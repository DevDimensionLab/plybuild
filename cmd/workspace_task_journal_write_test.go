package cmd

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskjournal"
)

// A waiting step is recorded with flags: its start names the reason, the
// dependency and the next actor, and the help shows how (backlog c961beef).
func TestJournalStepStartRecordsAWait(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	start := []string{"task", "journal", "step", "start", "moved", "--id", "w1", "--kind", "waiting", "--title", "Wait for answer", "--actor", "dev-1"}
	if _, err := runWorkspaceView(t, d, start...); err == nil || !strings.Contains(err.Error(), "--reason, --dependency and --next-actor") {
		t.Fatalf("waiting without its fields: %v", err)
	}
	other := []string{"task", "journal", "step", "start", "moved", "--id", "i1", "--kind", "implementation", "--title", "Implement", "--actor", "dev-1", "--reason", "x"}
	if _, err := runWorkspaceView(t, d, other...); err == nil || !strings.Contains(err.Error(), "only for --kind waiting") {
		t.Fatalf("waiting fields on another kind: %v", err)
	}
	if _, err := runWorkspaceView(t, d, append(start, "--reason", "Storage choice", "--dependency", "user answer", "--next-actor", "planner-a")...); err != nil {
		t.Fatal(err)
	}
	show, err := runWorkspaceView(t, d, "task", "journal", "show", "moved", "--view", "timeline")
	if err != nil || !strings.Contains(show, "waiting: Storage choice; dependency: user answer; next actor: planner-a") {
		t.Fatalf("show %v:\n%s", err, show)
	}
	help, _ := runWorkspaceView(t, d, "task", "journal", "step", "start", "--help")
	for _, want := range []string{"coordination, waiting", "--next-actor"} {
		if !strings.Contains(help, want) {
			t.Fatalf("help lacks %q:\n%s", want, help)
		}
	}
}

func TestJournalStepFinishClosesAWait(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	step := []string{"moved", "--id", "w1", "--title", "Wait for answer", "--actor", "dev-1"}
	start := append([]string{"task", "journal", "step", "start"}, step...)
	if _, err := runWorkspaceView(t, d, append(start, "--kind", "waiting", "--reason", "Storage choice", "--dependency", "user answer", "--next-actor", "planner-a")...); err != nil {
		t.Fatal(err)
	}
	finish := append([]string{"task", "journal", "step", "finish"}, step...)
	if _, err := runWorkspaceView(t, d, append(finish, "--kind", "implementation")...); err == nil || !strings.Contains(err.Error(), "step kind or parent differs") {
		t.Fatalf("finish with mismatched kind: %v", err)
	}
	if _, err := runWorkspaceView(t, d, append(finish, "--kind", "waiting", "--id", "missing")...); err == nil || !strings.Contains(err.Error(), "step requires an existing start") {
		t.Fatalf("finish without a matching ID: %v", err)
	}
	if _, err := runWorkspaceView(t, d, append(finish, "--kind", "waiting")...); err != nil {
		t.Fatalf("finish waiting without metadata or outcome: %v", err)
	}
	out, err := runWorkspaceView(t, d, "task", "journal", "show", "moved", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot taskjournal.Snapshot
	if err := json.Unmarshal([]byte(out), &snapshot); err != nil {
		t.Fatal(err)
	}
	stepIndex := slices.IndexFunc(snapshot.Steps, func(s taskjournal.Step) bool { return s.StepID == "w1" })
	if stepIndex < 0 {
		t.Fatal("snapshot lacks the waiting step")
	}
	wait := snapshot.Steps[stepIndex]
	if wait.Kind != "waiting" || wait.EndEventID == nil || wait.Waiting == nil || wait.Waiting.NextActor != "planner-a" {
		t.Fatalf("waiting step not closed with original metadata: %+v", wait)
	}
	endIndex := slices.IndexFunc(snapshot.Events, func(e taskjournal.Event) bool { return e.EventID == *wait.EndEventID })
	if endIndex < 0 {
		t.Fatal("snapshot lacks the finish event")
	}
	var recordedFinish taskjournal.EventInput
	if err := json.Unmarshal(snapshot.Events[endIndex].Data, &recordedFinish); err != nil {
		t.Fatal(err)
	}
	if recordedFinish.Waiting == nil || *recordedFinish.Waiting != *wait.Waiting {
		t.Fatalf("stored finish must preserve the waiting metadata for existing readers: %+v", recordedFinish.Waiting)
	}
}
