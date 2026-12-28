package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	baseOID = "1111111111111111111111111111111111111111"
	headOID = "2222222222222222222222222222222222222222"
)

// fakeWorktrees stands in for the Epic adapter in cmd. Create makes a plain
// directory; Inspect answers what the test sets.
type fakeWorktrees struct {
	t          *testing.T
	created    []WorktreeRequest
	pending    map[string]bool
	createErr  error
	noPrompt   bool
	inspection Inspection
	inspectErr error
	onInspect  func(RunWorktree)
	discarded  []RunWorktree
	actors     []string
	knowledge  []Material
	readErr    error
	read       []RunWorktree
}

func (f *fakeWorktrees) Pending(epic string) (bool, error) { return f.pending[epic], nil }

func (f *fakeWorktrees) Create(r WorktreeRequest) (RunWorktree, error) {
	f.created = append(f.created, r)
	id := r.Prefix
	if n := len(f.created); n > 1 {
		id = fmt.Sprintf("%s-%d", r.Prefix, n)
	}
	w := RunWorktree{Epic: id, Repo: r.Repo, Branch: id, Path: filepath.Join(r.Parent, id), BaseRef: r.BaseRef, BaseOID: baseOID}
	if f.createErr != nil {
		return w, f.createErr
	}
	if err := os.Mkdir(w.Path, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if !f.noPrompt {
		if err := os.WriteFile(filepath.Join(w.Path, "prompt.md"), []byte("sweep"), 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	head := baseOID
	w.HeadOID = &head
	f.pending[id] = true
	f.actors = append(f.actors, r.Actor)
	return w, nil
}

func (f *fakeWorktrees) Inspect(w RunWorktree) (Inspection, error) {
	if f.onInspect != nil {
		f.onInspect(w)
	}
	return f.inspection, f.inspectErr
}

func (f *fakeWorktrees) Knowledge(w RunWorktree) ([]Material, error) {
	f.read = append(f.read, w)
	return f.knowledge, f.readErr
}

func (f *fakeWorktrees) Discard(w RunWorktree, actor string) error {
	f.discarded = append(f.discarded, w)
	f.actors = append(f.actors, actor)
	f.pending[w.Epic] = false
	return nil
}

func worktreeFixture(t *testing.T) (Store, Job, *fakeWorktrees) {
	t.Helper()
	store, job := loopFixture(t)
	parent := t.TempDir()
	job.CWD, job.Repo, job.BaseRef, job.WorktreeParent = "", "app", "refs/heads/main", parent
	fake := &fakeWorktrees{t: t, pending: map[string]bool{}, inspection: Inspection{BaseOID: baseOID, HeadOID: headOID, OnBase: true, Clean: true}}
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	installFake(t, t.TempDir(), "claude")
	t.Setenv("PLY_TEST_AGENT_REPLY", receipt)
	return store.WithWorktrees(fake), job, fake
}

func TestWorktreeJobValidation(t *testing.T) {
	store, plain := loopFixture(t)
	good := plain
	good.CWD, good.Repo, good.BaseRef, good.WorktreeParent = "", "app", "refs/heads/main", t.TempDir()
	if err := validateJob(good); err != nil {
		t.Fatalf("valid worktree job: %v", err)
	}
	for name, edit := range map[string]func(*Job){
		"repo alone":              func(j *Job) { j.BaseRef, j.WorktreeParent = "", "" },
		"without base_ref":        func(j *Job) { j.BaseRef = "" },
		"without worktree_parent": func(j *Job) { j.WorktreeParent = "" },
		"with cwd":                func(j *Job) { j.CWD = plain.CWD },
		"short base_ref":          func(j *Job) { j.BaseRef = "main" },
		"tag base_ref":            func(j *Job) { j.BaseRef = "refs/tags/v1" },
		"relative parent":         func(j *Job) { j.WorktreeParent = "loop" },
		"missing parent":          func(j *Job) { j.WorktreeParent = filepath.Join(j.WorktreeParent, "absent") },
		"prompt with ..":          func(j *Job) { j.PromptFile = "../prompt.md" },
		"epic id from digit":      func(j *Job) { j.ID = "1sweep" },
		"epic id with --":         func(j *Job) { j.ID = "nightly--sweep" },
		"epic id ending in -":     func(j *Job) { j.ID = "sweep-" },
	} {
		job := good
		edit(&job)
		_, err := store.Add(job)
		var failure *Error
		if !errors.As(err, &failure) || failure.Code != "job_invalid" {
			t.Errorf("%s: error = %v, want job_invalid", name, err)
		}
	}
	plain.ID = "1sweep" // a job without worktree keeps the old ID rule
	if _, err := store.Add(plain); err != nil {
		t.Fatalf("plain job with digit ID: %v", err)
	}
	stored, err := store.Add(good)
	if err != nil || stored.CWD != "" || stored.Repo != "app" {
		t.Fatalf("add worktree job = %+v, %v", stored, err)
	}
	body, err := json.Marshal(plain)
	var fields map[string]any
	if err == nil {
		err = json.Unmarshal(body, &fields)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"repo", "base_ref", "worktree_parent"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("a job without worktree changed shape: %s", body)
		}
	}
}

func TestWorktreeRunCreatesEpicAndKeepsCommittedWork(t *testing.T) {
	store, job, fake := worktreeFixture(t)
	var duringAgent []Run
	fake.onInspect = func(RunWorktree) {
		var err error
		if duringAgent, err = store.readRuns(job.ID); err != nil {
			t.Fatal(err)
		}
	}
	run, err := store.Run(context.Background(), job.ID, "manual")
	if err != nil || run.Status != OK {
		t.Fatalf("run = %+v, %v", run, err)
	}
	want := job.ID + "-" + run.StartedAt.Local().Format("20060102")
	if len(fake.created) != 1 || fake.created[0] != (WorktreeRequest{Project: "test", Repo: "app", BaseRef: "refs/heads/main", Parent: job.WorktreeParent, Prefix: want, Title: job.Title, Actor: "ply-loop/sweep"}) {
		t.Fatalf("create = %+v", fake.created)
	}
	w := run.Worktree
	if w == nil || w.Epic != want || w.Path != filepath.Join(job.WorktreeParent, want) || w.BaseOID != baseOID || w.HeadOID == nil || *w.HeadOID != headOID || w.Discarded || len(fake.discarded) != 0 {
		t.Fatalf("worktree = %+v, discarded %+v", w, fake.discarded)
	}
	env, err := os.ReadFile(filepath.Join(w.Path, "agent-env"))
	if err != nil || string(env) != run.ID+"\n\nsweep" {
		t.Fatalf("agent did not run in the worktree: %q, %v", env, err)
	}
	if epic, err := os.ReadFile(filepath.Join(w.Path, "agent-epic")); err != nil || string(epic) != want {
		t.Fatalf("PLY_LOOP_EPIC = %q, %v", epic, err)
	}
	if len(duringAgent) != 1 || duringAgent[0].Status != Running || duringAgent[0].Worktree == nil || duringAgent[0].Worktree.Epic != want {
		t.Fatalf("running record before the check = %+v", duringAgent)
	}
	rows, err := store.Runs(job.ID, 1)
	if err != nil || len(rows) != 1 || rows[0].Worktree == nil || *rows[0].Worktree.HeadOID != headOID {
		t.Fatalf("runs = %+v, %v", rows, err)
	}
}

func TestWorktreeRunSkipsWhileEpicAwaitsReview(t *testing.T) {
	store, job, fake := worktreeFixture(t)
	first, err := store.Run(context.Background(), job.ID, "schedule")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestRun(job.ID); err != nil {
		t.Fatal(err)
	}
	skipped, err := store.Run(context.Background(), job.ID, "manual")
	requireCode(t, err, "pending_review")
	if skipped.Status != Skipped || skipped.Worktree != nil || skipped.EndedAt == nil || len(fake.created) != 1 || !strings.Contains(skipped.Error.Description, first.Worktree.Epic) {
		t.Fatalf("skipped = %+v, created %d", skipped, len(fake.created))
	}
	if shown, err := store.Show(job.ID); err != nil || shown.RequestedRunAt != nil {
		t.Fatalf("request not cleared: %+v, %v", shown, err)
	}
	fake.pending[first.Worktree.Epic] = false // integrated or discarded
	next, err := store.Run(context.Background(), job.ID, "schedule")
	if err != nil || len(fake.created) != 2 || next.Worktree.Epic != first.Worktree.Epic+"-2" {
		t.Fatalf("after review = %+v, %v", next, err)
	}
}

// An interrupted run that recorded its worktree also holds the next run back.
func TestWorktreeRunSkipsAfterInterruptedRun(t *testing.T) {
	store, job, fake := worktreeFixture(t)
	head := baseOID
	fake.pending["sweep-20260101"] = true
	abandoned := Run{Kind: RunKind, SchemaVersion: 1, ID: "abandoned", Project: "test", Job: job.ID, Status: Running, Trigger: "schedule",
		Worktree: &RunWorktree{Epic: "sweep-20260101", Repo: "app", Branch: "sweep-20260101", Path: "/x", BaseRef: "refs/heads/main", BaseOID: baseOID, HeadOID: &head}}
	if err := store.writeRun(abandoned); err != nil {
		t.Fatal(err)
	}
	run, err := store.Run(context.Background(), job.ID, "schedule")
	requireCode(t, err, "pending_review")
	if run.Status != Skipped || len(fake.created) != 0 {
		t.Fatalf("run = %+v", run)
	}
	rows, err := store.Runs(job.ID, 2)
	if err != nil || len(rows) != 2 || rows[1].Status != Interrupted {
		t.Fatalf("history = %+v, %v", rows, err)
	}
}

func TestWorktreeRunChecksBaseHeadAndCleanliness(t *testing.T) {
	for _, tc := range []struct {
		name            string
		inspection      Inspection
		inspectionError bool
		agent           string // "", "fail", "invalid" or "timeout"
		code            string
		status          Status
		breach          string
	}{
		{name: "base changed", inspection: Inspection{BaseOID: headOID, HeadOID: headOID, OnBase: true, Clean: true}, code: "base_changed", status: Failed},
		{name: "head not on base", inspection: Inspection{BaseOID: baseOID, HeadOID: headOID, Clean: true}, code: "head_not_on_base", status: Failed},
		{name: "dirty", inspection: Inspection{BaseOID: baseOID, HeadOID: headOID, OnBase: true}, code: "worktree_dirty", status: Failed},
		{name: "first breach wins", inspection: Inspection{BaseOID: headOID, HeadOID: headOID}, code: "base_changed", status: Failed},
		{name: "agent failed", inspection: Inspection{BaseOID: baseOID, HeadOID: headOID, OnBase: true}, agent: "fail", code: "agent_failed", status: Failed, breach: "worktree_dirty"},
		{name: "receipt invalid", inspection: Inspection{BaseOID: baseOID, HeadOID: headOID, Clean: true}, agent: "invalid", code: "result_invalid", status: Failed, breach: "head_not_on_base"},
		{name: "timeout", inspection: Inspection{BaseOID: headOID, HeadOID: headOID, OnBase: true, Clean: true}, agent: "timeout", code: "timeout", status: Timeout, breach: "base_changed"},
		{name: "inspection fails", inspectionError: true, code: "worktree_failed", status: Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, job, fake := worktreeFixture(t)
			fake.inspection = tc.inspection
			if tc.inspectionError {
				fake.inspectErr = errors.New("worktree is gone")
			}
			ctx := context.Background()
			switch tc.agent {
			case "fail":
				t.Setenv("PLY_TEST_AGENT_EXIT", "1")
			case "invalid":
				t.Setenv("PLY_TEST_AGENT_REPLY", "no receipt")
			case "timeout":
				expired, cancel := context.WithCancelCause(ctx)
				cancel(context.DeadlineExceeded) // the deadline has passed; no test waits for it
				ctx = expired
			}
			run, err := store.Run(ctx, job.ID, "schedule")
			requireCode(t, err, tc.code)
			if run.Status != tc.status || run.Worktree == nil || run.Worktree.Discarded || len(fake.discarded) != 0 {
				t.Fatalf("run = %+v", run)
			}
			if tc.breach != "" && !strings.Contains(run.LastMessage, tc.breach) {
				t.Fatalf("last_message %q lacks %s", run.LastMessage, tc.breach)
			}
			if !tc.inspectionError && (run.Worktree.HeadOID == nil || *run.Worktree.HeadOID != tc.inspection.HeadOID) {
				t.Fatalf("head = %v", run.Worktree.HeadOID)
			}
		})
	}
}

// Without a commit the Epic is discarded, also when the agent failed, so it
// does not hold the next run back.
func TestWorktreeRunDiscardsEpicWithoutCommit(t *testing.T) {
	for _, agentFails := range []bool{false, true} {
		t.Run(fmt.Sprint("agent fails ", agentFails), func(t *testing.T) {
			store, job, fake := worktreeFixture(t)
			fake.inspection = Inspection{BaseOID: baseOID, HeadOID: baseOID, OnBase: true, Clean: true}
			if agentFails {
				t.Setenv("PLY_TEST_AGENT_EXIT", "1")
			}
			run, err := store.Run(context.Background(), job.ID, "schedule")
			if agentFails {
				requireCode(t, err, "agent_failed")
			} else if err != nil || run.Status != OK {
				t.Fatalf("run = %+v, %v", run, err)
			}
			if !run.Worktree.Discarded || len(fake.discarded) != 1 || *fake.discarded[0].HeadOID != baseOID || fake.actors[len(fake.actors)-1] != "ply-loop/sweep" {
				t.Fatalf("run = %+v, discarded %+v by %v", run.Worktree, fake.discarded, fake.actors)
			}
			if next, _ := store.Run(context.Background(), job.ID, "schedule"); next.Status == Skipped {
				t.Fatal("discarded Epic held the next run back")
			}
		})
	}
	t.Run("dirty without commit", func(t *testing.T) {
		store, job, fake := worktreeFixture(t)
		fake.inspection = Inspection{BaseOID: baseOID, HeadOID: baseOID, OnBase: true}
		run, err := store.Run(context.Background(), job.ID, "schedule")
		requireCode(t, err, "worktree_dirty")
		if run.Worktree.Discarded || len(fake.discarded) != 0 {
			t.Fatalf("dirty worktree was discarded: %+v", run.Worktree)
		}
	})
}

func TestWorktreeRunCreateFailureStartsNoAgent(t *testing.T) {
	store, job, fake := worktreeFixture(t)
	fake.createErr = errors.New("Inspect epic show --format json; retry the identical create request")
	run, err := store.Run(context.Background(), job.ID, "schedule")
	requireCode(t, err, "worktree_failed")
	if run.Status != Failed || run.Worktree == nil || run.Worktree.HeadOID != nil || !strings.Contains(run.LastMessage, "retry the identical create request") || run.ExitCode != nil {
		t.Fatalf("run = %+v", run)
	}
	if _, err := os.Stat(run.Worktree.Path); !os.IsNotExist(err) {
		t.Fatal("agent ran without a worktree")
	}
	body, err := json.Marshal(run)
	if err != nil || !strings.Contains(string(body), `"head_oid":null`) {
		t.Fatalf("run JSON = %s, %v", body, err)
	}
}

func TestWorktreeRunUnreadablePromptDiscardsEpic(t *testing.T) {
	store, job, fake := worktreeFixture(t)
	fake.noPrompt = true
	run, err := store.Run(context.Background(), job.ID, "schedule")
	requireCode(t, err, "prompt_unreadable")
	if run.Status != Failed || !run.Worktree.Discarded || len(fake.discarded) != 1 || run.ExitCode != nil {
		t.Fatalf("run = %+v", run)
	}
	if _, err := os.Stat(filepath.Join(run.Worktree.Path, "agent-env")); !os.IsNotExist(err) {
		t.Fatal("agent ran without a prompt")
	}
}

func TestRunWithoutWorktreeHasNullWorktree(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	installFake(t, job.CWD, "claude")
	t.Setenv("PLY_TEST_AGENT_REPLY", receipt)
	run, err := store.Run(context.Background(), job.ID, "manual")
	if err != nil || run.Worktree != nil {
		t.Fatalf("run = %+v, %v", run, err)
	}
	body, err := json.Marshal(run)
	if err != nil || !strings.Contains(string(body), `"worktree":null`) {
		t.Fatalf("run JSON = %s, %v", body, err)
	}
	if epic, err := os.ReadFile(filepath.Join(job.CWD, "agent-epic")); err != nil || len(epic) != 0 {
		t.Fatalf("PLY_LOOP_EPIC = %q, %v", epic, err)
	}
}

func TestPendingEpicsSkipsRunningWorktree(t *testing.T) {
	store, job := loopFixture(t)
	job.CWD, job.Repo, job.BaseRef, job.WorktreeParent = "", "app", "refs/heads/main", t.TempDir()
	job.Owner = "plan"
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	lease, err := store.runLock(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	const epic = "sweep-20260101"
	store = store.WithWorktrees(&fakeWorktrees{t: t, pending: map[string]bool{epic: true}})
	run := Run{Kind: RunKind, SchemaVersion: 1, ID: "active", Project: store.project, Job: job.ID,
		Status: Running, Worktree: &RunWorktree{Epic: epic}}
	if err := store.writeRun(run); err != nil {
		t.Fatal(err)
	}
	pending, err := store.PendingEpics(job.Owner)
	if err != nil || len(pending) != 0 {
		t.Fatalf("running worktree reported as pending review: %+v, %v", pending, err)
	}
}

func TestWorktreeRunRecordsTheKnowledgeItCommitted(t *testing.T) {
	store, job, fake := worktreeFixture(t)
	fake.knowledge = []Material{
		{Effect: Created, Kind: KnowledgeMaterial, Project: "test", Repo: "app", ID: "k-new", Path: "knowledge/k-new.md", Commit: headOID},
		{Effect: Changed, Kind: KnowledgeMaterial, Project: "test", Repo: "app", ID: "k-old", Path: "knowledge/k-old.md", Commit: headOID},
	}
	run, err := store.Run(context.Background(), job.ID, "manual")
	if err != nil || run.Status != OK {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if len(fake.read) != 1 || fake.read[0].HeadOID == nil || *fake.read[0].HeadOID != headOID {
		t.Fatalf("knowledge read at %+v", fake.read)
	}
	if !slices.Equal(run.Material, fake.knowledge) {
		t.Fatalf("material %+v", run.Material)
	}
	rows, err := store.Runs(job.ID, 1)
	if err != nil || !slices.Equal(rows[0].Material, fake.knowledge) {
		t.Fatalf("runs = %+v, %v", rows, err)
	}
}

func TestWorktreeRunReadsNoKnowledgeWithoutACleanCommit(t *testing.T) {
	for name, inspection := range map[string]Inspection{
		"no commit": {BaseOID: baseOID, HeadOID: baseOID, OnBase: true, Clean: true},
		"dirty":     {BaseOID: baseOID, HeadOID: headOID, OnBase: true},
	} {
		t.Run(name, func(t *testing.T) {
			store, job, fake := worktreeFixture(t)
			fake.inspection = inspection
			fake.knowledge = []Material{{Effect: Created, Kind: KnowledgeMaterial, Project: "test", ID: "k-new"}}
			run, _ := store.Run(context.Background(), job.ID, "manual")
			if len(fake.read) != 0 || len(run.Material) != 0 {
				t.Fatalf("read %+v, material %+v", fake.read, run.Material)
			}
		})
	}
}

func TestWorktreeRunThatCannotReadItsKnowledgeSaysSoAndStaysOK(t *testing.T) {
	store, job, fake := worktreeFixture(t)
	fake.readErr = errors.New("git diff failed")
	run, err := store.Run(context.Background(), job.ID, "manual")
	if err != nil || run.Status != OK || len(run.Material) != 0 {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if !strings.HasSuffix(run.LastMessage, "material_failed: the knowledge the run committed could not be read: git diff failed") {
		t.Fatalf("last_message %q", run.LastMessage)
	}
}
