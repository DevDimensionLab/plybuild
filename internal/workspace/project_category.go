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
	return "ply workspace project relation remove " + string(project) + " --type " + shellWord(relation.Type) + " --from " + shellWord(relation.From.String()) + " --to " + shellWord(relation.To.String())
}

// SetRepoCategory gives member repo of Project id the category in
// ply-workspace.json. The member need not be cloned.
func SetRepoCategory(d Dependencies, id ProjectID, repo RepoID, category string) (ProjectMetadataMutation, error) {
	if err := ValidateIdentifier("repository", string(repo)); err != nil {
		return ProjectMetadataMutation{}, err
	}
	if err := ValidateCategory(category); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetRepoCategory(defs, string(id), string(repo), category)
	})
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
// to the repository with slashes, and its category.
type RepoPart struct {
	Path     string
	Category string
}

// ProjectNode is a repository of a Project, or its registered part Path.
type ProjectNode struct {
	Repo RepoID
	Path string
}

// String is the node as the command line writes it: repo or repo:path.
func (n ProjectNode) String() string {
	return workspacedef.Node{Repo: string(n.Repo), Path: n.Path}.String()
}

// ProjectRelation says that From has the relation Type to To.
type ProjectRelation struct {
	Type     string
	From, To ProjectNode
}

func (r ProjectRelation) definition() workspacedef.Relation {
	node := func(n ProjectNode) workspacedef.Node { return workspacedef.Node{Repo: string(n.Repo), Path: n.Path} }
	return workspacedef.Relation{Type: r.Type, From: node(r.From), To: node(r.To)}
}

// RelationTypeList is the relation types as help and errors show them.
func RelationTypeList() string { return strings.Join(workspacedef.RelationTypes(), ", ") }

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
	return ProjectNode{RepoID(repo), part}, err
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
// with the category, or changes its category. The directory must exist when
// the repository is cloned; a repository that is not cloned takes any part.
func SetProjectPart(d Dependencies, id ProjectID, repo RepoID, part, category string) (ProjectMetadataMutation, error) {
	if err := ValidateIdentifier("repository", string(repo)); err != nil {
		return ProjectMetadataMutation{}, err
	}
	part, err := ParsePartPath(part)
	if err != nil {
		return ProjectMetadataMutation{}, err
	}
	if err := ValidateCategory(category); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(root string, defs *workspacedef.Definitions) (bool, error) {
		changed, err := workspacedef.SetPart(defs, string(id), string(repo), part, category)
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

// ProjectPartRemoval is a removed part with the relations that left with it.
type ProjectPartRemoval struct {
	ProjectMetadataMutation
	Relations []ProjectRelation
}

// RemoveProjectPart removes the registered part of member repo of Project id
// and the relations that touch it. A part that is not registered is no change.
func RemoveProjectPart(d Dependencies, id ProjectID, repo RepoID, part string) (ProjectPartRemoval, error) {
	if err := ValidateIdentifier("repository", string(repo)); err != nil {
		return ProjectPartRemoval{}, err
	}
	part, err := ParsePartPath(part)
	if err != nil {
		return ProjectPartRemoval{}, err
	}
	var removed []workspacedef.Relation
	out, err := changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		var changed bool
		var err error
		changed, removed, err = workspacedef.RemovePart(defs, string(id), string(repo), part)
		return changed, err
	})
	return ProjectPartRemoval{out, projectRelations(removed)}, err
}

// AddProjectRelation adds relation to Project id. Its type must be one of the
// fixed list and both nodes a repository of the Project or a registered part
// of one.
func AddProjectRelation(d Dependencies, id ProjectID, relation ProjectRelation) (ProjectMetadataMutation, error) {
	if err := ValidateRelationType(relation.Type); err != nil {
		return ProjectMetadataMutation{}, err
	}
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.AddRelation(defs, string(id), relation.definition())
	})
}

// RemoveProjectRelation removes relation from Project id, whatever its type.
// A relation that is not there is no change.
func RemoveProjectRelation(d Dependencies, id ProjectID, relation ProjectRelation) (ProjectMetadataMutation, error) {
	return changeProject(d, id, func(_ string, defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.RemoveRelation(defs, string(id), relation.definition())
	})
}

// projectRelations is relations in the order given; nil when there are none.
func projectRelations(relations []workspacedef.Relation) []ProjectRelation {
	var out []ProjectRelation
	for _, r := range relations {
		out = append(out, ProjectRelation{r.Type, ProjectNode{RepoID(r.From.Repo), r.From.Path}, ProjectNode{RepoID(r.To.Repo), r.To.Path}})
	}
	return out
}

// sortProjectRelations orders relations by type, then by from and to node.
func sortProjectRelations(relations []ProjectRelation) {
	slices.SortStableFunc(relations, func(a, b ProjectRelation) int {
		return cmp.Or(cmp.Compare(a.Type, b.Type), cmp.Compare(a.From.Repo, b.From.Repo), cmp.Compare(a.From.Path, b.From.Path),
			cmp.Compare(a.To.Repo, b.To.Repo), cmp.Compare(a.To.Path, b.To.Path))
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
		parts = append(parts, RepoPart{part.Path, part.Category})
	}
	slices.SortStableFunc(parts, func(a, b RepoPart) int { return cmp.Compare(a.Path, b.Path) })
	return parts
}
