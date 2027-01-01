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

func TestAgentAssignmentLinksItsChoiceAndRefusesOneItWasNotMadeFrom(t *testing.T) {
	root := newAssignmentWorkspace(t)
	id := chooseInA(t, root)
	chosen := readChoiceLog(t, root, "--project", "a").Entries[0]
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launched := 0
	start := func(choice, provider, model, effort string) (string, string, error) {
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(filepath.Join(root, "a", "app")), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
			launched++
			return agentlaunch.Result{State: "agent_observed"}, nil
		}, func() time.Time { return registerNow }, herdrWith())
		var out, stderr bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&stderr)
		command.SilenceErrors, command.SilenceUsage = true, true
		command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--claude-bin", exe, "--codex-bin", exe, "--herdr-bin", exe,
			"--provider", provider, "--model", model, "--effort", effort, "--choice", choice})
		err := command.Execute()
		return out.String(), stderr.String(), err
	}
	out, stderr, err := start(id, chosen.Provider, chosen.Model, chosen.Effort)
	if err != nil || strings.Contains(stderr, "--choice") || strings.Contains(out, "choice") || launched != 1 {
		t.Fatalf("start %q %q %v", out, stderr, err)
	}
	log := readChoiceLog(t, root, "--project", "a", "--name", "ASSIGNMENT-7")
	if len(log.Entries) != 1 || log.Entries[0].Choice != id || log.Entries[0].Level != "light" || !agentchoice.ValidID(log.Entries[0].ID) {
		t.Fatalf("log %+v", log.Entries)
	}
	other := map[string]string{"claude": "codex", "codex": "claude"}[chosen.Provider]
	for _, c := range []struct {
		name, choice, provider, model, effort, refusal string
	}{
		{"an unknown choice", "ch_000000000000", chosen.Provider, chosen.Model, chosen.Effort, "agent_choice_unknown: --choice ch_000000000000 is not in the agent choice log of Project a"},
		{"a start that is no choice", log.Entries[0].ID, chosen.Provider, chosen.Model, chosen.Effort, "agent_choice_unknown: --choice " + log.Entries[0].ID + " is event assignment_start"},
		{"another provider", id, other, chosen.Model, chosen.Effort, "agent_choice_mismatch"},
		{"another model", id, chosen.Provider, chosen.Model + "-x", chosen.Effort, "agent_choice_mismatch"},
		{"another effort", id, chosen.Provider, chosen.Model, chosen.Effort + "x", "agent_choice_mismatch"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, _, err := start(c.choice, c.provider, c.model, c.effort); err == nil || !strings.Contains(err.Error(), c.refusal) {
				t.Fatalf("refusal %v, want %q", err, c.refusal)
			}
		})
	}
	if launched != 1 {
		t.Fatalf("a refused start opened a tab: %d launches", launched)
	}
	if log := readChoiceLog(t, root, "--project", "a", "--name", "ASSIGNMENT-7"); len(log.Entries) != 1 {
		t.Fatalf("a refused start was logged: %+v", log.Entries)
	}
	// The outcome of the start is shown by the name of the Assignment.
	if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "outcome", log.Entries[0].ID, "--model-fit", "low", "--reason", "missed a case"); err != nil {
		t.Fatal(err)
	}
	// The two clocks of the test put the outcome first.
	log = readChoiceLog(t, root, "--project", "a", "--name", "ASSIGNMENT-7")
	if len(log.Entries) != 2 || log.Entries[0].Event != agentchoice.EventOutcome || log.Entries[1].Outcome == nil || log.Entries[1].Outcome.ModelFit != "low" {
		t.Fatalf("log %+v", log.Entries)
	}
}

func TestGoalStartRefusesAChoiceItWasNotMadeFrom(t *testing.T) {
	d, _, worktree, _, _ := goalStartFixture(t)
	herdrLog := fakeHerdrOnPath(t)
	dir := filepath.Join(filepath.Dir(worktree), "data", "agent-choice")
	for _, e := range []agentchoice.Entry{
		{ID: "ch_00000000000a", At: "2026-12-10T21:00:00Z", Event: agentchoice.EventChoose, By: "planner", Level: "expert", Provider: "codex", Model: "gpt-5.5", Effort: "high"},
		{ID: "ch_00000000000b", At: "2026-12-10T21:00:00Z", Event: agentchoice.EventChoose, By: "planner", Level: "expert", Provider: "codex", Model: "gpt-6-astra", Effort: "medium"},
		{ID: "ch_00000000000c", At: "2026-12-10T21:00:00Z", Event: agentchoice.EventAssignmentStart, By: "planner", Provider: "codex", Model: "gpt-6-astra", Effort: "high"},
	} {
		if err := agentchoice.Append(dir, e); err != nil {
			t.Fatal(err)
		}
	}
	for choice, refusal := range map[string]string{
		"ch_00000000000f": "agent_choice_unknown",
		"ch_00000000000c": "agent_choice_unknown",
		"ch_00000000000a": "agent_choice_mismatch",
		"ch_00000000000b": "agent_choice_mismatch",
	} {
		if _, err := applyGoalStartIn(t, d, "1", "w1", "--choice", choice); err == nil || !strings.Contains(err.Error(), refusal) {
			t.Fatalf("--choice %s: %v, want %s", choice, err, refusal)
		}
	}
	if calls, err := os.ReadFile(herdrLog); err == nil && len(calls) > 0 {
		t.Fatalf("a refused start reached Herdr: %s", calls)
	}
	if entries, _, err := agentchoice.Read(dir, "moved"); err != nil || len(entries) != 0 {
		t.Fatalf("a refused start was logged: %+v %v", entries, err)
	}
}

func TestGoalStartLinksItsChoice(t *testing.T) {
	d, _, worktree, _, _ := goalStartFixture(t)
	fakeHerdrOnPath(t)
	dir := filepath.Join(filepath.Dir(worktree), "data", "agent-choice")
	if err := agentchoice.Append(dir, agentchoice.Entry{ID: "ch_00000000000a", At: "2026-12-10T21:00:00Z", Event: agentchoice.EventChoose, By: "planner", Level: "expert", Provider: "codex", Model: "gpt-6-astra", Effort: "high"}); err != nil {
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
