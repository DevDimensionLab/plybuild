package loop

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestRunsRecoverInterruptedAndSortNewestFirst(t *testing.T) {
	store, job := loopFixture(t)
	now := time.Now().UTC()
	for i, status := range []Status{"ok", "running", "ok"} {
		run := Run{
			Kind: "PlyLoopRun@1", SchemaVersion: 1, ID: []string{"old", "interrupted", "new"}[i], Project: "test",
			Job: job.ID, Status: status, StartedAt: now.Add(time.Duration(i) * time.Second),
		}
		if err := writeJSON(filepath.Join(store.root, "runs", job.ID, run.ID+".json"), run); err != nil {
			t.Fatal(err)
		}
	}
	runs, err := store.Runs("", 2)
	if err != nil || len(runs) != 2 || runs[0].ID != "new" || runs[1].Status != "interrupted" || runs[1].EndedAt == nil {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	runs, err = store.Runs(job.ID, 20)
	if err != nil || len(runs) != 3 || runs[1].Status != "interrupted" {
		t.Fatalf("persisted interruption = %+v, %v", runs, err)
	}
}

// A stored run is read tolerantly: a field a later Ply adds to a count, or an
// effect value it adds, does not stop the history from being read. Only the
// receipt from a job is read strictly.
func TestRunsReadCountsWithFieldsThisPlyDoesNotKnow(t *testing.T) {
	store, job := loopFixture(t)
	stored := `{"kind":"PlyLoopRun@1","schema_version":1,"id":"later","project":"test","job":"` + job.ID + `","status":"ok","started_at":"2026-12-27T10:00:00Z","trigger":"manual",` +
		`"result":{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Nye saker","value":2,"effect":"created","unit":"items"},{"label":"Flyttet","value":1,"effect":"moved"}]}}`
	if err := os.MkdirAll(filepath.Join(store.root, "runs", job.ID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.root, "runs", job.ID, "later.json"), []byte(stored), 0o644); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(job.ID, 1)
	if err != nil || len(runs) != 1 || runs[0].Result == nil {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	want := Counts{{Label: "Nye saker", Value: 2, Effect: Created}, {Label: "Flyttet", Value: 1, Effect: "moved"}}
	if !slices.Equal(runs[0].Result.Counts, want) {
		t.Fatalf("counts = %+v", runs[0].Result.Counts)
	}
}

// Running finds a run by the ID Ply gives the agent in PLY_LOOP_RUN_ID, in
// any job of the Project, only while the run is running and its job's run
// lock is held: a running record left by a runner that died is not a run.
func TestRunningFindsARunningRunByItsIDWhileItsLockIsHeld(t *testing.T) {
	store, job := loopFixture(t)
	running, done := "abcdefghijklmnopqrstuvwxyz", "zyxwvutsrqponmlkjihgfedcba"
	for id, status := range map[string]Status{running: Running, done: OK} {
		run := Run{Kind: RunKind, SchemaVersion: 1, ID: id, Project: "test", Job: job.ID, Status: status, StartedAt: time.Now().UTC()}
		if err := writeJSON(filepath.Join(store.root, "runs", job.ID, id+".json"), run); err != nil {
			t.Fatal(err)
		}
	}
	if run, found, err := store.Running(running); err != nil || found {
		t.Fatalf("left behind without its lock = %+v, %t, %v", run, found, err)
	}
	lease, err := store.runLock(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	run, found, err := store.Running(running)
	if err != nil || !found || run.Job != job.ID || run.ID != running {
		t.Fatalf("running = %+v, %t, %v", run, found, err)
	}
	for _, id := range []string{done, "abcdefghijklmnopqrstuvwxy2", "", "../" + running, "ABCDEFGHIJKLMNOPQRSTUVWXYZ"} {
		if run, found, err := store.Running(id); err != nil || found {
			t.Fatalf("%q = %+v, %t, %v", id, run, found, err)
		}
	}
}

func TestFindGivesARunByItsIDWhateverItsStatus(t *testing.T) {
	store, job := loopFixture(t)
	done := "zyxwvutsrqponmlkjihgfedcba"
	run := Run{Kind: RunKind, SchemaVersion: 1, ID: done, Project: "test", Job: job.ID, Status: OK, StartedAt: time.Now().UTC()}
	if err := writeJSON(filepath.Join(store.root, "runs", job.ID, done+".json"), run); err != nil {
		t.Fatal(err)
	}
	found, ok, err := store.Find(done)
	if err != nil || !ok || found.Job != job.ID || found.Status != OK {
		t.Fatalf("find = %+v, %t, %v", found, ok, err)
	}
	for _, id := range []string{"abcdefghijklmnopqrstuvwxyz", "", "../" + done} {
		if run, ok, err := store.Find(id); err != nil || ok {
			t.Fatalf("%q = %+v, %t, %v", id, run, ok, err)
		}
	}
}

func TestInterruptedWakeEndsSkipStreak(t *testing.T) {
	store, job := loopFixture(t)
	at := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	run := Run{Kind: RunKind, SchemaVersion: 1, ID: "abandoned", Project: "test", Job: job.ID, Status: Running, StartedAt: at.Add(time.Hour), Wake: &WakeState{FirstSkippedAt: &at, ConsecutiveSkips: 2, FlagReasons: []string{"delivery_failed"}}}
	if err := store.writeRun(run); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Runs(job.ID, 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("runs %v, %v", rows, err)
	}
	state := rows[0].Wake
	if rows[0].Status != Interrupted || state.ConsecutiveSkips != 0 || state.FirstSkippedAt != nil || !slices.Equal(state.FlagReasons, []string{"delivery_failed"}) {
		t.Fatalf("recovered %s with %+v", rows[0].Status, state)
	}
}

func TestWakeViewDerivesStreakFromRunHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, _ := loopFixture(t)
		job, err := store.Add(Job{Type: WakeJob, Owner: "plan", ID: "wake", Schedule: "0 * * * *", Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		// Runs written before the wake snapshot was introduced still count.
		first := time.Now().UTC()
		// A wake with no backlog item for the owner ends the streak like a delivery.
		if err := store.writeRun(Run{Kind: RunKind, SchemaVersion: 1, Project: job.Project, Job: job.ID, ID: "idle", Status: Skipped, StartedAt: first, Error: fail("no_backlog_item", "nothing")}); err != nil {
			t.Fatal(err)
		}
		for i, id := range []string{"first", "second"} {
			at := first.Add(time.Minute + time.Duration(i)*15*time.Minute)
			if err := store.writeRun(Run{Kind: RunKind, SchemaVersion: 1, Project: job.Project, Job: job.ID, ID: id, Status: Skipped, StartedAt: at, Error: fail("owner_not_idle", "busy")}); err != nil {
				t.Fatal(err)
			}
		}
		first = first.Add(time.Minute)
		details, err := store.Details(job.ID)
		if err != nil {
			t.Fatal(err)
		}
		state := details.Wake
		if state.ConsecutiveSkips != 2 || state.FirstSkippedAt == nil || !state.FirstSkippedAt.Equal(first) || len(state.FlagReasons) != 0 {
			t.Fatalf("details %+v", state)
		}
	})
}

func TestRemoveEndedBeforeKeepsWhatTheNextRunReads(t *testing.T) {
	store, _ := loopFixture(t)
	cutoff := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	write := func(job, id string, status Status, ended time.Time, worktree bool) {
		t.Helper()
		run := Run{Kind: RunKind, SchemaVersion: 1, ID: id, Project: "test", Job: job, Status: status, StartedAt: ended.Add(-time.Minute), Trigger: "schedule"}
		if status != Running {
			run.EndedAt = &ended
		}
		if worktree {
			run.Worktree = &RunWorktree{Epic: "e"}
		}
		if err := store.writeRun(run); err != nil {
			t.Fatal(err)
		}
	}
	old := cutoff.Add(-time.Nanosecond)
	write("fresh", "expired", OK, old.Add(-time.Hour), false)
	write("fresh", "boundary", Failed, cutoff, false)
	write("fresh", "recent", OK, cutoff.Add(time.Hour), false)
	write("stale", "unknown", Interrupted, old.Add(-4*time.Hour), false)
	write("stale", "oldest", OK, old.Add(-3*time.Hour), false)
	write("stale", "worktree", Failed, old.Add(-2*time.Hour), true)
	write("stale", "lastok", OK, old.Add(-90*time.Minute), false)
	write("stale", "failed", Failed, old.Add(-time.Hour), false)
	write("stale", "running", Running, old.Add(-30*time.Minute), false)
	write("stale", "newest", Skipped, old, false)
	want := map[string][]string{"fresh": {"recent", "boundary"}, "stale": {"newest", "running", "lastok", "worktree", "unknown"}}

	pending := map[string]bool{"unknown": true}
	store = store.WithAgentRetirement(func(id string) error {
		t.Fatalf("retired %s without a known process group", id)
		return nil
	})
	for _, apply := range []bool{false, true} {
		removed, err := store.RemoveEndedBefore(cutoff, apply, pending)
		if err != nil || removed != 3 {
			t.Fatalf("apply %v: removed %d, %v", apply, removed, err)
		}
	}
	for job, ids := range want {
		runs, err := store.readRuns(job)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, run := range runs {
			got = append(got, run.ID)
		}
		if !slices.Equal(got, ids) {
			t.Fatalf("%s kept %v, want %v", job, got, ids)
		}
	}
	if removed, err := store.RemoveEndedBefore(cutoff, true, pending); err != nil || removed != 0 {
		t.Fatalf("second clean removed %d, %v", removed, err)
	}
}

func TestARenewedWakeIsRecordedOnlyWhenItsRequestIsWritten(t *testing.T) {
	store, _ := loopFixture(t)
	job, err := store.Add(Job{Type: WakeJob, Owner: "plan", ID: "wake", Schedule: "0 * * * *", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	store = store.WithWake(func(Job, string, *time.Time) (WakeResult, error) {
		return WakeResult{Skip: OwnerNotIdle, Renew: true}, nil
	}).WithWakeRequestWarning(func(Job, error) {})
	jobs := filepath.Dir(store.jobPath(job.ID))
	if err := os.Chmod(jobs, 0o500); err != nil {
		t.Fatal(err)
	}
	run, err := store.Run(t.Context(), job.ID, "manual")
	if chmodErr := os.Chmod(jobs, 0o700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if run.Status != Skipped || run.Outcome == WakeRenewed {
		t.Fatalf("a run whose request could not be written: %+v, %v", run, err)
	}
	run, _ = store.Run(t.Context(), job.ID, "manual")
	shown, err := store.Show(job.ID)
	if err != nil || run.Outcome != WakeRenewed || shown.RequestedRunAt == nil {
		t.Fatalf("renewed run %+v, job %+v, %v", run, shown, err)
	}
}

func TestOnlyTheRunARenewedWakeRequestedIsLeftOutOfTheStreak(t *testing.T) {
	for _, c := range []struct {
		trigger string
		skips   int
	}{{"manual", 1}, {"schedule", 2}} {
		t.Run(c.trigger, func(t *testing.T) {
			store, _ := loopFixture(t)
			job, err := store.Add(Job{Type: WakeJob, Owner: "plan", ID: "wake", Schedule: "0 * * * *", Enabled: true})
			if err != nil {
				t.Fatal(err)
			}
			renew := true
			store = store.WithWake(func(Job, string, *time.Time) (WakeResult, error) {
				return WakeResult{Skip: OwnerNotIdle, Renew: renew}, nil
			})
			if run, _ := store.Run(t.Context(), job.ID, "manual"); run.Outcome != WakeRenewed || run.Wake.ConsecutiveSkips != 1 {
				t.Fatalf("renewed run %+v", run)
			}
			renew = false
			if run, _ := store.Run(t.Context(), job.ID, c.trigger); run.Wake.ConsecutiveSkips != c.skips {
				t.Fatalf("skips after a renewed run: %+v, want %d", run.Wake, c.skips)
			}
		})
	}
}

func TestWakeJobsGiveTheWakeJobDefinitionsWithoutRunningAnything(t *testing.T) {
	store, sweep := loopFixture(t)
	if _, err := store.Add(sweep); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if _, err := store.Add(Job{Type: WakeJob, Owner: id + "-plan", ID: id, Schedule: "0 * * * *", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := store.WakeJobs()
	ids := []string{}
	for _, job := range jobs {
		ids = append(ids, job.ID+" "+job.Owner)
	}
	if err != nil || !slices.Equal(ids, []string{"first first-plan", "second second-plan"}) {
		t.Fatalf("WakeJobs = %v, %v", ids, err)
	}
}

func TestLastRunReadsOnlyTheRunWrittenLastAndLeavesARunningRecordAsItIs(t *testing.T) {
	store, _ := loopFixture(t)
	if _, err := store.Add(Job{Type: WakeJob, Owner: "plan", ID: "wake", Schedule: "0 * * * *", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if run, err := store.LastRun("wake"); err != nil || run != nil {
		t.Fatalf("LastRun without runs = %+v, %v", run, err)
	}
	dir := filepath.Join(store.root, "runs", "wake")
	written := time.Date(2026, 12, 31, 19, 0, 0, 0, time.UTC)
	write := func(run Run, at time.Time) {
		t.Helper()
		run.Kind, run.SchemaVersion, run.Project, run.Job = RunKind, 1, "test", "wake"
		if err := store.writeRun(run); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(dir, run.ID+".json"), at, at); err != nil {
			t.Fatal(err)
		}
	}
	write(Run{ID: "aaaaaaaaaaaaaaaaaaaaaaaaaa", Status: OK, StartedAt: written}, written)
	write(Run{ID: "bbbbbbbbbbbbbbbbbbbbbbbbbb", Status: Running, StartedAt: written.Add(time.Hour)}, written.Add(time.Hour))
	if err := os.WriteFile(filepath.Join(dir, "cccccccccccccccccccccccccc.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, "cccccccccccccccccccccccccc.json"), written.Add(-time.Hour), written.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	run, err := store.LastRun("wake")
	if err != nil || run == nil || run.ID != "bbbbbbbbbbbbbbbbbbbbbbbbbb" || run.Status != Running {
		t.Fatalf("LastRun = %+v, %v; want the running record written last", run, err)
	}
}
