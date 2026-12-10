package loop

import (
	"path/filepath"
	"testing"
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
