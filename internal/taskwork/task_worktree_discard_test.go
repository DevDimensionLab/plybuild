package taskwork

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// The Task in newTaskRetireFixture has a commit that the Epic does not contain.
func (x taskRetireFixture) discard(expected string, apply bool) (TaskWorktreeDiscardResult, error) {
	return x.discardRecording(expected, apply, func(TaskWorktreeDiscardResult) error { return nil })
}

func (x taskRetireFixture) discardRecording(expected string, apply bool, record func(TaskWorktreeDiscardResult) error) (TaskWorktreeDiscardResult, error) {
	return DiscardTaskWorktree(x.f.dependencies, TaskWorktreeDiscardInput{TaskID: "retire-task", ExpectedOID: expected, Actor: "planner-a", Apply: apply, Record: record})
}

// neverRecord fails the test when a discard that must not take effect asks
// for its journal record.
func neverRecord(t *testing.T) func(TaskWorktreeDiscardResult) error {
	return func(r TaskWorktreeDiscardResult) error {
		t.Errorf("discard without effect recorded %+v", r)
		return nil
	}
}

func (x taskRetireFixture) lifecycle(t *testing.T) LifecycleState {
	t.Helper()
	l, err := ShowWorkItemLifecycle(x.f.dependencies, "task", "retire-task")
	if err != nil {
		t.Fatal(err)
	}
	return l.Lifecycle
}

func (x taskRetireFixture) requireUntouched(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(x.worktree); err != nil || !x.branchExists(t) || x.state(t) != WorkItemReady || x.lifecycle(t) != LifecycleActive {
		t.Fatalf("refused or checked discard changed something: %v", err)
	}
}

func TestDiscardTaskWorktreeRemovesUnintegratedWorktreeAndBranchAndArchives(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	check, err := x.discardRecording(head, false, neverRecord(t))
	if err != nil || check.Applied || check.Worktree != "would_remove" || check.Branch != "would_delete" || check.OID != head || check.ExpectedOID != head || check.State != WorkItemReady || check.Lifecycle != LifecycleActive {
		t.Fatalf("check %+v %v", check, err)
	}
	x.requireUntouched(t)
	applied, err := x.discard(head, true)
	if err != nil || !applied.Applied || applied.Worktree != "removed" || applied.Branch != "deleted" || applied.OID != head || applied.State != WorkItemRetired || applied.Lifecycle != LifecycleArchived {
		t.Fatalf("apply %+v %v", applied, err)
	}
	if _, err = os.Stat(x.worktree); !os.IsNotExist(err) || x.branchExists(t) || x.state(t) != WorkItemRetired {
		t.Fatal("worktree, branch or state remains")
	}
	lifecycle, err := ShowWorkItemLifecycle(x.f.dependencies, "task", "retire-task")
	if err != nil || lifecycle.Lifecycle != LifecycleArchived || len(lifecycle.Events) != 1 || lifecycle.Events[0].ActorClaim != "planner-a" {
		t.Fatalf("lifecycle %+v %v", lifecycle, err)
	}
	if kind := runLocalGit(t, x.epic, "cat-file", "-t", head); kind != "commit" {
		t.Fatalf("discarded commit is %q", kind)
	}
	again, err := x.discardRecording(head, true, neverRecord(t))
	if err != nil || again.Applied || again.Worktree != "absent" || again.Branch != "absent" || again.State != WorkItemRetired || again.Lifecycle != LifecycleArchived {
		t.Fatalf("repeat %+v %v", again, err)
	}
}

func TestDiscardTaskWorktreeRefusesBranchAtAnotherCommit(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	for _, apply := range []bool{false, true} {
		_, err := x.discardRecording(x.f.oid, apply, neverRecord(t))
		requireWorkClass(t, err, workspace.ErrorWorkRefConflict)
	}
	x.requireUntouched(t)
}

func TestDiscardTaskWorktreeRequiresFullOIDAndActor(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	for name, input := range map[string]TaskWorktreeDiscardInput{
		"short oid": {TaskID: "retire-task", ExpectedOID: head[:12], Actor: "planner-a", Apply: true},
		"no oid":    {TaskID: "retire-task", Actor: "planner-a", Apply: true},
		"no actor":  {TaskID: "retire-task", ExpectedOID: head, Apply: true},
	} {
		_, err := DiscardTaskWorktree(x.f.dependencies, input)
		if err == nil {
			t.Fatalf("%s accepted", name)
		}
		requireWorkClass(t, err, workspace.ErrorWorkInvalidArguments)
	}
	x.requireUntouched(t)
}

func TestDiscardTaskWorktreeRefusesDirtyWorktree(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]string{"untracked": "unsaved.txt", "modified": "work.txt"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newTaskRetireFixture(t)
			head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
			if err := os.WriteFile(filepath.Join(x.worktree, file), []byte("changed\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := x.discardRecording(head, true, neverRecord(t))
			requireWorkClass(t, err, workspace.ErrorWorkParentDirty)
			x.requireUntouched(t)
		})
	}
}

// After `git worktree move` the registered path is gone, but the branch is
// still checked out, with unsaved work, at the new path. Discard must refuse
// before archiving or deleting anything.
func TestDiscardTaskWorktreeRefusesBranchCheckedOutAtAMovedWorktree(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	moved := filepath.Join(filepath.Dir(x.worktree), "moved")
	runLocalGit(t, x.epic, "worktree", "move", x.worktree, moved)
	if err := os.WriteFile(filepath.Join(moved, "unsaved.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, apply := range []bool{false, true} {
		_, err := x.discard(head, apply)
		requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
	}
	if _, err := os.Stat(filepath.Join(moved, "unsaved.txt")); err != nil || !x.branchExists(t) || x.state(t) != WorkItemReady || x.lifecycle(t) != LifecycleActive {
		t.Fatal("refused discard changed something")
	}
}

// An interrupted discard archived the Task and removed the worktree, and
// perhaps the branch, but did not record the binding as retired. A new
// discard finishes it.
func TestDiscardTaskWorktreeFinishesAnInterruptedDiscard(t *testing.T) {
	t.Parallel()
	for name, branchLeft := range map[string]bool{"branch left": true, "branch deleted": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newTaskRetireFixture(t)
			head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
			if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "task", SubjectID: "retire-task", State: LifecycleArchived, ActorClaim: "planner-a"}); err != nil {
				t.Fatal(err)
			}
			runLocalGit(t, x.epic, "worktree", "remove", x.worktree)
			want := "deleted"
			if !branchLeft {
				runLocalGit(t, x.epic, "branch", "-D", "retire-task")
				want = "absent"
			}
			r, err := x.discard(head, true)
			if err != nil || !r.Applied || r.Worktree != "absent" || r.Branch != want || r.State != WorkItemRetired || r.Lifecycle != LifecycleArchived || x.branchExists(t) || x.state(t) != WorkItemRetired {
				t.Fatalf("finish %+v %v", r, err)
			}
		})
	}
}

// Go leaves read-only module directories in the Task's own .build; the
// worktree is still removed completely.
func TestDiscardTaskWorktreeRemovesReadOnlyBuildDirectories(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	readOnlyBuildTree(t, x.worktree)
	r, err := x.discard(head, true)
	if err != nil || r.Worktree != "removed" || r.Branch != "deleted" || r.State != WorkItemRetired {
		t.Fatalf("discard %+v %v", r, err)
	}
	if _, err = os.Lstat(x.worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree directory remains: %v", err)
	}
}

// A delivered Task whose worktree is already retired has nothing to discard:
// its lifecycle is left as it is.
func TestDiscardTaskWorktreeLeavesARetiredTaskAsItIs(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	x.integrate(t)
	if _, err := RetireTaskWorktree(x.f.dependencies, TaskWorktreeRetireInput{TaskID: "retire-task", Apply: true}); err != nil {
		t.Fatal(err)
	}
	r, err := x.discardRecording(head, true, neverRecord(t))
	if err != nil || r.Applied || r.Worktree != "absent" || r.Branch != "absent" || r.State != WorkItemRetired || r.Lifecycle != LifecycleActive || x.lifecycle(t) != LifecycleActive {
		t.Fatalf("discard of retired Task %+v %v", r, err)
	}
}

// The discard is recorded after the Task is archived and before Git loses
// anything, with what the journal needs to name the commit.
func TestDiscardTaskWorktreeRecordsBeforeAnyGitEffect(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	var recorded []TaskWorktreeDiscardResult
	r, err := x.discardRecording(head, true, func(r TaskWorktreeDiscardResult) error {
		recorded = append(recorded, r)
		if _, err := os.Stat(x.worktree); err != nil || !x.branchExists(t) || x.state(t) != WorkItemReady || x.lifecycle(t) != LifecycleArchived {
			t.Errorf("recorded with worktree %v, branch %v, state %s, lifecycle %s", err, x.branchExists(t), x.state(t), x.lifecycle(t))
		}
		return nil
	})
	if err != nil || !r.Applied || r.Worktree != "removed" {
		t.Fatalf("discard %+v %v", r, err)
	}
	if len(recorded) != 1 || recorded[0].TaskID != "retire-task" || recorded[0].ExpectedOID != head || recorded[0].Ref != "refs/heads/retire-task" || recorded[0].Locator != x.worktree || recorded[0].Lifecycle != LifecycleArchived {
		t.Fatalf("recorded %+v", recorded)
	}
}

// A journal that cannot be written stops the discard before Git loses
// anything; the next run records and finishes.
func TestDiscardTaskWorktreeFinishesAfterTheRecordFailed(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	calls := 0
	record := func(TaskWorktreeDiscardResult) error {
		calls++
		if calls == 1 {
			return errors.New("journal is read-only")
		}
		return nil
	}
	_, err := x.discardRecording(head, true, record)
	if err == nil || !strings.Contains(err.Error(), "journal is read-only") {
		t.Fatalf("failed record gave %v", err)
	}
	if _, err = os.Stat(x.worktree); err != nil || !x.branchExists(t) || x.state(t) != WorkItemReady || x.lifecycle(t) != LifecycleArchived {
		t.Fatalf("failed record left worktree %v, branch %v, state %s, lifecycle %s", err, x.branchExists(t), x.state(t), x.lifecycle(t))
	}
	r, err := x.discardRecording(head, true, record)
	if err != nil || !r.Applied || r.Worktree != "removed" || r.Branch != "deleted" || r.State != WorkItemRetired || calls != 2 {
		t.Fatalf("rerun %+v %v after %d records", r, err, calls)
	}
}

type lockObservingStore struct {
	WorkItemStore
	locks *int
	held  *bool
}

func (s lockObservingStore) WithLock(work workspace.ProjectWork, operation func(WorkItemStoreSession) error) error {
	*s.locks++
	return s.WorkItemStore.WithLock(work, func(session WorkItemStoreSession) error {
		*s.held = true
		defer func() { *s.held = false }()
		return operation(session)
	})
}

type lockObservingGit struct {
	WorkItemGit
	held    *bool
	effects *[]bool
}

func (g lockObservingGit) RemoveWorktree(repository workspace.RepoRecord, locator string) GitCommandOutcome {
	*g.effects = append(*g.effects, *g.held)
	return g.WorkItemGit.RemoveWorktree(repository, locator)
}

func (g lockObservingGit) DeleteRef(repository workspace.RepoRecord, ref, expectedOID string) GitCommandOutcome {
	*g.effects = append(*g.effects, *g.held)
	return g.WorkItemGit.DeleteRef(repository, ref, expectedOID)
}

// The check, the archiving, the record and the Git effects share one hold of
// the Project work lock, so no other Ply operation retires or reactivates
// the Task in between.
func TestDiscardTaskWorktreeHoldsOneProjectLockFromCheckToEffect(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	locks, held, effects := 0, false, []bool{}
	d := x.f.dependencies
	d.WorkItems = lockObservingStore{d.WorkItems, &locks, &held}
	d.WorkGit = lockObservingGit{d.WorkGit, &held, &effects}
	recordedUnderLock := false
	r, err := DiscardTaskWorktree(d, TaskWorktreeDiscardInput{TaskID: "retire-task", ExpectedOID: head, Actor: "planner-a", Apply: true, Record: func(TaskWorktreeDiscardResult) error {
		recordedUnderLock = held
		return nil
	}})
	if err != nil || !r.Applied || r.Lifecycle != LifecycleArchived {
		t.Fatalf("discard %+v %v", r, err)
	}
	if locks != 1 || !recordedUnderLock || len(effects) != 2 || !effects[0] || !effects[1] {
		t.Fatalf("%d lock holds, record under lock %v, Git effects under lock %v", locks, recordedUnderLock, effects)
	}
}

// Content of .build that Git tracks is left to Git: the worktree stays clean
// until Git removes it.
func TestDiscardTaskWorktreeLeavesTrackedBuildContentToGit(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	writeBuildFile(t, filepath.Join(x.worktree, ".build", ".gitkeep"), 0o644)
	runLocalGit(t, x.worktree, "add", "-f", ".build/.gitkeep")
	runLocalGit(t, x.worktree, "commit", "-m", "tracked build file")
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	readOnlyBuildTree(t, x.worktree)
	r, err := x.discard(head, true)
	if err != nil || !r.Applied || r.Worktree != "removed" || r.Branch != "deleted" || r.State != WorkItemRetired {
		t.Fatalf("discard %+v %v", r, err)
	}
	if _, err = os.Lstat(x.worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree directory remains: %v", err)
	}
}

// Git refuses to remove a locked worktree, so nothing may change before it.
func TestDiscardTaskWorktreeRefusesALockedWorktree(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	readOnlyBuildTree(t, x.worktree)
	runLocalGit(t, x.epic, "worktree", "lock", x.worktree)
	for _, apply := range []bool{false, true} {
		_, err := x.discardRecording(head, apply, neverRecord(t))
		requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
	}
	x.requireUntouched(t)
	requireMode(t, filepath.Join(x.worktree, ".build", "qa", "gomodcache", "module@v1.0.0"), 0o555)
}

// The registered path can come to hold a worktree of another clone with the
// same branch and commit, after ours was removed through Git or only deleted
// on disk, where Git still lists it. It is not ours: nothing in it may change.
func TestDiscardTaskWorktreeRefusesAnotherClonesWorktreeAtTheRegisteredPath(t *testing.T) {
	t.Parallel()
	for name, removeOurs := range map[string]func(*testing.T, taskRetireFixture){
		"ours removed through Git": func(t *testing.T, x taskRetireFixture) {
			runLocalGit(t, x.epic, "worktree", "remove", x.worktree)
		},
		"ours deleted on disk": func(t *testing.T, x taskRetireFixture) {
			if err := os.RemoveAll(x.worktree); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newTaskRetireFixture(t)
			head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
			removeOurs(t, x)
			clone := filepath.Join(t.TempDir(), "clone")
			runLocalGit(t, x.epic, "clone", "--quiet", filepath.Join(x.f.wrapper, "main"), clone)
			runLocalGit(t, clone, "worktree", "add", "-b", "retire-task", x.worktree, head)
			readOnlyBuildTree(t, x.worktree)
			for _, apply := range []bool{false, true} {
				_, err := x.discardRecording(head, apply, neverRecord(t))
				requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
			}
			if got := runLocalGit(t, x.worktree, "rev-parse", "HEAD"); got != head || !x.branchExists(t) || x.state(t) != WorkItemReady || x.lifecycle(t) != LifecycleActive {
				t.Fatalf("refused discard changed something: clone worktree at %s", got)
			}
			requireMode(t, filepath.Join(x.worktree, ".build", "qa", "gomodcache", "module@v1.0.0"), 0o555)
		})
	}
}

// An interrupted discard recorded its commit and deleted the branch, but did
// not record the binding as retired. With the branch gone, the record is what
// --expected-oid is checked against: another commit is refused and adds no
// record, the recorded commit finishes.
func TestDiscardTaskWorktreeChecksARerunAgainstTheRecordedCommit(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "task", SubjectID: "retire-task", State: LifecycleArchived, ActorClaim: "planner-a"}); err != nil {
		t.Fatal(err)
	}
	runLocalGit(t, x.epic, "worktree", "remove", x.worktree)
	runLocalGit(t, x.epic, "branch", "-D", "retire-task")
	rerun := func(expected string, recorded func() (string, error), record func(TaskWorktreeDiscardResult) error) (TaskWorktreeDiscardResult, error) {
		return DiscardTaskWorktree(x.f.dependencies, TaskWorktreeDiscardInput{TaskID: "retire-task", ExpectedOID: expected, Actor: "planner-a", Apply: true, Recorded: recorded, Record: record})
	}
	recordedHead := func() (string, error) { return head, nil }
	for _, apply := range []bool{false, true} {
		_, err := DiscardTaskWorktree(x.f.dependencies, TaskWorktreeDiscardInput{TaskID: "retire-task", ExpectedOID: x.f.oid, Actor: "planner-a", Apply: apply, Recorded: recordedHead, Record: neverRecord(t)})
		requireWorkClass(t, err, workspace.ErrorWorkRefConflict)
		if !strings.Contains(err.Error(), head) || !strings.Contains(err.Error(), x.f.oid) {
			t.Fatalf("refusal names neither commit: %v", err)
		}
	}
	if _, err := rerun(head, func() (string, error) { return "", errors.New("journal cannot be read") }, neverRecord(t)); err == nil || !strings.Contains(err.Error(), "journal cannot be read") {
		t.Fatalf("unreadable record gave %v", err)
	}
	if x.state(t) != WorkItemReady {
		t.Fatal("refused rerun retired the binding")
	}
	records := 0
	r, err := rerun(head, recordedHead, func(TaskWorktreeDiscardResult) error { records++; return nil })
	if err != nil || !r.Applied || r.Worktree != "absent" || r.Branch != "absent" || r.State != WorkItemRetired || records != 1 {
		t.Fatalf("rerun with the recorded commit %+v %v after %d records", r, err, records)
	}
}

// While the branch exists, Git decides: the record of an earlier attempt at
// another commit is not asked for.
func TestDiscardTaskWorktreeAsksForTheRecordOnlyWhenTheBranchIsGone(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	head := runLocalGit(t, x.worktree, "rev-parse", "HEAD")
	r, err := DiscardTaskWorktree(x.f.dependencies, TaskWorktreeDiscardInput{TaskID: "retire-task", ExpectedOID: head, Actor: "planner-a", Apply: true, Recorded: func() (string, error) {
		t.Error("asked for the record while the branch exists")
		return x.f.oid, nil
	}})
	if err != nil || !r.Applied || r.Branch != "deleted" {
		t.Fatalf("discard %+v %v", r, err)
	}
}
