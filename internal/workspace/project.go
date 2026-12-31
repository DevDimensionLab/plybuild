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
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/procenv"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workitem"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

const IdentifierRule = "^[a-z][a-z0-9]*(-[a-z0-9]+)*$ (1..63 ASCII bytes)"

var IdentifierPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

type ProjectID = workitem.ProjectID
type RepoID = workitem.RepoID

type ProjectAddInput struct {
	ProjectID ProjectID
	Name      string
	Wrapper   string
	Repos     []RepoInput
}

type RepoInput struct {
	RepoID RepoID
	Path   string
	// Category is one of workspacedef.Categories. The commands that register a
	// repository require it; empty registers the repository without one.
	Category string
}

type ProjectRecord struct {
	ID         ProjectID          `yaml:"id"`
	Name       string             `yaml:"name"`
	Wrapper    string             `yaml:"wrapper"`
	RepoIDs    []RepoID           `yaml:"repo_ids"`
	Companions []ProjectCompanion `yaml:"-"` // from ply-workspace.json; nil when none
	Knowledge  *KnowledgeSource   `yaml:"-"` // from ply-workspace.json, unchecked; nil when not set
	Relations  []ProjectRelation  `yaml:"-"` // from ply-workspace.json, as written and sorted; nil when none
	Groups     []ProjectGroup     `yaml:"-"` // from ply-workspace.json, as written and in its order; nil when none
	Externals  []ProjectExternal  `yaml:"-"` // from ply-workspace.json, as written and in its order; nil when none
	// GoToolchain is the Go version target from ply-workspace.json; empty when not set.
	GoToolchain string `yaml:"-"`
	// Owner is the agent that keeps the registration up to date, from
	// ply-workspace.json as written; empty when not set.
	Owner string `yaml:"-"`
}

// KnowledgeSource is a Project's knowledge pointer as ply-workspace.json
// holds it. Locator is the worktree of Repo when Repo is a repository of the
// Project, otherwise empty. Only the knowledge command checks the pointer.
type KnowledgeSource struct {
	Repo    RepoID
	Path    string
	Locator string
}

// Data is the Project's data area under its wrapper.
func (project ProjectRecord) Data() projectdata.Area {
	return projectdata.For(string(project.ID), project.Wrapper)
}

type RepoRecord struct {
	ID           RepoID `yaml:"id"`
	Locator      string `yaml:"locator"`
	GitCommonDir string `yaml:"git_common_dir"`
	Remote       string `yaml:"-"` // from ply-workspace.json
	Wrapper      string `yaml:"-"` // from ply-workspace.json; empty when not set
	Category     string `yaml:"-"` // from ply-workspace.json, as written; empty when not set
	// Purpose and UnderConstruction are from ply-workspace.json; empty and
	// false when not set.
	Purpose           string `yaml:"-"`
	UnderConstruction bool   `yaml:"-"`
	// Parts are the registered parts from ply-workspace.json, as written and
	// sorted by path; nil when none.
	Parts []RepoPart `yaml:"-"`
	// Unavailable says why the member could not be resolved, explained by
	// Diagnostic; empty when it is resolved. Locator is then the defined path
	// and GitCommonDir is empty. Reads and snapshots report unavailable
	// members; a write refuses one it adds or moves, and work in one is
	// refused where the member is looked up.
	Unavailable RepoAvailability `yaml:"-"`
	Diagnostic  string           `yaml:"-"`
}

// RepoAvailability is why a member could not be resolved: its directory
// does not exist, or the directory or its Git identity cannot be read.
type RepoAvailability string

const (
	RepoMissing    RepoAvailability = "missing"
	RepoUnreadable RepoAvailability = "unreadable"
)

type ProjectResult struct {
	Workspace string
	Project   ProjectRecord
	Repos     []RepoRecord
	Created   bool
}

type ProjectListResult struct {
	Workspace      string
	Projects       []ProjectRecord
	RegistrySHA256 *string
}

const (
	ErrorProjectInvalidArguments ErrorClass = "workspace_project_invalid_arguments"
	ErrorWorkspaceNotFound       ErrorClass = "workspace_not_found"
	ErrorProjectWorkspace        ErrorClass = "workspace_project_workspace_conflict"
	ErrorProjectPath             ErrorClass = "workspace_project_path_error"
	ErrorProjectRepoInvalid      ErrorClass = "workspace_project_repo_invalid"
	ErrorProjectRepoObservation  ErrorClass = "workspace_project_repo_observation_error"
	ErrorProjectDuplicateRepo    ErrorClass = "workspace_project_duplicate_repo"
	ErrorProjectNotFound         ErrorClass = "workspace_project_not_found"
	ErrorProjectConflict         ErrorClass = "workspace_project_conflict"
	ErrorProjectStoreConflict    ErrorClass = "workspace_project_store_conflict"
	ErrorProjectIO               ErrorClass = "workspace_project_io_error"
)

type ProjectError struct {
	Class  ErrorClass
	Detail string
	Err    error
}

func (err *ProjectError) Error() string {
	detail := err.Detail
	if detail == "" && err.Err != nil {
		detail = err.Err.Error()
	}
	return fmt.Sprintf("%s: %s", err.Class, detail)
}

func (err *ProjectError) Unwrap() error { return err.Err }

func ProjectInvalidArguments(detail string) error {
	return &ProjectError{Class: ErrorProjectInvalidArguments, Detail: detail}
}

func ParseProjectID(value string) (ProjectID, error) {
	if err := ValidateIdentifier("project", value); err != nil {
		return "", err
	}
	return ProjectID(value), nil
}

func ParseRepoID(value string) (RepoID, error) {
	if err := ValidateIdentifier("repository", value); err != nil {
		return "", err
	}
	return RepoID(value), nil
}

// ParseProjectAddInput reads project add: repositories as <repo-id>=<path>
// and one category for each of them as <repo-id>=<category>.
func ParseProjectAddInput(projectID, name, wrapper string, repositories, categories []string) (ProjectAddInput, error) {
	id, err := ParseProjectID(projectID)
	if err != nil {
		return ProjectAddInput{}, err
	}
	input := ProjectAddInput{ProjectID: id, Name: name, Wrapper: wrapper}
	for _, repository := range repositories {
		repoID, path, found := strings.Cut(repository, "=")
		if !found || repoID == "" || path == "" {
			return ProjectAddInput{}, ProjectInvalidArguments(fmt.Sprintf("repository member %q must be <repo-id>=<path>", repository))
		}
		if err := ValidateIdentifier("repository", repoID); err != nil {
			return ProjectAddInput{}, err
		}
		input.Repos = append(input.Repos, RepoInput{RepoID: RepoID(repoID), Path: path})
	}
	if err := validateProjectAddInput(input); err != nil {
		return ProjectAddInput{}, err
	}
	for _, value := range categories {
		repoID, category, found := strings.Cut(value, "=")
		if !found || repoID == "" || category == "" {
			return ProjectAddInput{}, ProjectInvalidArguments(fmt.Sprintf("category %q must be <repo-id>=<category>", value))
		}
		if err := ValidateCategory(category); err != nil {
			return ProjectAddInput{}, err
		}
		member := slices.IndexFunc(input.Repos, func(r RepoInput) bool { return string(r.RepoID) == repoID })
		switch {
		case member < 0:
			return ProjectAddInput{}, ProjectInvalidArguments(fmt.Sprintf("category %s names no repository given with --repo", value))
		case input.Repos[member].Category != "":
			return ProjectAddInput{}, ProjectInvalidArguments(fmt.Sprintf("repository %s has more than one category", repoID))
		}
		input.Repos[member].Category = category
	}
	for _, repository := range input.Repos {
		if repository.Category == "" {
			return ProjectAddInput{}, missingCategory(repository.RepoID)
		}
	}
	return input, nil
}

func missingCategory(repo RepoID) error {
	return ProjectInvalidArguments(fmt.Sprintf("repository %s has no category; add --category %s=<category> (%s)", repo, repo, CategoryList()))
}

func validateProjectAddInput(input ProjectAddInput) error {
	if err := ValidateIdentifier("project", string(input.ProjectID)); err != nil {
		return err
	}
	if err := validateName(input.Name); err != nil {
		return err
	}
	if input.Wrapper == "" {
		return ProjectInvalidArguments("--wrapper is required")
	}
	seen := make(map[RepoID]struct{}, len(input.Repos))
	for _, repository := range input.Repos {
		if err := ValidateIdentifier("repository", string(repository.RepoID)); err != nil {
			return err
		}
		if repository.Path == "" {
			return ProjectInvalidArguments(fmt.Sprintf("repository %s path is empty", repository.RepoID))
		}
		if _, duplicate := seen[repository.RepoID]; duplicate {
			return projectError(ErrorProjectDuplicateRepo, fmt.Sprintf("repository ID %s appears more than once", repository.RepoID), nil)
		}
		seen[repository.RepoID] = struct{}{}
	}
	return nil
}

func ValidateIdentifier(kind, value string) error {
	if len(value) < 1 || len(value) > 63 || !IsASCII(value) || !IdentifierPattern.MatchString(value) {
		return ProjectInvalidArguments(fmt.Sprintf("%s ID %q must match %s", kind, value, IdentifierRule))
	}
	return nil
}

func validateName(name string) error {
	if !utf8.ValidString(name) || name == "" || strings.TrimSpace(name) != name || utf8.RuneCountInString(name) > 128 {
		return ProjectInvalidArguments("project name must be valid UTF-8, contain 1..128 characters, and have no surrounding whitespace")
	}
	for _, character := range name {
		if unicode.IsControl(character) {
			return ProjectInvalidArguments("project name must be one line without control characters")
		}
	}
	return nil
}

func IsASCII(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] > unicode.MaxASCII {
			return false
		}
	}
	return true
}

func AddProject(dependencies Dependencies, input ProjectAddInput) (ProjectResult, error) {
	if err := validateProjectAddInput(input); err != nil {
		return ProjectResult{}, err
	}
	for _, repository := range input.Repos {
		if repository.Category != "" {
			if err := ValidateCategory(repository.Category); err != nil {
				return ProjectResult{}, err
			}
		}
	}
	if dependencies.Files == nil || dependencies.Repos == nil || dependencies.Projects == nil {
		return ProjectResult{}, projectError(ErrorProjectIO, "dependencies: filesystem, repository observer, and project store are required", nil)
	}
	cwd, err := ProjectPhysicalWorkingDirectory(dependencies.Files)
	if err != nil {
		return ProjectResult{}, err
	}
	workspaceRoot, err := dependencies.LocateContainingWorkspace(cwd)
	if err != nil {
		return ProjectResult{}, err
	}
	wrapper, err := CanonicalDirectory(dependencies.Files, cwd, input.Wrapper, "wrapper")
	if err != nil {
		return ProjectResult{}, err
	}

	remotes, ok := dependencies.Repos.(RemoteObserver)
	if !ok {
		return ProjectResult{}, projectError(ErrorProjectIO, "dependencies: the repository observer cannot read remotes", nil)
	}
	defined := workspacedef.Project{ID: string(input.ProjectID), Name: input.Name, Wrapper: definitionPath(workspaceRoot, wrapper), Repos: []workspacedef.Repo{}}
	commonDirectories := make(map[string]RepoID, len(input.Repos))
	for _, repository := range input.Repos {
		locator, err := CanonicalDirectory(dependencies.Files, cwd, repository.Path, fmt.Sprintf("repository %s", repository.RepoID))
		if err != nil {
			return ProjectResult{}, err
		}
		observation, err := dependencies.Repos.Observe(locator)
		if err != nil {
			var typed *ProjectError
			if errors.As(err, &typed) {
				return ProjectResult{}, err
			}
			return ProjectResult{}, projectError(ErrorProjectRepoObservation, fmt.Sprintf("observe repository %s at %s: %v", repository.RepoID, locator, err), err)
		}
		if observation.Locator != locator || !ValidStoredPath(observation.Locator) || !ValidStoredPath(observation.GitCommonDir) {
			return ProjectResult{}, projectError(ErrorProjectRepoObservation, fmt.Sprintf("observe repository %s at %s: observer returned malformed physical paths", repository.RepoID, locator), nil)
		}
		if existing, duplicate := commonDirectories[observation.GitCommonDir]; duplicate {
			return ProjectResult{}, projectError(ErrorProjectDuplicateRepo, fmt.Sprintf("repositories %s and %s resolve to Git common directory %s", existing, repository.RepoID, observation.GitCommonDir), nil)
		}
		commonDirectories[observation.GitCommonDir] = repository.RepoID
		remote, err := remotes.Remote(locator)
		if err != nil {
			return ProjectResult{}, err
		}
		defined.Repos = append(defined.Repos, workspacedef.Repo{ID: string(repository.RepoID), Path: definitionPath(workspaceRoot, locator), Remote: remote, Category: repository.Category})
	}
	sort.Slice(defined.Repos, func(i, j int) bool { return defined.Repos[i].ID < defined.Repos[j].ID })

	created, err := updateDefinitions(workspaceRoot, defineProject(defined), definedRepoIDs(defined)...)
	if err != nil {
		return ProjectResult{}, err
	}
	project, repositories, err := definedProject(workspaceRoot, input.ProjectID)
	if err != nil {
		return ProjectResult{}, err
	}
	return ProjectResult{Workspace: workspaceRoot, Project: project, Repos: repositories, Created: created}, nil
}

// defineProject appends defined to the definitions. The same Project with the
// same name, wrapper and repositories is no change; any difference is a
// conflict. Companions, repository wrappers, parts, purposes and under
// construction are not compared, and a repository defined without category
// matches any.
func defineProject(defined workspacedef.Project) func(*workspacedef.Definitions) (bool, error) {
	return func(defs *workspacedef.Definitions) (bool, error) {
		for _, p := range defs.Projects {
			if p.ID != defined.ID {
				continue
			}
			if p.Name == defined.Name && p.Wrapper == defined.Wrapper &&
				slices.EqualFunc(p.Repos, defined.Repos, func(existing, requested workspacedef.Repo) bool {
					existing.Wrapper, existing.Parts, existing.Purpose, existing.UnderConstruction = "", nil, "", false
					if requested.Category == "" {
						existing.Category = ""
					}
					return existing.Equal(requested)
				}) {
				return false, nil
			}
			return false, projectError(ErrorProjectConflict, fmt.Sprintf("project %s is already defined in %s with other name, wrapper or repositories", defined.ID, workspacedef.File), nil)
		}
		defs.Projects = append(defs.Projects, defined)
		return true, nil
	}
}

// definedRepoIDs is the IDs of the members of defined.
func definedRepoIDs(defined workspacedef.Project) []RepoID {
	ids := make([]RepoID, len(defined.Repos))
	for i, repo := range defined.Repos {
		ids[i] = RepoID(repo.ID)
	}
	return ids
}

func ShowProject(dependencies Dependencies, id ProjectID) (ProjectResult, error) {
	return ShowProjectMember(dependencies, id, "")
}

// ShowProjectMember is ShowProject with only member repo in Repos, or every
// member when repo is empty.
func ShowProjectMember(dependencies Dependencies, id ProjectID, repo RepoID) (ProjectResult, error) {
	if err := ValidateIdentifier("project", string(id)); err != nil {
		return ProjectResult{}, err
	}
	workspaceRoot, projects, repositories, err := projectSnapshot(dependencies, id, repo)
	if err != nil {
		return ProjectResult{}, err
	}
	for _, project := range projects {
		if project.ID == id {
			return ProjectResult{Workspace: workspaceRoot, Project: project, Repos: repositoriesForProject(project, repositories)}, nil
		}
	}
	return ProjectResult{}, projectError(ErrorProjectNotFound, fmt.Sprintf("project %s is not registered in Ply workspace %s", id, workspaceRoot), nil)
}

func ListProjects(dependencies Dependencies) (ProjectListResult, error) {
	workspaceRoot, projects, _, err := projectSnapshot(dependencies, "", "")
	if err != nil {
		return ProjectListResult{}, err
	}
	return ProjectListResult{Workspace: workspaceRoot, Projects: projects}, nil
}

func projectSnapshot(dependencies Dependencies, only ProjectID, repo RepoID) (string, []ProjectRecord, []RepoRecord, error) {
	workspaceRoot, err := projectWorkspaceRoot(dependencies)
	if err != nil {
		return "", nil, nil, err
	}
	projects, repositories, err := readableProjects(workspaceRoot, only, repo)
	return workspaceRoot, projects, repositories, err
}

func projectWorkspaceRoot(dependencies Dependencies) (string, error) {
	if dependencies.Files == nil || dependencies.Projects == nil {
		return "", projectError(ErrorProjectIO, "dependencies: filesystem and project store are required", nil)
	}
	cwd, err := ProjectPhysicalWorkingDirectory(dependencies.Files)
	if err != nil {
		return "", err
	}
	return dependencies.LocateContainingWorkspace(cwd)
}

func ProjectPhysicalWorkingDirectory(files FileSystem) (string, error) {
	workingDirectory, err := files.Getwd()
	if err != nil {
		return "", projectPathError("getwd", "", err)
	}
	return CanonicalDirectory(files, "", workingDirectory, "working directory")
}

func CanonicalDirectory(files FileSystem, base, input, kind string) (string, error) {
	path := input
	if !filepath.IsAbs(path) && base != "" {
		path = filepath.Join(base, path)
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", projectPathError("abs", input, err)
	}
	absolute = filepath.Clean(absolute)
	physical, err := files.EvalSymlinks(absolute)
	if err != nil {
		return "", projectPathError("eval-symlinks", absolute, err)
	}
	physical, err = filepath.Abs(physical)
	if err != nil {
		return "", projectPathError("abs", physical, err)
	}
	physical = filepath.Clean(physical)
	info, err := files.Stat(physical)
	if err != nil {
		return "", projectPathError("stat", physical, err)
	}
	if !info.IsDir() {
		return "", projectPathError("stat", physical, fmt.Errorf("%s is not a directory", kind))
	}
	return physical, nil
}

func (d Dependencies) LocateContainingWorkspace(cwd string) (string, error) {
	var ceiling string
	if d.Ceiling != nil {
		ceiling = d.Ceiling()
	}
	return locateContainingWorkspace(d.Files, cwd, ceiling, true)
}

// FindContainingWorkspace is LocateContainingWorkspace that only reads: a
// root with ply-workspace.json and no .ply is found without creating the
// marker.
func (d Dependencies) FindContainingWorkspace(cwd string) (string, error) {
	var ceiling string
	if d.Ceiling != nil {
		ceiling = d.Ceiling()
	}
	return locateContainingWorkspace(d.Files, cwd, ceiling, false)
}

// locateContainingWorkspace finds the nearest workspace root above cwd. With
// create, a root that has only its definitions gets its marker (see
// definitionWorkspace).
func locateContainingWorkspace(files FileSystem, cwd, limit string, create bool) (string, error) {
	ceiling, err := workspaceCeiling(files, limit)
	if err != nil {
		return "", err
	}
	for ancestor := cwd; ceiling == "" || ancestor == ceiling || strings.HasPrefix(ancestor, ceiling+string(filepath.Separator)); ancestor = filepath.Dir(ancestor) {
		reserved := filepath.Join(ancestor, MarkerDirectory)
		info, err := files.Lstat(reserved)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if found, configErr := definitionWorkspace(files, ancestor, create); configErr != nil {
				return "", configErr
			} else if found {
				return ancestor, nil
			}
		case err != nil:
			return "", projectError(ErrorProjectWorkspace, fmt.Sprintf("inspect %s: %v", reserved, err), err)
		case !info.IsDir() || info.Mode()&fs.ModeSymlink != 0:
			return "", projectError(ErrorProjectWorkspace, fmt.Sprintf("%s: %s", reserved, reasonReservedPath), nil)
		default:
			markerPath := filepath.Join(reserved, MarkerFile)
			markerInfo, markerErr := files.Lstat(markerPath)
			switch {
			case errors.Is(markerErr, fs.ErrNotExist):
			case markerErr != nil:
				return "", projectError(ErrorProjectWorkspace, fmt.Sprintf("inspect %s: %v", markerPath, markerErr), markerErr)
			case !markerInfo.Mode().IsRegular() || markerInfo.Mode()&fs.ModeSymlink != 0:
				return "", projectError(ErrorProjectWorkspace, fmt.Sprintf("%s: %s", markerPath, reasonMarkerType), nil)
			default:
				if reason := readAndValidateMarker(files, markerPath, ancestor); reason != "" {
					return "", projectError(ErrorProjectWorkspace, fmt.Sprintf("%s: %s", markerPath, reason), nil)
				}
				return ancestor, nil
			}
		}
		if ancestor == filepath.Dir(ancestor) {
			break
		}
	}
	return "", projectError(ErrorWorkspaceNotFound, fmt.Sprintf("no Ply workspace contains %s", cwd), nil)
}

// workspaceCeiling is the physical directory named by WorkspaceCeilingVariable, or "" when it is unset.
func workspaceCeiling(files FileSystem, ceiling string) (string, error) {
	if ceiling == "" {
		return "", nil
	}
	if !filepath.IsAbs(ceiling) {
		return "", projectError(ErrorProjectPath, procenv.WorkspaceCeilingVariable+" must be an absolute directory", nil)
	}
	physical, err := files.EvalSymlinks(filepath.Clean(ceiling))
	if err != nil {
		return "", projectError(ErrorProjectPath, fmt.Sprintf("resolve %s %s: %v", procenv.WorkspaceCeilingVariable, ceiling, err), err)
	}
	return physical, nil
}

func ValidStoredPath(path string) bool {
	return path != "" && filepath.IsAbs(path) && filepath.Clean(path) == path
}

func repositoriesForProject(project ProjectRecord, repositories []RepoRecord) []RepoRecord {
	byID := make(map[RepoID]RepoRecord, len(repositories))
	for _, repository := range repositories {
		byID[repository.ID] = repository
	}
	result := make([]RepoRecord, 0, len(project.RepoIDs))
	for _, id := range project.RepoIDs {
		if repository, found := byID[id]; found {
			result = append(result, repository)
		}
	}
	return result
}

func projectPathError(operation, path string, err error) error {
	detail := operation
	if path != "" {
		detail += " " + path
	}
	if err != nil {
		detail += ": " + err.Error()
	}
	return projectError(ErrorProjectPath, detail, err)
}

func projectError(class ErrorClass, detail string, err error) error {
	return &ProjectError{Class: class, Detail: detail, Err: err}
}
