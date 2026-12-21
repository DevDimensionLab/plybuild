package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// chooseInA makes a choice logged in Project a and returns its choice_id.
func chooseInA(t *testing.T, root string) string {
	t.Helper()
	quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("PLY_ACTOR", "a-plan")
	t.Chdir(filepath.Join(root, "a", "app"))
	out, _, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "light", "--reason", "rename a test", "--format", "json")
	var choice struct {
		ChoiceID string `json:"choice_id"`
		Model    string `json:"model"`
	}
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || !agentchoice.ValidID(choice.ChoiceID) || choice.Model == "" {
		t.Fatalf("choice %s %v", out, err)
	}
	return choice.ChoiceID
}

func TestAgentChooseGivesTheIDOfItsLogEntry(t *testing.T) {
	root := newAssignmentWorkspace(t)
	id := chooseInA(t, root)
	if log := readChoiceLog(t, root, "--project", "a"); len(log.Entries) != 1 || log.Entries[0].ID != id {
		t.Fatalf("log %+v", log)
	}
	out, _, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "light", "--reason", "r")
	if err != nil || !strings.Contains(out, "choice_id ch_") {
		t.Fatalf("text %q %v", out, err)
	}
	// A choice that was not logged has no id to give.
	t.Chdir(root)
	out, stderr, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "light", "--reason", "r", "--format", "json")
	if err != nil || strings.Contains(out, "choice_id") || !strings.Contains(stderr, "not logged") {
		t.Fatalf("unlogged %s %s %v", out, stderr, err)
	}
}

func TestOutcomesOnAChoiceStayAndTheLatestHolds(t *testing.T) {
	root := newAssignmentWorkspace(t)
	id := chooseInA(t, root)
	if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", id, "--level-fit", "high", "--model-fit", "ok", "--reason", "a rename needed less"); err != nil {
		t.Fatal(err)
	}
	out, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", id, "--level-fit", "ok", "--reason", "on second thought", "--evidence", "ASSIGNMENT-7")
	if err != nil || !strings.HasPrefix(out, "outcome ch_") || !strings.Contains(out, " on "+id) {
		t.Fatalf("outcome %q %v", out, err)
	}
	log := readChoiceLog(t, root, "--project", "a")
	if len(log.Entries) != 3 || log.Entries[1].Event != agentchoice.EventOutcome || log.Entries[1].Ref != id || log.Entries[1].By != "a-plan" || log.Entries[2].Evidence != "ASSIGNMENT-7" {
		t.Fatalf("entries %+v", log.Entries)
	}
	if o := log.Entries[0].Outcome; o == nil || o.LevelFit != "ok" || o.ModelFit != "" || o.Reason != "on second thought" {
		t.Fatalf("outcome %+v", o)
	}
	text, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "log", "--project", "a")
	if err != nil || !strings.Contains(text, " choose "+id+" claude ") || !strings.Contains(text, "\n  outcome level_fit ok by a-plan: on second thought (evidence ASSIGNMENT-7)\n") || strings.Count(text, "\n") != 2 {
		t.Fatalf("text %q %v", text, err)
	}
}

func TestAnOutcomeNeedsAKnownEntryAFitAndOneLine(t *testing.T) {
	root := newAssignmentWorkspace(t)
	id := chooseInA(t, root)
	for _, args := range [][]string{
		{"ch_000000000000", "--level-fit", "ok", "--reason", "r"},
		{id, "--reason", "r"},
		{id, "--level-fit", "fine", "--reason", "r"},
		{id, "--model-fit", "ok", "--reason", "two\nlines"},
		{id, "--model-fit", "ok"},
	} {
		if _, _, err := runAgent(t, &agentFakes{}, append([]string{"agent", "choose", "outcome"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	// An outcome is not an entry to judge.
	if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", id, "--level-fit", "ok", "--reason", "r"); err != nil {
		t.Fatal(err)
	}
	outcome := readChoiceLog(t, root, "--project", "a").Entries[1].ID
	if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", outcome, "--level-fit", "ok", "--reason", "r"); err == nil {
		t.Fatal("judged an outcome")
	}
	if log := readChoiceLog(t, root, "--project", "a"); len(log.Entries) != 2 {
		t.Fatalf("entries %+v", log.Entries)
	}
}

func TestAnOutcomeThatCannotBeWrittenFails(t *testing.T) {
	root := newAssignmentWorkspace(t)
	t.Chdir(filepath.Join(root, "a", "app"))
	dir := filepath.Join(root, "a", "data", "agent-choice")
	// The choice is in an earlier day; the file of the outcome's day cannot be appended to.
	if err := agentchoice.Append(dir, agentchoice.Entry{ID: "ch_00000000000a", At: "2026-12-01T10:00:00Z", Event: agentchoice.EventChoose, By: "p", Level: "light"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, agentNow.UTC().Format(time.DateOnly)+".jsonl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", "ch_00000000000a", "--level-fit", "ok", "--reason", "r"); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("an unwritten outcome: %v", err)
	}
}

func TestAgentAssignmentLinksItsChoiceAndWarnsOfAnUnknownOne(t *testing.T) {
	root := newAssignmentWorkspace(t)
	id := chooseInA(t, root)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func(choice string) (string, string) {
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(filepath.Join(root, "a", "app")), systemAbsoluteStateDirectory, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
			return agentlaunch.Result{State: "agent_observed"}, nil
		}, func() time.Time { return registerNow }, herdrWith())
		var out, stderr bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&stderr)
		command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe, "--choice", choice})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String(), stderr.String()
	}
	out, stderr := start(id)
	if strings.Contains(stderr, "--choice") || strings.Contains(out, "choice") {
		t.Fatalf("start %q %q", out, stderr)
	}
	if _, stderr := start("ch_000000000000"); !strings.Contains(stderr, "warning: --choice ch_000000000000 is not in the agent choice log") {
		t.Fatalf("unknown %q", stderr)
	}
	log := readChoiceLog(t, root, "--project", "a", "--name", "ASSIGNMENT-7")
	if len(log.Entries) != 2 || log.Entries[0].Choice != id || log.Entries[0].Level != "light" || log.Entries[1].Choice != "ch_000000000000" || log.Entries[1].Level != "" || !agentchoice.ValidID(log.Entries[0].ID) {
		t.Fatalf("log %+v", log.Entries)
	}
	// The outcome of the start is shown by the name of the Assignment.
	if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", log.Entries[0].ID, "--model-fit", "low", "--reason", "missed a case"); err != nil {
		t.Fatal(err)
	}
	// The id of a start is in the log but is not a choice.
	if _, stderr := start(log.Entries[0].ID); !strings.Contains(stderr, "warning: --choice "+log.Entries[0].ID+" is not a choice of ply agent choose but event assignment_start") {
		t.Fatalf("start as choice %q", stderr)
	}
	// The two clocks of the test put the outcome first.
	log = readChoiceLog(t, root, "--project", "a", "--name", "ASSIGNMENT-7")
	if len(log.Entries) != 4 || log.Entries[0].Event != agentchoice.EventOutcome || log.Entries[1].Outcome == nil || log.Entries[1].Outcome.ModelFit != "low" {
		t.Fatalf("log %+v", log.Entries)
	}
}

func TestGoalStartLinksItsChoice(t *testing.T) {
	d, _, worktree, _, _ := goalStartFixture(t)
	fakeHerdrOnPath(t)
	dir := filepath.Join(filepath.Dir(worktree), "data", "agent-choice")
	if err := agentchoice.Append(dir, agentchoice.Entry{ID: "ch_00000000000a", At: "2026-12-10T21:00:00Z", Event: agentchoice.EventChoose, By: "planner", Level: "expert"}); err != nil {
		t.Fatal(err)
	}
	receipt, err := applyGoalStartIn(t, d, "1", "w1", "--choice", "ch_00000000000a")
	if err != nil || receipt.Reached == "" {
		t.Fatalf("start %+v %v", receipt, err)
	}
	entries, _, err := agentchoice.Read(dir, "moved")
	if err != nil || len(entries) != 1 || entries[0].Choice != "ch_00000000000a" || entries[0].Level != "expert" || !agentchoice.ValidID(entries[0].ID) {
		t.Fatalf("log %+v %v", entries, err)
	}
}

func TestAgentChooseLogSummaryCountsTheLatestOutcomes(t *testing.T) {
	root := newAssignmentWorkspace(t)
	id := chooseInA(t, root)
	for _, fit := range []string{"high", "ok"} {
		if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", id, "--level-fit", fit, "--model-fit", "ok", "--reason", "r"); err != nil {
			t.Fatal(err)
		}
	}
	out, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "log", "--project", "a", "--summary", "--format", "json")
	var log struct {
		Kind          string               `json:"kind"`
		SchemaVersion int                  `json:"schema_version"`
		Entries       []agentchoice.Entry  `json:"entries"`
		Summary       *agentchoice.Summary `json:"summary"`
	}
	if err != nil || json.Unmarshal([]byte(out), &log) != nil || log.Kind != agentchoice.Kind || log.SchemaVersion != 1 || len(log.Entries) != 3 || log.Summary == nil {
		t.Fatalf("log %s %v", out, err)
	}
	if log.Summary.Levels["light"] != (agentchoice.FitCount{OK: 1}) || log.Summary.Models["claude-sonnet-5-5"] != (agentchoice.FitCount{OK: 1}) {
		t.Fatalf("summary %+v", log.Summary)
	}
	text, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "log", "--project", "a", "--summary")
	if err != nil || !strings.HasSuffix(text, "summary level light: low 0 ok 1 high 0\nsummary model claude-sonnet-5-5: low 0 ok 1 high 0\n") {
		t.Fatalf("text %q %v", text, err)
	}
	// Without --summary the JSON has none.
	if out, _, _ := runAgent(t, &agentFakes{}, "agent", "choose", "log", "--project", "a", "--format", "json"); strings.Contains(out, `"summary"`) {
		t.Fatalf("summary without the flag %s", out)
	}
}
