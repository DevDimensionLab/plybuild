package taskwork

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func openNowhere(EpicID, []TaskID) bool { return false }

func nothingElsewhere(decide func(EpicOpenElsewhere) error) error { return decide(openNowhere) }

type archivedEpicFixture struct {
	taskRetireFixture
	root string
	work workspace.ProjectWork
}

// newArchivedEpicFixture has Epic "epic" retired and archived with its Tasks
// "task" (never bound) and "retire-task" (retired and archived), still in the
// registry.
func newArchivedEpicFixture(t *testing.T) archivedEpicFixture {
	t.Helper()
	return newArchivedEpicFixtureWith(t, func(taskRetireFixture) {})
}

// newArchivedEpicFixtureWith is newArchivedEpicFixture with before run before
// any of its Tasks is integrated.
func newArchivedEpicFixtureWith(t *testing.T, before func(taskRetireFixture)) archivedEpicFixture {
	t.Helper()
	x := newTaskRetireFixture(t)
	x.f.dependencies.WorkClock = fixedWorkClock{value: time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)}
	before(x)
	x.integrate(t)
	if _, err := RetireTaskWorktree(x.f.dependencies, TaskWorktreeRetireInput{TaskID: "retire-task", Apply: true}); err != nil {
		t.Fatal(err)
	}
	root := filepath.Dir(x.f.wrapper)
	work := testWork(t, root)
	if _, err := ArchiveSettledTasks(x.f.dependencies, work, true); err != nil {
		t.Fatal(err)
	}
	runLocalGit(t, physicalPath(t, filepath.Join(x.f.wrapper, "main")), "merge", "--ff-only", "epic")
	if _, err := RetireEpic(x.f.dependencies, EpicRetireInput{EpicID: "epic", RepoID: "ply", TargetRef: "refs/heads/main", Actor: "planner-a", Apply: true}); err != nil {
		t.Fatal(err)
	}
	return archivedEpicFixture{taskRetireFixture: x, root: root, work: work}
}

func (x archivedEpicFixture) active(t *testing.T) WorkItemRegistry {
	t.Helper()
	r, err := x.f.dependencies.WorkItems.Snapshot(x.work)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (x archivedEpicFixture) move(t *testing.T) {
	t.Helper()
	moved, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere)
	if err != nil || !slices.Equal(moved, []EpicID{"epic"}) {
		t.Fatalf("move = %v %v", moved, err)
	}
}

func TestEpicArchiveMovesASettledEpicWithEverythingItOwns(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	before := x.active(t)
	preview, err := ArchiveSettledEpics(x.f.dependencies, x.work, false, nothingElsewhere)
	if err != nil || !slices.Equal(preview, []EpicID{"epic"}) {
		t.Fatalf("preview = %v %v", preview, err)
	}
	if _, err := os.Lstat(filepath.Join(x.work.Archive(), "epic.yaml")); !os.IsNotExist(err) {
		t.Fatalf("preview wrote the archive: %v", err)
	}
	x.move(t)
	active := x.active(t)
	if len(active.Epics) != 0 || len(active.Tasks) != 0 || len(active.EpicBaseVersions) != 0 || len(active.TaskProblemRevisions) != 0 || len(active.TaskContentPublications) != 0 {
		t.Fatalf("the registry kept records of the moved Epic: %+v", active)
	}
	archive, err := x.f.dependencies.WorkItems.SnapshotArchive(x.work)
	if err != nil || len(archive) != 1 {
		t.Fatalf("archive = %v %v", archive, err)
	}
	want, err := encodeWorkItemRegistry(before)
	if err != nil {
		t.Fatal(err)
	}
	got, err := encodeWorkItemRegistry(archive[0])
	if err != nil || string(got) != string(want) {
		t.Fatalf("archive differs from the moved records: %v\n%s\nwant\n%s", err, got, want)
	}
	if again, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere); err != nil || len(again) != 0 {
		t.Fatalf("second run = %v %v", again, err)
	}
}

func TestEpicArchiveKeepsAnArchivedEpicWithAnOpenTask(t *testing.T) {
	t.Parallel()
	x := newTaskRetireFixture(t)
	x.f.dependencies.WorkClock = fixedWorkClock{value: time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)}
	if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: "epic", State: LifecycleArchived, ActorClaim: "planner-a"}); err != nil {
		t.Fatal(err)
	}
	moved, err := ArchiveSettledEpics(x.f.dependencies, testWork(t, filepath.Dir(x.f.wrapper)), true, nothingElsewhere)
	if err != nil || len(moved) != 0 {
		t.Fatalf("an Epic with a Task worktree was moved: %v %v", moved, err)
	}
}

func TestEpicArchiveKeepsAnEpicWithATaskInAnotherLifecycle(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "task", SubjectID: "task", State: LifecycleParked, ActorClaim: "planner-a"}); err != nil {
		t.Fatal(err)
	}
	moved, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere)
	if err != nil || len(moved) != 0 {
		t.Fatalf("an Epic with a parked Task was moved: %v %v", moved, err)
	}
}

func TestEpicArchiveFinishesAMoveThatStoppedAfterTheArchiveFile(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	before := x.active(t)
	part, _ := splitEpic(before, "epic")
	raw, err := newSystemWorkItemStore().encodeStoredRegistry(x.work, &part, before)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(x.work.Archive(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(x.work.Archive(), "epic.yaml"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	x.move(t)
	if len(x.active(t).Epics) != 0 {
		t.Fatal("the Epic stayed in the registry")
	}
}

func TestEpicArchiveRefusesAnArchiveFileWithOtherRecords(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	before := x.active(t)
	part, _ := splitEpic(before, "epic")
	part.Epics[0].Title = "Changed"
	raw, err := newSystemWorkItemStore().encodeStoredRegistry(x.work, &part, before)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(x.work.Archive(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(x.work.Archive(), "epic.yaml"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere)
	requireWorkClass(t, err, workspace.ErrorWorkStoreConflict)
	if len(x.active(t).Epics) != 1 {
		t.Fatal("the Epic left the registry beside a different archive file")
	}
}

func TestEpicArchiveShowReadsAMovedEpicAndTask(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	epic, err := ShowEpic(x.f.dependencies, "epic")
	if err != nil || epic.Epic.ID != "epic" || epic.Lifecycle != LifecycleArchived {
		t.Fatalf("epic show = %+v %v", epic, err)
	}
	task, err := ShowTask(x.f.dependencies, "retire-task")
	if err != nil || task.Task.ID != "retire-task" || task.Lifecycle != LifecycleArchived {
		t.Fatalf("task show = %+v %v", task, err)
	}
	lifecycle, err := ShowWorkItemLifecycle(x.f.dependencies, "task", "task")
	if err != nil || lifecycle.Lifecycle != LifecycleActive {
		t.Fatalf("lifecycle show = %+v %v", lifecycle, err)
	}
}

func TestEpicArchiveJournalBasisNamesTheArchiveFileItWasReadFrom(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	b, err := ReadTaskJournalHistory(x.f.dependencies, "retire-task")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(b.RegistryFile())
	if err != nil || digestTaskBytes(raw) != b.Registry.RawSHA256 {
		t.Fatalf("registry file %s does not hold the registry read: %v", b.RegistryFile(), err)
	}
}

func TestEpicArchiveListsReadTheArchiveOnlyForAll(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	items := &countingViewWorkItems{WorkItemStore: x.f.dependencies.WorkItems}
	d := x.f.dependencies
	d.WorkItems = items
	epics, err := ListEpics(d, false)
	if err != nil || len(epics.Epics) != 0 {
		t.Fatalf("epic list = %+v %v", epics, err)
	}
	tasks, err := ListTasksWithFilters(d, TaskListFilters{})
	if err != nil || len(tasks.Tasks) != 0 {
		t.Fatalf("task list = %+v %v", tasks, err)
	}
	if _, err := ReadViewBasis(d); err != nil {
		t.Fatal(err)
	}
	if items.archives != 0 {
		t.Fatalf("lists opened the archive %d times", items.archives)
	}
	epics, err = ListEpics(d, true)
	if err != nil || len(epics.Epics) != 1 || epics.Epics[0].ID != "epic" {
		t.Fatalf("epic list --all = %+v %v", epics, err)
	}
	tasks, err = ListTasksWithFilters(d, TaskListFilters{All: true})
	if err != nil || len(tasks.Tasks) != 2 || tasks.Titles["task"].Title == nil {
		t.Fatalf("task list --all = %+v %v", tasks, err)
	}
	history, err := ReadHistoryViewBasis(d)
	if err != nil || len(history.Registry.Epics) != 1 || len(history.Registry.Tasks) != 2 {
		t.Fatalf("history view = %+v %v", history.Registry, err)
	}
}

func TestEpicArchiveKeepsIDsReservedForNewWork(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	in, err := ParseTaskCreateInput("retire-task", "Again", "Same ID", "epic", "ply", "ply")
	if err != nil {
		t.Fatal(err)
	}
	_, err = CreateTask(x.f.dependencies, in)
	requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
	main := physicalPath(t, filepath.Join(x.f.wrapper, "main"))
	adopt, err := ParseEpicAdoptInput("epic", "Again", "ply", "ply", main, "refs/heads/main", runLocalGit(t, main, "rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = AdoptEpic(x.f.dependencies, adopt)
	requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
}

func TestEpicArchiveWritersRefuseAMovedEpic(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	_, err := RetireEpic(x.f.dependencies, EpicRetireInput{EpicID: "epic", RepoID: "ply", TargetRef: "refs/heads/main", Actor: "planner-a", Apply: true})
	requireWorkClass(t, err, workspace.ErrorWorkNotFound)
	if !strings.Contains(err.Error(), "archive") || !strings.Contains(err.Error(), "lifecycle set") {
		t.Fatalf("refusal does not say the Epic is archived and how to bring it back: %v", err)
	}
}

func TestEpicArchiveDeliveryLookupReadsAMovedEpic(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	target, err := LocateEpicDelivery(x.f.dependencies, "epic", "ply")
	if err != nil || target.Title != "Epic" || target.Binding.RepoID != "ply" {
		t.Fatalf("delivery lookup = %+v %v", target, err)
	}
}

func TestEpicArchiveLifecycleSetBringsAMovedEpicBack(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	before := x.active(t)
	x.move(t)
	if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: "epic", State: LifecycleActive, ActorClaim: "planner-a"}); err != nil {
		t.Fatal(err)
	}
	want, err := encodeWorkItemRegistry(before)
	if err != nil {
		t.Fatal(err)
	}
	got, err := encodeWorkItemRegistry(x.active(t))
	if err != nil || string(got) != string(want) {
		t.Fatalf("the registry after the return differs: %v\n%s\nwant\n%s", err, got, want)
	}
	if _, err := os.Lstat(filepath.Join(x.work.Archive(), "epic.yaml")); !os.IsNotExist(err) {
		t.Fatalf("the archive file stayed: %v", err)
	}
	epic, err := ShowEpic(x.f.dependencies, "epic")
	if err != nil || epic.Lifecycle != LifecycleActive {
		t.Fatalf("epic show = %+v %v", epic, err)
	}
}

func TestEpicArchiveLifecycleSetRefusesATaskOfAMovedEpic(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	_, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "task", SubjectID: "task", State: LifecycleParked, ActorClaim: "planner-a"})
	requireWorkClass(t, err, workspace.ErrorWorkNotFound)
	if !strings.Contains(err.Error(), "epic lifecycle set") {
		t.Fatalf("refusal does not say how to bring the Epic back: %v", err)
	}
}

func TestEpicArchiveShowChecksTheEvidenceOfTheMovedEpic(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	archive, err := x.f.dependencies.WorkItems.SnapshotArchive(x.work)
	if err != nil || len(archive) != 1 || len(archive[0].integrationEvidenceRefs) == 0 {
		t.Fatalf("archive = %v %v", archive, err)
	}
	evidence := taskContentPath(x.work, integrationEvidenceKind, archive[0].integrationEvidenceRefs[0])
	if err := os.Chmod(evidence, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evidence, []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ListTasksWithFilters(x.f.dependencies, TaskListFilters{}); err != nil {
		t.Fatalf("the active list read the archived evidence: %v", err)
	}
	if _, err := ShowTask(x.f.dependencies, "retire-task"); err == nil {
		t.Fatal("show of the moved Task accepted changed evidence")
	}
}

func TestPipelineKeepsArchivedEpicPeriodsWithUnreadableTaskEvidence(t *testing.T) {
	t.Parallel()
	const itemID = "20261001-12345678"
	x := newArchivedEpicFixtureWith(t, func(x taskRetireFixture) {
		work := testWork(t, filepath.Dir(x.f.wrapper))
		err := x.f.dependencies.WorkItems.WithLock(work, func(session WorkItemStoreSession) error {
			registry, err := session.Snapshot()
			if err != nil {
				return err
			}
			clock := fixedWorkClock{value: time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)}
			if err := recordEpicBacklogItems(&registry.Epics[0], []string{itemID}, clock); err != nil {
				return err
			}
			return session.Publish(registry)
		})
		if err != nil {
			t.Fatal(err)
		}
	})
	x.move(t)
	archive, err := x.f.dependencies.WorkItems.SnapshotArchive(x.work)
	if err != nil || len(archive) != 1 || len(archive[0].integrationEvidenceRefs) == 0 {
		t.Fatalf("archive = %v %v", archive, err)
	}
	evidence := taskContentPath(x.work, integrationEvidenceKind, archive[0].integrationEvidenceRefs[0])
	if err := os.Rename(evidence, evidence+".unavailable"); err != nil {
		t.Fatal(err)
	}

	periods, folders, err := PipelineEpicBacklogWork(x.work, time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("read pipeline periods: %v", err)
	}
	if _, found := folders.Epic(x.epic); found {
		t.Fatal("pipeline treats the archived Epic as active")
	}
	pipeline := backlog.NewPipeline([]backlog.Summary{
		{ID: itemID, Status: backlog.StatusOpen, CreatedAt: "2026-10-01T08:00:00Z"},
	}, backlog.PipelineFacts{Work: periods}, 10)
	if len(pipeline.Items) != 1 || pipeline.Items[0].Phase != backlog.PipelineQueue ||
		pipeline.Items[0].Since == nil || *pipeline.Items[0].Since != "2026-10-02T08:00:00Z" {
		t.Fatalf("queue item did not keep the end of the Epic period: %+v", pipeline.Items)
	}
	path := filepath.Join(x.work.Archive(), archivedEpicName("epic"))
	if err := os.WriteFile(path, []byte("not an Epic registry\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err = PipelineEpicBacklogWork(x.work, time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC))
	requireWorkClass(t, err, workspace.ErrorWorkStoreConflict)
}

func TestPipelineReadsOnlyArchivedEpicsWhoseLifecycleEndsAtOrAfterFrom(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	lifecycle, err := ReadProjectLifecycle(x.work)
	if err != nil {
		t.Fatal(err)
	}
	var end time.Time
	for _, event := range lifecycle.Events {
		if event.SubjectKind == "epic" && event.SubjectID == "epic" {
			end, _ = time.Parse(time.RFC3339Nano, event.RecordedAtUTC)
		}
	}
	if end.IsZero() || lifecycle.Epic("epic") != LifecycleArchived {
		t.Fatalf("archived Epic has no ending lifecycle event: %+v", lifecycle.Events)
	}
	path := filepath.Join(x.work.Archive(), archivedEpicName("epic"))
	if err := os.WriteFile(path, []byte("not an Epic registry\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	periods, _, err := PipelineEpicBacklogWork(x.work, end.Add(time.Nanosecond))
	if err != nil || len(periods) != 0 {
		t.Fatalf("an Epic archived before from was read: %v %v", periods, err)
	}
	_, _, err = PipelineEpicBacklogWork(x.work, end)
	requireWorkClass(t, err, workspace.ErrorWorkStoreConflict)
}

// newTask adopts an active Epic "second" from main and creates Task
// "new-task" in it; it returns the commit the Epic starts from.
func (x archivedEpicFixture) newTask(t *testing.T) string {
	t.Helper()
	main := physicalPath(t, filepath.Join(x.f.wrapper, "main"))
	base := runLocalGit(t, main, "rev-parse", "HEAD")
	second := filepath.Join(x.f.wrapper, "second")
	runLocalGit(t, main, "worktree", "add", "-b", "second", second, base)
	adopt, err := ParseEpicAdoptInput("second", "Second", "ply", "ply", physicalPath(t, second), "refs/heads/second", base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AdoptEpic(x.f.dependencies, adopt); err != nil {
		t.Fatal(err)
	}
	in, err := ParseTaskCreateInput("new-task", "New", "New task", "second", "ply", "ply")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CreateTask(x.f.dependencies, in); err != nil {
		t.Fatal(err)
	}
	return base
}

func TestEpicArchiveKeepsGitResourcesOfMovedTasksReserved(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	base := x.newTask(t)
	_, err := CreateTaskWorktree(x.f.dependencies, TaskWorktreeCreateInput{TaskID: "new-task", Branch: "retire-task", Path: filepath.Join(x.f.wrapper, "new-task"), ExpectedParentOID: base})
	requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
	if !strings.Contains(err.Error(), "retire-task") {
		t.Fatalf("refusal does not name the moved Task: %v", err)
	}
}

func TestEpicArchiveKeepsPublicationKeysOfMovedTasksReserved(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	x.newTask(t)
	r := x.active(t)
	doc := filepath.Join(x.root, "problem.md")
	b := []byte("# New problem\n\nA new need.\n")
	if err := os.WriteFile(doc, b, 0o600); err != nil {
		t.Fatal(err)
	}
	in := contentFixtureDraftFor(t, x.root, "new-task", "WorkspaceTaskProblemDraft@1", "task-create/task", map[string]canonicaljson.Value{
		"expected_previous": contentRefValue(taskContentState(r, "new-task").ProblemHead), "origin": contentObject(map[string]canonicaljson.Value{"kind": "authored"}),
		"title": "New problem", "summary": "A new need.", "problem_document_id": "problem",
		"documents": []canonicaljson.Value{contentObject(map[string]canonicaljson.Value{"id": "problem", "source": contentObject(map[string]canonicaljson.Value{"kind": "file", "locator": doc, "sha256": digestTaskBytes(b), "size_bytes": int64(len(b)), "media_type": "text/markdown", "git_provenance": nil})})},
		"sources":   []canonicaljson.Value{}, "claims": []canonicaljson.Value{}, "deadline": nil, "change_reason": "New need.",
	})
	_, err := RecordTaskProblem(x.f.dependencies, in)
	if err == nil || !strings.Contains(err.Error(), "archived Epic") {
		t.Fatalf("a publication key of a moved Task was used again: %v", err)
	}
}

// archiveStageStore runs at on each named stage of the system store.
func archiveStageStore(at func(stage string) error) *systemWorkItemStore {
	return &systemWorkItemStore{faults: &workItemStoreFaults{fail: at}}
}

func (x archivedEpicFixture) idLockBusy(t *testing.T) bool {
	t.Helper()
	lock, err := filelock.Acquire(filepath.Join(x.root, workspace.MarkerDirectory, workIDsLock), filelock.Options{Nonblocking: true})
	if errors.Is(err, filelock.ErrBusy) {
		return true
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	return false
}

func TestEpicArchiveMovesAndReturnsHoldTheWorkIDsLock(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	var held []bool
	x.f.dependencies.WorkItems = archiveStageStore(func(stage string) error {
		if stage == "replace" {
			held = append(held, x.idLockBusy(t))
		}
		return nil
	})
	x.move(t)
	if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: "epic", State: LifecycleActive, ActorClaim: "planner-a"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(held, []bool{true, true}) {
		t.Fatalf("the move and the return published the registry without the ID lock: %v", held)
	}
}

// movingStore moves the settled Epics of work right after the first
// registration read, as a clean that runs between a lookup and its lock.
type movingStore struct {
	WorkItemStore
	move func()
	done bool
}

func (s *movingStore) SnapshotRegistrations(work workspace.ProjectWork) (WorkItemRegistry, error) {
	r, err := s.WorkItemStore.SnapshotRegistrations(work)
	if !s.done {
		s.done = true
		s.move()
	}
	return r, err
}

func TestEpicArchiveLifecycleSetFindsAnEpicMovedAfterItsLookup(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	d := x.f.dependencies
	d.WorkItems = &movingStore{WorkItemStore: x.f.dependencies.WorkItems, move: func() { x.move(t) }}
	if _, err := SetWorkItemLifecycle(d, WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: "epic", State: LifecycleActive, ActorClaim: "planner-a"}); err != nil {
		t.Fatal(err)
	}
	if len(x.active(t).Epics) != 1 {
		t.Fatal("the Epic stayed in the archive while its lifecycle became active")
	}
	if _, err := os.Lstat(filepath.Join(x.work.Archive(), "epic.yaml")); !os.IsNotExist(err) {
		t.Fatalf("the archive file stayed: %v", err)
	}
}

func TestEpicArchiveLifecycleSetRefusesBeforeMovingBack(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	wrong := 0
	_, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: "epic", State: LifecycleActive, ActorClaim: "planner-a", ExpectedRevision: &wrong})
	requireWorkClass(t, err, workspace.ErrorWorkIdentityConflict)
	if len(x.active(t).Epics) != 0 {
		t.Fatal("a refused lifecycle change moved the Epic back")
	}
	if _, err := os.Lstat(filepath.Join(x.work.Archive(), "epic.yaml")); err != nil {
		t.Fatalf("a refused lifecycle change removed the archive file: %v", err)
	}
}

func TestEpicArchiveKeepsAnEpicWithGitWorkLeft(t *testing.T) {
	t.Parallel()
	for name, leave := range map[string]func(x archivedEpicFixture, main string){
		"Epic branch": func(x archivedEpicFixture, main string) { runLocalGit(t, main, "branch", "epic") },
		"Epic worktree": func(x archivedEpicFixture, main string) {
			runLocalGit(t, main, "worktree", "add", "--detach", filepath.Join(x.f.wrapper, "epic"))
		},
		"Task branch": func(x archivedEpicFixture, main string) { runLocalGit(t, main, "branch", "retire-task") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := newArchivedEpicFixture(t)
			leave(x, physicalPath(t, filepath.Join(x.f.wrapper, "main")))
			moved, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere)
			if err != nil || len(moved) != 0 {
				t.Fatalf("moved %v %v", moved, err)
			}
		})
	}
}

func TestEpicArchiveKeepsAnEpicWithWorkOpenElsewhere(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	var asked []TaskID
	moved, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, func(decide func(EpicOpenElsewhere) error) error {
		return decide(func(epic EpicID, tasks []TaskID) bool {
			asked = tasks
			return epic == "epic"
		})
	})
	if err != nil || len(moved) != 0 {
		t.Fatalf("moved %v %v", moved, err)
	}
	if !slices.Equal(asked, []TaskID{"retire-task", "task"}) {
		t.Fatalf("asked about Tasks %v", asked)
	}
}

func TestEpicArchiveKeepsAnEpicWithAQueuedGoal(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixtureWith(t, func(x taskRetireFixture) {
		in := firstGoalFixture(t, x.f)
		preview, err := RegisterFirstGoal(x.f.dependencies, in, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := RegisterFirstGoal(x.f.dependencies, in, true, preview.Confirmation); err != nil {
			t.Fatal(err)
		}
	})
	moved, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere)
	if err != nil || len(moved) != 0 {
		t.Fatalf("moved %v %v", moved, err)
	}
}

func TestEpicArchiveMovesAnEpicWhoseQueuedGoalsAreDone(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixtureWith(t, func(x taskRetireFixture) {
		in := firstGoalFixture(t, x.f)
		preview, err := RegisterFirstGoal(x.f.dependencies, in, false, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := RegisterFirstGoal(x.f.dependencies, in, true, preview.Confirmation); err != nil {
			t.Fatal(err)
		}
		if _, err := CreateTaskWorktree(x.f.dependencies, TaskWorktreeCreateInput{TaskID: in.TaskID, Branch: string(in.TaskID), Path: filepath.Join(x.f.wrapper, string(in.TaskID)), ExpectedParentOID: runLocalGit(t, x.epic, "rev-parse", "HEAD")}); err != nil {
			t.Fatal(err)
		}
		if _, err := RetireTaskWorktree(x.f.dependencies, TaskWorktreeRetireInput{TaskID: in.TaskID, Apply: true}); err != nil {
			t.Fatal(err)
		}
	})
	x.move(t)
}

func TestEpicArchiveKeepsAnEpicNamingABacklogItemInWork(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	r := x.active(t)
	lifecycle, err := readWorkItemLifecycle(x.work)
	if err != nil {
		t.Fatal(err)
	}
	r.Epics[0].BacklogItems = []string{"20261228-aaaaaaaa"}
	other := r.Epics[0]
	other.ID, other.BacklogItems = "other", []string{"20261228-aaaaaaaa"}
	r.Epics = append(r.Epics, other)
	s := &epicSettlement{d: x.f.dependencies, registry: r, lifecycle: lifecycle, elsewhere: openNowhere, worktrees: map[string]map[string]bool{}}
	if ok, err := s.settled("epic"); err != nil || ok {
		t.Fatalf("an Epic naming an item an active Epic works on was settled: %v %v", ok, err)
	}
	r.Epics[1].BacklogItems = []string{"20261228-bbbbbbbb"}
	if ok, err := s.settled("epic"); err != nil || !ok {
		t.Fatalf("an Epic naming no item in work was kept: %v %v", ok, err)
	}
}

func TestEpicArchiveSyncsANewArchiveDirectoryBeforeThePublish(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.f.dependencies.WorkItems = archiveStageStore(func(stage string) error {
		if stage == "archive-directory-sync" {
			return errors.New("injected")
		}
		return nil
	})
	_, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere)
	requireWorkClass(t, err, workspace.ErrorWorkIO)
	if len(x.active(t).Epics) != 1 {
		t.Fatal("the registry lost the Epic although its archive directory was not synced")
	}
}

func TestEpicArchiveShowsAMoveThatStoppedOnce(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	before := x.active(t)
	part, _ := splitEpic(before, "epic")
	raw, err := newSystemWorkItemStore().encodeStoredRegistry(x.work, &part, before)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(x.work.Archive(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(x.work.Archive(), "epic.yaml"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	epics, err := ListEpics(x.f.dependencies, true)
	if err != nil || len(epics.Epics) != 1 {
		t.Fatalf("epic list --all = %+v %v", epics.Epics, err)
	}
	tasks, err := ListTasksWithFilters(x.f.dependencies, TaskListFilters{All: true})
	if err != nil || len(tasks.Tasks) != 2 {
		t.Fatalf("task list --all = %+v %v", tasks.Tasks, err)
	}
}

func TestEpicArchiveReadsContentAndBaseOfAMovedEpic(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	x.move(t)
	problem, err := ShowTaskProblem(x.f.dependencies, TaskContentQuery{TaskID: "retire-task"})
	if err != nil {
		t.Fatalf("problem show of a moved Task: %v", err)
	}
	if fields := contentFields(problem.Value); contentString(fields, "freshness") != "fresh" {
		t.Fatalf("problem show of a moved Task is not fresh: %v", fields["freshness"])
	}
	if _, err := ListTaskSpecs(x.f.dependencies, TaskContentQuery{TaskID: "retire-task"}); err != nil {
		t.Fatalf("spec list of a moved Task: %v", err)
	}
}

func TestEpicArchiveBaseShowReadsAMovedEpicAsBeforeTheMove(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	before, beforeErr := ShowEpicBase(x.f.dependencies, EpicBaseInput{EpicID: "epic", RepoID: "ply"})
	x.move(t)
	after, afterErr := ShowEpicBase(x.f.dependencies, EpicBaseInput{EpicID: "epic", RepoID: "ply"})
	if fmt.Sprint(beforeErr) != fmt.Sprint(afterErr) || !reflect.DeepEqual(before, after) {
		t.Fatalf("base show changed with the move:\n%+v %v\n%+v %v", before, beforeErr, after, afterErr)
	}
}

func TestEpicArchiveDecidesInsideTheGuardUnderTheWorkIDsLock(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	var held []bool
	moved, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, func(decide func(EpicOpenElsewhere) error) error {
		held = append(held, x.idLockBusy(t))
		return decide(openNowhere)
	})
	if err != nil || !slices.Equal(moved, []EpicID{"epic"}) || !slices.Equal(held, []bool{true}) {
		t.Fatalf("moved %v %v; guard under the ID lock %v", moved, err, held)
	}
}

func TestEpicArchivePreviewCountsTheTasksTheRunArchivesFirst(t *testing.T) {
	t.Parallel()
	x := newArchivedEpicFixture(t)
	if _, err := SetWorkItemLifecycle(x.f.dependencies, WorkItemLifecycleInput{SubjectKind: "task", SubjectID: "retire-task", State: LifecycleParked, ActorClaim: "planner-a"}); err != nil {
		t.Fatal(err)
	}
	tasks, err := ArchiveSettledTasks(x.f.dependencies, x.work, false)
	if err != nil || !slices.Equal(tasks, []TaskID{"retire-task"}) {
		t.Fatalf("task preview %v %v", tasks, err)
	}
	preview, err := ArchiveSettledEpics(x.f.dependencies, x.work, false, nothingElsewhere)
	if err != nil || !slices.Equal(preview, []EpicID{"epic"}) {
		t.Fatalf("Epic preview %v %v", preview, err)
	}
	if _, err := ArchiveSettledTasks(x.f.dependencies, x.work, true); err != nil {
		t.Fatal(err)
	}
	moved, err := ArchiveSettledEpics(x.f.dependencies, x.work, true, nothingElsewhere)
	if err != nil || !slices.Equal(moved, preview) {
		t.Fatalf("moved %v %v, preview %v", moved, err, preview)
	}
}
