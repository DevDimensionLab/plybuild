// Package workspacedef reads and updates the workspace definitions file
// ply-workspace.json under the workspace's projects.lock. Identifier, path
// and Git rules belong to the caller's check.
package workspacedef

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// File lives beside .ply, independently of disposable runtime data.
const File = "ply-workspace.json"

// Absent is the basis digest of a missing definitions file.
const Absent = "absent"

type Definitions struct {
	extensions
	FormatVersion int       `json:"format_version"`
	Projects      []Project `json:"projects"`
	Profiles      []Profile `json:"profiles,omitempty"`
}
type Agent struct {
	extensions
	Name     string        `json:"name"`
	Space    string        `json:"space,omitempty"`
	Role     string        `json:"role"`
	Repo     string        `json:"repo"`
	Work     string        `json:"work"`
	Provider string        `json:"provider,omitempty"`
	Model    string        `json:"model,omitempty"`
	Handoff  *AgentHandoff `json:"handoff,omitempty"`
	Read     []string      `json:"read"`
	Prompt   string        `json:"prompt"`
	Enabled  bool          `json:"enabled"`
	// Design says that the agent's work is design; absent when it is not.
	Design bool `json:"design,omitempty"`
}
type AgentHandoff struct {
	extensions
	File string `json:"file"`
	Form string `json:"form"`
}

type Project struct {
	extensions
	Agents     []Agent     `json:"agents,omitempty"`
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Wrapper    string      `json:"wrapper"`
	Repos      []Repo      `json:"repos"`
	Companions []Companion `json:"companions,omitempty"`
	Knowledge  *Knowledge  `json:"knowledge,omitempty"` // curated knowledge source; absent when not set
	// Relations start in a repository or part of the Project.
	Relations []Relation `json:"relations,omitempty"`
	// Groups gather nodes of the Project, in the order they are shown; a node
	// is in at most one group.
	Groups []Group `json:"groups,omitempty"`
	// Externals are the nodes outside the Project that its relations end in,
	// in the order they were registered.
	Externals []External `json:"externals,omitempty"`
	// GoToolchain is the Go version target of the Project's repositories, as
	// the toolchain line of go.mod writes it; absent when not set.
	GoToolchain string `json:"go_toolchain,omitempty"`
	// Owner is the name of the agent that keeps the registration of the
	// Project up to date; absent when not set. Reading keeps a name that no
	// agent of the Project has.
	Owner string `json:"owner,omitempty"`
}
type Repo struct {
	extensions
	ID      string `json:"id"`
	Path    string `json:"path"`
	Remote  string `json:"remote,omitempty"`  // clone URL; absent when the repository has none
	Wrapper string `json:"wrapper,omitempty"` // directory enclosing the repository; absent when not set
	// Category is what kind of repository this is, one of Categories; absent
	// when not set. Reading keeps any value as written.
	Category string `json:"category,omitempty"`
	// Parts are the registered directories of the repository that have a
	// category of their own.
	Parts []Part `json:"parts,omitempty"`
	// Purpose is one line on what the repository is for, and
	// UnderConstruction says that it is being built; each is absent when not set.
	Purpose           string `json:"purpose,omitempty"`
	UnderConstruction bool   `json:"under_construction,omitempty"`
}

// Part is a directory of a repository with its own category. Path is relative
// to the repository, with slashes. Purpose and UnderConstruction are as on Repo.
type Part struct {
	extensions
	Path              string `json:"path"`
	Category          string `json:"category"`
	Purpose           string `json:"purpose,omitempty"`
	UnderConstruction bool   `json:"under_construction,omitempty"`
}

// External is a node outside the Project, such as a service of others, that a
// relation can end in.
type External struct {
	extensions
	ID   string `json:"id"`
	Name string `json:"name"`
}

// NodeProperties are what set changes on a repository or a part: a nil field
// stays as it is, an empty purpose and false remove theirs.
type NodeProperties struct {
	Category, Purpose *string
	UnderConstruction *bool
}

// apply gives category, purpose and underConstruction the properties that are
// set, and reports whether that changed them.
func (props NodeProperties) apply(category, purpose *string, underConstruction *bool) bool {
	changed := false
	for _, field := range []struct{ to, from *string }{{category, props.Category}, {purpose, props.Purpose}} {
		if field.from != nil && *field.to != *field.from {
			*field.to, changed = *field.from, true
		}
	}
	if props.UnderConstruction != nil && *underConstruction != *props.UnderConstruction {
		*underConstruction, changed = *props.UnderConstruction, true
	}
	return changed
}

// Node is a repository of a Project, or the part Path of it, or the external
// External of the Project, which has no repository.
type Node struct {
	extensions
	Repo     string `json:"repo,omitempty"`
	Path     string `json:"path,omitempty"`
	External string `json:"external,omitempty"`
	Project  string `json:"project,omitempty"` // target Project of a relation, omitted for a local node
}

// Equal compares the known fields of two nodes.
func (n Node) Equal(other Node) bool {
	return n.Repo == other.Repo && n.Path == other.Path && n.External == other.External && n.Project == other.Project
}

// String is the node as the command line writes it: repo or repo:path, and
// "external <id>" for an external.
func (n Node) String() string {
	switch {
	case n.External != "":
		return "external " + n.External
	case n.Path == "":
		return n.Repo
	}
	return n.Repo + ":" + n.Path
}

// Relation says that node From has the relation Type, one of RelationTypes,
// to node To. To may name a repository or part in another Project.
// Type, From and To identify the relation. Strength is
// one of Strengths, and Label a short text shown with it; each is absent when
// not set. Reading keeps any value as written.
type Relation struct {
	extensions
	Type     string `json:"type"`
	Strength string `json:"strength,omitempty"`
	Label    string `json:"label,omitempty"`
	From     Node   `json:"from"`
	To       Node   `json:"to"`
}

// Is reports whether r and other are the same relation: the same type between
// the same nodes, whatever their strength and label.
func (r Relation) Is(other Relation) bool {
	return r.Type == other.Type && r.From.Equal(other.From) && r.To.Equal(other.To)
}

// Equal compares the known fields of two relations.
func (r Relation) Equal(other Relation) bool {
	return r.Is(other) && r.Strength == other.Strength && r.Label == other.Label
}

// Group gathers nodes of a Project under an optional Name. Area is one of
// GroupAreas and Kind one of GroupKinds or absent. Members keep their order.
// UnderConstruction says that the group is being built. Reading keeps any
// value as written.
type Group struct {
	extensions
	ID                string `json:"id"`
	Name              string `json:"name,omitempty"`
	Area              string `json:"area"`
	Kind              string `json:"kind,omitempty"`
	UnderConstruction bool   `json:"under_construction,omitempty"`
	Members           []Node `json:"members"`
}

// Equal compares the known fields of two groups, with their members in order.
func (g Group) Equal(other Group) bool {
	return g.ID == other.ID && g.Name == other.Name && g.Area == other.Area && g.Kind == other.Kind && g.UnderConstruction == other.UnderConstruction &&
		slices.EqualFunc(g.Members, other.Members, Node.Equal)
}

// String names the group as errors show it: its ID, with its name when set.
func (g Group) String() string {
	if g.Name == "" {
		return g.ID
	}
	return g.ID + " (" + g.Name + ")"
}

// GroupMember is node Node as a member of group Group.
type GroupMember struct {
	Group string
	Node  Node
}

// touches reports whether r starts or ends in repository repo, or in its part
// path when path is not empty.
func (r Relation) touches(repo, path string) bool {
	for _, n := range []Node{r.From, r.To} {
		if n.Project == "" && n.Repo == repo && (path == "" || n.Path == path) {
			return true
		}
	}
	return false
}

// categories is the fixed list of what a repository or a registered part of
// one can be.
var categories = []string{"ui", "service", "batch", "library", "contract", "cli", "infra", "docs", "other"}

// Categories is the fixed list of categories, in the order help shows them.
func Categories() []string { return slices.Clone(categories) }

// ValidCategory reports whether category is one of Categories.
func ValidCategory(category string) bool { return slices.Contains(categories, category) }

// relationTypes is the fixed list of what one node can be to another.
var relationTypes = []string{"backend", "contract_for", "client_for", "infra_for", "copy_of", "runs", "reads", "shows", "tests_with", "installs", "uses_library"}

// RelationTypes is the fixed list of relation types, in the order help shows them.
func RelationTypes() []string { return slices.Clone(relationTypes) }

// ValidRelationType reports whether relation is one of RelationTypes.
func ValidRelationType(relation string) bool { return slices.Contains(relationTypes, relation) }

// strengths is the fixed list of how tightly a relation binds its nodes.
var strengths = []string{"strong", "loose"}

// Strengths is the fixed list of relation strengths, in the order help shows them.
func Strengths() []string { return slices.Clone(strengths) }

// ValidStrength reports whether strength is one of Strengths.
func ValidStrength(strength string) bool { return slices.Contains(strengths, strength) }

// DefaultStrength is the strength of a relation of type relation that has no
// stored one: strong for backend, loose for the other RelationTypes, and empty
// for a type outside them.
func DefaultStrength(relation string) string {
	switch {
	case relation == "backend":
		return "strong"
	case ValidRelationType(relation):
		return "loose"
	}
	return ""
}

// groupAreas is the fixed list of where a group stands; groupKinds what a
// group can be besides a set of nodes.
var groupAreas, groupKinds = []string{"system", "support"}, []string{"app"}

// GroupAreas is the fixed list of group areas, in the order help shows them.
func GroupAreas() []string { return slices.Clone(groupAreas) }

// ValidGroupArea reports whether area is one of GroupAreas.
func ValidGroupArea(area string) bool { return slices.Contains(groupAreas, area) }

// GroupKinds is the fixed list of group kinds, in the order help shows them.
func GroupKinds() []string { return slices.Clone(groupKinds) }

// ValidGroupKind reports whether kind is one of GroupKinds.
func ValidGroupKind(kind string) bool { return slices.Contains(groupKinds, kind) }

// Equal compares the known fields of two repository definitions, with their parts.
func (r Repo) Equal(other Repo) bool {
	return r.ID == other.ID && r.Path == other.Path && r.Remote == other.Remote && r.Wrapper == other.Wrapper && r.Category == other.Category &&
		r.Purpose == other.Purpose && r.UnderConstruction == other.UnderConstruction &&
		slices.EqualFunc(r.Parts, other.Parts, func(a, b Part) bool {
			return a.Path == b.Path && a.Category == b.Category && a.Purpose == b.Purpose && a.UnderConstruction == b.UnderConstruction
		})
}

const PlanningRole = "planning"

// Companion is a directory with a role in a Project: planning, docs or other.
// It may also be one of the Project's repositories; a planning repository is
// both a repository and a companion with role planning.
type Companion struct {
	extensions
	Role string `json:"role"`
	Path string `json:"path"`
	// Repos names repo or repo:path targets. An empty list covers the whole Project.
	Repos []string `json:"repos,omitempty"`
}

// Is reports whether c is the companion with role at path.
func (c Companion) Is(role, path string) bool { return c.Role == role && c.Path == path }

// Covers reports whether c plans for repository repo: it names the
// repository, or names none and so covers the whole Project.
func (c Companion) Covers(repo string) bool {
	return len(c.Repos) == 0 || slices.Contains(c.Repos, repo)
}

func PlanningTarget(value string) Node {
	repo, path, _ := strings.Cut(value, ":")
	return Node{Repo: repo, Path: path}
}

func (c Companion) PartTargets(repo string) []string {
	var parts []string
	for _, name := range c.Repos {
		target := PlanningTarget(name)
		if target.Repo == repo && target.Path != "" {
			parts = append(parts, name)
		}
	}
	return parts
}

func (c *Companion) AddTargets(targets []string) bool {
	if len(c.Repos) == 0 || len(targets) == 0 {
		return false
	}
	return c.SetTargets(append(slices.Clone(c.Repos), targets...))
}

func (c *Companion) SetTargets(targets []string) bool {
	selected := make(map[string]bool, len(targets))
	for _, name := range targets {
		selected[name] = true
	}
	var names []string
	for name := range selected {
		node := PlanningTarget(name)
		if node.Path == "" || !selected[node.Repo] {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	if slices.Equal(names, slices.Sorted(slices.Values(c.Repos))) {
		return false
	}
	c.Repos = names
	return true
}

// Knowledge points to a Project's curated knowledge: the directory Path,
// relative to the worktree of the Project repository Repo. Only the knowledge
// command checks it, so a bad pointer never stops reading the workspace.
type Knowledge struct {
	extensions
	Repo string `json:"repo"`
	Path string `json:"path"`
}

// Effect is what an Update did to the definitions file.
type Effect string

const (
	NotAttempted Effect = "not_attempted"
	Completed    Effect = "completed"
	NoEffect     Effect = "no_effect"
	Unknown      Effect = "unknown"
)

type Result struct {
	Effect  Effect
	Changed bool
}

type Kind string

const (
	KindUsage      Kind = "usage"
	KindNotRegular Kind = "not_regular"
	KindInvalid    Kind = "invalid"
	KindSchema     Kind = "schema"
	KindFormat     Kind = "format"
	KindMissing    Kind = "missing"
	KindNotFound   Kind = "not_found"
	KindConflict   Kind = "conflict"
	KindPublish    Kind = "publish"
	KindReadback   Kind = "readback"
)

type Error struct {
	Kind   Kind
	Path   string
	Detail string
	Err    error
}

func (e *Error) Error() string {
	message := string(e.Kind)
	if e.Path != "" {
		message += " " + e.Path
	}
	if e.Detail != "" {
		message += ": " + e.Detail
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

func (e *Error) Unwrap() error { return e.Err }

// Read returns the definitions and the digest of their raw bytes, or
// (nil, Absent, nil) when the file does not exist. OS errors are returned as is.
func Read(root string) (*Definitions, string, error) {
	path := filepath.Join(root, File)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, Absent, nil
	}
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0 {
		return nil, "", &Error{Kind: KindNotRegular, Path: path, Detail: "definitions must be a regular file"}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	defs, err := decode(path, raw)
	if err != nil {
		return nil, "", err
	}
	return defs, digest(raw), nil
}

func decode(path string, raw []byte) (*Definitions, error) {
	if _, err := canonicaljson.DecodeStrict(raw); err != nil {
		return nil, &Error{Kind: KindInvalid, Path: path, Detail: "invalid definitions", Err: err}
	}
	var out Definitions
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &Error{Kind: KindSchema, Path: path, Detail: err.Error()}
	}
	if out.FormatVersion != 1 || out.Projects == nil {
		return nil, &Error{Kind: KindFormat, Path: path, Detail: "expected format_version 1 and projects array"}
	}
	for _, p := range out.Projects {
		if p.GoToolchain != "" && !goToolchain.MatchString(p.GoToolchain) {
			return nil, &Error{Kind: KindSchema, Path: path, Detail: fmt.Sprintf("go_toolchain of Project %s must be a Go version like go1.27.4", p.ID)}
		}
		for _, r := range p.Repos {
			if len(r.Remote) > maxRemoteBytes || strings.IndexFunc(r.Remote, unicode.IsSpace) >= 0 || strings.IndexFunc(r.Remote, unicode.IsControl) >= 0 {
				return nil, &Error{Kind: KindSchema, Path: path, Detail: fmt.Sprintf("remote of repository %s in Project %s must be one URL without spaces", r.ID, p.ID)}
			}
		}
	}
	if _, err := transferExtensions(raw, &out, false); err != nil {
		return nil, &Error{Kind: KindSchema, Path: path, Detail: err.Error()}
	}
	return &out, nil
}

func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// maxRemoteBytes bounds a remote URL.
const maxRemoteBytes = 1024

// AddRepo appends {id, path, remote, category} to project's repos. An
// identical member is no change, and an empty remote or category matches any;
// a member without remote or category gets the one given. The same id with
// another path, remote or category is a conflict.
func AddRepo(d *Definitions, project, id, path, remote, category string) (bool, error) {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		for j, r := range p.Repos {
			if r.ID != id {
				continue
			}
			switch {
			case r.Path != path:
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is already defined with path %s", id, project, r.Path)}
			case remote != "" && r.Remote != "" && r.Remote != remote:
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is already defined with remote %s", id, project, r.Remote)}
			case category != "" && r.Category != "" && r.Category != category:
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is already defined with category %s", id, project, r.Category)}
			}
			changed := false
			if r.Remote == "" && remote != "" {
				p.Repos[j].Remote, changed = remote, true
			}
			if r.Category == "" && category != "" {
				p.Repos[j].Category, changed = category, true
			}
			return changed, nil
		}
		p.Repos = append(p.Repos, Repo{ID: id, Path: path, Remote: remote, Category: category})
		return true, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// SetRepo gives the member id of project the properties that are set,
// replacing those it has. The same properties are no change.
func SetRepo(d *Definitions, project, id string, props NodeProperties) (bool, error) {
	repo, err := member(d, project, id)
	if err != nil {
		return false, err
	}
	return props.apply(&repo.Category, &repo.Purpose, &repo.UnderConstruction), nil
}

// member is the member id of project in d.
func member(d *Definitions, project, id string) (*Repo, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return nil, err
	}
	for j := range p.Repos {
		if p.Repos[j].ID == id {
			return &p.Repos[j], nil
		}
	}
	return nil, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("repository %s is not a member of Project %s", id, project)}
}

// definedProject is Project project in d.
func definedProject(d *Definitions, project string) (*Project, error) {
	for i := range d.Projects {
		if d.Projects[i].ID == project {
			return &d.Projects[i], nil
		}
	}
	return nil, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// SetPart gives the part path of member repo of project the properties that
// are set, creating the part when the repository has none at path; a new part
// needs a category. The same properties are no change.
func SetPart(d *Definitions, project, repo, path string, props NodeProperties) (bool, error) {
	r, err := member(d, project, repo)
	if err != nil {
		return false, err
	}
	parts := slices.Clone(r.Parts)
	i := slices.IndexFunc(parts, func(part Part) bool { return part.Path == path })
	if i < 0 {
		if props.Category == nil {
			return false, &Error{Kind: KindUsage, Detail: fmt.Sprintf("%s is no registered part; a new part needs a category", Node{Repo: repo, Path: path})}
		}
		parts, i = append(parts, Part{Path: path}), len(parts)
	}
	if !props.apply(&parts[i].Category, &parts[i].Purpose, &parts[i].UnderConstruction) {
		return false, nil
	}
	r.Parts = parts
	return true, nil
}

// RemovePart removes the part path of member repo of project, the relations
// that touch it and its group membership, which it returns. An absent part is
// no change.
func RemovePart(d *Definitions, project, repo, path string) (bool, []Relation, []GroupMember, error) {
	r, err := member(d, project, repo)
	if err != nil {
		return false, nil, nil, err
	}
	i := slices.IndexFunc(r.Parts, func(part Part) bool { return part.Path == path })
	if i < 0 {
		return false, nil, nil, nil
	}
	if r.Parts = append(slices.Clone(r.Parts[:i]), r.Parts[i+1:]...); len(r.Parts) == 0 {
		r.Parts = nil
	}
	p, _ := definedProject(d, project)
	var removed []Relation
	var members []GroupMember
	p.Relations, removed = withoutRelations(p.Relations, repo, path)
	p.Groups, members = withoutMembers(p.Groups, repo, path)
	p.Companions = rewriteCompanionTargets(p.Companions, repo, path, "")
	return true, removed, members, nil
}

// RepoGroupMembers is the group members of project that are member repo or
// one of its parts, as RemoveRepo removes them; nil when there are none.
func RepoGroupMembers(d *Definitions, project, repo string) []GroupMember {
	p, err := definedProject(d, project)
	if err != nil {
		return nil
	}
	_, members := withoutMembers(p.Groups, repo, "")
	return members
}

// withoutMembers is groups, in a new slice, without the members that are
// repository repo (its part path when path is not empty), and those members.
// A group keeps its place when it loses every member; groups is returned as
// given when no member goes.
func withoutMembers(groups []Group, repo, path string) ([]Group, []GroupMember) {
	is := func(n Node) bool { return n.Repo == repo && (path == "" || n.Path == path) }
	if !slices.ContainsFunc(groups, func(g Group) bool { return slices.ContainsFunc(g.Members, is) }) {
		return groups, nil
	}
	out := slices.Clone(groups)
	var removed []GroupMember
	for i, g := range out {
		kept := []Node{}
		for _, n := range g.Members {
			if is(n) {
				removed = append(removed, GroupMember{g.ID, n})
			} else {
				kept = append(kept, n)
			}
		}
		out[i].Members = kept
	}
	return out, removed
}

// RepoRelations is the relations of project that touch member repo or one of
// its parts, as RemoveRepo removes them; nil when there are none.
func RepoRelations(d *Definitions, project, repo string) []Relation {
	p, err := definedProject(d, project)
	if err != nil {
		return nil
	}
	_, touching := withoutRelations(p.Relations, repo, "")
	return touching
}

// withoutRelations splits relations, in a new slice, into those that do not
// touch repository repo (its part path when path is not empty) and those that
// do. Each is nil when empty.
func withoutRelations(relations []Relation, repo, path string) (kept, removed []Relation) {
	for _, r := range relations {
		if r.touches(repo, path) {
			removed = append(removed, r)
		} else {
			kept = append(kept, r)
		}
	}
	return kept, removed
}

// RequireNode checks the registration of a repository or part in p.
func (p *Project) RequireNode(n Node) error {
	for _, r := range p.Repos {
		if r.ID == n.Repo && (n.Path == "" || slices.ContainsFunc(r.Parts, func(part Part) bool { return part.Path == n.Path })) {
			return nil
		}
	}
	return &Error{Kind: KindNotFound, Detail: fmt.Sprintf("%s is no repository or registered part of Project %s", n, p.ID)}
}

// inProject checks the Project qualifier and gives a local target its stored form.
func (r Relation) inProject(project string) (Relation, error) {
	if r.From.Project != "" {
		return r, &Error{Kind: KindUsage, Detail: "only the target of a relation may name a Project"}
	}
	if r.To.Project != "" && r.To.External != "" {
		return r, &Error{Kind: KindUsage, Detail: "an external relation target cannot name a Project"}
	}
	if r.To.Project == project {
		r.To.Project = ""
	}
	return r, nil
}

// relationEnds checks both registrations in the same definitions snapshot.
func (p *Project) relationEnds(d *Definitions, relation Relation) error {
	if relation.From.External != "" {
		return &Error{Kind: KindUsage, Detail: fmt.Sprintf("a relation starts in a repository or part, not in %s", relation.From)}
	}
	if err := p.RequireNode(relation.From); err != nil {
		return err
	}
	if to := relation.To.External; to != "" {
		if !slices.ContainsFunc(p.Externals, func(e External) bool { return e.ID == to }) {
			return &Error{Kind: KindNotFound, Detail: fmt.Sprintf("external %s is not defined in Project %s", to, p.ID)}
		}
		return nil
	}
	target, err := definedProject(d, cmp.Or(relation.To.Project, p.ID))
	if err != nil {
		return err
	}
	return target.RequireNode(relation.To)
}

// AddRelation gives project relation as a whole: a relation with its type and
// nodes takes the strength and label of relation in its place, and another is
// added last. From must be a repository of the Project or a registered part of
// one. To can also name a repository or part of another Project, or an external
// of the owning Project. The same relation is no change.
func AddRelation(d *Definitions, project string, relation Relation) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	relation, err = relation.inProject(project)
	if err != nil {
		return false, err
	}
	if err := p.relationEnds(d, relation); err != nil {
		return false, err
	}
	i := slices.IndexFunc(p.Relations, relation.Is)
	switch {
	case i < 0:
		p.Relations = append(slices.Clone(p.Relations), relation)
	case p.Relations[i].Equal(relation):
		return false, nil
	default:
		p.Relations = slices.Clone(p.Relations)
		p.Relations[i].Strength, p.Relations[i].Label = relation.Strength, relation.Label
	}
	return true, nil
}

// RemoveRelation removes the relation of project with the type and nodes of
// relation. A relation that is not there is no change.
func RemoveRelation(d *Definitions, project string, relation Relation) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	relation, err = relation.inProject(project)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(p.Relations, relation.Is)
	if i < 0 {
		return false, nil
	}
	if p.Relations = append(slices.Clone(p.Relations[:i]), p.Relations[i+1:]...); len(p.Relations) == 0 {
		p.Relations = nil
	}
	return true, nil
}

// SetGroup gives project the group with the ID of group, replacing the group
// with that ID in its place or adding it last. Its members must be repositories
// of the Project or registered parts of one, each named once and in no other
// group. A member that stays keeps its unknown fields. The same group is no
// change.
func SetGroup(d *Definitions, project string, group Group) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	for i, n := range group.Members {
		if n.Project != "" {
			return false, &Error{Kind: KindUsage, Detail: "a group member cannot name a Project"}
		}
		if n.External != "" {
			return false, &Error{Kind: KindUsage, Detail: fmt.Sprintf("%s cannot be a group member", n)}
		}
		if err := p.RequireNode(n); err != nil {
			return false, err
		}
		if slices.ContainsFunc(group.Members[:i], n.Equal) {
			return false, &Error{Kind: KindUsage, Detail: fmt.Sprintf("%s is named twice in group %s", n, group.ID)}
		}
		for _, other := range p.Groups {
			if other.ID != group.ID && slices.ContainsFunc(other.Members, n.Equal) {
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("%s is in group %s; a node is in at most one group", n, other)}
			}
		}
	}
	i := slices.IndexFunc(p.Groups, func(g Group) bool { return g.ID == group.ID })
	if i < 0 {
		p.Groups = append(slices.Clone(p.Groups), group)
		return true, nil
	}
	if p.Groups[i].Equal(group) {
		return false, nil
	}
	group.extensions = p.Groups[i].extensions
	group.Members = slices.Clone(group.Members)
	for j, n := range group.Members {
		if k := slices.IndexFunc(p.Groups[i].Members, n.Equal); k >= 0 {
			group.Members[j].extensions = p.Groups[i].Members[k].extensions
		}
	}
	p.Groups = slices.Clone(p.Groups)
	p.Groups[i] = group
	return true, nil
}

// RemoveGroup removes group id from project; its nodes stay. A group that is
// not there is no change.
func RemoveGroup(d *Definitions, project, id string) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(p.Groups, func(g Group) bool { return g.ID == id })
	if i < 0 {
		return false, nil
	}
	if p.Groups = append(slices.Clone(p.Groups[:i]), p.Groups[i+1:]...); len(p.Groups) == 0 {
		p.Groups = nil
	}
	return true, nil
}

// SetExternal gives project the external with the ID of external, replacing
// the name of the external with that ID in its place, with its unknown fields,
// or adding it last. The same external is no change.
func SetExternal(d *Definitions, project string, external External) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(p.Externals, func(e External) bool { return e.ID == external.ID })
	switch {
	case i < 0:
		p.Externals = append(slices.Clone(p.Externals), external)
	case p.Externals[i].Name == external.Name:
		return false, nil
	default:
		p.Externals = slices.Clone(p.Externals)
		p.Externals[i].Name = external.Name
	}
	return true, nil
}

// RemoveExternal removes external id from project. An external that a
// relation ends in is a conflict that names the relations; one that is not
// there is no change.
func RemoveExternal(d *Definitions, project, id string) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(p.Externals, func(e External) bool { return e.ID == id })
	if i < 0 {
		return false, nil
	}
	var relations []string
	for _, r := range p.Relations {
		if r.To.External == id {
			relations = append(relations, r.Type+" "+r.From.String()+" -> "+r.To.String())
		}
	}
	if len(relations) > 0 {
		return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("external %s has relations: %s; remove them first", id, strings.Join(relations, "; "))}
	}
	if p.Externals = append(slices.Clone(p.Externals[:i]), p.Externals[i+1:]...); len(p.Externals) == 0 {
		p.Externals = nil
	}
	return true, nil
}

// RemoveRepo removes the member {id, path} from project's repos, with its
// parts, the relations that touch it or one of them and their group
// membership and planning targets. An absent id is no change;
// the same id with another path is a conflict.
func RemoveRepo(d *Definitions, project, id, path string) (bool, error) {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		for j, r := range p.Repos {
			if r.ID == id && r.Path != path {
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is defined with path %s, not %s", id, project, r.Path, path)}
			}
			if r.ID == id {
				p.Repos = append(append([]Repo{}, p.Repos[:j]...), p.Repos[j+1:]...)
				p.Relations, _ = withoutRelations(p.Relations, id, "")
				p.Groups, _ = withoutMembers(p.Groups, id, "")
				p.Companions = rewriteCompanionTargets(p.Companions, id, "", "")
				return true, nil
			}
		}
		return false, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// RemoveCompanions removes the companions of project with path, whatever their
// role, into a new slice, and reports whether there were any.
func RemoveCompanions(d *Definitions, project, path string) bool {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		var kept []Companion
		for _, c := range p.Companions {
			if c.Path != path {
				kept = append(kept, c)
			}
		}
		if len(kept) == len(p.Companions) {
			return false
		}
		p.Companions = kept
		return true
	}
	return false
}

// MoveRepo gives the member id of project the ID newID, the path and the
// remote, keeping its wrapper, category and parts; the agents, relations,
// group members and companions that name it follow the new ID. newID may be id; another member's ID is a
// conflict. An identical member is no change.
func MoveRepo(d *Definitions, project, id, newID, path, remote string) (bool, error) {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		member := -1
		for j, r := range p.Repos {
			if r.ID == newID && newID != id {
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is already defined", newID, project)}
			}
			if r.ID == id {
				member = j
			}
		}
		if member < 0 {
			return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("repository %s is not a member of Project %s", id, project)}
		}
		r := &p.Repos[member]
		if r.ID == newID && r.Path == path && r.Remote == remote {
			return false, nil
		}
		if newID != id {
			if err := renameRelationRepo(d, project, id, newID); err != nil {
				return false, err
			}
		}
		r.ID, r.Path, r.Remote = newID, path, remote
		for i := range p.Agents {
			if p.Agents[i].Repo == id {
				p.Agents[i].Repo = newID
			}
		}
		if slices.ContainsFunc(p.Groups, func(g Group) bool { return slices.ContainsFunc(g.Members, func(n Node) bool { return n.Repo == id }) }) {
			p.Groups = slices.Clone(p.Groups)
			for i := range p.Groups {
				p.Groups[i].Members = slices.Clone(p.Groups[i].Members)
				for j := range p.Groups[i].Members {
					if p.Groups[i].Members[j].Repo == id {
						p.Groups[i].Members[j].Repo = newID
					}
				}
			}
		}
		p.Companions = rewriteCompanionTargets(p.Companions, id, "", newID)
		return true, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// renameRelationRepo applies the rename only after all affected Projects accept it.
func renameRelationRepo(d *Definitions, project, id, newID string) error {
	updates := make([][]Relation, len(d.Projects))
	for i, owner := range d.Projects {
		relations, err := relationsRenamingRepo(owner, project, id, newID)
		if err != nil {
			return err
		}
		updates[i] = relations
	}
	for i, relations := range updates {
		d.Projects[i].Relations = relations
	}
	return nil
}

// relationsRenamingRepo checks each new identity against the other relations of its owner.
func relationsRenamingRepo(owner Project, project, id, newID string) ([]Relation, error) {
	relations := slices.Clone(owner.Relations)
	for i, r := range owner.Relations {
		if owner.ID == project && r.From.Repo == id {
			r.From.Repo = newID
		}
		targetProject := cmp.Or(r.To.Project, owner.ID)
		if targetProject == project && r.To.Repo == id {
			r.To.Repo = newID
		}
		if r.Is(owner.Relations[i]) {
			continue
		}
		if slices.ContainsFunc(relations, r.Is) {
			return nil, &Error{Kind: KindConflict, Detail: fmt.Sprintf("move would duplicate relation %s: %s -> %s (Project %s) in Project %s", r.Type, r.From, r.To, targetProject, owner.ID)}
		}
		relations[i] = r
	}
	return relations, nil
}

// RenameAgent gives the agent name of project the name newName; every other
// field, its repo too, stays, and a Project it owns names it newName. A newName that an agent of any Project has is a
// conflict: a name identifies one agent in the whole workspace.
func RenameAgent(d *Definitions, project, name, newName string) (bool, error) {
	var found *Agent
	defined := false
	for i := range d.Projects {
		p := &d.Projects[i]
		defined = defined || p.ID == project
		for j := range p.Agents {
			a := &p.Agents[j]
			if a.Name == newName {
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("agent %s is already defined in Project %s", newName, p.ID)}
			}
			if a.Name == name && p.ID == project {
				found = a
			}
		}
	}
	switch {
	case !defined:
		return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
	case found == nil:
		return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("agent %s is not defined in Project %s", name, project)}
	}
	found.Name = newName
	d.renameProfileMember(name, newName)
	for i := range d.Projects {
		if d.Projects[i].ID == project && d.Projects[i].Owner == name {
			d.Projects[i].Owner = newName
		}
	}
	return true, nil
}

// SetOwner makes the agent owner, defined in project, the owner of project;
// an empty owner removes it. A name no agent of project has is not found, with
// the names that are defined. The same owner is no change.
func SetOwner(d *Definitions, project, owner string) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	if owner != "" && !slices.ContainsFunc(p.Agents, func(a Agent) bool { return a.Name == owner }) {
		defined := "it defines no agents"
		if len(p.Agents) > 0 {
			var names []string
			for _, a := range p.Agents {
				names = append(names, a.Name)
			}
			defined = "defined agents: " + strings.Join(names, ", ")
		}
		return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("agent %s is not defined in Project %s; %s", owner, project, defined)}
	}
	changed := p.Owner != owner
	p.Owner = owner
	return changed, nil
}

// SetKnowledge points project to its curated knowledge k, whose repository
// must be a member of project; nil removes it. The same pointer is no change.
func SetKnowledge(d *Definitions, project string, k *Knowledge) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	if k != nil {
		if _, err := member(d, project, k.Repo); err != nil {
			return false, err
		}
	}
	if (p.Knowledge == nil) == (k == nil) && (k == nil || (p.Knowledge.Repo == k.Repo && p.Knowledge.Path == k.Path)) {
		return false, nil
	}
	p.Knowledge = k
	return true, nil
}

func rewriteCompanionTargets(companions []Companion, repo, path, newRepo string) []Companion {
	var out []Companion
	for _, c := range companions {
		var kept []string
		removedPart := false
		for _, name := range c.Repos {
			node := PlanningTarget(name)
			switch {
			case node.Repo != repo || (path != "" && node.Path != path):
				kept = append(kept, name)
			case newRepo != "":
				node.Repo = newRepo
				kept = append(kept, node.String())
			case node.Path != "":
				removedPart = true
			}
		}
		if c.Role == PlanningRole && removedPart && len(kept) == 0 {
			continue
		}
		c.Repos = kept
		out = append(out, c)
	}
	return out
}

// goToolchain is a released Go version as the toolchain line of go.mod names it.
var goToolchain = regexp.MustCompile(`^go[0-9]+\.[0-9]+\.[0-9]+$`)

// SetGoToolchain sets the Go version target of project. The same value is no
// change; a value that is not a released Go version is a usage error.
func SetGoToolchain(d *Definitions, project, toolchain string) (bool, error) {
	if !goToolchain.MatchString(toolchain) {
		return false, &Error{Kind: KindUsage, Detail: fmt.Sprintf("Go version %q must look like go1.27.4", toolchain)}
	}
	for i := range d.Projects {
		if d.Projects[i].ID != project {
			continue
		}
		changed := d.Projects[i].GoToolchain != toolchain
		d.Projects[i].GoToolchain = toolchain
		return changed, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// hooks is a private, per-call test seam; production has no mutable hooks.
type hooks struct {
	beforeFresh func()
	replace     func(string, []byte, fs.FileMode) error
}

func systemHooks() hooks {
	return hooks{beforeFresh: func() {}, replace: atomicfile.Replace}
}

// Create writes definitions without Projects when root has none, while
// holding <root>/.ply/projects.lock. Existing definitions are left unchanged.
func Create(root string) error {
	return WithLock(root, func() error {
		path := filepath.Join(root, File)
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		raw, err := json.MarshalIndent(Definitions{FormatVersion: 1, Projects: []Project{}}, "", "  ")
		if err != nil {
			return err
		}
		return atomicfile.Replace(path, append(raw, '\n'), 0o644)
	})
}

// Update applies mutate to a copy of the definitions whose digest is basis
// while holding <root>/.ply/projects.lock. check runs on the current
// definitions and on a changed candidate before anything is written; it must
// not take projects.lock. Lock and release failures are filelock errors.
func Update(root, basis string, mutate func(*Definitions) (bool, error), check func(Definitions) error) (Result, error) {
	return update(root, basis, mutate, check, systemHooks())
}

func update(root, basis string, mutate func(*Definitions) (bool, error), check func(Definitions) error, h hooks) (Result, error) {
	if mutate == nil || check == nil {
		return Result{Effect: NotAttempted}, &Error{Kind: KindUsage, Detail: "mutate and check are required"}
	}
	result := Result{Effect: NotAttempted}
	err := WithLock(root, func() error {
		var err error
		result, err = updateLocked(root, basis, mutate, check, h)
		return err
	})
	return result, err
}

// Apply is Update against the definitions as they are under the lock, so
// concurrent Applies serialize instead of conflicting.
func Apply(root string, mutate func(*Definitions) (bool, error), check func(Definitions) error) (Result, error) {
	if mutate == nil || check == nil {
		return Result{Effect: NotAttempted}, &Error{Kind: KindUsage, Detail: "mutate and check are required"}
	}
	result := Result{Effect: NotAttempted}
	err := WithLock(root, func() error {
		_, basis, err := Read(root)
		if err != nil {
			return err
		}
		result, err = updateLocked(root, basis, mutate, check, systemHooks())
		return err
	})
	return result, err
}

// WithLock runs fn while holding <root>/.ply/projects.lock, the lock Update
// takes. fn must not take projects.lock. Lock and release failures are
// filelock errors; a release failure after fn failed is errors.Join(fnErr, releaseErr).
// fn's own error is returned unchanged.
func WithLock(root string, fn func() error) error {
	if fn == nil {
		return &Error{Kind: KindUsage, Detail: "fn is required"}
	}
	lock, err := filelock.Acquire(filepath.Join(root, ".ply", "projects.lock"), filelock.Options{})
	if err != nil {
		return err
	}
	err = fn()
	if releaseErr := lock.Release(); releaseErr != nil {
		if err != nil {
			return errors.Join(err, releaseErr)
		}
		return releaseErr
	}
	return err
}

func updateLocked(root, basis string, mutate func(*Definitions) (bool, error), check func(Definitions) error, h hooks) (Result, error) {
	path := filepath.Join(root, File)
	notAttempted := Result{Effect: NotAttempted}
	current, currentDigest, err := Read(root)
	if err != nil {
		return notAttempted, err
	}
	if current == nil {
		return notAttempted, &Error{Kind: KindMissing, Path: path, Detail: "definitions do not exist"}
	}
	if currentDigest != basis {
		return notAttempted, &Error{Kind: KindConflict, Path: path, Detail: "definitions changed since they were read"}
	}
	if err := check(clone(*current)); err != nil {
		return notAttempted, err
	}
	candidate := clone(*current)
	changed, err := mutate(&candidate)
	if err != nil {
		return notAttempted, err
	}
	if !changed {
		return Result{Effect: Completed}, nil
	}
	if err := check(clone(candidate)); err != nil {
		return notAttempted, err
	}
	raw, err := marshalDefinitions(&candidate)
	if err != nil {
		return notAttempted, err
	}
	raw = append(raw, '\n')

	// A fresh raw read narrows the window against editors that ignore the lock;
	// it is not an atomic compare-and-swap.
	h.beforeFresh()
	info, err := os.Lstat(path)
	if err != nil {
		return notAttempted, err
	}
	fresh, err := os.ReadFile(path)
	if err != nil {
		return notAttempted, err
	}
	if digest(fresh) != basis {
		return notAttempted, &Error{Kind: KindConflict, Path: path, Detail: "definitions changed before they were replaced"}
	}
	replaced := h.replace(path, raw, info.Mode().Perm())
	_, after, readErr := Read(root)
	switch {
	case readErr == nil && after == digest(raw):
		return Result{Effect: Completed, Changed: true}, nil
	case readErr == nil && after == basis:
		return Result{Effect: NoEffect}, &Error{Kind: KindPublish, Path: path, Detail: "definitions were not replaced", Err: replaced}
	default:
		cause := replaced
		if cause == nil {
			cause = readErr
		} else if readErr != nil {
			cause = errors.Join(replaced, readErr)
		}
		return Result{Effect: Unknown}, &Error{Kind: KindReadback, Path: path, Detail: "definitions hold unexpected content after replacement", Err: cause}
	}
}

func clone(d Definitions) Definitions {
	out := d
	out.Profiles = slices.Clone(d.Profiles)
	for i, p := range out.Profiles {
		out.Profiles[i].Agents = slices.Clone(p.Agents)
	}
	out.Projects = make([]Project, len(d.Projects))
	for i, p := range d.Projects {
		// Keep nil and empty slices apart: they marshal as null and [].
		if p.Repos != nil {
			p.Repos = append([]Repo{}, p.Repos...)
			for j := range p.Repos {
				p.Repos[j].Parts = slices.Clone(p.Repos[j].Parts)
			}
		}
		p.Relations = slices.Clone(p.Relations)
		p.Externals = slices.Clone(p.Externals)
		if p.Groups != nil {
			p.Groups = slices.Clone(p.Groups)
			for j := range p.Groups {
				p.Groups[j].Members = slices.Clone(p.Groups[j].Members)
			}
		}
		if p.Companions != nil {
			p.Companions = append([]Companion{}, p.Companions...)
			for j := range p.Companions {
				p.Companions[j].Repos = slices.Clone(p.Companions[j].Repos)
			}
		}
		if p.Knowledge != nil {
			knowledge := *p.Knowledge
			p.Knowledge = &knowledge
		}
		if p.Agents != nil {
			p.Agents = append([]Agent{}, p.Agents...)
			for j := range p.Agents {
				a := &p.Agents[j]
				if a.Read != nil {
					a.Read = append([]string{}, a.Read...)
				}
				if a.Handoff != nil {
					h := *a.Handoff
					a.Handoff = &h
				}
			}
		}
		out.Projects[i] = p
	}
	return out
}
