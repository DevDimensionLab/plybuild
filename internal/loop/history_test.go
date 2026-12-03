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
