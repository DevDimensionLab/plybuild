package taskwork

import (
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func taskLifecycle(t *testing.T, d Dependencies, root string, id TaskID) LifecycleState {
	t.Helper()
	lifecycles, err := ReadWorkItemLifecycle(d, root)
	if err != nil {
		t.Fatal(err)
	}
	return lifecycles.Task(id)
}

func TestSettledTaskArchiveArchivesTasksWithRemovedWorktree(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	x.f.dependencies.WorkClock = fixedWorkClock{value: time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)}
	x.integrate(t)
	root := filepath.Dir(x.f.wrapper)
	work := testWork(t, root)
	if settled, err := ArchiveSettledTasks(x.f.dependencies, work, true); err != nil || len(settled) != 0 {
		t.Fatalf("Task with its worktree archived: %v %v", settled, err)
	}
	if _, err := RetireTaskWorktree(x.f.dependencies, TaskWorktreeRetireInput{TaskID: "retire-task", Apply: true}); err != nil {
		t.Fatal(err)
	}
	settled, err := ArchiveSettledTasks(x.f.dependencies, work, false)
	if err != nil || !slices.Equal(settled, []TaskID{"retire-task"}) {
		t.Fatalf("preview = %v %v", settled, err)
	}
	if taskLifecycle(t, x.f.dependencies, root, "retire-task") != LifecycleActive {
		t.Fatal("preview archived the Task")
	}
	settled, err = ArchiveSettledTasks(x.f.dependencies, work, true)
	if err != nil || !slices.Equal(settled, []TaskID{"retire-task"}) {
		t.Fatalf("archive = %v %v", settled, err)
	}
	if taskLifecycle(t, x.f.dependencies, root, "retire-task") != LifecycleArchived {
		t.Fatal("Task with a removed worktree stayed active")
	}
	if taskLifecycle(t, x.f.dependencies, root, "task") != LifecycleActive {
		t.Fatal("Task without a removed worktree was archived")
	}
	if settled, err = ArchiveSettledTasks(x.f.dependencies, work, true); err != nil || len(settled) != 0 {
		t.Fatalf("second run = %v %v", settled, err)
	}
}

func TestSettledTaskArchiveArchivesACompletedTaskWithRemovedWorktree(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	x.f.dependencies.WorkClock = fixedWorkClock{value: time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)}
	x.integrate(t)
	if _, err := RetireTaskWorktree(x.f.dependencies, TaskWorktreeRetireInput{TaskID: "retire-task", Apply: true}); err != nil {
		t.Fatal(err)
	}
	work := testWork(t, filepath.Dir(x.f.wrapper))
	completed := WorkItemLifecycleEvent{Sequence: 1, SubjectKind: "task", SubjectID: "retire-task", From: LifecycleActive, To: LifecycleCompleted, ActorClaim: "native integration closeout", RecordedAtUTC: "2026-10-01T00:00:00Z"}
	completed.ID = lifecycleEventID(completed)
	raw, err := encodeWorkItemLifecycle([]WorkItemLifecycleEvent{completed})
	if err != nil {
		t.Fatal(err)
	}
	if err := (workspaceMetadataPublisher{}).publish(work.Dir, workspace.WorkItemLifecycleFile, raw); err != nil {
		t.Fatal(err)
	}
	settled, err := ArchiveSettledTasks(x.f.dependencies, work, true)
	if err != nil || !slices.Equal(settled, []TaskID{"retire-task"}) {
		t.Fatalf("archive = %v %v", settled, err)
	}
	if taskLifecycle(t, x.f.dependencies, filepath.Dir(x.f.wrapper), "retire-task") != LifecycleArchived {
		t.Fatal("completed Task with a removed worktree stayed completed")
	}
}
