package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// ResolveDefinedProject returns the Project record id from the workspace that
// contains the physical working directory, through the project metadata lookup:
// ply-workspace.json when present, otherwise the legacy registry. An empty id
// selects the single Project whose wrapper contains the working directory.
// Only the ProjectRecord leaves; repository records stay private.
func ResolveDefinedProject(d Dependencies, id ProjectID) (ProjectRecord, error) {
	project, _, err := ResolveDefinedProjectWithRoot(d, id)
	return project, err
}

// ResolveDefinedProjectWithRoot also returns the workspace root used to look up id.
func ResolveDefinedProjectWithRoot(d Dependencies, id ProjectID) (ProjectRecord, string, error) {
	if id != "" {
		if err := ValidateIdentifier("project", string(id)); err != nil {
			return ProjectRecord{}, "", err
		}
	}
	root, err := projectWorkspaceRoot(d)
	if err != nil {
		return ProjectRecord{}, "", err
	}
	snapshot, err := metadataProjects(d, root)
	if err != nil {
		return ProjectRecord{}, "", err
	}
	if id != "" {
		for _, project := range snapshot.Projects {
			if project.ID == id {
				return project, root, nil
			}
		}
		return ProjectRecord{}, "", projectError(ErrorProjectNotFound, fmt.Sprintf("project %s is not registered", id), nil)
	}
	candidates, err := projectsContainingWorkingDirectory(d.Files, snapshot.Projects)
	if err != nil {
		return ProjectRecord{}, "", err
	}
	if len(candidates) != 1 {
		return ProjectRecord{}, "", ProjectInvalidArguments(fmt.Sprintf("project is required: %d projects contain the current directory", len(candidates)))
	}
	return candidates[0], root, nil
}

// DefinedProjectPaths returns every Project of the workspace that contains the
// physical working directory, through the project metadata lookup, and the
// sorted paths that lookup resolves: each Project's wrapper and companions and
// each repository's path and wrapper, with the repositories of the same
// lookup. No path is checked to exist.
func DefinedProjectPaths(d Dependencies) ([]ProjectRecord, []RepoRecord, []string, error) {
	root, err := projectWorkspaceRoot(d)
	if err != nil {
		return nil, nil, nil, err
	}
	snapshot, err := metadataProjects(d, root)
	if err != nil {
		return nil, nil, nil, err
	}
	var paths []string
	for _, project := range snapshot.Projects {
		paths = append(paths, project.Wrapper)
		for _, companion := range project.Companions {
			paths = append(paths, companion.Locator)
		}
	}
	for _, repo := range snapshot.Repos {
		paths = append(paths, repo.Locator)
		if repo.Wrapper != "" {
			paths = append(paths, repo.Wrapper)
		}
	}
	sort.Strings(paths)
	return snapshot.Projects, snapshot.Repos, slices.Compact(paths), nil
}

// projectsContainingWorkingDirectory returns the Projects whose physical
// wrapper is or contains the physical working directory. A wrapper that does
// not exist is skipped.
func projectsContainingWorkingDirectory(files FileSystem, projects []ProjectRecord) ([]ProjectRecord, error) {
	cwd, err := ProjectPhysicalWorkingDirectory(files)
	if err != nil {
		return nil, err
	}
	var candidates []ProjectRecord
	for _, project := range projects {
		wrapper, err := files.EvalSymlinks(project.Wrapper)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, projectError(ErrorProjectPath, fmt.Sprintf("cannot resolve wrapper of project %s", project.ID), nil)
		}
		if inside, err := filepath.Rel(wrapper, cwd); err == nil && inside != ".." && !strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
			candidates = append(candidates, project)
		}
	}
	return candidates, nil
}
