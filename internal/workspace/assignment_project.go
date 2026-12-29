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
	records, root, err := ResolveDefinedProjectsWithRoot(d, []string{string(id)})
	if err != nil {
		return ProjectRecord{}, "", err
	}
	return records[0], root, nil
}

// ResolveDefinedProjectsWithRoot resolves the requested Projects in flag order
// from one metadata snapshot. No IDs selects the Project of the current directory.
func ResolveDefinedProjectsWithRoot(d Dependencies, ids []string) ([]ProjectRecord, string, error) {
	for _, id := range ids {
		if id != "" || len(ids) > 1 {
			if err := ValidateIdentifier("project", id); err != nil {
				return nil, "", err
			}
		}
	}
	root, err := projectWorkspaceRoot(d)
	if err != nil {
		return nil, "", err
	}
	snapshot, err := metadataProjects(d, root)
	if err != nil {
		return nil, "", err
	}
	if len(ids) == 0 || len(ids) == 1 && ids[0] == "" {
		candidates, err := projectsContainingWorkingDirectory(d.Files, snapshot.Projects)
		if err != nil {
			return nil, "", err
		}
		if len(candidates) != 1 {
			return nil, "", ProjectInvalidArguments(fmt.Sprintf("project is required: %d projects contain the current directory", len(candidates)))
		}
		return candidates, root, nil
	}
	records := make([]ProjectRecord, 0, len(ids))
	for _, id := range ids {
		i := slices.IndexFunc(snapshot.Projects, func(project ProjectRecord) bool {
			return string(project.ID) == id
		})
		if i < 0 {
			return nil, "", projectError(ErrorProjectNotFound, fmt.Sprintf("project %s is not registered", id), nil)
		}
		records = append(records, snapshot.Projects[i])
	}
	return records, root, nil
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
