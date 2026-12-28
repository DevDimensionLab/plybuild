package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type choiceLog struct {
	Kind    string                   `json:"kind"`
	Project string                   `json:"project"`
	Entries []agentchoice.Entry      `json:"entries"`
	Invalid []agentchoice.InvalidLog `json:"invalid"`
}

func readChoiceLog(t *testing.T, cwd string, args ...string) choiceLog {
	t.Helper()
	c := newAgentChooseCommand((&agentFakes{}).readers(t), workspace.SystemDependenciesAt(cwd))
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs(append([]string{"log", "--format", "json"}, args...))
	err := c.Execute()
	var log choiceLog
	if err != nil || json.Unmarshal(out.Bytes(), &log) != nil || log.Kind != "PlyAgentChoiceLog@1" {
		t.Fatalf("log %s %v", out.String(), err)
	}
	return log
}

func TestAgentChooseIsLoggedInTheProjectOfTheWorkingDirectory(t *testing.T) {
	root := newAssignmentWorkspace(t)
	quotaReportState(t)
	t.Setenv("PLY_ACTOR", "a-plan")
	t.Chdir(filepath.Join(root, "a", "app"))
	if _, _, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "light", "--reason", "rename a test"); err != nil {
		t.Fatal(err)
	}
	log := readChoiceLog(t, root, "--project", "a")
	if log.Project != "a" || len(log.Entries) != 1 || len(log.Invalid) != 0 {
		t.Fatalf("log %+v", log)
	}
	e := log.Entries[0]
	if e.Event != agentchoice.EventChoose || e.By != "a-plan" || e.Level != "light" || e.Reason != "rename a test" || e.Provider != "claude" || e.Model != "claude-sonnet-5-5" || e.Effort != "low" || e.ChoiceReason == "" || e.At == "" {
		t.Fatalf("entry %+v", e)
	}
	if len(e.Quota) != 2 || e.Quota[0].Provider != "codex" || *e.Quota[0].RemainingPercent != 40 || e.Quota[0].CapacityPerDay == nil || !e.Quota[1].Selectable {
		t.Fatalf("quota %+v", e.Quota)
	}
	out, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "log", "--project", "a")
	if err != nil || !regexp.MustCompile(` choose ch_[0-9a-f]{12} claude claude-sonnet-5-5 low level light by a-plan: rename a test\n`).MatchString(out) {
		t.Fatalf("text %q %v", out, err)
	}
	if log := readChoiceLog(t, root, "--project", "a", "--name", "someone-else"); len(log.Entries) != 0 {
		t.Fatalf("name filter %+v", log)
	}
}

// PLAN-394: each provider of a logged choice has the reserve its capacity
// counted, written as null when none was.
func TestAgentChooseLogsTheCountedReservePerProvider(t *testing.T) {
	root := newAssignmentWorkspace(t)
	quotaReportState(t)
	t.Chdir(filepath.Join(root, "a", "app"))
	reserve, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: agentNow.Add(48 * time.Hour)}, agentNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "light", "--reason", "r"); err != nil {
		t.Fatal(err)
	}
	e := readChoiceLog(t, root, "--project", "a").Entries[0]
	if len(e.Quota) != 2 || e.Quota[0].CountedReserve == nil || *e.Quota[0].CountedReserve != reserve || e.Quota[1].CountedReserve != nil {
		t.Fatalf("quota %+v", e.Quota)
	}
	raw, err := os.ReadFile(filepath.Join(root, "a", "data", "agent-choice", agentNow.Format("2006-01-02")+".jsonl"))
	if err != nil || !strings.Contains(string(raw), `"provider":"claude","remaining_percent":60,`) || !strings.Contains(string(raw), `"counted_reserve":null}`) {
		t.Fatalf("log line %s %v", raw, err)
	}
}

func TestAgentChooseLogFailureNeverStopsTheChoice(t *testing.T) {
	root := newAssignmentWorkspace(t)
	quotaReportState(t)
	// A file where the log directory should be.
	if err := os.MkdirAll(filepath.Join(root, "a", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "data", "agent-choice"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(root, "a", "app"))
	out, stderr, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "standard", "--reason", "r", "--format", "json")
	if err != nil || !strings.Contains(out, `"level": "standard"`) || !strings.Contains(stderr, "warning: the agent choice was not logged") {
		t.Fatalf("choice %s %s %v", out, stderr, err)
	}
	// Outside any Project the choice is made and the warning says so.
	t.Chdir(root)
	if _, stderr, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "standard", "--reason", "r"); err != nil || !strings.Contains(stderr, "warning: the agent choice was not logged") {
		t.Fatalf("outside %s %v", stderr, err)
	}
}

func TestAgentStartLogsTheChoiceAndARepeatedResumeNothing(t *testing.T) {
	root, d, h := planAgentFixture(t)
	t.Setenv("PLY_ACTOR", "owner")
	d.quota = goalQuota(40, 60).readers(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, _ := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	h.agents = append(h.agents, herdrAgent("claude", "s1", "w1:p2", "w1:t2", ""))
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
	// The receipt is finished: the resume starts nothing.
	if _, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume"); err != nil {
		t.Fatal(err)
	}
	log := readChoiceLog(t, root, "--project", "a", "--name", "planner")
	if len(log.Entries) != 1 {
		t.Fatalf("log %+v", log)
	}
	start := log.Entries[0]
	if start.Event != agentchoice.EventAgentStart || start.By != "owner" || start.Target != "planner" || start.Level != "expert" || start.Provider != "claude" || start.Model != "claude-fable-5-2" || start.Effort != "high" || len(start.Quota) != 2 {
		t.Fatalf("start %+v", start)
	}
	// The log says where the start spent its time.
	for _, step := range []string{"quota", "prepare", "total"} {
		if seconds, found := start.Seconds[step]; !found || seconds < 0 || seconds > start.Seconds["total"] {
			t.Errorf("seconds %s: %v in %v", step, seconds, start.Seconds)
		}
	}
}

func TestAResumeThatSendsThePromptIsLoggedWithoutANewChoice(t *testing.T) {
	root, d, h := planAgentFixture(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, _ := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	marker := filepath.Join(filepath.Dir(binary.Path), "fail-start")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err == nil {
		t.Fatal("expected fake start failure")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	h.agents = append(h.agents, herdrAgent("claude", "s1", "w1:p2", "w1:t2", ""))
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume"); err != nil {
		t.Fatal(err)
	}
	entries := readChoiceLog(t, root, "--project", "a").Entries
	if len(entries) != 1 || entries[0].ChoiceReason != "continue the existing agent" || entries[0].Model != "claude-fable-5-2" || entries[0].Quota != nil {
		t.Fatalf("entries %+v", entries)
	}
}

func TestATabStartIsLoggedWhenTheAgentStartedThoughRegistrationFailed(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
	d.start = func(context.Context, agentstart.StartInput) (agentstart.Receipt, error) {
		state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
		if err != nil {
			t.Fatal(err)
		}
		// The register cannot be written after the agent has started.
		if err := os.RemoveAll(filepath.Join(state, "agents")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "agents"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		return agentstart.Receipt{Reached: agentstart.ReachedPromptSubmitted, Session: "s1", Pane: "w1:p2", StartID: startIDForTest}, nil
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err == nil {
		t.Fatal("expected a registration failure")
	}
	if entries := readChoiceLog(t, root, "--project", "a").Entries; len(entries) != 1 || entries[0].Target != "planner" {
		t.Fatalf("entries %+v", entries)
	}
}

func TestAgentStartHereLogsBeforeTheAgentReplacesPly(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("PLY_ACTOR", "")
	var logged int
	d.here = func(string, string, string, string, string, string, []string) error {
		logged = len(readChoiceLog(t, root, "--project", "a").Entries)
		return nil
	}
	t.Chdir(filepath.Join(root, "a", "app"))
	if _, err := runPlanAgent(t, d); err != nil {
		t.Fatal(err)
	}
	if logged != 1 {
		t.Fatalf("entries before exec %d", logged)
	}
	if e := readChoiceLog(t, root, "--project", "a").Entries[0]; e.By != "unknown" || e.Target != "planner" {
		t.Fatalf("entry %+v", e)
	}
}

func TestAgentCheckAndPrintPromptLogNothing(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	for _, mode := range []string{"--check", "--print-prompt"} {
		if _, err := runPlanAgent(t, d, "planner", "--project", "a", mode); err != nil {
			t.Fatal(err)
		}
	}
	if log := readChoiceLog(t, root, "--project", "a"); len(log.Entries) != 0 {
		t.Fatalf("logged %+v", log)
	}
}

func TestGoalStartLogsTheExecutorWithoutALevel(t *testing.T) {
	d, _, worktree, _, _ := goalStartFixture(t)
	fakeHerdrOnPath(t)
	// The second apply finds the finished receipt and starts nothing.
	for range 2 {
		if _, err := applyGoalStart(t, d, "1"); err != nil {
			t.Fatal(err)
		}
	}
	// The fixture's Project example has the workspace root as its wrapper.
	entries, invalid, err := agentchoice.Read(filepath.Join(filepath.Dir(worktree), "data", "agent-choice"), "")
	if err != nil || len(invalid) != 0 || len(entries) != 1 {
		t.Fatalf("log %+v %+v %v", entries, invalid, err)
	}
	e := entries[0]
	if e.Event != agentchoice.EventGoalStart || e.By != "planner" || e.Target != "moved" || e.Level != "" || e.Provider != "codex" || e.Model != "gpt-6-astra" || e.Effort != "high" || len(e.Quota) != 2 {
		t.Fatalf("entry %+v", e)
	}
}

func TestAgentChooseLogNeedsAProject(t *testing.T) {
	newAssignmentWorkspace(t)
	if _, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "log"); err == nil {
		t.Fatal("log outside a Project")
	}
}

func TestAgentAssignmentLogsTheStartInItsProject(t *testing.T) {
	root := createAssignmentWorkspace(t)
	t.Setenv("PLY_ACTOR", "a-plan")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logged := -1
	fail := true
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		logged = len(readChoiceLog(t, root, "--project", "a").Entries)
		if fail {
			return agentlaunch.Result{State: "launch_failed"}, errors.New("no agent")
		}
		return agentlaunch.Result{State: "agent_observed"}, nil
	}, func() time.Time { return registerNow }, herdrWith())
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err == nil || len(readChoiceLog(t, root, "--project", "a").Entries) != 0 {
		t.Fatalf("a failed start is logged: %v", err)
	}
	fail = false
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	entries := readChoiceLog(t, root, "--project", "a").Entries
	if logged != 0 || len(entries) != 1 || entries[0].At != registerNow.UTC().Format(time.RFC3339) || entries[0].Event != agentchoice.EventAssignmentStart || entries[0].By != "a-plan" || entries[0].Target != "ASSIGNMENT-7" || entries[0].Provider != "claude" {
		t.Fatalf("logged %d before the start, entries %+v", logged, entries)
	}
}

func TestAgentChooseLogsInTheProjectGiven(t *testing.T) {
	root := newAssignmentWorkspace(t)
	quotaReportState(t)
	if _, stderr, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "standard", "--reason", "r", "--project", "b"); err != nil || stderr != "" {
		t.Fatalf("choice %s %v", stderr, err)
	}
	if log := readChoiceLog(t, root, "--project", "b"); len(log.Entries) != 1 || log.Entries[0].Level != "standard" {
		t.Fatalf("log %+v", log)
	}
	t.Chdir(filepath.Join(root, "a", "app"))
	if _, stderr, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "--level", "standard", "--reason", "r", "--project", "nope"); err != nil || !strings.Contains(stderr, "warning: the agent choice was not logged") {
		t.Fatalf("unknown project %s %v", stderr, err)
	}
	if log := readChoiceLog(t, root, "--project", "a"); len(log.Entries) != 0 {
		t.Fatalf("logged in the directory's Project %+v", log)
	}
}

func TestAgentChooseWithoutAModelIsLoggedWithItsCode(t *testing.T) {
	root := newAssignmentWorkspace(t)
	quotaReportState(t)
	t.Chdir(filepath.Join(root, "a", "app"))
	for _, args := range [][]string{{}, {"--author-provider", "codex", "--author-model", "gpt-6.2-astra"}} {
		if _, _, err := runAgent(t, goalQuota(0, 0), append([]string{"agent", "choose", "--level", "expert", "--reason", "big change"}, args...)...); err == nil {
			t.Fatal("chose with no quota")
		}
	}
	entries := readChoiceLog(t, root, "--project", "a").Entries
	if len(entries) != 2 || entries[0].Code != "no_provider" || entries[1].Code != "no_reviewer" || entries[0].Model != "" || entries[0].Provider != "" || entries[0].Level != "expert" || entries[0].Reason != "big change" || len(entries[0].Quota) != 2 {
		t.Fatalf("entries %+v", entries)
	}
	out, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "log", "--project", "a")
	if err != nil || !regexp.MustCompile(` choose ch_[0-9a-f]{12} no_provider level expert by `).MatchString(out) {
		t.Fatalf("text %q %v", out, err)
	}
}

func TestAFailedTabStartIsNotLogged(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, _ := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	if err := os.WriteFile(filepath.Join(filepath.Dir(binary.Path), "fail-start"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err == nil {
		t.Fatal("expected fake start failure")
	}
	if log := readChoiceLog(t, root, "--project", "a"); len(log.Entries) != 0 {
		t.Fatalf("logged %+v", log)
	}
}

func TestAFailedGoalStartIsNotLogged(t *testing.T) {
	d, _, worktree, _, _ := goalStartFixture(t)
	log := fakeHerdrOnPath(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "fail-start"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := applyGoalStart(t, d, "1"); err == nil {
		t.Fatal("expected fake start failure")
	}
	entries, _, err := agentchoice.Read(filepath.Join(filepath.Dir(worktree), "data", "agent-choice"), "")
	if err != nil || len(entries) != 0 {
		t.Fatalf("logged %+v %v", entries, err)
	}
}

func TestAgentChooseMarksAReviewInTheLog(t *testing.T) {
	root := newAssignmentWorkspace(t)
	quotaReportState(t)
	t.Chdir(filepath.Join(root, "a", "app"))
	for _, args := range [][]string{{}, {"--author-provider", "codex", "--author-model", "gpt-6.2-astra"}} {
		if _, stderr, err := runAgent(t, goalQuota(40, 60), append([]string{"agent", "choose", "--level", "standard", "--reason", "r"}, args...)...); err != nil {
			t.Fatalf("choice %v: %s %v", args, stderr, err)
		}
	}
	entries := readChoiceLog(t, root, "--project", "a").Entries
	if len(entries) != 2 || entries[0].Review || !entries[1].Review {
		t.Fatalf("entries %+v", entries)
	}
	out, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "log", "--project", "a", "--format", "json")
	if err != nil || strings.Count(out, `"review": true`) != 1 {
		t.Fatalf("json %s %v", out, err)
	}
}
