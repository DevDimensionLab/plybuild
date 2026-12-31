package taskwork

import (
	"errors"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func epicCreateFixture(t *testing.T) (workItemJourneyFixture, EpicCreateInput) {
	t.Helper()
	f := newWorkItemJourneyFixture(t)
	repo := filepath.Join(f.wrapper, "main")
	in := EpicCreateInput{EpicID: "new-epic", Title: "New Epic", ProjectID: "ply", RepoID: "ply", ParentRef: "refs/heads/main", ExpectedParentOID: runLocalGit(t, repo, "rev-parse", "HEAD"), Branch: "new-epic", Path: filepath.Join(f.wrapper, "new-epic")}
	return f, in
}

func TestEpicCreateRequiresAbsoluteWorktreePath(t *testing.T) {
	t.Parallel()
	f, input := epicCreateFixture(t)
	assertRelativeWorktreePathRejected(t, f, filepath.Join("ply", "new-epic"), func(path string) error {
		relative := input
		relative.Path = path
		_, err := CreateEpic(f.dependencies, relative)
		return err
	})
	result, err := CreateEpic(f.dependencies, input)
	if err != nil || result.Outcome != "created" {
		t.Fatalf("absolute path: outcome = %q, error = %v", result.Outcome, err)
	}
}

func TestEpicCreateHistoricalRetryAndTaskAnchor(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	got, err := CreateEpic(f.dependencies, in)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != "created" || got.Epic == nil || got.Epic.RepoBindings[0].Worktree.Origin != "ply_created" {
		t.Fatalf("%+v", got)
	}
	if _, err = ShowEpic(f.dependencies, in.EpicID); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(f.wrapper, "main")
	runLocalGit(t, repo, "commit", "--allow-empty", "-m", "parent moved")
	if err = os.WriteFile(filepath.Join(in.Path, "dirty"), []byte("dirty"), 0600); err != nil {
		t.Fatal(err)
	}
	again, err := CreateEpic(f.dependencies, in)
	if err != nil || again.Outcome != "already_created" || again.Operation.ID != got.Operation.ID {
		t.Fatalf("%+v %v", again, err)
	}
	in.Title = "Changed"
	if _, err = CreateEpic(f.dependencies, in); err == nil {
		t.Fatal("changed retry accepted")
	}
}

type epicCreateFaultGit struct {
	WorkItemGit
	mode  string
	calls int
}

func (g *epicCreateFaultGit) CreateBranchAndWorktree(in GitCreateInput) GitCommandOutcome {
	g.calls++
	if g.mode == "branch" {
		out := runSafeIntegrationGit([]string{"-C", in.Repository.Locator, "branch", in.Branch, in.ParentOID}, nil)
		if out.Err != nil {
			return out
		}
		return GitCommandOutcome{Exit: 1, Err: errors.New("lost response")}
	}
	if g.mode == "unknown" {
		_ = os.Mkdir(in.TargetLocator, 0700)
		return GitCommandOutcome{Exit: 1, Err: errors.New("partial directory")}
	}
	if g.mode == "none" {
		return GitCommandOutcome{Exit: 1, Err: errors.New("known no effect")}
	}
	out := g.WorkItemGit.CreateBranchAndWorktree(in)
	if out.Err == nil {
		out.Exit = 1
		out.Err = errors.New("lost response")
	}
	return out
}
func TestEpicCreateRecoveryAndReservation(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"branch", "exact", "none", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			f, in := epicCreateFixture(t)
			g := &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: mode}
			f.dependencies.WorkGit = g
			got, err := CreateEpic(f.dependencies, in)
			if mode == "exact" {
				if err != nil || got.Outcome != "created" {
					t.Fatalf("%+v %v", got, err)
				}
				return
			}
			if err == nil {
				t.Fatal("fault should remain pending")
			}
			r, e := f.dependencies.WorkItems.Snapshot(testWork(t, filepath.Dir(f.wrapper)))
			if e != nil {
				t.Fatal(e)
			}
			if len(r.EpicCreateOperations) != 1 {
				t.Fatal("intent missing")
			}
			if epic, _ := findEpic(r, in.EpicID); epic != nil {
				t.Fatal("pending Epic fabricated")
			}
			if _, e = AdoptEpic(f.dependencies, EpicAdoptInput{EpicID: in.EpicID, Title: in.Title, ProjectID: in.ProjectID, RepoID: in.RepoID, Worktree: filepath.Join(f.wrapper, "main"), Ref: in.ParentRef, ExpectedOID: in.ExpectedParentOID}); e == nil {
				t.Fatal("pending identity not reserved")
			}
			if mode == "unknown" {
				_, e = CreateEpic(f.dependencies, in)
				if e == nil || g.calls != 1 {
					t.Fatal("unknown retried Git")
				}
				return
			}
			g.mode = "exact"
			got, e = CreateEpic(f.dependencies, in)
			if e != nil || got.Outcome != "created" {
				t.Fatalf("retry: %+v %v", got, e)
			}
			if mode == "branch" && g.calls != 1 {
				t.Fatal("branch recreated")
			}
		})
	}
}
func TestAnUnfinishedEpicCreateLeavesItsParentToOtherCreates(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	g := &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: "none"}
	f.dependencies.WorkGit = g
	if got, err := CreateEpic(f.dependencies, in); err == nil || got.Operation.State != "pending" {
		t.Fatalf("fault should remain pending: %+v %v", got, err)
	}
	g.mode = "exact"
	other := in
	other.EpicID, other.Branch, other.Path = "other-epic", "other-epic", filepath.Join(f.wrapper, "other-epic")
	if got, err := CreateEpic(f.dependencies, other); err != nil || got.Outcome != "created" {
		t.Fatalf("create from the parent of an unfinished create: %+v %v", got, err)
	}
	if got, err := CreateEpic(f.dependencies, in); err != nil || got.Outcome != "created" {
		t.Fatalf("the unfinished create resumed: %+v %v", got, err)
	}
}

func TestEpicCreateRefusesTheBranchOfAnUnfinishedCreateAsParent(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	f.dependencies.WorkGit = &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: "branch"}
	if got, err := CreateEpic(f.dependencies, in); err == nil || got.Operation.State != "pending" {
		t.Fatalf("fault should remain pending: %+v %v", got, err)
	}
	child := in
	child.EpicID, child.Branch, child.Path, child.ParentRef = "child-epic", "child-epic", filepath.Join(f.wrapper, "child-epic"), "refs/heads/"+in.Branch
	_, err := CreateEpic(f.dependencies, child)
	requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
}

func TestEpicCreateRejectsUnsafeParentTargetAndFilter(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"nested", "symlink", "owned", "filter"} {
		t.Run(mode, func(t *testing.T) {
			f, in := epicCreateFixture(t)
			repo := filepath.Join(f.wrapper, "main")
			switch mode {
			case "nested":
				in.Path = filepath.Join(repo, "nested")
			case "symlink":
				if e := os.Symlink("missing", in.Path); e != nil {
					t.Fatal(e)
				}
			case "owned":
				in.ParentRef = "refs/heads/epic"
			case "filter":
				_ = os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("README.md filter=evil\n"), 0600)
				runLocalGit(t, repo, "add", ".gitattributes")
				runLocalGit(t, repo, "commit", "-m", "attributes")
				in.ExpectedParentOID = runLocalGit(t, repo, "rev-parse", "HEAD")
				runLocalGit(t, repo, "config", "filter.evil.smudge", "touch "+filepath.Join(f.wrapper, "forbidden"))
			}
			if _, e := CreateEpic(f.dependencies, in); e == nil {
				t.Fatal("unsafe request accepted")
			}
			if _, e := os.Stat(filepath.Join(f.wrapper, "forbidden")); !os.IsNotExist(e) {
				t.Fatal("filter executed")
			}
			if out := runSafeIntegrationGit([]string{"-C", repo, "show-ref", "--verify", "refs/heads/new-epic"}, nil); out.Exit == 0 {
				t.Fatal("ref created")
			}
		})
	}
}

type epicTerminalFaultStore struct {
	WorkItemStore
	fail bool
}
type epicTerminalFaultSession struct {
	WorkItemStoreSession
	owner *epicTerminalFaultStore
}

func (s *epicTerminalFaultSession) Publish(r WorkItemRegistry) error {
	if s.owner.fail && len(r.EpicCreateOperations) > 0 && r.EpicCreateOperations[0].State == "completed" {
		s.owner.fail = false
		return errors.New("terminal publication interrupted")
	}
	return s.WorkItemStoreSession.Publish(r)
}
func (s *epicTerminalFaultStore) WithLock(root workspace.ProjectWork, f func(WorkItemStoreSession) error) error {
	return s.WorkItemStore.WithLock(root, func(inner WorkItemStoreSession) error { return f(&epicTerminalFaultSession{inner, s}) })
}
func TestEpicCreateLostTerminalPublication(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	g := &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: "exact"}
	f.dependencies.WorkGit = g
	f.dependencies.WorkItems = &epicTerminalFaultStore{WorkItemStore: f.dependencies.WorkItems, fail: true}
	if _, e := CreateEpic(f.dependencies, in); e == nil {
		t.Fatal("lost publication should report error")
	}
	read, e := ShowEpic(f.dependencies, in.EpicID)
	if e != nil || read.Creation == nil || read.Epic.ID != "" {
		t.Fatalf("pending read: %+v %v", read, e)
	}
	if _, e = MarshalEpicReadback(read); e != nil {
		t.Fatal(e)
	}
	if _, e = CreateTaskWorktree(f.dependencies, TaskWorktreeCreateInput{TaskID: "task", Branch: in.Branch, Path: in.Path, ExpectedParentOID: in.ExpectedParentOID}); e == nil {
		t.Fatal("Task consumed reserved target")
	}
	got, e := CreateEpic(f.dependencies, in)
	if e != nil || got.Outcome != "created" || g.calls != 1 {
		t.Fatalf("exact recovery replayed Git: %+v %v calls=%d", got, e, g.calls)
	}
}
func TestEpicCreateEffectBoundaryAndNewTask(t *testing.T) {
	f, in := epicCreateFixture(t)
	repo := filepath.Join(f.wrapper, "main")
	marker := filepath.Join(f.wrapper, "forbidden")
	hook := filepath.Join(repo, ".git", "hooks", "post-checkout")
	if e := os.WriteFile(hook, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700); e != nil {
		t.Fatal(e)
	}
	runLocalGit(t, repo, "config", "core.fsmonitor", "touch '"+marker+"'")
	t.Setenv("GIT_DIR", filepath.Join(f.wrapper, "wrong-git"))
	t.Setenv("GIT_WORK_TREE", f.wrapper)
	got, e := CreateEpic(f.dependencies, in)
	if e != nil {
		t.Fatal(e)
	}
	if got.Outcome != "created" {
		t.Fatal(got)
	}
	if _, e = os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("hook/fsmonitor executed")
	}
	// Task worktree creation remains usable with a newly created anchor.
	t.Setenv("GIT_DIR", "")
	t.Setenv("GIT_WORK_TREE", "")
	os.Unsetenv("GIT_DIR")
	os.Unsetenv("GIT_WORK_TREE")
	runLocalGit(t, repo, "config", "--unset", "core.fsmonitor")
	task, e := ParseTaskCreateInput("new-task", "New task", "A fixture task", string(in.EpicID), "ply", "ply")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = CreateTask(f.dependencies, task); e != nil {
		t.Fatal(e)
	}
	if _, e = CreateTaskWorktree(f.dependencies, TaskWorktreeCreateInput{TaskID: task.TaskID, Branch: "new-task", Path: filepath.Join(f.wrapper, "new-task"), ExpectedParentOID: in.ExpectedParentOID}); e != nil {
		t.Fatal(e)
	}
}

func TestEpicCreateUnusedFilterDoesNotRunDuringStatus(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	repo := filepath.Join(f.wrapper, "main")
	marker := filepath.Join(f.wrapper, "filter-executed")
	for _, key := range []string{"filter.unused.clean", "filter.unused.smudge", "filter.unused.process"} {
		runLocalGit(t, repo, "config", key, "touch '"+marker+"'")
	}
	runLocalGit(t, repo, "config", "filter.unused.required", "true")
	// An index-clean parent with no filter attribute in the chosen tree must work.
	got, e := CreateEpic(f.dependencies, in)
	if e != nil || got.Outcome != "created" {
		t.Fatalf("unused driver blocked ordinary create: %+v %v", got, e)
	}
	if _, e = os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("unused driver ran")
	}
	// Working attributes in the parent checkout can differ from the selected
	// commit. Create reads the parent only as ref and OID, so they run nothing.
	in.EpicID = "next-epic"
	in.Branch = "next-epic"
	in.Path = filepath.Join(f.wrapper, "next-epic")
	if e = os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("README.md filter=unused\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(repo, "README.md"), []byte("changed\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if got, e = CreateEpic(f.dependencies, in); e != nil || got.Outcome != "created" {
		t.Fatalf("dirty parent checkout blocked create: %+v %v", got, e)
	}
	if _, e = os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("working attributes ran a clean driver")
	}
}

// An interrupted create is retried while the parent checkout is dirty and on
// another branch. The retry keeps its identity and history and creates the Epic.
func TestEpicCreateRetryAfterInterruptedCreateIgnoresParentCheckout(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	repo := filepath.Join(f.wrapper, "main")
	lock := filepath.Join(repo, ".git", "refs", "heads", in.Branch+".lock")
	// A private fixture ref lock creates a real Git no-effect failure. It is
	// neither an OS/provider refusal nor a production lock or store mutation.
	if e := os.WriteFile(lock, []byte("AL36 disposable regression lock\n"), 0600); e != nil {
		t.Fatal(e)
	}
	initial, e := CreateEpic(f.dependencies, in)
	if e == nil || initial.Operation.State != "pending" || len(initial.Operation.Attempts) != 1 || initial.Operation.Attempts[0].Exit == 0 {
		t.Fatalf("initial no-effect: %+v %v", initial, e)
	}
	original := initial.Operation
	if e = os.Remove(lock); e != nil {
		t.Fatal(e)
	}
	runLocalGit(t, repo, "checkout", "-b", "elsewhere")
	if e = os.WriteFile(filepath.Join(repo, "README.md"), []byte("changed\n"), 0600); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(repo, "untracked"), []byte("x\n"), 0600); e != nil {
		t.Fatal(e)
	}
	made, e := CreateEpic(f.dependencies, in)
	if e != nil || made.Outcome != "created" || made.Operation.ID != original.ID || made.Operation.WorktreeID != original.WorktreeID || made.Operation.IntentDigest != original.IntentDigest {
		t.Fatalf("retry with parent checkout elsewhere: %+v %v", made, e)
	}
	if len(made.Operation.Attempts) != 2 || !reflect.DeepEqual(made.Operation.Attempts[:1], original.Attempts) || !reflect.DeepEqual(made.Operation.Observations[:len(original.Observations)], original.Observations) {
		t.Fatal("retry lost failed attempt or observation history")
	}
	if _, e = ShowEpic(f.dependencies, in.EpicID); e != nil {
		t.Fatalf("created Epic does not read back: %v", e)
	}
}

// Parent is a ref with an expected OID. Whether and how it is checked out
// does not matter, and nothing from the checkout comes into the Epic.
func TestEpicCreateReadsParentAsRefOnly(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"not checked out", "dirty checkout", "checked out on another branch"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f, in := epicCreateFixture(t)
			repo := filepath.Join(f.wrapper, "main")
			switch mode {
			case "not checked out":
				runLocalGit(t, repo, "branch", "base")
				in.ParentRef = "refs/heads/base"
			case "dirty checkout":
				if e := os.WriteFile(filepath.Join(repo, "README.md"), []byte("changed\n"), 0600); e != nil {
					t.Fatal(e)
				}
				if e := os.WriteFile(filepath.Join(repo, "untracked"), []byte("x\n"), 0600); e != nil {
					t.Fatal(e)
				}
			case "checked out on another branch":
				runLocalGit(t, repo, "checkout", "-b", "elsewhere")
				runLocalGit(t, repo, "commit", "--allow-empty", "-m", "elsewhere")
			}
			got, e := CreateEpic(f.dependencies, in)
			if e != nil || got.Outcome != "created" {
				t.Fatalf("%+v %v", got, e)
			}
			if got.Operation.ParentLocator != "" {
				t.Fatalf("create stored the parent checkout %q", got.Operation.ParentLocator)
			}
			if head := runLocalGit(t, in.Path, "rev-parse", "HEAD"); head != in.ExpectedParentOID {
				t.Fatalf("Epic head %s, want %s", head, in.ExpectedParentOID)
			}
			if status := runLocalGit(t, in.Path, "status", "--porcelain"); status != "" {
				t.Fatalf("Epic worktree not clean: %q", status)
			}
			if _, e = ShowEpic(f.dependencies, in.EpicID); e != nil {
				t.Fatalf("created Epic does not read back: %v", e)
			}
		})
	}
}

// A parent ref that moved after the intent was recorded keeps the create
// pending, without a Git attempt, until the ref is back at the expected OID.
func TestEpicCreateRetryWaitsForMovedParentRef(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	g := &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: "none"}
	f.dependencies.WorkGit = g
	if _, e := CreateEpic(f.dependencies, in); e == nil {
		t.Fatal("fault should remain pending")
	}
	repo := filepath.Join(f.wrapper, "main")
	runLocalGit(t, repo, "commit", "--allow-empty", "-m", "parent moved")
	got, e := CreateEpic(f.dependencies, in)
	if !hasWorkErrorClass(e, workspace.ErrorWorkParentStale) || got.Operation.State != "pending" || g.calls != 1 {
		t.Fatalf("moved parent: %+v %v calls=%d", got, e, g.calls)
	}
	runLocalGit(t, repo, "update-ref", "refs/heads/main", in.ExpectedParentOID)
	g.mode = "exact"
	if got, e = CreateEpic(f.dependencies, in); e != nil || got.Outcome != "created" {
		t.Fatalf("restored parent: %+v %v", got, e)
	}
}

// Task create still observes its Epic parent worktree and refuses a dirty one.
func TestTaskWorktreeCreateStillRequiresCleanEpicParent(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	if _, e := CreateEpic(f.dependencies, in); e != nil {
		t.Fatal(e)
	}
	task, e := ParseTaskCreateInput("new-task", "New task", "A fixture task", string(in.EpicID), "ply", "ply")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = CreateTask(f.dependencies, task); e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(filepath.Join(in.Path, "untracked"), []byte("x\n"), 0600); e != nil {
		t.Fatal(e)
	}
	_, e = CreateTaskWorktree(f.dependencies, TaskWorktreeCreateInput{TaskID: task.TaskID, Branch: "new-task", Path: filepath.Join(f.wrapper, "new-task"), ExpectedParentOID: in.ExpectedParentOID})
	requireWorkClass(t, e, workspace.ErrorWorkParentDirty)
}

func TestEpicCreateDirtyParentDoesNotHidePartialEffect(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	g := &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: "none"}
	f.dependencies.WorkGit = g
	initial, e := CreateEpic(f.dependencies, in)
	if e == nil || initial.Operation.State != "pending" {
		t.Fatalf("initial: %+v %v", initial, e)
	}
	if e = os.WriteFile(filepath.Join(f.wrapper, "main", "temporary-dirty"), []byte("temporary\n"), 0600); e != nil {
		t.Fatal(e)
	}
	// The selected target has since become occupied. A historical no-effect
	// attempt and ordinary dirty validation must not conceal that partial effect.
	if e = os.Mkdir(in.Path, 0700); e != nil {
		t.Fatal(e)
	}
	got, e := CreateEpic(f.dependencies, in)
	if e == nil || got.Operation.State != "reconciliation_required" || g.calls != 1 || !reflect.DeepEqual(got.Operation.Attempts, initial.Operation.Attempts) {
		t.Fatalf("partial effect became retryable: %+v %v calls=%d", got, e, g.calls)
	}
	if e = os.Remove(filepath.Join(f.wrapper, "main", "temporary-dirty")); e != nil {
		t.Fatal(e)
	}
	if _, e = CreateEpic(f.dependencies, in); e == nil || g.calls != 1 {
		t.Fatal("partial effect retried Git after parent restoration")
	}
}

func TestEpicCreateExplainsParentWithoutCommit(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	in.ParentRef = "refs/heads/unborn"
	in.ExpectedParentOID = strings.Repeat("0", 40)
	_, e := CreateEpic(f.dependencies, in)
	if e == nil || !strings.Contains(e.Error(), "refs/heads/unborn has no commit") || !strings.Contains(e.Error(), "first commit") {
		t.Fatalf("missing first-commit guidance: %v", e)
	}
}

// A create interrupted before 6.12.2026 stored the parent checkout
// (ParentLocator and parent worktree fields). Its retry observes only the
// parent ref and must still finish.
func TestEpicCreateFinishesAnInterruptedCreateStoredWithParentCheckout(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	real := f.dependencies.WorkGit
	f.dependencies.WorkGit = &epicCreateFaultGit{WorkItemGit: real, mode: "none"}
	if _, e := CreateEpic(f.dependencies, in); e == nil {
		t.Fatal("fault should remain pending")
	}
	root := filepath.Dir(f.wrapper)
	work := testWork(t, root)
	r, e := f.dependencies.WorkItems.Snapshot(work)
	if e != nil {
		t.Fatal(e)
	}
	op := &r.EpicCreateOperations[0]
	repo := physicalPath(t, filepath.Join(f.wrapper, "main"))
	op.ParentLocator = repo
	for i := range op.Observations {
		o := &op.Observations[i]
		o.ParentWorktreeLocator, o.ParentWorktreeRef = stringPointer(repo), stringPointer(in.ParentRef)
		o.ParentWorktreeOID, o.ParentWorktreeTree = stringPointer(in.ExpectedParentOID), stringPointer(op.ParentTree)
		o.ParentWorktreeGitCommonDir, o.ParentWorktreeClean = stringPointer(op.GitCommonDir), boolPointer(true)
	}
	op.IntentDigest = epicCreateDigest(*op)
	if e = os.WriteFile(work.Registry(), storedRegistryBytes(t, root, r), 0o600); e != nil {
		t.Fatal(e)
	}
	f.dependencies.WorkGit = real
	got, e := CreateEpic(f.dependencies, in)
	if e != nil || got.Outcome != "created" || got.Operation.ParentLocator != repo {
		t.Fatalf("retry of an old-format create: %+v %v", got, e)
	}
	if _, e = ShowEpic(f.dependencies, in.EpicID); e != nil {
		t.Fatalf("created Epic does not read back: %v", e)
	}
}

// A retry that would run Git checks the backlog items again: an item archived
// after the intent was stored is refused, and no Git is attempted.
func TestEpicCreateRetryRefusesABacklogItemArchivedAfterTheIntent(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	project, err := workspace.ShowProject(f.dependencies.Dependencies, in.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	archiveDir, err := project.Project.Data().BacklogArchive()
	if err != nil {
		t.Fatal(err)
	}
	items := backlog.Open(dir)
	item, err := items.Add("Item", "Work", "plan")
	if err != nil {
		t.Fatal(err)
	}
	in.BacklogItems = []string{item.ID}
	g := &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: "none"}
	f.dependencies.WorkGit = g
	if _, err = CreateEpic(f.dependencies, in); err == nil {
		t.Fatal("fault should remain pending")
	}
	if _, err = items.SetStatus(item.ID, backlog.StatusDone); err != nil {
		t.Fatal(err)
	}
	if _, err = items.Archive(item.ID, backlog.OpenArchive(archiveDir, project.Project.Wrapper), "done", true); err != nil {
		t.Fatal(err)
	}
	g.mode = "exact"
	got, err := CreateEpic(f.dependencies, in)
	if err == nil || !strings.Contains(err.Error(), "backlog item "+item.ID+" is not in the backlog of project ply") || got.Outcome == "created" || g.calls != 1 {
		t.Fatalf("retry with an archived item = %+v, %v (Git calls %d)", got, err, g.calls)
	}
	if _, statErr := os.Stat(in.Path); !os.IsNotExist(statErr) {
		t.Fatalf("refused retry made a worktree: %v", statErr)
	}
}

// A member whose directory is gone stops only work in that member: an Epic is
// created in another member while members of its own and of another Project
// are missing, and an Epic in the missing member is refused by name.
func TestEpicCreateWithMissingMembers(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	root := filepath.Dir(f.wrapper)
	if err := os.Mkdir(filepath.Join(root, "other"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(root, workspace.DefinitionsFile), `{"format_version": 1, "projects": [`+
		`{"id": "other", "name": "Other", "wrapper": "other", "repos": [{"id": "lost", "path": "other/lost"}]}, `+
		`{"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [{"id": "gone", "path": "ply/gone"}, {"id": "ply", "path": "ply/main"}]}]}`+"\n")

	created, err := CreateEpic(f.dependencies, in)
	if err != nil || created.Outcome != "created" {
		t.Fatalf("Epic in the present member: outcome = %q, error = %v", created.Outcome, err)
	}

	missing := in
	missing.EpicID, missing.RepoID, missing.Branch, missing.Path = "gone-epic", "gone", "gone-epic", filepath.Join(f.wrapper, "gone-epic")
	_, err = CreateEpic(f.dependencies, missing)
	var workErr *workspace.WorkItemError
	if !errors.As(err, &workErr) || workErr.Class != workspace.ErrorWorkProjectConflict {
		t.Fatalf("Epic in the missing member: %v", err)
	}
	for _, want := range []string{"repository gone", filepath.Join(f.wrapper, "gone"), "the directory does not exist"} {
		if !strings.Contains(workErr.Detail, want) {
			t.Errorf("error %q does not name %q", workErr.Detail, want)
		}
	}
	if _, err := os.Lstat(missing.Path); !os.IsNotExist(err) {
		t.Fatalf("refused Epic left a worktree: %v", err)
	}

	// The Epic of the present member reads as before.
	shown, err := ShowEpic(f.dependencies, in.EpicID)
	if err != nil || !shown.Ready {
		t.Fatalf("Epic show with missing members: ready = %v, reasons = %v, error = %v", shown.Ready, shown.Reasons, err)
	}

	// An Epic and a Task whose own member is gone read as stale, not as an error.
	if err := os.Rename(filepath.Join(f.wrapper, "main"), filepath.Join(f.wrapper, "moved")); err != nil {
		t.Fatal(err)
	}
	stale, err := ShowEpic(f.dependencies, in.EpicID)
	if err != nil || stale.Ready || !slices.Contains(stale.Reasons, "project_binding_stale") {
		t.Fatalf("Epic show with its member gone: ready = %v, reasons = %v, error = %v", stale.Ready, stale.Reasons, err)
	}
	task, err := ShowTask(f.dependencies, "task")
	if err != nil || !slices.Contains(task.Reasons, "project_binding_stale") {
		t.Fatalf("Task show with its member gone: reasons = %v, error = %v", task.Reasons, err)
	}
}

// A new worktree is refused where it overlaps the registered path of a member
// without a readable directory: on the path, on a path that holds it, and
// inside the directory of a member that is no Git worktree root. The member
// would otherwise come back as a worktree of another repository, or with one
// inside it. The path is compared as the physical path it would be.
func TestWorktreeCreateRefusesRegisteredPathOfUnavailableMember(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	root := filepath.Dir(f.wrapper)
	if err := os.Symlink(f.wrapper, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(f.wrapper, "plain"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(root, workspace.DefinitionsFile), `{"format_version": 1, "projects": [{"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [`+
		`{"id": "gone", "path": "ply/gone"}, {"id": "linked", "path": "alias/lost"}, {"id": "nested", "path": "ply/deep/main"}, {"id": "plain", "path": "ply/plain"}, {"id": "ply", "path": "ply/main"}]}]}`+"\n")
	refused := func(err error, path, member string) {
		t.Helper()
		var workErr *workspace.WorkItemError
		if !errors.As(err, &workErr) || workErr.Class != workspace.ErrorWorkPathConflict || !strings.Contains(workErr.Detail, "repository "+member) {
			t.Fatalf("worktree at %s: %v", path, err)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("refused worktree at %s exists: %v", path, err)
		}
	}
	for path, member := range map[string]string{
		filepath.Join(f.wrapper, "gone"):        "gone",   // the registered path itself
		filepath.Join(f.wrapper, "GONE"):        "gone",   // the same directory on a volume that folds case
		filepath.Join(root, "alias", "gone"):    "gone",   // through a link to its parent
		filepath.Join(f.wrapper, "lost"):        "linked", // registered through a link
		filepath.Join(f.wrapper, "deep"):        "nested", // holds the registered path
		filepath.Join(root, "alias", "deep"):    "nested",
		filepath.Join(f.wrapper, "plain", "in"): "plain", // inside a directory that is no Git worktree root
	} {
		epic := in
		epic.Path = path
		_, err := CreateEpic(f.dependencies, epic)
		refused(err, path, member)
		task, err := ParseTaskWorktreeCreateInput("task", "task", path, f.oid)
		if err != nil {
			t.Fatal(err)
		}
		_, err = CreateTaskWorktree(f.dependencies, task)
		refused(err, path, member)
	}

	// Nothing was reserved, and the Project still reads.
	if created, err := CreateEpic(f.dependencies, in); err != nil || created.Outcome != "created" {
		t.Fatalf("Epic at a free path: outcome = %q, error = %v", created.Outcome, err)
	}
	task, err := ParseTaskWorktreeCreateInput("task", "task", filepath.Join(f.wrapper, "task"), f.oid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateTaskWorktree(f.dependencies, task); err != nil {
		t.Fatalf("Task worktree at a free path: %v", err)
	}
	if _, _, err := f.dependencies.Projects.Snapshot(root); err != nil {
		t.Fatalf("Project snapshot: %v", err)
	}
}

func TestEpicRegistrationRefusesTheIDOfADelivery(t *testing.T) {
	t.Parallel()
	f, in := epicCreateFixture(t)
	projects, err := workspace.DefinedProjects(f.dependencies.Dependencies, filepath.Dir(f.wrapper))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := projects.Projects[0].Data().Deliveries()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new-epic.ply.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := CreateEpic(f.dependencies, in)
	if err == nil || !strings.Contains(err.Error(), "Epic ID new-epic was delivered") || result.Effects.Worktree != "not_attempted" {
		t.Fatalf("create = %+v %v", result, err)
	}
	r, err := f.dependencies.WorkItems.Snapshot(testWork(t, filepath.Dir(f.wrapper)))
	if err != nil {
		t.Fatal(err)
	}
	parent := r.Epics[0].RepoBindings[0].Worktree
	adopt := EpicAdoptInput{EpicID: "new-epic", Title: "New Epic", ProjectID: "ply", RepoID: "ply", Worktree: parent.Locator, Ref: parent.Ref, ExpectedOID: parent.OID}
	if _, err := AdoptEpic(f.dependencies, adopt); err == nil || !strings.Contains(err.Error(), "Epic ID new-epic was delivered") {
		t.Fatalf("adopt = %v", err)
	}
	if _, err := os.Lstat(in.Path); !os.IsNotExist(err) {
		t.Fatalf("refused create left a worktree: %v", err)
	}
}
