package taskwork

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// The Epic in newEpicRetireFixture has a commit that main does not contain.
func (x epicRetireFixture) discard(t *testing.T, expected string, apply bool) (EpicDiscardResult, error) {
	t.Helper()
	return DiscardEpic(x.f.dependencies, EpicDiscardInput{EpicID: "epic", RepoID: "ply", ExpectedOID: expected, Actor: "ply-loop/sweep", Apply: apply})
}

func (x epicRetireFixture) branchExists() bool {
	return runSafeIntegrationGit([]string{"-C", x.repository, "show-ref", "--verify", "--quiet", "refs/heads/epic"}, nil).Exit == 0
}

func TestDiscardEpicRemovesUnintegratedWorktreeAndBranchAndArchives(t *testing.T) {
	t.Parallel()
	x := newEpicRetireFixture(t)
	head := runLocalGit(t, x.epic, "rev-parse", "HEAD")
	check, err := x.discard(t, head, false)
	if err != nil || check.Applied || check.Worktree != "would_remove" || check.Branch != "would_delete" || check.OID != head {
		t.Fatalf("check %+v %v", check, err)
	}
	if _, err = os.Stat(x.epic); err != nil || !x.branchExists() || x.lifecycle(t) != LifecycleActive {
		t.Fatal("check changed something")
	}
	applied, err := x.discard(t, head, true)
	if err != nil || !applied.Applied || applied.Worktree != "removed" || applied.Branch != "deleted" || applied.Lifecycle != LifecycleArchived {
		t.Fatalf("apply %+v %v", applied, err)
	}
	if _, err = os.Stat(x.epic); !os.IsNotExist(err) || x.branchExists() {
		t.Fatal("worktree or branch remains")
	}
	lifecycle, err := ShowWorkItemLifecycle(x.f.dependencies, "epic", "epic")
	if err != nil || lifecycle.Lifecycle != LifecycleArchived || len(lifecycle.Events) == 0 || lifecycle.Events[len(lifecycle.Events)-1].ActorClaim != "ply-loop/sweep" {
		t.Fatalf("lifecycle %+v %v", lifecycle, err)
	}
	if _, err = ShowEpic(x.f.dependencies, "epic"); err != nil {
		t.Fatalf("registry lost the Epic binding: %v", err)
	}
	again, err := x.discard(t, head, true)
	if err != nil || again.Worktree != "absent" || again.Branch != "absent" || again.Lifecycle != LifecycleArchived {
		t.Fatalf("repeat %+v %v", again, err)
	}
}

func TestDiscardEpicRefusesBranchAtAnotherCommit(t *testing.T) {
	t.Parallel()
	x := newEpicRetireFixture(t)
	_, err := x.discard(t, x.f.oid, true)
	requireWorkClass(t, err, workspace.ErrorWorkRefConflict)
	if _, err = os.Stat(x.epic); err != nil || !x.branchExists() || x.lifecycle(t) != LifecycleActive {
		t.Fatal("refused discard changed something")
	}
}

func TestDiscardEpicRefusesDirtyWorktree(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]string{"untracked": "unsaved.txt", "modified": "epic.txt"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newEpicRetireFixture(t)
			head := runLocalGit(t, x.epic, "rev-parse", "HEAD")
			if err := os.WriteFile(filepath.Join(x.epic, file), []byte("changed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := x.discard(t, head, true)
			requireWorkClass(t, err, workspace.ErrorWorkParentDirty)
			if _, err = os.Stat(x.epic); err != nil || !x.branchExists() || x.lifecycle(t) != LifecycleActive {
				t.Fatal("refused discard changed something")
			}
		})
	}
}

func TestDiscardEpicRefusesOpenTasks(t *testing.T) {
	t.Parallel()
	f := newWorkItemJourneyFixture(t)
	x := epicRetireFixture{f: f, repository: physicalPath(t, filepath.Join(f.wrapper, "main")), epic: physicalPath(t, filepath.Join(f.wrapper, "epic"))}
	head := f.oid
	in, err := ParseTaskCreateInput("open-task", "Open", "Open task", "epic", "ply", "ply")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = CreateTask(x.f.dependencies, in); err != nil {
		t.Fatal(err)
	}
	if _, err = CreateTaskWorktree(x.f.dependencies, TaskWorktreeCreateInput{TaskID: "open-task", Branch: "open-task", Path: filepath.Join(x.f.wrapper, "open-task"), ExpectedParentOID: head}); err != nil {
		t.Fatal(err)
	}
	_, err = x.discard(t, head, true)
	requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
	if _, err = os.Stat(x.epic); err != nil || x.lifecycle(t) != LifecycleActive {
		t.Fatal("refused discard changed something")
	}
}

func TestDiscardEpicNeverRemovesTheMainWorktree(t *testing.T) {
	t.Parallel()
	f := newWorkItemJourneyFixtureHistory(t, false, "master")
	_, err := DiscardEpic(f.dependencies, EpicDiscardInput{EpicID: "epic", RepoID: "ply", ExpectedOID: f.oid, Actor: "a", Apply: true})
	requireWorkClass(t, err, workspace.ErrorWorkInvalidArguments)
}

// An interrupted discard archived the Epic and removed the worktree, but left
// the branch. A new discard finishes it.
func TestDiscardEpicFinishesAnInterruptedDiscard(t *testing.T) {
	t.Parallel()
	x := newEpicRetireFixture(t)
	head := runLocalGit(t, x.epic, "rev-parse", "HEAD")
	if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: "epic", State: LifecycleArchived, ActorClaim: "ply-loop/sweep"}); err != nil {
		t.Fatal(err)
	}
	runLocalGit(t, x.repository, "worktree", "remove", x.epic)
	r, err := x.discard(t, head, true)
	if err != nil || r.Worktree != "absent" || r.Branch != "deleted" || r.Lifecycle != LifecycleArchived || x.branchExists() {
		t.Fatalf("finish %+v %v", r, err)
	}
}

// After `git worktree move` the registered path is gone, but the branch is
// still checked out, with unsaved work, at the new path. Discard must refuse
// before archiving or deleting anything.
func TestDiscardEpicRefusesBranchCheckedOutAtAMovedWorktree(t *testing.T) {
	t.Parallel()
	x := newEpicRetireFixture(t)
	head := runLocalGit(t, x.epic, "rev-parse", "HEAD")
	moved := filepath.Join(filepath.Dir(x.epic), "moved")
	runLocalGit(t, x.repository, "worktree", "move", x.epic, moved)
	if err := os.WriteFile(filepath.Join(moved, "unsaved.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, apply := range []bool{false, true} {
		_, err := x.discard(t, head, apply)
		requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
	}
	if _, err := os.Stat(filepath.Join(moved, "unsaved.txt")); err != nil || !x.branchExists() || x.lifecycle(t) != LifecycleActive {
		t.Fatal("refused discard changed something")
	}
}
