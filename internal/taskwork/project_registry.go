package taskwork

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// workIDsLock serializes the creation of Epic and Task IDs across the
// registries of all Projects. It is the only work file left in .ply.
const workIDsLock = "work-ids.lock"

// ProjectRegistry is one Project's registry snapshot.
type ProjectRegistry struct {
	Work     workspace.ProjectWork
	Registry WorkItemRegistry
}

// SnapshotWorkspace reads the registry of every defined Project, for reads
// that span the workspace. The snapshots are independent read-only files.
func SnapshotWorkspace(d Dependencies, root string) ([]ProjectRegistry, error) {
	if d.WorkItems == nil {
		return nil, workspace.WorkError(workspace.ErrorWorkIO, "work-item store dependency is required", nil)
	}
	works, err := workspace.DefinedWork(root)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectRegistry, 0, len(works))
	for _, work := range works {
		registry, err := d.WorkItems.SnapshotRegistrations(work)
		if err != nil {
			return nil, err
		}
		out = append(out, ProjectRegistry{Work: work, Registry: registry})
	}
	return out, nil
}

// SnapshotWorkspaceHistory is SnapshotWorkspace with each Project's archive
// joined to its registry, for reads of history. Digest and evidence
// references stay those of the Project's registry.
func SnapshotWorkspaceHistory(d Dependencies, root string) ([]ProjectRegistry, error) {
	registries, err := SnapshotWorkspace(d, root)
	if err != nil {
		return nil, err
	}
	for i, r := range registries {
		joined, err := registryWithArchive(d, r.Work, r.Registry)
		if err != nil {
			return nil, err
		}
		registries[i].Registry = joined
	}
	return registries, nil
}

func registryWithArchive(d Dependencies, work workspace.ProjectWork, registry WorkItemRegistry) (WorkItemRegistry, error) {
	joined, err := withArchive(d, work, registry)
	if err != nil {
		return WorkItemRegistry{}, err
	}
	joined.RawSHA256, joined.integrationEvidenceRefs = registry.RawSHA256, registry.integrationEvidenceRefs
	return joined, nil
}

// MergeRegistries joins Project registries into one read-only view for
// listing. It has no physical digest and no evidence references: content and
// evidence are read through the owning ProjectRegistry.
func MergeRegistries(registries []ProjectRegistry) WorkItemRegistry {
	plain := make([]WorkItemRegistry, len(registries))
	for i, p := range registries {
		plain[i] = p.Registry
	}
	return joinRegistries(plain...)
}

// registryOf returns the registry of project, or false.
func registryOf(registries []ProjectRegistry, project workspace.ProjectID) (ProjectRegistry, bool) {
	for _, r := range registries {
		if r.Work.Project == project {
			return r, true
		}
	}
	return ProjectRegistry{}, false
}

func hasEpic(r WorkItemRegistry, id EpicID) bool {
	if epic, _ := findEpic(r, id); epic != nil {
		return true
	}
	op, _ := findEpicCreate(r, id)
	return op != nil
}

func hasTask(r WorkItemRegistry, id TaskID) bool {
	task, _ := findTask(r, id)
	return task != nil
}

// LocateEpic returns the work of the Project whose registry holds Epic id,
// registered or pending creation. An Epic in the archive is refused.
func LocateEpic(d Dependencies, root string, id EpicID) (workspace.ProjectWork, error) {
	return locate(d, root, fmt.Sprintf("Epic %s", id), func(r WorkItemRegistry) bool { return hasEpic(r, id) })
}

// LocateTask returns the work of the Project whose registry holds Task id. A
// Task in the archive is refused.
func LocateTask(d Dependencies, root string, id TaskID) (workspace.ProjectWork, error) {
	return locate(d, root, fmt.Sprintf("Task %s", id), func(r WorkItemRegistry) bool { return hasTask(r, id) })
}

func isWorkNotFound(err error) bool {
	var typed *workspace.WorkItemError
	return errors.As(err, &typed) && typed.Class == workspace.ErrorWorkNotFound
}

func locate(d Dependencies, root, item string, holds func(WorkItemRegistry) bool) (workspace.ProjectWork, error) {
	work, registry, archived, err := locateHistory(d, root, item, holds)
	if err != nil {
		return workspace.ProjectWork{}, err
	}
	if archived {
		return workspace.ProjectWork{}, archivedWorkError(item, registry.Epics[0].ID)
	}
	return work, nil
}

// locateHistory returns the work of the Project that holds item and the
// registry that holds it: the Project's registry, or, for item in the archive,
// the archived Epic with everything it owns.
func locateHistory(d Dependencies, root, item string, holds func(WorkItemRegistry) bool) (workspace.ProjectWork, WorkItemRegistry, bool, error) {
	registries, err := SnapshotWorkspace(d, root)
	if err != nil {
		return workspace.ProjectWork{}, WorkItemRegistry{}, false, err
	}
	var owners []ProjectRegistry
	for _, r := range registries {
		if holds(r.Registry) {
			owners = append(owners, r)
		}
	}
	switch len(owners) {
	case 0:
		work, part, found, err := archivedHolder(d, registries, holds)
		if err != nil || found {
			return work, part, found, err
		}
		return workspace.ProjectWork{}, WorkItemRegistry{}, false, workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("%s is not registered", item), nil)
	case 1:
		return owners[0].Work, owners[0].Registry, false, nil
	default:
		return workspace.ProjectWork{}, WorkItemRegistry{}, false, workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("%s is registered in Projects %s and %s", item, owners[0].Work.Project, owners[1].Work.Project), nil)
	}
}

func locateEpicHistory(d Dependencies, root string, id EpicID) (workspace.ProjectWork, WorkItemRegistry, bool, error) {
	return locateHistory(d, root, fmt.Sprintf("Epic %s", id), func(r WorkItemRegistry) bool { return hasEpic(r, id) })
}

func locateTaskHistory(d Dependencies, root string, id TaskID) (workspace.ProjectWork, WorkItemRegistry, bool, error) {
	return locateHistory(d, root, fmt.Sprintf("Task %s", id), func(r WorkItemRegistry) bool { return hasTask(r, id) })
}

// withNewWorkID registers a new Epic or Task ID in the Project of work. It
// holds the workspace ID lock, checks that no other Project's registry and no
// Project's archive holds the ID, then runs operation, which writes only work's own registry. Lock
// order: definitions lock (when the caller holds it), ID lock, work lock.
func withNewWorkID(d Dependencies, work workspace.ProjectWork, item string, holds func(WorkItemRegistry) bool, operation func() error) error {
	return withWorkIDsLock(work.Workspace, func() error {
		registries, err := SnapshotWorkspace(d, work.Workspace)
		if err != nil {
			return err
		}
		for _, r := range registries {
			if r.Work.Project != work.Project && holds(r.Registry) {
				return workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("%s is already registered in Project %s; IDs are unique in the workspace", item, r.Work.Project), nil)
			}
		}
		if owner, part, found, err := archivedHolder(d, registries, holds); err != nil {
			return err
		} else if found {
			return workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("%s is already registered in Project %s with archived Epic %s; IDs are unique in the workspace", item, owner.Project, part.Epics[0].ID), nil)
		}
		return operation()
	})
}

// withWorkIDsLock runs operation under the workspace ID lock. New IDs and
// every move between a registry and its archive take it, so a new ID is
// checked against registries and archives as one.
func withWorkIDsLock(root string, operation func() error) error {
	path := filepath.Join(root, workspace.MarkerDirectory, workIDsLock)
	lock, err := filelock.Acquire(path, filelock.Options{})
	var lockErr *filelock.Error
	if errors.As(err, &lockErr) {
		return workItemLockError(path, lockErr)
	}
	if err != nil {
		return err
	}
	opErr := operation()
	var releaseErr error
	if err := lock.Release(); err != nil {
		releaseErr = workItemReleaseError(err)
	}
	if opErr != nil {
		return opErr
	}
	return releaseErr
}

// withTaskWork holds the definitions lock, locates the Project that owns Task
// id and holds that Project's work lock while operation runs.
func withTaskWork(d Dependencies, root string, id TaskID, operation func(workspace.ProjectSnapshot, workspace.ProjectWork, WorkItemStoreSession) error) error {
	return d.ProjectLocks.WithSnapshotLock(root, func(projects workspace.ProjectSnapshot) error {
		work, err := LocateTask(d, root, id)
		if err != nil {
			return err
		}
		return d.WorkItems.WithLock(work, func(session WorkItemStoreSession) error { return operation(projects, work, session) })
	})
}

// withEpicWork is withTaskWork for the Project that owns Epic id.
func withEpicWork(d Dependencies, root string, id EpicID, operation func(workspace.ProjectSnapshot, workspace.ProjectWork, WorkItemStoreSession) error) error {
	return d.ProjectLocks.WithSnapshotLock(root, func(projects workspace.ProjectSnapshot) error {
		work, err := LocateEpic(d, root, id)
		if err != nil {
			return err
		}
		return d.WorkItems.WithLock(work, func(session WorkItemStoreSession) error { return operation(projects, work, session) })
	})
}
