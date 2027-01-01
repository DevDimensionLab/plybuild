package taskwork

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type queueIntakeFixture struct {
	workItemJourneyFixture
	in            EpicCreateInput
	items         backlog.Store
	first, second string
	git           *epicCreateFaultGit
}

func newQueueIntakeFixture(t *testing.T, mode string) *queueIntakeFixture {
	t.Helper()
	journey, in := epicCreateFixture(t)
	f := &queueIntakeFixture{workItemJourneyFixture: journey, in: in}
	project, err := workspace.ShowProject(f.dependencies.Dependencies, in.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	f.items = backlog.Open(dir)
	for _, id := range []*string{&f.first, &f.second} {
		item, err := f.items.Add("Item", "Work", "plan")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.items.QueueAdd(item.ID); err != nil {
			t.Fatal(err)
		}
		*id = item.ID
	}
	f.in.BacklogItems = []string{f.first}
	f.git = &epicCreateFaultGit{WorkItemGit: f.dependencies.WorkGit, mode: mode}
	f.dependencies.WorkGit = f.git
	return f
}

func (f *queueIntakeFixture) start(in EpicCreateInput) (EpicCreateResult, error) {
	return f.startAs("plan", in)
}

func (f *queueIntakeFixture) startAs(agent string, in EpicCreateInput) (EpicCreateResult, error) {
	return CreateEpicFromQueue(f.dependencies, in, EpicQueueIntake{Agent: agent, Waiting: func(workspace.ProjectWork) (map[string]bool, error) { return nil, nil }})
}

func (f *queueIntakeFixture) queue(t *testing.T) []backlog.QueueEntry {
	t.Helper()
	queue, err := f.items.Queue(nil)
	if err != nil || len(queue.Invalid) != 0 {
		t.Fatalf("queue: %+v %v", queue, err)
	}
	return queue.Items
}

func (f *queueIntakeFixture) unfinishedCreations(t *testing.T) []EpicID {
	t.Helper()
	r, err := f.dependencies.WorkItems.Snapshot(testWork(t, filepath.Dir(f.wrapper)))
	if err != nil {
		t.Fatal(err)
	}
	var epics []EpicID
	for _, op := range r.EpicCreateOperations {
		if op.InProgress() {
			epics = append(epics, op.Request.EpicID)
		}
	}
	return epics
}

func (f *queueIntakeFixture) direct(t *testing.T, epic EpicID, items ...string) (EpicCreateResult, error) {
	t.Helper()
	in := f.in
	in.EpicID, in.Branch, in.Path, in.BacklogItems = epic, string(epic), filepath.Join(f.wrapper, string(epic)), items
	return CreateEpic(f.dependencies, in)
}

func (f *queueIntakeFixture) epicsNaming(t *testing.T, item string) []EpicID {
	t.Helper()
	r, err := f.dependencies.WorkItems.Snapshot(testWork(t, filepath.Dir(f.wrapper)))
	if err != nil {
		t.Fatal(err)
	}
	var epics []EpicID
	for _, epic := range r.Epics {
		if slices.Contains(epic.BacklogItems, item) {
			epics = append(epics, epic.ID)
		}
	}
	return epics
}

func (f *queueIntakeFixture) another() EpicCreateInput {
	in := f.in
	in.EpicID, in.Branch, in.Path = "other-epic", "other-epic", filepath.Join(f.wrapper, "other-epic")
	return in
}

func requireQueueConflict(t *testing.T, err error, mentions string) {
	t.Helper()
	if !hasWorkErrorClass(err, workspace.ErrorWorkBacklogQueueConflict) || !strings.Contains(err.Error(), mentions) {
		t.Fatalf("error = %v, want %s naming %s", err, workspace.ErrorWorkBacklogQueueConflict, mentions)
	}
}

func TestAnUnfinishedStartWithoutGitEffectFollowsTheQueueWhenRetried(t *testing.T) {
	t.Parallel()
	f := newQueueIntakeFixture(t, "none")
	if got, err := f.start(f.in); err == nil || got.Operation.State != "pending" {
		t.Fatalf("fault should remain pending: %+v %v", got, err)
	}
	if _, err := f.items.QueueMove(f.second, f.first, false); err != nil {
		t.Fatal(err)
	}
	got, err := f.start(f.in)
	requireQueueConflict(t, err, f.second)
	if got.Outcome == "created" || f.git.calls != 1 {
		t.Fatalf("retry after the owner moved the item = %+v (Git calls %d)", got, f.git.calls)
	}

	if _, err := f.items.QueueMove(f.first, f.second, false); err != nil {
		t.Fatal(err)
	}
	f.git.mode = "exact"
	if got, err := f.start(f.in); err != nil || got.Outcome != "created" {
		t.Fatalf("retry when the item is next again: %+v %v", got, err)
	}
	if got, err := f.start(f.in); err != nil || got.Outcome != "already_created" {
		t.Fatalf("identical request after the Epic exists: %+v %v", got, err)
	}
	_, err = f.start(f.another())
	requireQueueConflict(t, err, "Epic new-epic")
}

func TestAnUnfinishedStartWithAGitEffectResumes(t *testing.T) {
	t.Parallel()
	f := newQueueIntakeFixture(t, "branch")
	if got, err := f.start(f.in); err == nil || got.Operation.State != "pending" || got.Effects.Worktree != "partial" {
		t.Fatalf("fault should leave the branch: %+v %v", got, err)
	}
	if _, err := f.items.QueueMove(f.second, f.first, false); err != nil {
		t.Fatal(err)
	}
	_, err := f.start(f.another())
	requireQueueConflict(t, err, "Epic new-epic")
	f.git.mode = "exact"
	if got, err := f.start(f.in); err != nil || got.Outcome != "created" {
		t.Fatalf("resumed start: %+v %v", got, err)
	}
}

func TestAStartFromTheQueueNamesOneItemAndItsAgent(t *testing.T) {
	t.Parallel()
	f := newQueueIntakeFixture(t, "exact")
	two := f.in
	two.BacklogItems = []string{f.first, f.second}
	for name, start := range map[string]func() (EpicCreateResult, error){
		"two items": func() (EpicCreateResult, error) { return f.start(two) },
		"no agent": func() (EpicCreateResult, error) {
			return CreateEpicFromQueue(f.dependencies, f.in, EpicQueueIntake{Waiting: func(workspace.ProjectWork) (map[string]bool, error) { return nil, nil }})
		},
	} {
		if got, err := start(); !hasWorkErrorClass(err, workspace.ErrorWorkInvalidArguments) || got.Effects.Worktree != "not_attempted" || f.git.calls != 0 {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
	}
}

type pausedObserveGit struct {
	WorkItemGit
	reached, resume chan struct{}
	once            sync.Once
}

func (g *pausedObserveGit) ObserveRepo(repo workspace.RepoRecord) (GitRepoObservation, error) {
	g.once.Do(func() {
		close(g.reached)
		<-g.resume
	})
	return g.WorkItemGit.ObserveRepo(repo)
}

func TestAStartOvertakenByAMoveAndACloseCreatesNoEpic(t *testing.T) {
	t.Parallel()
	f := newQueueIntakeFixture(t, "exact")
	git := &pausedObserveGit{WorkItemGit: f.dependencies.WorkGit, reached: make(chan struct{}), resume: make(chan struct{})}
	f.dependencies.WorkGit = git
	type outcome struct {
		result EpicCreateResult
		err    error
	}
	started := make(chan outcome, 1)
	go func() {
		result, err := f.start(f.in)
		started <- outcome{result, err}
	}()
	select {
	case <-git.reached:
	case early := <-started:
		t.Fatalf("start ended before it observed the repository: %+v %v", early.result, early.err)
	}
	if _, err := f.items.QueueMove(f.second, f.first, false); err != nil {
		t.Fatal(err)
	}
	want := []backlog.QueueEntry{{ID: f.second, Agent: "plan", Next: true, Startable: true}, {ID: f.first, Agent: "plan"}}
	if got := f.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue after the move = %+v, want %+v", got, want)
	}
	if _, err := f.items.SetStatus(f.first, backlog.StatusDone); err != nil {
		t.Fatal(err)
	}
	close(git.resume)
	got := <-started
	requireQueueConflict(t, got.err, f.second)
	if epics := f.epicsNaming(t, f.first); len(epics) != 0 {
		t.Fatalf("Epics for the closed item: %v", epics)
	}
	if _, err := os.Stat(f.in.Path); !os.IsNotExist(err) {
		t.Fatalf("refused start made a worktree: %v", err)
	}
	want = []backlog.QueueEntry{{ID: f.second, Agent: "plan", Next: true, Startable: true}}
	if got := f.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue at the end = %+v, want %+v", got, want)
	}
}

func TestTheNewAgentStartsItsItemAfterAStartWithoutGitEffect(t *testing.T) {
	t.Parallel()
	for _, order := range []string{"old agent first", "new agent first", "together"} {
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			f := newQueueIntakeFixture(t, "none")
			if got, err := f.start(f.in); err == nil || got.Operation.State != "pending" {
				t.Fatalf("fault should remain pending: %+v %v", got, err)
			}
			if _, err := f.items.SetAgent(f.first, "plan-b"); err != nil {
				t.Fatal(err)
			}
			want := []backlog.QueueEntry{{ID: f.first, Agent: "plan-b", Next: true, Startable: true}, {ID: f.second, Agent: "plan", Next: true, Startable: true}}
			if got := f.queue(t); !slices.Equal(got, want) {
				t.Fatalf("queue after the item moved to plan-b = %+v, want %+v", got, want)
			}
			f.git.mode = "exact"
			var created EpicCreateResult
			var oldErr, newErr error
			old := func() { _, oldErr = f.start(f.in) }
			next := func() { created, newErr = f.startAs("plan-b", f.another()) }
			switch order {
			case "old agent first":
				old()
				next()
			case "new agent first":
				next()
				old()
			default:
				var both sync.WaitGroup
				both.Go(old)
				both.Go(next)
				both.Wait()
			}
			if newErr != nil || created.Outcome != "created" {
				t.Fatalf("start by the new agent: %+v %v", created, newErr)
			}
			if !hasWorkErrorClass(oldErr, workspace.ErrorWorkBacklogQueueConflict) {
				t.Fatalf("repeated start by the old agent: %v", oldErr)
			}
			if epics := f.epicsNaming(t, f.first); !slices.Equal(epics, []EpicID{"other-epic"}) {
				t.Fatalf("Epics for the item = %v", epics)
			}
			old()
			if !hasWorkErrorClass(oldErr, workspace.ErrorWorkBacklogQueueConflict) || len(f.epicsNaming(t, f.first)) != 1 {
				t.Fatalf("later start by the old agent: %v", oldErr)
			}
		})
	}
}

func TestAStartWithAGitEffectKeepsTheItemFromTheNewAgent(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"branch", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			f := newQueueIntakeFixture(t, mode)
			if got, err := f.start(f.in); err == nil || got.Outcome == "created" {
				t.Fatalf("fault should leave an unfinished creation: %+v %v", got, err)
			}
			if _, err := f.items.SetAgent(f.first, "plan-b"); err != nil {
				t.Fatal(err)
			}
			f.git.mode = "exact"
			_, err := f.startAs("plan-b", f.another())
			requireQueueConflict(t, err, "Epic new-epic")
			if epics := f.epicsNaming(t, f.first); len(epics) != 0 {
				t.Fatalf("Epics for the item = %v", epics)
			}
			if unfinished := f.unfinishedCreations(t); !slices.Equal(unfinished, []EpicID{"new-epic"}) {
				t.Fatalf("unfinished creations = %v", unfinished)
			}
		})
	}
}

func TestATakenOverStartWithoutGitEffectIsRemovedAndFreesDirectWork(t *testing.T) {
	t.Parallel()
	for _, when := range []string{"while the item is open", "after the item is closed and archived", "after the takeover itself failed once"} {
		t.Run(when, func(t *testing.T) {
			t.Parallel()
			f := newQueueIntakeFixture(t, "none")
			if got, err := f.start(f.in); err == nil || got.Operation.State != "pending" {
				t.Fatalf("fault should remain pending: %+v %v", got, err)
			}
			if _, err := f.items.SetAgent(f.first, "plan-b"); err != nil {
				t.Fatal(err)
			}
			if when == "after the takeover itself failed once" {
				if got, err := f.startAs("plan-b", f.another()); err == nil || got.Operation.State != "pending" {
					t.Fatalf("fault should remain pending: %+v %v", got, err)
				}
				if unfinished := f.unfinishedCreations(t); !slices.Equal(unfinished, []EpicID{"other-epic"}) {
					t.Fatalf("unfinished creations after the failed takeover = %v", unfinished)
				}
			}
			f.git.mode = "exact"
			if got, err := f.startAs("plan-b", f.another()); err != nil || got.Outcome != "created" {
				t.Fatalf("start by the new agent: %+v %v", got, err)
			}
			if unfinished := f.unfinishedCreations(t); len(unfinished) != 0 {
				t.Fatalf("unfinished creations after the takeover = %v", unfinished)
			}
			if _, err := ShowEpic(f.dependencies, f.in.EpicID); !hasWorkErrorClass(err, workspace.ErrorWorkNotFound) {
				t.Fatalf("the taken-over creation is still shown: %v", err)
			}
			if epics := f.epicsNaming(t, f.first); !slices.Equal(epics, []EpicID{"other-epic"}) {
				t.Fatalf("Epics for the item = %v", epics)
			}
			if when == "after the item is closed and archived" {
				project, err := workspace.ShowProject(f.dependencies.Dependencies, f.in.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				archive, err := project.Project.Data().BacklogArchive()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.items.SetStatus(f.first, backlog.StatusDone); err != nil {
					t.Fatal(err)
				}
				if _, err := f.items.Archive(f.first, backlog.OpenArchive(archive, project.Project.Wrapper), "done", true); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := f.direct(t, "direct-epic", f.second); err != nil || got.Outcome != "created" {
				t.Fatalf("direct start from the same parent for another item: %+v %v", got, err)
			}
			refusal := workspace.ErrorWorkBacklogQueueConflict
			if when == "after the item is closed and archived" {
				refusal = workspace.ErrorWorkInvalidArguments
			}
			if _, err := f.start(f.in); !hasWorkErrorClass(err, refusal) {
				t.Fatalf("the old agent's request from the queue: %v", err)
			}
			if epics := f.epicsNaming(t, f.first); !slices.Equal(epics, []EpicID{"other-epic"}) || len(f.unfinishedCreations(t)) != 0 {
				t.Fatalf("Epics for the item = %v, unfinished %v", epics, f.unfinishedCreations(t))
			}
		})
	}
}

func TestATakeoverKeepsAnUnfinishedCreationForAnotherItem(t *testing.T) {
	t.Parallel()
	f := newQueueIntakeFixture(t, "none")
	if got, err := f.direct(t, "unrelated", f.second); err == nil || got.Operation.State != "pending" {
		t.Fatalf("fault should remain pending: %+v %v", got, err)
	}
	f.git.mode = "exact"
	if got, err := f.start(f.in); err != nil || got.Outcome != "created" {
		t.Fatalf("start from the parent of an unfinished creation: %+v %v", got, err)
	}
	if unfinished := f.unfinishedCreations(t); !slices.Equal(unfinished, []EpicID{"unrelated"}) {
		t.Fatalf("unfinished creations = %v", unfinished)
	}
	if got, err := f.direct(t, "unrelated", f.second); err != nil || got.Outcome != "created" {
		t.Fatalf("the unrelated creation resumed: %+v %v", got, err)
	}
}

func TestAnUnfinishedCreationLeavesTheRegistryOnlyInATakeover(t *testing.T) {
	t.Parallel()
	creation := func(epic EpicID, state string, items ...string) EpicCreateOperation {
		op := EpicCreateOperation{Request: EpicCreateInput{EpicID: epic, ProjectID: "ply", BacklogItems: items}, State: state}
		op.IntentDigest = epicCreateDigest(op)
		return op
	}
	item, other := "20261230-00000001", "20261230-00000002"
	for name, tc := range map[string]struct {
		old, next []EpicCreateOperation
		allowed   bool
	}{
		"taken over":              {[]EpicCreateOperation{creation("a", "pending", item)}, []EpicCreateOperation{creation("b", "pending", item)}, true},
		"dropped":                 {[]EpicCreateOperation{creation("a", "pending", item)}, nil, false},
		"another item":            {[]EpicCreateOperation{creation("a", "pending", item)}, []EpicCreateOperation{creation("b", "pending", other)}, false},
		"unknown effect":          {[]EpicCreateOperation{creation("a", "reconciliation_required", item)}, []EpicCreateOperation{creation("b", "pending", item)}, false},
		"completed":               {[]EpicCreateOperation{creation("a", "completed", item)}, []EpicCreateOperation{creation("b", "pending", item)}, false},
		"names another item too":  {[]EpicCreateOperation{creation("a", "pending", item, other)}, []EpicCreateOperation{creation("b", "pending", item)}, false},
		"taken with another item": {[]EpicCreateOperation{creation("a", "pending", item)}, []EpicCreateOperation{creation("b", "pending", item, other)}, false},
		"kept beside a new one":   {[]EpicCreateOperation{creation("a", "pending", item)}, []EpicCreateOperation{creation("a", "pending", item), creation("b", "pending", other)}, true},
	} {
		err := validateEpicCreateTransition(WorkItemRegistry{EpicCreateOperations: tc.old}, WorkItemRegistry{EpicCreateOperations: tc.next})
		if (err == nil) != tc.allowed {
			t.Errorf("%s: %v", name, err)
		}
	}
}
