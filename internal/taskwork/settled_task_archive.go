package taskwork

import (
	"errors"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const SettledTaskArchiveActor = "ply workspace clean"

func ArchiveSettledTasks(d Dependencies, work workspace.ProjectWork, apply bool) ([]TaskID, error) {
	if _, err := os.Lstat(work.Registry()); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var settled []TaskID
	err := d.WorkItems.WithLock(work, func(session WorkItemStoreSession) error {
		registry, err := session.Snapshot()
		if err != nil {
			return err
		}
		lifecycle, err := readWorkItemLifecycle(work)
		if err != nil {
			return err
		}
		settled = settledTasks(registry, lifecycle)
		if !apply || len(settled) == 0 {
			return nil
		}
		if err := publishPendingTaskRemoval(d, session, registry, SettledTaskArchiveActor, SettledTaskArchiveActor,
			func(id TaskID) bool { return slices.Contains(settled, id) }); err != nil {
			return err
		}
		return publishArchivedTasks(d, work, lifecycle, settled, SettledTaskArchiveActor)
	})
	return settled, err
}

func settledTasks(registry WorkItemRegistry, lifecycle WorkItemLifecycleSnapshot) []TaskID {
	var settled []TaskID
	for _, task := range registry.Tasks {
		if task.WorktreeState == WorkItemRetired && lifecycle.Task(task.ID) != LifecycleArchived {
			settled = append(settled, task.ID)
		}
	}
	return settled
}

func (e WorkItemLifecycleEvent) Activity() bool {
	return LifecycleActivity(e.ActorClaim)
}

func LifecycleActivity(actor string) bool {
	return actor != SettledTaskArchiveActor
}

func publishArchivedTasks(d Dependencies, work workspace.ProjectWork, lifecycle WorkItemLifecycleSnapshot, tasks []TaskID, actor string) error {
	events := append([]WorkItemLifecycleEvent{}, lifecycle.Events...)
	now := d.WorkClock.Now().UTC().Format(time.RFC3339Nano)
	for i, id := range tasks {
		event := WorkItemLifecycleEvent{Sequence: lifecycle.Revision + 1 + i, SubjectKind: "task", SubjectID: string(id), From: lifecycle.Task(id), To: LifecycleArchived, ActorClaim: actor, RecordedAtUTC: now}
		event.ID = lifecycleEventID(event)
		events = append(events, event)
	}
	bytes, err := encodeWorkItemLifecycle(events)
	if err != nil {
		return err
	}
	return workspaceMetadataPublisher{}.publish(work.Dir, workspace.WorkItemLifecycleFile, bytes)
}
