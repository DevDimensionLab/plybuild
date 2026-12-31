package workspace

import (
	"cmp"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// CategoryList is the categories a repository or a registered part of one can
// have, as help and errors show them.
func CategoryList() string { return strings.Join(workspacedef.Categories(), ", ") }

// ValidateCategory refuses no category and one outside the fixed list.
func ValidateCategory(category string) error {
	if category == "" {
		return ProjectInvalidArguments("a category is required: one of " + CategoryList())
	}
	if !workspacedef.ValidCategory(category) {
		return ProjectInvalidArguments(fmt.Sprintf("category %q must be one of %s", category, CategoryList()))
	}
	return nil
}

// SetRepoCategoryFix is the command that sets the category of member repo of
// project.
func SetRepoCategoryFix(project ProjectID, repo RepoID) string {
	return "ply workspace project repo-category set " + string(project) + " --repo " + string(repo) + " --category <" + strings.Join(workspacedef.Categories(), "|") + ">"
}

// SetPartCategoryFix is the command that sets the category of part path of
// member repo of project.
func SetPartCategoryFix(project ProjectID, repo RepoID, part string) string {
	return "ply workspace project part set " + string(project) + " --repo " + string(repo) + " --path " + shellWord(part) + " --category <" + strings.Join(workspacedef.Categories(), "|") + ">"
}

// RemoveRelationFix is the command that removes relation from project.
func RemoveRelationFix(project ProjectID, relation ProjectRelation) string {
	return "ply workspace project relation remove " + string(project) + relationFlags(relation)
}

// relationFlags are the flags that name relation on the command line, each
// after a space: its type, --from and target, including the target Project when set.
func relationFlags(relation ProjectRelation) string {
	to := " --to " + shellWord(relation.To.definition().String())
	if relation.To.External != "" {
		to = " --to-external " + shellWord(relation.To.External)
	} else if relation.To.Project != "" {
		to += " --to-project " + shellWord(string(relation.To.Project))
	}
	return " --type " + shellWord(relation.Type) + " --from " + shellWord(relation.From.String()) + to
}

// SetRelationStrengthFix is the command that gives relation of project a
// strength of the fixed list, keeping its label.
func SetRelationStrengthFix(project ProjectID, relation ProjectRelation) string {
	fix := "ply workspace project relation add " + string(project) + relationFlags(relation) +
		" --strength <" + strings.Join(workspacedef.Strengths(), "|") + ">"
	if relation.Label != "" {
		fix += " --label " + shellWord(relation.Label)
	}
	return fix
}

// SetGroupFix is the command that registers group in project as it is given,
// under construction too; an empty area or kind outside the fixed list is
// shown as the choice of values. A group without members is removed instead.
func SetGroupFix(project ProjectID, group ProjectGroup) string {
	if len(group.Members) == 0 {
		return "ply workspace project group remove " + string(project) + " --group " + shellWord(group.ID)
	}
	fix := "ply workspace project group set " + string(project) + " --group " + shellWord(group.ID)
	if group.Name != "" {
		fix += " --name " + shellWord(group.Name)
	}
	area := group.Area
	if !workspacedef.ValidGroupArea(area) {
		area = "<" + strings.Join(workspacedef.GroupAreas(), "|") + ">"
	}
	fix += " --area " + area
	switch {
	case group.Kind == "":
	case workspacedef.ValidGroupKind(group.Kind):
		fix += " --kind " + group.Kind
	default:
		fix += " --kind <" + strings.Join(workspacedef.GroupKinds(), "|") + ">"
	}
	if group.UnderConstruction {
		fix += " --under-construction"
	}
	for _, n := range group.Members {
		fix += " --member " + shellWord(n.String())
	}
	return fix
}

// SetProjectRepo gives member repo of Project id the properties that are set
// in ply-workspace.json; the others stay. The member need not be cloned.
func SetProjectRepo(d Dependencies, id ProjectID, repo RepoID, props workspacedef.NodeProperties) (ProjectMetadataMutation, error) {
	if err := ValidateIdentifier("repository", string(repo)); err != nil {
		return ProjectMetadataMutation{}, err
	}
	if err := ValidateRepoProperties(props); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(root string, defs *workspacedef.Definitions) (bool, error) {
		if props.Category != nil && *props.Category == "" && !isPlanningRepo(root, defs, string(id), string(repo)) {
			return false, ValidateCategory("")
		}
		return workspacedef.SetRepo(defs, string(id), string(repo), props)
	})
}

// maxPurposeRunes bounds the purpose of a repository or a part and the name of
// an external.
const maxPurposeRunes = 120

// ValidateRepoProperties is ValidateNodeProperties for a repository, which
// also accepts an empty category: only a planning repository can have none,
// and SetProjectRepo checks that.
func ValidateRepoProperties(props workspacedef.NodeProperties) error {
	if props.Category != nil && *props.Category == "" {
		props.Category = nil
		if props.Purpose == nil && props.UnderConstruction == nil {
			return nil
		}
	}
	return ValidateNodeProperties(props)
}

// isPlanningRepo reports whether member repo of project is registered as a
// planning companion of the project.
func isPlanningRepo(root string, defs *workspacedef.Definitions, project, repo string) bool {
	for _, p := range defs.Projects {
		if p.ID != project {
			continue
		}
		for _, r := range p.Repos {
			if r.ID != repo {
				continue
			}
			for _, c := range p.Companions {
				if c.Role == string(CompanionPlanning) && ResolveDefinitionPath(root, c.Path) == ResolveDefinitionPath(root, r.Path) {
					return true
				}
			}
		}
	}
	return false
}

// ValidateNodeProperties refuses properties without any set, a category
// outside the fixed list and a purpose that is not one line of at most 120
// characters; an empty purpose removes it.
func ValidateNodeProperties(props workspacedef.NodeProperties) error {
	if props.Category == nil && props.Purpose == nil && props.UnderConstruction == nil {
		return ProjectInvalidArguments("nothing to set: give --category, --purpose or --under-construction")
	}
	if props.Category != nil {
		if err := ValidateCategory(*props.Category); err != nil {
			return err
		}
	}
	if props.Purpose != nil && (!oneLine(*props.Purpose) || utf8.RuneCountInString(*props.Purpose) > maxPurposeRunes) {
		return ProjectInvalidArguments(fmt.Sprintf("purpose must be one line of at most %d characters without control characters, not %q", maxPurposeRunes, *props.Purpose))
	}
	return nil
}

// ProjectExternal is a node outside a Project that its relations can end in.
type ProjectExternal struct {
	ID, Name string
}

// ValidateExternal refuses an external without a valid ID or a name of one
// line of at most 120 characters.
func ValidateExternal(external ProjectExternal) error {
	if err := ValidateIdentifier("external", external.ID); err != nil {
		return err
	}
	if external.Name == "" {
		return ProjectInvalidArguments("an external needs a name: --name <name>")
	}
	if !oneLine(external.Name) || utf8.RuneCountInString(external.Name) > maxPurposeRunes {
		return ProjectInvalidArguments(fmt.Sprintf("external name must be one line of at most %d characters without control characters, not %q", maxPurposeRunes, external.Name))
	}
	return nil
}

// SetProjectExternal gives Project id the external: a new one goes last, and
// one with its ID gets its name in its place.
func SetProjectExternal(d Dependencies, id ProjectID, external ProjectExternal) (ProjectMetadataMutation, error) {
	if err := ValidateExternal(external); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetExternal(defs, string(id), workspacedef.External{ID: external.ID, Name: external.Name})
	})
}

// RemoveProjectExternal removes external from Project id; one that a
// relation ends in is refused with the relations. One that is not there is no
// change.
func RemoveProjectExternal(d Dependencies, id ProjectID, external string) (ProjectMetadataMutation, error) {
	if err := ValidateIdentifier("external", external); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.RemoveExternal(defs, string(id), external)
	})
}

// SetProjectOwner makes agent, defined in Project id, its owner; a name no
// agent of the Project has is refused with the names that are defined.
func SetProjectOwner(d Dependencies, id ProjectID, agent string) (ProjectMetadataMutation, error) {
	if agent == "" {
		return ProjectMetadataMutation{}, ProjectInvalidArguments("an owner is required: --agent <name>")
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetOwner(defs, string(id), agent)
	})
}

// RemoveProjectOwner removes the owner of Project id; none is no change.
func RemoveProjectOwner(d Dependencies, id ProjectID) (ProjectMetadataMutation, error) {
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetOwner(defs, string(id), "")
	})
}

// SetProjectKnowledge points Project id to its curated knowledge, the
// directory path inside its member repo.
func SetProjectKnowledge(d Dependencies, id ProjectID, repo, path string) (ProjectMetadataMutation, error) {
	switch {
	case repo == "":
		return ProjectMetadataMutation{}, ProjectInvalidArguments("a knowledge repository is required: --repo <id>")
	case path == "":
		return ProjectMetadataMutation{}, ProjectInvalidArguments("a knowledge path is required: --path <path>")
	case !filepath.IsLocal(filepath.FromSlash(path)):
		return ProjectMetadataMutation{}, ProjectInvalidArguments(fmt.Sprintf("knowledge path %s must be a relative path inside repository %s", path, repo))
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetKnowledge(defs, string(id), &workspacedef.Knowledge{Repo: repo, Path: path})
	})
}

// RemoveProjectKnowledge removes the knowledge source of Project id; none is
// no change.
func RemoveProjectKnowledge(d Dependencies, id ProjectID) (ProjectMetadataMutation, error) {
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetKnowledge(defs, string(id), nil)
	})
}

// SetOwnerFix is the command that makes one of agents, the agents defined in
// project, its owner.
func SetOwnerFix(project ProjectID, agents []string) string {
	choice := strings.Join(agents, "|")
	if choice == "" {
		choice = "name"
	}
	return "ply workspace project owner set " + string(project) + " --agent <" + choice + ">"
}

// SetExternalFix is the command that registers external of project, with a
// name to fill in.
func SetExternalFix(project ProjectID, external string) string {
	return "ply workspace project external set " + string(project) + " --external " + shellWord(external) + " --name <name>"
}

// changeProject applies mutate to ply-workspace.json under projects.lock,
// with the physical workspace root, and answers with Project id as project
// show reads it afterwards. No member has to be readable.
func changeProject(d Dependencies, id ProjectID, mutate func(root string, defs *workspacedef.Definitions) (bool, error)) (ProjectMetadataMutation, error) {
	if err := ValidateIdentifier("project", string(id)); err != nil {
		return ProjectMetadataMutation{}, err
	}
	root, err := projectWorkspaceRoot(d)
	if err != nil {
		return ProjectMetadataMutation{}, err
	}
	changed, err := updateDefinitions(root, func(defs *workspacedef.Definitions) (bool, error) { return mutate(root, defs) })
	if err != nil {
		return ProjectMetadataMutation{}, err
	}
	shown, err := ShowProject(d, id)
	return ProjectMetadataMutation{shown, changed}, err
}

// RepoPart is a registered part of a repository: the directory Path, relative
// to the repository with slashes, its category, purpose and whether it is
// under construction.
type RepoPart struct {
	Path              string
	Category          string
	Purpose           string
	UnderConstruction bool
}

// ProjectNode is a repository of a Project, or its registered part Path, or
// the external External of the Project, which has no repository.
type ProjectNode struct {
	Repo     RepoID
	Path     string
	External string
	Project  ProjectID
}

// String is the displayed node, qualified when its repository belongs to another Project.
func (n ProjectNode) String() string {
	name := n.definition().String()
	if n.Project != "" {
		return name + " (Project " + string(n.Project) + ")"
	}
	return name
}

// ProjectRelation says that From has the relation Type to To. Strength and
// Label are as stored; each is empty when not set.
type ProjectRelation struct {
	Type            string
	Strength, Label string
	From, To        ProjectNode
}

func (n ProjectNode) definition() workspacedef.Node {
	return workspacedef.Node{Repo: string(n.Repo), Path: n.Path, External: n.External, Project: string(n.Project)}
}

func (r ProjectRelation) definition() workspacedef.Relation {
	return workspacedef.Relation{Type: r.Type, Strength: r.Strength, Label: r.Label, From: r.From.definition(), To: r.To.definition()}
}

// ProjectGroup gathers nodes of a Project. Name and Kind are empty when not
// set; Members keep their order.
type ProjectGroup struct {
	ID, Name, Area, Kind string
	UnderConstruction    bool
	Members              []ProjectNode
}

func (g ProjectGroup) definition() workspacedef.Group {
	members := []workspacedef.Node{}
	for _, n := range g.Members {
		members = append(members, n.definition())
	}
	return workspacedef.Group{ID: g.ID, Name: g.Name, Area: g.Area, Kind: g.Kind, UnderConstruction: g.UnderConstruction, Members: members}
}

// ProjectGroupMember is node Node as a member of group Group.
type ProjectGroupMember struct {
	Group string
	Node  ProjectNode
}

// RelationTypeList is the relation types as help and errors show them.
func RelationTypeList() string { return strings.Join(workspacedef.RelationTypes(), ", ") }

// StrengthList is the relation strengths as help and errors show them.
func StrengthList() string { return strings.Join(workspacedef.Strengths(), ", ") }

// GroupAreaList and GroupKindList are the group areas and kinds as help and
// errors show them.
func GroupAreaList() string { return strings.Join(workspacedef.GroupAreas(), ", ") }
func GroupKindList() string { return strings.Join(workspacedef.GroupKinds(), ", ") }

// maxLabelRunes bounds the label of a relation.
const maxLabelRunes = 40

// ValidateRelationProperties refuses a strength outside the fixed list and a
// label that is not one line of at most 40 characters; each may be empty.
func ValidateRelationProperties(strength, label string) error {
	if strength != "" && !workspacedef.ValidStrength(strength) {
		return ProjectInvalidArguments(fmt.Sprintf("strength %q must be one of %s", strength, StrengthList()))
	}
	if !oneLine(label) || utf8.RuneCountInString(label) > maxLabelRunes {
		return ProjectInvalidArguments(fmt.Sprintf("label must be one line of at most %d characters without control characters, not %q", maxLabelRunes, label))
	}
	return nil
}

// oneLine reports whether value is valid UTF-8 without control characters
// and line or paragraph separators, line breaks included.
func oneLine(value string) bool {
	return utf8.ValidString(value) && !strings.ContainsFunc(value, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) })
}

// ValidateGroup refuses a group without a valid ID, an area of the fixed list
// or a member, a kind outside the fixed list, and a name that is not one line.
func ValidateGroup(group ProjectGroup) error {
	if err := ValidateIdentifier("group", group.ID); err != nil {
		return err
	}
	if !oneLine(group.Name) {
		return ProjectInvalidArguments(fmt.Sprintf("group name must be one line without control characters, not %q", group.Name))
	}
	if group.Area == "" {
		return ProjectInvalidArguments("an area is required: one of " + GroupAreaList())
	}
	if !workspacedef.ValidGroupArea(group.Area) {
		return ProjectInvalidArguments(fmt.Sprintf("area %q must be one of %s", group.Area, GroupAreaList()))
	}
	if group.Kind != "" && !workspacedef.ValidGroupKind(group.Kind) {
		return ProjectInvalidArguments(fmt.Sprintf("kind %q must be one of %s", group.Kind, GroupKindList()))
	}
	if len(group.Members) == 0 {
		return ProjectInvalidArguments("a group needs at least one member: --member <repo-id> or <repo-id>:<path>")
	}
	return nil
}

// ValidateRelationType refuses no relation type and one outside the fixed list.
func ValidateRelationType(relation string) error {
	if relation == "" {
		return ProjectInvalidArguments("a relation type is required: one of " + RelationTypeList())
	}
	if !workspacedef.ValidRelationType(relation) {
		return ProjectInvalidArguments(fmt.Sprintf("relation type %q must be one of %s", relation, RelationTypeList()))
	}
	return nil
}

// ParseProjectNode reads a node as the command line writes it: a repository
// ID, or <repo-id>:<part path>.
func ParseProjectNode(value string) (ProjectNode, error) {
	repo, part, isPart := strings.Cut(value, ":")
	if err := ValidateIdentifier("repository", repo); err != nil {
		return ProjectNode{}, err
	}
	if !isPart {
		return ProjectNode{Repo: RepoID(repo)}, nil
	}
	part, err := ParsePartPath(part)
	return ProjectNode{Repo: RepoID(repo), Path: part}, err
}

// ParsePartPath is the stored form of a part path: relative to the
// repository, clean and with slashes. The repository itself and anything
// outside it are refused.
func ParsePartPath(value string) (string, error) {
	clean := path.Clean(filepath.ToSlash(value))
	if value == "" || clean == "." || !filepath.IsLocal(filepath.FromSlash(clean)) || !utf8.ValidString(clean) || strings.ContainsFunc(clean, unicode.IsControl) {
		return "", ProjectInvalidArguments(fmt.Sprintf("part path %q must be a directory below the repository, relative to it", value))
	}
	return clean, nil
}

// SetProjectPart registers the directory part of member repo of Project id
// with the properties that are set, or changes those of the part; a new part
// needs a category. The directory must exist when the repository is cloned; a
// repository that is not cloned takes any part.
func SetProjectPart(d Dependencies, id ProjectID, repo RepoID, part string, props workspacedef.NodeProperties) (ProjectMetadataMutation, error) {
	if err := ValidateIdentifier("repository", string(repo)); err != nil {
		return ProjectMetadataMutation{}, err
	}
	part, err := ParsePartPath(part)
	if err != nil {
		return ProjectMetadataMutation{}, err
	}
	if err := ValidateNodeProperties(props); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(root string, defs *workspacedef.Definitions) (bool, error) {
		changed, err := workspacedef.SetPart(defs, string(id), string(repo), part, props)
		if err != nil || !changed {
			return changed, err
		}
		for _, p := range defs.Projects {
			for _, r := range p.Repos {
				if p.ID != string(id) || r.ID != string(repo) {
					continue
				}
				locator := ResolveDefinitionPath(root, r.Path)
				if info, err := d.Files.Stat(locator); err != nil || !info.IsDir() {
					continue // not cloned: nothing to check the part against
				}
				directory := filepath.Join(locator, filepath.FromSlash(part))
				if info, err := d.Files.Stat(directory); err != nil || !info.IsDir() {
					return false, ProjectInvalidArguments(fmt.Sprintf("part %s is not a directory of repository %s (%s)", part, repo, directory))
				}
			}
		}
		return true, nil
	})
}

// ProjectPartRemoval is a removed part with the relations and the group
// membership that left with it.
type ProjectPartRemoval struct {
	ProjectMetadataMutation
	Relations []ProjectRelation
	Members   []ProjectGroupMember
}

// RemoveProjectPart removes the registered part of member repo of Project id,
// the relations that touch it and its group membership. A part that is not
// registered is no change.
func RemoveProjectPart(d Dependencies, id ProjectID, repo RepoID, part string) (ProjectPartRemoval, error) {
	if err := ValidateIdentifier("repository", string(repo)); err != nil {
		return ProjectPartRemoval{}, err
	}
	part, err := ParsePartPath(part)
	if err != nil {
		return ProjectPartRemoval{}, err
	}
	var removed []workspacedef.Relation
	var members []workspacedef.GroupMember
	out, err := changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		var changed bool
		var err error
		changed, removed, members, err = workspacedef.RemovePart(defs, string(id), string(repo), part)
		return changed, err
	})
	return ProjectPartRemoval{out, projectRelations(removed), projectGroupMembers(members)}, err
}

// AddProjectRelation gives Project id relation as a whole: the relation with
// its type and nodes takes its strength and label, an empty one not set. Its
// type and strength must be of the fixed lists and its label one line.
// The target can belong to another Project or be a registered external.
func AddProjectRelation(d Dependencies, id ProjectID, relation ProjectRelation) (ProjectMetadataMutation, error) {
	if err := ValidateRelationType(relation.Type); err != nil {
		return ProjectMetadataMutation{}, err
	}
	if err := ValidateRelationProperties(relation.Strength, relation.Label); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.AddRelation(defs, string(id), relation.definition())
	})
}

// SetProjectGroup gives Project id group as a whole, with its members in the
// order given: a new group goes last, and an existing one keeps its place.
// Each member must be a repository of the Project or a registered part of
// one, named once and in no other group.
func SetProjectGroup(d Dependencies, id ProjectID, group ProjectGroup) (ProjectMetadataMutation, error) {
	if err := ValidateGroup(group); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetGroup(defs, string(id), group.definition())
	})
}

// RemoveProjectGroup removes group from Project id; its nodes stay. A group
// that is not there is no change.
func RemoveProjectGroup(d Dependencies, id ProjectID, group string) (ProjectMetadataMutation, error) {
	if err := ValidateIdentifier("group", group); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.RemoveGroup(defs, string(id), group)
	})
}

// RemoveProjectRelation removes the relation of Project id with the type and
// nodes of relation. A relation that is not there is no change.
func RemoveProjectRelation(d Dependencies, id ProjectID, relation ProjectRelation) (ProjectMetadataMutation, error) {
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.RemoveRelation(defs, string(id), relation.definition())
	})
}

// projectNode is n as a node of a Project.
func projectNode(n workspacedef.Node) ProjectNode {
	return ProjectNode{Repo: RepoID(n.Repo), Path: n.Path, External: n.External, Project: ProjectID(n.Project)}
}

// projectRelations is relations in the order given; nil when there are none.
func projectRelations(relations []workspacedef.Relation) []ProjectRelation {
	var out []ProjectRelation
	for _, r := range relations {
		out = append(out, ProjectRelation{r.Type, r.Strength, r.Label, projectNode(r.From), projectNode(r.To)})
	}
	return out
}

// projectGroupMembers is members in the order given; nil when there are none.
func projectGroupMembers(members []workspacedef.GroupMember) []ProjectGroupMember {
	var out []ProjectGroupMember
	for _, m := range members {
		out = append(out, ProjectGroupMember{m.Group, projectNode(m.Node)})
	}
	return out
}

// definitionGroups is the groups of p as written and in their order; nil when
// it has none. A group without members has an empty list.
func definitionGroups(p workspacedef.Project) []ProjectGroup {
	var out []ProjectGroup
	for _, g := range p.Groups {
		members := []ProjectNode{}
		for _, n := range g.Members {
			members = append(members, projectNode(n))
		}
		out = append(out, ProjectGroup{g.ID, g.Name, g.Area, g.Kind, g.UnderConstruction, members})
	}
	return out
}

// definitionExternals is the externals of p as written and in their order;
// nil when it has none.
func definitionExternals(p workspacedef.Project) []ProjectExternal {
	var out []ProjectExternal
	for _, e := range p.Externals {
		out = append(out, ProjectExternal{e.ID, e.Name})
	}
	return out
}

// sortProjectRelations orders relations by type, then by from and to node.
func sortProjectRelations(relations []ProjectRelation) {
	slices.SortStableFunc(relations, func(a, b ProjectRelation) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.From.Repo, b.From.Repo), cmp.Compare(a.From.Path, b.From.Path),
			cmp.Compare(a.To.Repo, b.To.Repo), cmp.Compare(a.To.Path, b.To.Path), cmp.Compare(a.To.External, b.To.External), cmp.Compare(a.To.Project, b.To.Project))
	})
}

// definitionRelations is the relations of p as written, sorted; nil when it has none.
func definitionRelations(p workspacedef.Project) []ProjectRelation {
	relations := projectRelations(p.Relations)
	sortProjectRelations(relations)
	return relations
}

// definitionParts is the parts of r as written, sorted by path; nil when it has none.
func definitionParts(r workspacedef.Repo) []RepoPart {
	var parts []RepoPart
	for _, part := range r.Parts {
		parts = append(parts, RepoPart{part.Path, part.Category, part.Purpose, part.UnderConstruction})
	}
	slices.SortStableFunc(parts, func(a, b RepoPart) int { return cmp.Compare(a.Path, b.Path) })
	return parts
}
