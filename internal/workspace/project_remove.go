package workspace

import (
	"fmt"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// RemoveProject removes the definition of id while holding projects.lock.
// blockers reads the Project's registrations under the same lock, without
// taking it again. The Project wrapper and data directories are left in place.
// The result is the workspace root.
func RemoveProject(d Dependencies, id ProjectID, blockers func(ProjectRecord, ProjectWork) ([]string, error)) (string, error) {
	if err := ValidateIdentifier("project", string(id)); err != nil {
		return "", err
	}
	if d.Files == nil || blockers == nil {
		return "", projectError(ErrorProjectIO, "dependencies: filesystem and Project registration readers are required", nil)
	}
	cwd, err := ProjectPhysicalWorkingDirectory(d.Files)
	if err != nil {
		return "", err
	}
	root, err := d.LocateContainingWorkspace(cwd)
	if err != nil {
		return "", err
	}

	_, err = workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		index := slices.IndexFunc(defs.Projects, func(p workspacedef.Project) bool {
			return p.ID == string(id)
		})
		if index < 0 {
			return false, projectError(ErrorProjectNotFound, fmt.Sprintf("project %s is not defined in %s", id, DefinitionsFile), nil)
		}
		project, err := definitionProject(d.Files, root, defs.Projects[index])
		if err != nil {
			return false, err
		}
		work, err := workOf(root, project)
		if err != nil {
			return false, err
		}
		remaining, err := blockers(project, work)
		if err != nil {
			return false, err
		}
		if len(remaining) > 0 {
			return false, projectError(ErrorProjectConflict, fmt.Sprintf("project %s cannot be removed:\n  %s", id, strings.Join(remaining, "\n  ")), nil)
		}
		for _, a := range defs.Projects[index].Agents {
			defs.RemoveProfileMember(a.Name)
		}
		defs.Projects = slices.Delete(defs.Projects, index, index+1)
		return true, nil
	}, validateDefinitions)
	if err != nil {
		return "", definitionUpdateError(err)
	}
	return root, nil
}
