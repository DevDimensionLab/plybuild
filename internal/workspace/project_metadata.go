package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

type CompanionRole string

const (
	CompanionPlanning       CompanionRole = workspacedef.PlanningRole
	CompanionDocs           CompanionRole = "docs"
	CompanionOther          CompanionRole = "other"
	ProjectCompanionAdd                   = "companion_add"
	ProjectCompanionSet                   = "companion_set"
	ProjectCompanionRemove                = "companion_remove"
	ProjectRepoWrapperSet                 = "repo_wrapper_set"
	ProjectRepoWrapperClear               = "repo_wrapper_clear"
)

type ProjectCompanion struct {
	Role    CompanionRole
	Locator string
	Targets []ProjectNode
	// RepoID is the repository of the Project registered at the companion's
	// path; nil when the companion is no repository.
	RepoID *RepoID
}

func validCompanionRole(role CompanionRole) bool {
	return role == CompanionPlanning || role == CompanionDocs || role == CompanionOther
}

// ProjectMetadataInput is one change of a Project's companions or of a
// repository wrapper in ply-workspace.json.
type ProjectMetadataInput struct {
	Operation string
	ProjectID ProjectID
	RepoID    RepoID
	Role      CompanionRole
	Locator   string
	Targets   []string
}

func (in ProjectMetadataInput) Validate() error {
	if _, err := ParseProjectID(string(in.ProjectID)); err != nil {
		return err
	}
	switch in.Operation {
	case ProjectCompanionAdd, ProjectCompanionSet, ProjectCompanionRemove:
		if !validCompanionRole(in.Role) {
			return ProjectInvalidArguments("--role must be planning, docs, or other")
		}
		if in.RepoID != "" {
			return ProjectInvalidArguments("companion changes do not take a repository ID")
		}
		if in.Operation == ProjectCompanionSet && in.Role != CompanionPlanning {
			return ProjectInvalidArguments("companion set requires --role planning")
		}
		if len(in.Targets) > 0 && (in.Operation == ProjectCompanionRemove || in.Role != CompanionPlanning) {
			return ProjectInvalidArguments("--repo names the repositories a planning companion plans for; only companion add or set --role planning takes it")
		}
		for _, name := range in.Targets {
			if _, err := ParseProjectNode(name); err != nil {
				return err
			}
		}
	case ProjectRepoWrapperSet, ProjectRepoWrapperClear:
		if err := ValidateIdentifier("repository", string(in.RepoID)); err != nil {
			return err
		}
		if in.Role != "" || len(in.Targets) > 0 {
			return ProjectInvalidArguments("repository wrapper changes do not take a companion role or its repositories")
		}
	default:
		return ProjectInvalidArguments("unknown project metadata operation")
	}
	if in.Operation == ProjectRepoWrapperClear {
		if in.Locator != "" {
			return ProjectInvalidArguments("clearing a repository wrapper does not take a path")
		}
	} else if in.Locator == "" || !utf8.ValidString(in.Locator) || strings.IndexByte(in.Locator, 0) >= 0 {
		return ProjectInvalidArguments("metadata path must be nonempty valid UTF-8 and contain no NUL")
	}
	return nil
}

// ProjectMetadataMutation is the Project as project show reads it after the
// change, and whether ply-workspace.json changed.
type ProjectMetadataMutation struct {
	ProjectResult
	Changed bool
}

// UpdateProjectMetadata applies one validated change to ply-workspace.json
// under projects.lock; a relative path is resolved against the working
// directory. An unchanged registration writes nothing.
func UpdateProjectMetadata(d Dependencies, in ProjectMetadataInput) (ProjectMetadataMutation, error) {
	if err := in.Validate(); err != nil {
		return ProjectMetadataMutation{}, err
	}
	root, err := projectWorkspaceRoot(d)
	if err != nil {
		return ProjectMetadataMutation{}, err
	}
	if in.Locator != "" {
		cwd, err := ProjectPhysicalWorkingDirectory(d.Files)
		if err != nil {
			return ProjectMetadataMutation{}, err
		}
		if in.Locator, err = projectMetadataPath(d.Files, cwd, in.Locator, in.Operation == ProjectCompanionRemove || in.Operation == ProjectCompanionSet); err != nil {
			return ProjectMetadataMutation{}, err
		}
		if !utf8.ValidString(in.Locator) {
			return ProjectMetadataMutation{}, ProjectInvalidArguments("physical metadata path must be valid UTF-8")
		}
	}
	changed, err := updateDefinitions(root, func(defs *workspacedef.Definitions) (bool, error) {
		return applyProjectMetadata(root, defs, in, true)
	})
	if err != nil {
		return ProjectMetadataMutation{}, err
	}
	shown, err := ShowProject(d, in.ProjectID)
	return ProjectMetadataMutation{shown, changed}, err
}

// SetProjectGoToolchain sets the Go version target of Project id in
// ply-workspace.json and reports whether the file changed.
func SetProjectGoToolchain(d Dependencies, id ProjectID, toolchain string) (bool, error) {
	if err := ValidateIdentifier("project", string(id)); err != nil {
		return false, err
	}
	root, err := projectWorkspaceRoot(d)
	if err != nil {
		return false, err
	}
	return updateDefinitions(root, func(defs *workspacedef.Definitions) (bool, error) {
		return workspacedef.SetGoToolchain(defs, string(id), toolchain)
	})
}

// SetRepositoryWrapperAt sets the physical wrapper of repo in the workspace
// at root when the repository has none. The same wrapper is no change;
// another wrapper is a conflict and is kept.
func SetRepositoryWrapperAt(d Dependencies, root, project, repo, wrapper string) (bool, error) {
	in := ProjectMetadataInput{Operation: ProjectRepoWrapperSet, ProjectID: ProjectID(project), RepoID: RepoID(repo), Locator: wrapper}
	if err := in.Validate(); err != nil {
		return false, err
	}
	observed, err := ObserveRoot(d, root)
	if err != nil {
		return false, err
	}
	return updateDefinitions(observed.Root, func(defs *workspacedef.Definitions) (bool, error) {
		return applyProjectMetadata(observed.Root, defs, in, false)
	})
}

// AddPlanningCompanionAt registers the existing directory path as the
// planning companion of repository repo of project in the workspace at root,
// keeping any existing targets for parts of repo.
func AddPlanningCompanionAt(d Dependencies, root, project, path, repo string) (bool, error) {
	in := ProjectMetadataInput{Operation: ProjectCompanionAdd, ProjectID: ProjectID(project), Role: CompanionPlanning, Locator: path, Targets: []string{repo}}
	if err := in.Validate(); err != nil {
		return false, err
	}
	physical, err := d.Files.EvalSymlinks(path)
	if err != nil {
		return false, projectPathError("resolve planning companion", path, err)
	}
	in.Locator = physical
	observed, err := ObserveRoot(d, root)
	if err != nil {
		return false, err
	}
	return updateDefinitions(observed.Root, func(defs *workspacedef.Definitions) (bool, error) {
		return applyProjectMetadata(observed.Root, defs, in, false)
	})
}

// applyProjectMetadata applies in, whose locator is physical, to defs. A set
// replaces another wrapper only for an explicit change. A companion that is
// added again keeps its repositories and gets those of in that it does not
// cover; one for the whole Project covers them all.
func applyProjectMetadata(root string, defs *workspacedef.Definitions, in ProjectMetadataInput, explicit bool) (bool, error) {
	var project *workspacedef.Project
	for i := range defs.Projects {
		if defs.Projects[i].ID == string(in.ProjectID) {
			project = &defs.Projects[i]
		}
	}
	if project == nil {
		return false, projectError(ErrorProjectNotFound, fmt.Sprintf("project %s is not registered", in.ProjectID), nil)
	}
	stored := definitionPath(root, in.Locator)
	switch in.Operation {
	case ProjectCompanionAdd, ProjectCompanionSet, ProjectCompanionRemove:
		return applyCompanionTargets(project, stored, in, explicit)
	}
	var repo *workspacedef.Repo
	for i := range project.Repos {
		if project.Repos[i].ID == string(in.RepoID) {
			repo = &project.Repos[i]
		}
	}
	if repo == nil {
		return false, WorkError(ErrorWorkProjectConflict, fmt.Sprintf("repository %s is not a member of Project %s", in.RepoID, in.ProjectID), nil)
	}
	if in.Operation == ProjectRepoWrapperClear {
		changed := repo.Wrapper != ""
		repo.Wrapper = ""
		return changed, nil
	}
	if repo.Wrapper == stored {
		return false, nil
	}
	if repo.Wrapper != "" && !explicit {
		return false, projectError(ErrorProjectConflict, fmt.Sprintf("repository %s already has wrapper %s, not %s", in.RepoID, ResolveDefinitionPath(root, repo.Wrapper), in.Locator), nil)
	}
	rel, err := filepath.Rel(in.Locator, ResolveDefinitionPath(root, repo.Path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, ProjectInvalidArguments("repository wrapper must contain the registered repository locator")
	}
	repo.Wrapper = stored
	return true, nil
}

func applyCompanionTargets(project *workspacedef.Project, stored string, in ProjectMetadataInput, explicit bool) (bool, error) {
	names := make([]string, 0, len(in.Targets))
	for _, target := range in.Targets {
		node, err := ParseProjectNode(target)
		if err != nil {
			return false, err
		}
		if err := project.RequireNode(node.definition()); err != nil {
			if node.Path == "" {
				return false, ProjectInvalidArguments(fmt.Sprintf("repository %s is not a member of Project %s", node.Repo, in.ProjectID))
			}
			return false, err
		}
		names = append(names, node.String())
	}
	for i := range project.Companions {
		existing := &project.Companions[i]
		if !existing.Is(string(in.Role), stored) {
			continue
		}
		switch in.Operation {
		case ProjectCompanionSet:
			return existing.SetTargets(names), nil
		case ProjectCompanionAdd:
			if !explicit {
				names = slices.DeleteFunc(names, func(repo string) bool { return len(existing.PartTargets(repo)) > 0 })
			}
			return existing.AddTargets(names), nil
		default:
			project.Companions = slices.Delete(project.Companions, i, i+1)
			return true, nil
		}
	}
	if in.Operation == ProjectCompanionSet {
		return false, ProjectInvalidArguments(fmt.Sprintf("no planning companion registered at %s in Project %s", in.Locator, in.ProjectID))
	}
	if in.Operation == ProjectCompanionRemove {
		return false, nil
	}
	companion := workspacedef.Companion{Role: string(in.Role), Path: stored}
	companion.SetTargets(names)
	project.Companions = append(project.Companions, companion)
	return true, nil
}

func projectMetadataPath(files FileSystem, cwd, input string, allowMissing bool) (string, error) {
	if !allowMissing {
		return CanonicalDirectory(files, cwd, input, "metadata")
	}
	path := input
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	path = filepath.Clean(path)
	ancestor := path
	missing := []string{}
	for {
		physical, err := files.EvalSymlinks(ancestor)
		if err == nil {
			// Removed children still belong to their physical parent. Preserve
			// that identity when the caller repeats the alias used at add time.
			return filepath.Join(append([]string{physical}, missing...)...), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(ancestor) == ancestor {
			return "", projectPathError("resolve registered metadata path", path, err)
		}
		missing = append([]string{filepath.Base(ancestor)}, missing...)
		ancestor = filepath.Dir(ancestor)
	}
}

// PlanningCompanionMissing is the finding for a registered repository an
// agent with role planner works in, that is no planning companion of the
// Project.
const PlanningCompanionMissing = "planning_companion_missing"

// PlanningCompanionFix is the command that makes path a planning companion of
// project, with path single-quoted for the shell unless it is a plain path.
func PlanningCompanionFix(project ProjectID, path string) string {
	return "ply workspace project companion add " + string(project) + " --role " + string(CompanionPlanning) + " --path " + shellWord(path)
}

// shellWord is value as one word of a shell command: single-quoted unless it
// is a plain path.
func shellWord(value string) string {
	if plainShellPath.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// plainShellPath matches a path a shell passes on as one word unchanged.
var plainShellPath = regexp.MustCompile(`^[A-Za-z0-9/._+@:,-]+$`)

// HasPlanningCompanion reports whether locator is a planning companion of p,
// comparing physical paths; a path whose links cannot be resolved is compared
// clean.
func (p ProjectRecord) HasPlanningCompanion(files FileSystem, locator string) bool {
	resolve := func(path string) string {
		if resolved, err := files.EvalSymlinks(path); err == nil {
			return resolved
		}
		return filepath.Clean(path)
	}
	for _, c := range p.Companions {
		if c.Role == CompanionPlanning && resolve(c.Locator) == resolve(locator) {
			return true
		}
	}
	return false
}
