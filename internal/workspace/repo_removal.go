package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// RemoveDefinitionRepo removes the member {repo, path} of project from
// ply-workspace.json under projects.lock. expectedBasis is the digest the
// caller previewed; it is never replaced by a fresh read. The current and the
// changed definitions are validated like AddDefinitionRepo validates them.
func RemoveDefinitionRepo(d Dependencies, root, project, repo, path, expectedBasis string) (DefinitionRepoResult, error) {
	projectID, err := ParseProjectID(project)
	if err != nil {
		return DefinitionRepoResult{}, err
	}
	if err := ValidateIdentifier("repository", repo); err != nil {
		return DefinitionRepoResult{}, err
	}
	observed, err := ObserveRoot(d, root)
	if err != nil {
		return DefinitionRepoResult{}, err
	}
	removed := false
	// The repository leaves with its companion registrations; remove-member
	// keeps them, since it leaves the directory.
	mutate := func(defs *workspacedef.Definitions) (bool, error) {
		changed, err := workspacedef.RemoveRepo(defs, project, repo, path)
		removed = changed
		if changed {
			workspacedef.RemoveCompanions(defs, project, path)
		}
		return changed, err
	}
	check := func(defs workspacedef.Definitions) error {
		if err := validateDefinitions(defs); err != nil {
			return err
		}
		if removed {
			if err := keepsRepository(defs, project, repo); err != nil {
				return err
			}
		}
		_, err := definitionProjects(observed.Root, defs)
		return err
	}
	result, err := workspacedef.Update(observed.Root, expectedBasis, mutate, check)
	if err != nil {
		return DefinitionRepoResult{}, definitionUpdateError(err)
	}
	return DefinitionRepoResult{Workspace: observed.Root, ProjectID: projectID, RepoID: RepoID(repo), Path: path, Changed: result.Changed}, nil
}

// keepsRepository refuses definitions where removing repo left project without
// repositories: only a new Project has none.
func keepsRepository(defs workspacedef.Definitions, project, repo string) error {
	for _, p := range defs.Projects {
		if p.ID == project && len(p.Repos) == 0 {
			return ProjectInvalidArguments(fmt.Sprintf("repository %s is the last member of Project %s; a Project needs at least one repository", repo, project))
		}
	}
	return nil
}

// CheckRepoRemoval reports, without lock or write, whether repo can leave
// project: the definitions stay valid without it, and nothing else names it or
// lies inside its wrapper <Project root>/<repo>. References are
// ErrorProjectConflict; unreadable sources keep their own classes.
func CheckRepoRemoval(d Dependencies, root, project, repo string) error {
	if _, err := ParseProjectID(project); err != nil {
		return err
	}
	if err := ValidateIdentifier("repository", repo); err != nil {
		return err
	}
	if d.RepoUses == nil {
		return projectError(ErrorProjectIO, "work-item store dependency is required", nil)
	}
	observed, err := ObserveRoot(d, root)
	if err != nil {
		return err
	}
	root = observed.Root
	defs, _, err := workspacedef.Read(root)
	if err != nil {
		return definitionUpdateError(err)
	}
	if defs == nil {
		return definitionUpdateError(&workspacedef.Error{Kind: workspacedef.KindMissing, Path: filepath.Join(root, workspacedef.File), Detail: "definitions do not exist"})
	}
	referenced := func(format string, args ...interface{}) error {
		return projectError(ErrorProjectConflict, fmt.Sprintf("repository %s cannot be removed: ", repo)+fmt.Sprintf(format, args...), nil)
	}
	resolve := func(path string) string {
		if filepath.IsAbs(path) {
			return filepath.Clean(path)
		}
		return filepath.Join(root, filepath.FromSlash(path))
	}
	wrapper, member := "", ""
	for _, p := range defs.Projects {
		if p.ID == project {
			wrapper = filepath.Join(resolve(p.Wrapper), repo)
			for _, r := range p.Repos {
				if r.ID == repo {
					member = r.Path
				}
			}
		}
	}
	if wrapper == "" {
		return ProjectInvalidArguments(fmt.Sprintf("Project %s is not defined", project))
	}
	candidate := *defs
	candidate.Projects = append([]workspacedef.Project{}, defs.Projects...)
	removed, err := workspacedef.RemoveRepo(&candidate, project, repo, member)
	if err != nil {
		return definitionUpdateError(err)
	}
	if removed {
		workspacedef.RemoveCompanions(&candidate, project, member)
	}
	if err := validateDefinitions(candidate); err != nil {
		return err
	}
	if removed {
		if err := keepsRepository(candidate, project, repo); err != nil {
			return err
		}
	}
	physicalWrapper, err := physicalLocation(d.Files, wrapper)
	if err != nil {
		return err
	}
	within := func(parent, path string) bool {
		rel, err := filepath.Rel(parent, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	// inside compares the stored and the physical location, so that an alias
	// outside the wrapper that resolves into it is a reference too.
	inside := func(path string) (bool, error) {
		if within(wrapper, path) {
			return true, nil
		}
		physical, err := physicalLocation(d.Files, path)
		return err == nil && within(physicalWrapper, physical), err
	}
	for _, p := range defs.Projects {
		if found, err := inside(resolve(p.Wrapper)); err != nil || found {
			return firstErr(err, referenced("Project %s has its root inside wrapper %s", p.ID, wrapper))
		}
		for _, r := range p.Repos {
			if p.ID == project && r.ID == repo {
				continue
			}
			if found, err := inside(resolve(r.Path)); err != nil || found {
				return firstErr(err, referenced("repository %s of Project %s is inside wrapper %s", r.ID, p.ID, wrapper))
			}
		}
	}
	// The companions that remain after the removal, as RemoveDefinitionRepo
	// leaves them.
	for _, p := range candidate.Projects {
		for _, companion := range definitionCompanions(root, p) {
			if found, err := inside(companion.Locator); err != nil || found {
				return firstErr(err, referenced("companion %s of Project %s is inside wrapper %s", companion.Locator, p.ID, wrapper))
			}
		}
	}
	// The repository belongs only to this Project, so only its registry can
	// bind the repository.
	work, err := DefinedProjectWork(root, ProjectID(project))
	if err != nil {
		return err
	}
	uses, err := d.RepoUses.RepoUses(work)
	if err != nil {
		return err
	}
	for _, use := range uses {
		if use.Kind != RepoUseEpic || !use.Live {
			continue
		}
		if string(use.RepoID) == repo {
			return referenced("Epic %s in %s binds it", use.ID, work.Registry())
		}
		if found, err := inside(use.Worktree); err != nil || found {
			return firstErr(err, referenced("Epic %s is inside wrapper %s", use.ID, wrapper))
		}
	}
	if registration := repoRegistration(uses, repo, work.Registry()); registration != "" {
		return referenced("%s", registration)
	}
	return nil
}

func firstErr(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

// physicalLocation resolves the absolute path like a metadata removal path: an
// existing path must resolve, and a missing one keeps its physical ancestor.
func physicalLocation(files FileSystem, path string) (string, error) {
	if _, err := files.Lstat(path); err == nil {
		physical, err := files.EvalSymlinks(path)
		if err != nil {
			return "", projectPathError("resolve reference", path, err)
		}
		return physical, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", projectPathError("inspect reference", path, err)
	}
	return projectMetadataPath(files, "", path, true)
}
