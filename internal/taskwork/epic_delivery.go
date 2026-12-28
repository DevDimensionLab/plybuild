package taskwork

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// EpicDeliveryTarget is what a delivery of one Epic repository binding acts
// on: the Project, the registered repository and the binding's worktree.
type EpicDeliveryTarget struct {
	Title        string
	Project      workspace.ProjectRecord
	Work         workspace.ProjectWork
	Repo         workspace.RepoRecord
	Binding      EpicRepoBinding
	BacklogItems []string
}

// LocateEpicDelivery reads the Project, repository and binding of an Epic
// without changing anything.
func LocateEpicDelivery(d Dependencies, epicID EpicID, repoID workspace.RepoID) (EpicDeliveryTarget, error) {
	var out EpicDeliveryTarget
	if err := requireWorkMutationDependencies(d); err != nil {
		return out, err
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return out, err
	}
	err = withEpicWork(d, root, epicID, func(projects workspace.ProjectSnapshot, work workspace.ProjectWork, session WorkItemStoreSession) error {
		registry, err := session.Snapshot()
		if err != nil {
			return err
		}
		epic, _ := findEpic(registry, epicID)
		if epic == nil {
			return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s is not registered", epicID), nil)
		}
		binding, _ := findEpicRepo(*epic, repoID)
		if binding == nil {
			return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s has no binding for repository %s", epicID, repoID), nil)
		}
		out.Project, out.Repo, err = projectAndRepo(projects, work.Project, repoID)
		out.Work = work
		out.Title, out.Binding = epic.Title, *binding
		out.BacklogItems = epic.BacklogItems
		return err
	})
	if err != nil {
		return EpicDeliveryTarget{}, mapMutationError(err)
	}
	return out, nil
}

// LocateProjectRepo reads a registered repository of a Project with its
// registered remote.
func LocateProjectRepo(d Dependencies, projectID workspace.ProjectID, repoID workspace.RepoID) (workspace.RepoRecord, error) {
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return workspace.RepoRecord{}, err
	}
	var repo workspace.RepoRecord
	err = d.ProjectLocks.WithSnapshotLock(root, func(projects workspace.ProjectSnapshot) error {
		_, repo, err = projectAndRepo(projects, projectID, repoID)
		return err
	})
	return repo, err
}
