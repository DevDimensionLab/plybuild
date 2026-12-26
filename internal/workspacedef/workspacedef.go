// Package workspacedef reads and updates the workspace definitions file
// ply-workspace.json under the workspace's projects.lock. Identifier, path
// and Git rules belong to the caller's check.
package workspacedef

import (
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
}
type Agent struct {
	extensions
	Name     string        `json:"name"`
	Role     string        `json:"role"`
	Repo     string        `json:"repo"`
	Work     string        `json:"work"`
	Provider string        `json:"provider,omitempty"`
	Model    string        `json:"model,omitempty"`
	Handoff  *AgentHandoff `json:"handoff,omitempty"`
	Read     []string      `json:"read"`
	Prompt   string        `json:"prompt"`
	Enabled  bool          `json:"enabled"`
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
	// Relations join nodes of the Project: its repositories and their parts.
	Relations []Relation `json:"relations,omitempty"`
	// Groups gather nodes of the Project, in the order they are shown; a node
	// is in at most one group.
	Groups []Group `json:"groups,omitempty"`
	// GoToolchain is the Go version target of the Project's repositories, as
	// the toolchain line of go.mod writes it; absent when not set.
	GoToolchain string `json:"go_toolchain,omitempty"`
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
}

// Part is a directory of a repository with its own category. Path is relative
// to the repository, with slashes.
type Part struct {
	extensions
	Path     string `json:"path"`
	Category string `json:"category"`
}

// Node is a repository of a Project, or the part Path of it.
type Node struct {
	extensions
	Repo string `json:"repo"`
	Path string `json:"path,omitempty"`
}

// Equal compares the known fields of two nodes.
func (n Node) Equal(other Node) bool { return n.Repo == other.Repo && n.Path == other.Path }

// String is the node as the command line writes it: repo or repo:path.
func (n Node) String() string {
	if n.Path == "" {
		return n.Repo
	}
	return n.Repo + ":" + n.Path
}

// Relation says that node From has the relation Type, one of RelationTypes,
// to node To of the same Project. Type, From and To identify it. Strength is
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
// Reading keeps any value as written.
type Group struct {
	extensions
	ID      string `json:"id"`
	Name    string `json:"name,omitempty"`
	Area    string `json:"area"`
	Kind    string `json:"kind,omitempty"`
	Members []Node `json:"members"`
}

// Equal compares the known fields of two groups, with their members in order.
func (g Group) Equal(other Group) bool {
	return g.ID == other.ID && g.Name == other.Name && g.Area == other.Area && g.Kind == other.Kind && slices.EqualFunc(g.Members, other.Members, Node.Equal)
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
		if n.Repo == repo && (path == "" || n.Path == path) {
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
var relationTypes = []string{"backend", "contract_for", "client_for", "infra_for", "copy_of", "runs", "reads", "shows", "tests_with", "installs"}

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
		slices.EqualFunc(r.Parts, other.Parts, func(a, b Part) bool { return a.Path == b.Path && a.Category == b.Category })
}

// Companion is a directory with a role in a Project: planning, docs or other.
// It may also be one of the Project's repositories; a planning repository is
// both a repository and a companion with role planning.
type Companion struct {
	extensions
	Role string `json:"role"`
	Path string `json:"path"`
	// Repos is the repositories of the Project a planning companion plans
	// for; absent or empty means the whole Project.
	Repos []string `json:"repos,omitempty"`
}

// Is reports whether c is the companion with role at path.
func (c Companion) Is(role, path string) bool { return c.Role == role && c.Path == path }

// Covers reports whether c plans for repository repo: it names the
// repository, or names none and so covers the whole Project.
func (c Companion) Covers(repo string) bool {
	return len(c.Repos) == 0 || slices.Contains(c.Repos, repo)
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

// SetRepoCategory gives the member id of project the category, replacing
// another. The same category is no change.
func SetRepoCategory(d *Definitions, project, id, category string) (bool, error) {
	repo, err := member(d, project, id)
	if err != nil || repo.Category == category {
		return false, err
	}
	repo.Category = category
	return true, nil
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

// SetPart gives the part path of member repo of project the category,
// creating the part when the repository has none at path. The same category is
// no change.
func SetPart(d *Definitions, project, repo, path, category string) (bool, error) {
	r, err := member(d, project, repo)
	if err != nil {
		return false, err
	}
	for i, part := range r.Parts {
		if part.Path != path {
			continue
		}
		if part.Category == category {
			return false, nil
		}
		r.Parts = slices.Clone(r.Parts)
		r.Parts[i].Category = category
		return true, nil
	}
	r.Parts = append(slices.Clone(r.Parts), Part{Path: path, Category: category})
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

// hasNode reports whether n is a repository of p, or a registered part of one.
func (p *Project) hasNode(n Node) bool {
	for _, r := range p.Repos {
		if r.ID == n.Repo {
			return n.Path == "" || slices.ContainsFunc(r.Parts, func(part Part) bool { return part.Path == n.Path })
		}
	}
	return false
}

// AddRelation gives project relation as a whole: a relation with its type and
// nodes takes the strength and label of relation in its place, and another is
// added last. Both nodes must be a repository of the Project or a registered
// part of one. The same relation is no change.
func AddRelation(d *Definitions, project string, relation Relation) (bool, error) {
	p, err := definedProject(d, project)
	if err != nil {
		return false, err
	}
	for _, n := range []Node{relation.From, relation.To} {
		if !p.hasNode(n) {
			return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("%s is no repository or registered part of Project %s", n, project)}
		}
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
		if !p.hasNode(n) {
			return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("%s is no repository or registered part of Project %s", n, project)}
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

// RemoveRepo removes the member {id, path} from project's repos, with its
// parts, the relations that touch it or one of them and their group
// membership; its companions stay,
// and the companions that name it name it no more. An absent id is no change;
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
				p.Companions = companionsRenaming(p.Companions, id, "")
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
		r.ID, r.Path, r.Remote = newID, path, remote
		for i := range p.Agents {
			if p.Agents[i].Repo == id {
				p.Agents[i].Repo = newID
			}
		}
		for i := range p.Relations {
			for _, n := range []*Node{&p.Relations[i].From, &p.Relations[i].To} {
				if n.Repo == id {
					n.Repo = newID
				}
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
		p.Companions = companionsRenaming(p.Companions, id, newID)
		return true, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// RenameAgent gives the agent name of project the name newName; every other
// field, its repo too, stays. A newName that an agent of any Project has is a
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
	return true, nil
}

// companionsRenaming is companions where repository id is named newID, or
// left out when newID is empty. Companions that name id are copied; the slice
// is the one given when none does.
func companionsRenaming(companions []Companion, id, newID string) []Companion {
	if !slices.ContainsFunc(companions, func(c Companion) bool { return slices.Contains(c.Repos, id) }) {
		return companions
	}
	out := slices.Clone(companions)
	for i, c := range out {
		var repos []string
		for _, repo := range c.Repos {
			switch {
			case repo != id:
				repos = append(repos, repo)
			case newID != "":
				repos = append(repos, newID)
			}
		}
		out[i].Repos = repos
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
