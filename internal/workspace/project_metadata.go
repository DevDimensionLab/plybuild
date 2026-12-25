package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

type CompanionRole string

const (
	CompanionPlanning       CompanionRole = "planning"
	CompanionDocs           CompanionRole = "docs"
	CompanionOther          CompanionRole = "other"
	ProjectCompanionAdd                   = "companion_add"
	ProjectCompanionRemove                = "companion_remove"
	ProjectRepoWrapperSet                 = "repo_wrapper_set"
	ProjectRepoWrapperClear               = "repo_wrapper_clear"
)

type ProjectCompanion struct {
	Role    CompanionRole `json:"role"`
	Locator string        `json:"locator"`
	// Repos is the repositories of the Project a planning companion plans
	// for, sorted; none means the whole Project.
	Repos []RepoID `json:"repos"`
	// RepoID is the repository of the Project registered at the companion's
	// path; nil when the companion is no repository.
	RepoID *RepoID `json:"repo_id"`
}

func validCompanionRole(role CompanionRole) bool {
	return role == CompanionPlanning || role == CompanionDocs || role == CompanionOther
}

// sortedCompanions orders companions by role, then locator, and is never nil;
// neither are the repositories of a companion.
func sortedCompanions(companions []ProjectCompanion) []ProjectCompanion {
	items := append([]ProjectCompanion{}, companions...)
	for i := range items {
		items[i].Repos = append([]RepoID{}, items[i].Repos...)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Role != items[j].Role {
			return items[i].Role < items[j].Role
		}
		return items[i].Locator < items[j].Locator
	})
	return items
}

// ProjectMetadataInput is one change of a Project's companions or of a
// repository wrapper in ply-workspace.json. Repos is the repositories a
// planning companion that is added plans for: a new companion without any
// plans for the whole Project, and one that is registered gets those it does
// not cover and loses none.
type ProjectMetadataInput struct {
	Operation string
	ProjectID ProjectID
	RepoID    RepoID
	Role      CompanionRole
	Locator   string
	Repos     []RepoID
}

func (in ProjectMetadataInput) Validate() error {
	if _, err := ParseProjectID(string(in.ProjectID)); err != nil {
		return err
	}
	switch in.Operation {
	case ProjectCompanionAdd, ProjectCompanionRemove:
		if !validCompanionRole(in.Role) {
			return ProjectInvalidArguments("--role must be planning, docs, or other")
		}
		if in.RepoID != "" {
			return ProjectInvalidArguments("companion changes do not take a repository ID")
		}
		if len(in.Repos) > 0 && (in.Operation != ProjectCompanionAdd || in.Role != CompanionPlanning) {
			return ProjectInvalidArguments("--repo names the repositories a planning companion plans for; only companion add --role planning takes it")
		}
		for _, repo := range in.Repos {
			if err := ValidateIdentifier("repository", string(repo)); err != nil {
				return err
			}
		}
	case ProjectRepoWrapperSet, ProjectRepoWrapperClear:
		if err := ValidateIdentifier("repository", string(in.RepoID)); err != nil {
			return err
		}
		if in.Role != "" || len(in.Repos) > 0 {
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
		if in.Locator, err = projectMetadataPath(d.Files, cwd, in.Locator, in.Operation == ProjectCompanionRemove); err != nil {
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
// as ply workspace project companion add --repo does. A new companion plans
// for repo alone; one at path that already covers repo is no change, and one
// that does not gets repo added to its repositories.
func AddPlanningCompanionAt(d Dependencies, root, project, path, repo string) (bool, error) {
	in := ProjectMetadataInput{Operation: ProjectCompanionAdd, ProjectID: ProjectID(project), Role: CompanionPlanning, Locator: path, Repos: []RepoID{RepoID(repo)}}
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
// replaces another wrapper only when replace is true. A companion that is
// added again keeps its repositories and gets those of in that it does not
// cover; one for the whole Project covers them all.
func applyProjectMetadata(root string, defs *workspacedef.Definitions, in ProjectMetadataInput, replace bool) (bool, error) {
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
	case ProjectCompanionAdd, ProjectCompanionRemove:
		var repos []string
		for _, repo := range in.Repos {
			if !slices.ContainsFunc(project.Repos, func(r workspacedef.Repo) bool { return r.ID == string(repo) }) {
				return false, ProjectInvalidArguments(fmt.Sprintf("repository %s is not a member of Project %s", repo, in.ProjectID))
			}
			repos = append(repos, string(repo))
		}
		slices.Sort(repos)
		repos = slices.Compact(repos)
		for i, existing := range project.Companions {
			if !existing.Is(string(in.Role), stored) {
				continue
			}
			if in.Operation == ProjectCompanionRemove {
				project.Companions = append(append([]workspacedef.Companion{}, project.Companions[:i]...), project.Companions[i+1:]...)
				return true, nil
			}
			repos = slices.DeleteFunc(repos, existing.Covers)
			if len(repos) == 0 {
				return false, nil
			}
			repos = append(slices.Clone(existing.Repos), repos...)
			slices.Sort(repos)
			project.Companions = slices.Clone(project.Companions)
			project.Companions[i].Repos = repos
			return true, nil
		}
		if in.Operation == ProjectCompanionRemove {
			return false, nil
		}
		project.Companions = append(project.Companions, workspacedef.Companion{Role: string(in.Role), Path: stored, Repos: repos})
		return true, nil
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
	if repo.Wrapper != "" && !replace {
		return false, projectError(ErrorProjectConflict, fmt.Sprintf("repository %s already has wrapper %s, not %s", in.RepoID, ResolveDefinitionPath(root, repo.Wrapper), in.Locator), nil)
	}
	rel, err := filepath.Rel(in.Locator, ResolveDefinitionPath(root, repo.Path))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false, ProjectInvalidArguments("repository wrapper must contain the registered repository locator")
	}
	repo.Wrapper = stored
	return true, nil
}

func projectMetadataPath(files FileSystem, cwd, input string, remove bool) (string, error) {
	if !remove {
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
			return "", projectPathError("resolve metadata removal", path, err)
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
