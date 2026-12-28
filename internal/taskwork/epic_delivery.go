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
		out, err = epicDeliveryTarget(projects, work, registry, epicID, repoID)
		return err
	})
	if isWorkNotFound(err) {
		err = archivedEpicDeliveryTarget(d, root, epicID, repoID, &out)
	}
	if err != nil {
		return EpicDeliveryTarget{}, mapMutationError(err)
	}
	return out, nil
}

// archivedEpicDeliveryTarget reads the target of an Epic in the archive, so a
// completed delivery can be read again; nothing in the archive is changed.
func archivedEpicDeliveryTarget(d Dependencies, root string, epicID EpicID, repoID workspace.RepoID, out *EpicDeliveryTarget) error {
	work, registry, _, err := locateEpicHistory(d, root, epicID)
	if err != nil {
		return err
	}
	return d.ProjectLocks.WithSnapshotLock(root, func(projects workspace.ProjectSnapshot) error {
		target, err := epicDeliveryTarget(projects, work, registry, epicID, repoID)
		*out = target
		return err
	})
}

func epicDeliveryTarget(projects workspace.ProjectSnapshot, work workspace.ProjectWork, registry WorkItemRegistry, epicID EpicID, repoID workspace.RepoID) (EpicDeliveryTarget, error) {
	var out EpicDeliveryTarget
	epic, _ := findEpic(registry, epicID)
	if epic == nil {
		return out, workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s is not registered", epicID), nil)
	}
	binding, _ := findEpicRepo(*epic, repoID)
	if binding == nil {
		return out, workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s has no binding for repository %s", epicID, repoID), nil)
	}
	var err error
	out.Project, out.Repo, err = projectAndRepo(projects, work.Project, repoID)
	out.Work = work
	out.Title, out.Binding = epic.Title, *binding
	out.BacklogItems = epic.BacklogItems
	return out, err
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
