package taskwork

import (
	"bytes"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func queueFixtureDraft(t *testing.T, f workItemJourneyFixture, id TaskID, key string, prev *TaskRevisionRef) TaskContentInput {
	t.Helper()
	ensureFixtureTaskProblem(t, f, id)
	in := contentFixtureSpec(t, f, key, prev)
	raw, e := os.ReadFile(in.File)
	if e != nil {
		t.Fatal(e)
	}
	v, e := canonicaljson.DecodeStrict(raw)
	if e != nil {
		t.Fatal(e)
	}
	m := contentFields(v)
	r, e := f.dependencies.WorkItems.Snapshot(testWork(t, filepath.Dir(f.wrapper)))
	if e != nil {
		t.Fatal(e)
	}
	task, _ := findTask(r, id)
	ep, b := queueTargetBinding(r, QueueTarget{EpicID: task.ParentEpicID, RepoID: task.RepoID})
	base := currentEpicBase(r, ep, b)
	m["task_id"] = string(id)
	m["problem"] = contentRefValue(taskContentState(r, id).ProblemHead)
	basis := contentFields(m["implementation_basis"])
	basis["parent_oid"] = base.OID
	basis["parent_tree"] = base.Tree
	basis["start_oid"] = base.OID
	basis["start_tree"] = base.Tree
	m["implementation_basis"] = contentObject(basis)
	if prev != nil {
		docs := contentArray(m, "documents")
		for _, doc := range docs {
			dm := contentFields(doc)
			dm["source"] = contentObject(map[string]canonicaljson.Value{"kind": "snapshot", "manifest_sha256": prev.ManifestSHA256, "document_id": contentString(dm, "id")})
			docs[0] = contentObject(dm)
		}
		m["documents"] = docs
	}
	raw, e = canonicaljson.Marshal(contentObject(m))
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(in.File, raw, 0600); e != nil {
		t.Fatal(e)
	}
	in.TaskID = id
	return in
}
func queueSelect(t *testing.T, f workItemJourneyFixture, id TaskID, key string, prev *TaskRevisionRef) TaskDecisionRef {
	t.Helper()
	root := filepath.Dir(f.wrapper)
	record, e := RecordTaskSpec(f.dependencies, queueFixtureDraft(t, f, id, key+"-spec", prev))
	if e != nil {
		t.Fatal(e)
	}
	ref := TaskRevisionRef{*record.OutcomeRef.Revision, record.OutcomeRef.ManifestSHA256}
	checks := []canonicaljson.Value{}
	for _, n := range []string{"acceptance_coverage", "implementation_basis", "problem_coverage", "recovery", "scope_and_phases", "three_parts"} {
		checks = append(checks, contentObject(map[string]canonicaljson.Value{"id": n, "outcome": "pass", "reason": "Synthetic fixture only.", "evidence_document_ids": []canonicaljson.Value{}}))
	}
	rewrite := func(in TaskContentInput) TaskContentInput {
		raw, _ := os.ReadFile(in.File)
		v, _ := canonicaljson.DecodeStrict(raw)
		m := contentFields(v)
		m["task_id"] = string(id)
		raw, _ = canonicaljson.Marshal(contentObject(m))
		if e := os.WriteFile(in.File, raw, 0600); e != nil {
			t.Fatal(e)
		}
		in.TaskID = id
		return in
	}
	assessment, e := AssessTaskSpec(f.dependencies, rewrite(contentFixtureDraft(t, root, "WorkspaceTaskSpecAssessmentDraft@1", key+"-assessment", map[string]canonicaljson.Value{"spec_id": "solution", "spec": contentRefValue(ref), "expected_previous_assessment": nil, "outcome": "ready", "reason": "Synthetic readiness.", "open_questions": []canonicaljson.Value{}, "checks": checks, "documents": []canonicaljson.Value{}})))
	if e != nil {
		t.Fatal(e)
	}
	r, e := f.dependencies.WorkItems.Snapshot(testWork(t, root))
	if e != nil {
		t.Fatal(e)
	}
	state := taskContentState(r, id)
	selected, e := SelectTaskSolution(f.dependencies, rewrite(contentFixtureDraft(t, root, "WorkspaceTaskSolutionSelectionDraft@1", key+"-selection", map[string]canonicaljson.Value{"expected_previous_selection": contentRefValue(state.SelectionEvent), "action": "select", "solution": contentObject(map[string]canonicaljson.Value{"spec_id": "solution", "spec": contentRefValue(ref), "problem": contentRefValue(state.ProblemHead), "assessment": contentRefValue(TaskDecisionRef{*assessment.OutcomeRef.ID, assessment.OutcomeRef.ManifestSHA256})}), "reason": "Synthetic choice.", "human_decision": contentObject(map[string]canonicaljson.Value{"actor_claim": "fixture only", "decided_at_utc": "2026-09-30T00:00:00Z", "source": "explicit_human_instruction", "statement": "Synthetic selection; not actual human QA."})})))
	if e != nil {
		t.Fatal(e)
	}
	return TaskDecisionRef{*selected.OutcomeRef.ID, selected.OutcomeRef.ManifestSHA256}
}
func queueTargetFixture() QueueTargetInput { return QueueTargetInput{"ply", "ply", "epic"} }
func queueSetFixture(t *testing.T, f workItemJourneyFixture, key string, entries []TaskGoalQueueEntry) WorkspaceTaskQueueReadback {
	t.Helper()
	root := filepath.Dir(f.wrapper)
	r, e := f.dependencies.WorkItems.Snapshot(testWork(t, root))
	if e != nil {
		t.Fatal(e)
	}
	ep, b := queueTargetBinding(r, QueueTarget{EpicID: "epic", RepoID: "ply"})
	tgt := QueueTarget{ProjectID: ep.ProjectID, RepoID: b.RepoID, EpicID: ep.ID}
	q := foldQueue(r, queueID(root, tgt))
	draft := WorkspaceTaskGoalQueueDraft{Kind: "WorkspaceTaskQueueDraft@2", SchemaVersion: 2, PublicationKey: key, ProjectID: "ply", RepoID: "ply", EpicID: "epic", ExpectedRevision: q.Revision, Entries: entries, Recorder: TaskGoalQueueRecorder{ActorClaim: "synthetic fixture", ControlSurface: "synthetic test", RecordedAtUTC: "2026-09-30T00:00:00Z"}}
	raw, _ := contentCanonical(draft)
	file := filepath.Join(root, "queue.json")
	if e = os.WriteFile(file, raw, 0600); e != nil {
		t.Fatal(e)
	}
	out, e := SetTaskQueue(f.dependencies, file)
	if e != nil {
		t.Fatal(e)
	}
	return out
}
func queueStateBytes(t *testing.T, f workItemJourneyFixture) string {
	t.Helper()
	root := filepath.Dir(f.wrapper)
	m := map[string]string{}
	e := filepath.Walk(filepath.Join(root, workspace.MarkerDirectory), func(path string, info os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		if info.Mode().IsRegular() {
			b, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			m[path] = digestTaskBytes(b)
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	m["refs"] = runLocalGit(t, filepath.Join(f.wrapper, "main"), "show-ref")
	m["inventory"] = runLocalGit(t, filepath.Join(f.wrapper, "main"), "worktree", "list", "--porcelain")
	return queueDigest(m)
}
func TestTaskQueueQ1Q2Q3Q4(t *testing.T) {
	t.Parallel()
	f := newWorkItemJourneyFixture(t)
	root := filepath.Dir(f.wrapper)
	before := queueStateBytes(t, f)
	q, e := ListTaskQueue(f.dependencies, queueTargetFixture(), false)
	if e != nil || q.Revision != 0 || len(q.Pending) != 0 {
		t.Fatalf("empty: %#v %v", q, e)
	}
	if _, e = ListTaskQueue(f.dependencies, QueueTargetInput{}, false); e == nil {
		t.Fatal("workspace cwd inferred an Epic")
	}
	if before != queueStateBytes(t, f) {
		t.Fatal("read-only view wrote state")
	}
	if _, e = CreateTask(f.dependencies, TaskCreateInput{TaskID: "task-b", Title: "Task", Description: "Second", ParentEpicID: "epic", ProjectID: "ply", RepoID: "ply"}); e != nil {
		t.Fatal(e)
	}
	first, second := goalFixture(t, f, "task", "a"), goalFixture(t, f, "task-b", "b")
	q = queueSetFixture(t, f, "priority", []TaskGoalQueueEntry{{TaskID: "task-b", Goal: &second}, {TaskID: "task", Goal: &first}})
	if len(q.Pending) != 2 || q.Pending[0].TaskID != "task-b" || q.Pending[1].TaskID != "task" || q.Pending[0].State != "ready" {
		t.Fatalf("queue: %#v", q)
	}
	q = queueSetFixture(t, f, "reorder", []TaskGoalQueueEntry{{TaskID: "task", Goal: &first}, {TaskID: "task-b", Goal: &second}})
	if q.Pending[0].TaskID != "task" || q.Pending[0].Rank != 1 {
		t.Fatal("priority ignored")
	}
	// A selected solution alone was input to the removed preparation.
	if _, e = CreateTask(f.dependencies, TaskCreateInput{TaskID: "task-c", Title: "Task", Description: "Third", ParentEpicID: "epic", ProjectID: "ply", RepoID: "ply"}); e != nil {
		t.Fatal(e)
	}
	selected := queueSelect(t, f, "task-c", "selection", nil)
	before = queueStateBytes(t, f)
	r := mustQueueRegistry(t, f)
	selectionDraft := WorkspaceTaskGoalQueueDraft{Kind: "WorkspaceTaskQueueDraft@2", SchemaVersion: 2, PublicationKey: "selection-only", ProjectID: "ply", RepoID: "ply", EpicID: "epic", ExpectedRevision: foldQueue(r, q.QueueID).Revision, Entries: []TaskGoalQueueEntry{{TaskID: "task-c", Selection: &selected}}, Recorder: TaskGoalQueueRecorder{ActorClaim: "synthetic fixture", ControlSurface: "synthetic test", RecordedAtUTC: "2026-09-30T00:00:00Z"}}
	rawSelection, _ := contentCanonical(selectionDraft)
	os.WriteFile(filepath.Join(root, "selection-queue.json"), rawSelection, 0600)
	if _, e = SetTaskQueue(f.dependencies, filepath.Join(root, "selection-queue.json")); e == nil || !strings.Contains(e.Error(), "task_queue_goal_required") || before != queueStateBytes(t, f) {
		t.Fatalf("selection-only entry accepted or wrote state: %v", e)
	}
	all, e := ListTasks(f.dependencies, nil)
	if e != nil || len(all.Tasks) != 3 {
		t.Fatal("registered task list changed")
	}
	draft := queueFixtureDraft(t, f, "task", "dependency", taskContentState(mustQueueRegistry(t, f), "task").SpecHead)
	raw, _ := os.ReadFile(draft.File)
	raw = bytes.Replace(raw, []byte(`"dependencies":[]`), []byte(`"dependencies":["task-b"]`), 1)
	os.WriteFile(draft.File, raw, 0600)
	before = queueStateBytes(t, f)
	if _, e = RecordTaskSpec(f.dependencies, draft); e == nil {
		t.Fatal("dependency accepted")
	}
	raw, _ = os.ReadFile(filepath.Join(root, "queue.json"))
	raw = append([]byte(`{"unknown":true,`), raw[1:]...)
	os.WriteFile(filepath.Join(root, "bad-queue.json"), raw, 0600)
	if _, e = SetTaskQueue(f.dependencies, filepath.Join(root, "bad-queue.json")); e == nil {
		t.Fatal("unknown queue field accepted")
	}
	if before != queueStateBytes(t, f) {
		t.Fatal("rejected inputs wrote state")
	}
}
func mustQueueRegistry(t *testing.T, f workItemJourneyFixture) WorkItemRegistry {
	t.Helper()
	r, e := f.dependencies.WorkItems.Snapshot(testWork(t, filepath.Dir(f.wrapper)))
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func TestEpicBaseB1B2AndCurrentSpecFreshness(t *testing.T) {
	t.Parallel()
	f := newWorkItemJourneyFixture(t)
	queueSelect(t, f, "task", "a", nil)
	queueSetFixture(t, f, "initial", []TaskGoalQueueEntry{})
	r := mustQueueRegistry(t, f)
	oldSpecs := queueDigest(r.TaskSpecRevisions)
	oldTasks := queueDigest(r.Tasks)
	oldOps := queueDigest(r.WorktreeOperations)
	epic := filepath.Join(f.wrapper, "epic")
	runLocalGit(t, epic, "commit", "--allow-empty", "-m", "advance base")
	in := EpicBaseInput{EpicID: "epic", RepoID: "ply"}
	preview, e := UpdateEpicBase(f.dependencies, in)
	if e != nil || preview.Confirmation == nil {
		t.Fatalf("base preview: %#v %v", preview, e)
	}
	before := runLocalGit(t, epic, "show-ref")
	in.Apply = true
	in.Confirmation = *preview.Confirmation
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, e := UpdateEpicBase(f.dependencies, in); errs <- e }()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	r = mustQueueRegistry(t, f)
	if len(r.EpicBaseVersions) != 2 || oldSpecs != queueDigest(r.TaskSpecRevisions) || oldTasks != queueDigest(r.Tasks) || oldOps != queueDigest(r.WorktreeOperations) || before != runLocalGit(t, epic, "show-ref") {
		t.Fatal("base update rewrote history or Git")
	}
	in.Apply = false
	in.Confirmation = ""
	same, e := UpdateEpicBase(f.dependencies, in)
	if e != nil || same.State != "unchanged" || same.Confirmation != nil {
		t.Fatal("same OID is not no-op")
	}
	task, _ := findTask(r, "task")
	ps, rs, _ := f.dependencies.Projects.Snapshot(filepath.Dir(f.wrapper))
	eval, e := currentTaskSpec(f.dependencies, testWork(t, filepath.Dir(f.wrapper)), r, workspace.ProjectSnapshot{Projects: ps, Repos: rs}, *task, false)
	if e != nil || eval.TargetFreshness != "stale" || eval.ContentIntegrity != "valid" {
		t.Fatalf("historical integrity confused with current: %#v %v", eval, e)
	}
}

func TestTaskQueueDropsClosedTasks(t *testing.T) {
	for _, operation := range []string{"retire", "discard", "archive-task", "archive-settled-task"} {
		t.Run(operation, func(t *testing.T) {
			f := newWorkItemJourneyFixture(t)
			createRegisteredQueueTask(t, f, "closing")
			closing := goalFixture(t, f, "closing", "closing")
			other := goalFixture(t, f, "task", "other")
			queuedAt := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
			f.dependencies.WorkClock = fixedWorkClock{value: queuedAt}
			before := goalQueueFixture(t, f, []TaskGoalQueueEntry{{TaskID: "closing", Goal: &closing}, {TaskID: "task", Goal: &other}})
			if len(before.Pending) != 2 {
				t.Fatalf("expected both Tasks in queue, got %+v", before.Pending)
			}

			epicPath := filepath.Join(f.wrapper, "epic")
			head := runLocalGit(t, epicPath, "rev-parse", "HEAD")
			if operation == "retire" || operation == "discard" || operation == "archive-settled-task" {
				_, err := CreateTaskWorktree(f.dependencies, TaskWorktreeCreateInput{TaskID: "closing", Branch: "closing", Path: filepath.Join(f.wrapper, "closing"), ExpectedParentOID: head})
				if err != nil {
					t.Fatal(err)
				}
			}
			work := testWork(t, filepath.Dir(f.wrapper))
			if operation == "archive-settled-task" {
				err := f.dependencies.WorkItems.WithLock(work, func(session WorkItemStoreSession) error {
					registry, err := session.Snapshot()
					if err != nil {
						return err
					}
					_, index := findTask(registry, "closing")
					registry.Tasks[index].WorktreeState = WorkItemRetired
					return session.Publish(registry)
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			closeTask := func(apply bool) error {
				switch operation {
				case "retire":
					_, err := RetireTaskWorktree(f.dependencies, TaskWorktreeRetireInput{TaskID: "closing", Apply: apply})
					return err
				case "discard":
					_, err := DiscardTaskWorktree(f.dependencies, TaskWorktreeDiscardInput{TaskID: "closing", ExpectedOID: head, Actor: "fixture", Apply: apply})
					return err
				case "archive-task":
					_, err := SetWorkItemLifecycle(f.dependencies, WorkItemLifecycleInput{SubjectKind: "task", SubjectID: "closing", State: LifecycleArchived, ActorClaim: "fixture"})
					return err
				default:
					_, err := ArchiveSettledTasks(f.dependencies, work, apply)
					return err
				}
			}
			readQueue := func() WorkspaceTaskQueueReadback {
				t.Helper()
				out, err := ListTaskQueue(f.dependencies, queueTargetFixture(), false)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			if operation == "retire" || operation == "discard" || operation == "archive-settled-task" {
				if err := closeTask(false); err != nil {
					t.Fatal(err)
				}
				if got := readQueue(); got.Revision != before.Revision || len(got.Pending) != 2 {
					t.Fatalf("preview changed queue: %+v", got)
				}
			}
			closedAt := queuedAt.Add(time.Hour)
			f.dependencies.WorkClock = fixedWorkClock{value: closedAt}
			if err := closeTask(true); err != nil {
				t.Fatal(err)
			}
			after := readQueue()
			if after.Revision != before.Revision+1 {
				t.Fatalf("queue revision after %s = %d, want %d", operation, after.Revision, before.Revision+1)
			}
			if len(after.Pending) != 1 || after.Pending[0].TaskID != "task" || after.Pending[0].Rank != 1 || !reflect.DeepEqual(after.Pending[0].Goal, &other) {
				t.Fatalf("expected only the other Task and its Goal at rank 1, got %+v", after.Pending)
			}
			wantActivity := closedAt.Format(time.RFC3339)
			if operation == "archive-settled-task" {
				wantActivity = queuedAt.Format(time.RFC3339)
			}
			basis := registeredQueueBasis(t, f)
			if got := RegisteredEpicActivityTimes(basis.Registry)["epic"]; got == nil || *got != wantActivity {
				t.Errorf("Epic activity after %s = %v, want %s", operation, activityTimeText(got), wantActivity)
			}
			events := basis.Registry.TaskQueueEvents
			if got := events[len(events)-1].RecordedAtUTC; got != closedAt.Format(time.RFC3339) {
				t.Errorf("queue event recorded at %s, want %s", got, closedAt)
			}
			queues := readRegisteredQueueFixture(f, basis).Queues
			if len(queues) != 1 || len(queues[0].Pending) != 1 || queues[0].Revision != after.Revision {
				t.Fatalf("registered queue after %s = %+v", operation, queues)
			}
			if got := activityTimeText(queues[0].SinceUTC); got != wantActivity {
				t.Errorf("queue since after %s = %s, want %s", operation, got, wantActivity)
			}
			if got := queues[0].Pending[0].SinceUTC; got == nil || *got != wantActivity {
				t.Errorf("pending since after %s = %v, want %s", operation, activityTimeText(got), wantActivity)
			}
			if err := closeTask(true); err != nil {
				t.Fatal(err)
			}
			if got := readQueue(); !reflect.DeepEqual(after.Pending, got.Pending) || after.Revision != got.Revision {
				t.Fatalf("repeat changed queue: %+v", got)
			}
		})
	}
}

func activityTimeText(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
