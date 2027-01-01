package cmd

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// fakeCompactHerdr shows the input field and the states after a prompt.
// When /compact finishes, afterCompact publishes the relay observation.
type fakeCompactHerdr struct {
	agents        []agentwork.Observation
	screen        string
	compactResult int
	clockOffset   time.Duration
	afterCompact  func(int)
	onGet         func()
	onList        func()
	states        []string
	sent          []string
}

func (f *fakeCompactHerdr) List() ([]agentwork.Observation, error) {
	if f.onList != nil {
		f.onList()
	}
	return f.agents, nil
}
func (f *fakeCompactHerdr) Get(i agentwork.Identity) (agentwork.Observation, error) {
	if f.onGet != nil {
		f.onGet()
	}
	for _, a := range f.agents {
		if a.Pane == i.Pane {
			if len(f.sent) > 0 && len(f.states) > 0 {
				a.Status = f.states[0]
				f.states = f.states[1:]
				if a.Status == "done" && f.sent[len(f.sent)-1] == "/compact" && f.afterCompact != nil {
					f.afterCompact(f.compactResult)
				}
			}
			return a, nil
		}
	}
	return agentwork.Observation{}, errors.New("agent_not_found")
}
func (f *fakeCompactHerdr) PaneText(string, int, bool) (string, error) {
	return f.screen, nil
}
func (f *fakeCompactHerdr) Tabs() ([]agentwork.Tab, error) { return nil, nil }
func (f *fakeCompactHerdr) Workspaces() ([]agentwork.Workspace, error) {
	return nil, nil
}
func (f *fakeCompactHerdr) ReportDisplayAgent(string, string, string, time.Duration) error {
	return nil
}
func (f *fakeCompactHerdr) ClearDisplayAgent(string, string) error { return nil }
func (f *fakeCompactHerdr) Panes() ([]agentwork.Pane, error)       { return nil, nil }
func (f *fakeCompactHerdr) Prompt(_ agentwork.Identity, message string) error {
	f.sent = append(f.sent, message)
	return nil
}
func (f *fakeCompactHerdr) PromptUntilWorking(_ agentwork.Identity, message string) error {
	f.sent = append(f.sent, message)
	return nil
}
func (f *fakeCompactHerdr) SendText(string, string) error { panic("unexpected pane text send") }
func (f *fakeCompactHerdr) SendKey(string, string) error  { panic("unexpected pane key send") }

// compactWorld is messageWorld with b-plan at 10% context, which /compact
// takes to 0% after one poll in which it works.
func compactWorld(t *testing.T) (string, *fakeCompactHerdr) {
	t.Helper()
	root, message := messageWorld(t)
	return root, &fakeCompactHerdr{agents: message.agents, screen: messageFieldEmpty, states: []string{"working", "done"}}
}

func runCompact(t *testing.T, herdr *fakeCompactHerdr, cwd string, args ...string) (string, error) {
	t.Helper()
	clock := registerNow.Add(herdr.clockOffset)
	agent := &cobra.Command{Use: "agent"}
	agent.AddCommand(newAgentCompactCommand(agentMessageDependencies{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependenciesAt(cwd), now: func() time.Time { return registerNow }}, herdr: herdr,
		now: func() time.Time { return clock }, sleep: func(d time.Duration) { clock = clock.Add(d) }}))
	agent.SilenceUsage, agent.SilenceErrors = true, true // as RootCmd under ExecuteE
	before := 10
	recordTestClaudeContext(t, messageRecipientID, &before, clock)
	herdr.afterCompact = func(percent int) { recordTestClaudeContext(t, messageRecipientID, &percent, clock) }
	var stdout bytes.Buffer
	agent.SetOut(&stdout)
	agent.SetErr(&bytes.Buffer{})
	agent.SetArgs(args)
	err := agent.Execute()
	return stdout.String(), err
}

type compactLogOutput struct {
	Kind          string
	SchemaVersion int `json:"schema_version"`
	Project       string
	Attempts      []agentmessage.CompactAttempt
	Invalid       []agentmessage.InvalidLog
}

func compactLogJSON(t *testing.T, herdr *fakeCompactHerdr, cwd string, args ...string) compactLogOutput {
	t.Helper()
	out, err := runCompact(t, herdr, cwd, append([]string{"compact", "log", "--format", "json"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	var log compactLogOutput
	if keys := decodeAssignmentJSON(t, out, &log); len(keys) != 5 || log.Kind != "PlyAgentCompactLog@1" || log.SchemaVersion != 1 {
		t.Fatalf("log %s", out)
	}
	return log
}

func TestAgentCompactRunCompactsAndLogsWhoAsked(t *testing.T) {
	root, herdr := compactWorld(t)
	defineWakePlanner(t, root)
	writePlannerOverrides(t, root, "b", `{"b-plan":["wake","compact"]}`)
	out, err := runCompact(t, herdr, root+"/a/app", "compact", "run", "b-plan")
	if err != nil || out != "b-plan compacted context 10% -> 0%\n" {
		t.Fatalf("run %q, %v", out, err)
	}
	if !reflect.DeepEqual(herdr.sent, []string{"/compact"}) {
		t.Fatalf("sent %q", herdr.sent)
	}
	ten, zero := 10, 0
	want := agentmessage.CompactAttempt{At: "2026-12-06T18:00:00Z", FinishedAt: "2026-12-06T18:00:02Z", RequestedBy: "a-plan", Name: "b-plan", Provider: "claude", Session: messageRecipientID,
		Pane: "w1:p2", State: "idle", ContextBefore: &ten, ContextAfter: &zero, Outcome: agentmessage.OutcomeCompacted}
	log := compactLogJSON(t, herdr, root, "--project", "b")
	if log.Project != "b" || !reflect.DeepEqual(log.Attempts, []agentmessage.CompactAttempt{want}) || len(log.Invalid) != 0 {
		t.Fatalf("log %+v", log)
	}
	// Without --project the Project of the current directory is read.
	if log := compactLogJSON(t, herdr, root+"/b/app", "--name", "b-plan"); len(log.Attempts) != 1 {
		t.Fatalf("log of b-plan %+v", log)
	}
	if log := compactLogJSON(t, herdr, root+"/b/app", "--name", "a-plan"); len(log.Attempts) != 0 {
		t.Fatalf("log of a-plan %+v", log)
	}
	out, err = runCompact(t, herdr, root, "compact", "log", "--project", "b")
	if err != nil || out != "2026-12-06T18:00:00Z b-plan compacted context 10% -> 0% by a-plan\n" {
		t.Fatalf("log text %q, %v", out, err)
	}
	// Context that is not lower is no proof; the answer still names it.
	herdr.sent, herdr.states = nil, []string{"working", "done"}
	herdr.clockOffset, herdr.compactResult = time.Minute, 10
	out, err = runCompact(t, herdr, root, "compact", "run", "b-plan", "--format", "json")
	requireAssignmentError(t, err, "agent_not_compacted: b-plan unknown context_not_reduced context 10% -> 10%")
	var ran struct {
		Project    string
		Compaction agentmessage.CompactAttempt
	}
	if decodeAssignmentJSON(t, out, &ran); ran.Project != "b" || ran.Compaction.Outcome != agentmessage.OutcomeUnknown || ran.Compaction.Reason != agentmessage.ReasonContextNotReduced {
		t.Fatalf("run json %q, %v", out, err)
	}
}

func TestAgentCompactRunLeavesStatusUnchanged(t *testing.T) {
	root, herdr := compactWorld(t)
	if _, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", "claude:"+messageRecipientID,
		"--pane", "w1:p2", "--state", "done", "--for", "1h"); err != nil {
		t.Fatal(err)
	}
	before := messageStatusPosts(t, root, "b")
	if len(before) != 1 || before[0].State != "done" {
		t.Fatalf("status before compaction %+v", before)
	}
	if out, err := runCompact(t, herdr, root, "compact", "run", "b-plan"); err != nil || out != "b-plan compacted context 10% -> 0%\n" {
		t.Fatalf("run %q, %v", out, err)
	}
	if after := messageStatusPosts(t, root, "b"); !reflect.DeepEqual(after, before) {
		t.Fatalf("status after compaction %+v, before %+v", after, before)
	}
}

func TestAgentCompactRunRefusesAWorkingAgentAndTextInTheField(t *testing.T) {
	root, herdr := compactWorld(t)
	herdr.agents[0].Status = "working"
	out, err := runCompact(t, herdr, root, "compact", "run", "b-plan")
	requireAssignmentError(t, err, "agent_not_compacted: b-plan not_compacted recipient_working")
	if out != "b-plan not_compacted recipient_working\n" {
		t.Fatalf("out %q", out)
	}
	herdr.agents[0].Status, herdr.screen = "idle", messageFieldTyped
	_, err = runCompact(t, herdr, root, "compact", "run", "b-plan")
	requireAssignmentError(t, err, "agent_not_compacted: b-plan not_compacted input_has_text")
	if len(herdr.sent) != 0 {
		t.Fatalf("sent %q", herdr.sent)
	}
	log := compactLogJSON(t, herdr, root, "--project", "b")
	if len(log.Attempts) != 2 || log.Attempts[0].Reason != agentmessage.ReasonRecipientWorking || log.Attempts[1].Reason != agentmessage.ReasonInputHasText {
		t.Fatalf("log %+v", log)
	}
}

func TestAgentCompactRunFromALoopRunIsRequestedByTheJob(t *testing.T) {
	root, herdr := compactWorld(t)
	writeLoopRun(t, "compact-evening", "running", true)
	t.Setenv("PLY_LOOP_RUN_ID", loopRunID)
	if _, err := runCompact(t, herdr, root, "compact", "run", "b-plan"); err != nil {
		t.Fatal(err)
	}
	log := compactLogJSON(t, herdr, root, "--project", "b")
	if len(log.Attempts) != 1 || log.Attempts[0].RequestedBy != "loop:compact-evening" || log.Attempts[0].LoopRunID != loopRunID {
		t.Fatalf("log %+v", log)
	}
}

func TestAgentCompactRunWithoutAnAgentSessionIsRequestedByTheOwner(t *testing.T) {
	root, herdr := compactWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	if out, err := runCompact(t, herdr, root, "compact", "run", "b-plan"); err != nil || out != "b-plan compacted context 10% -> 0%\n" {
		t.Fatalf("run %q, %v", out, err)
	}
	log := compactLogJSON(t, herdr, root, "--project", "b")
	if len(log.Attempts) != 1 || log.Attempts[0].RequestedBy != "owner" || log.Attempts[0].LoopRunID != "" {
		t.Fatalf("log %+v", log)
	}
	out, err := runCompact(t, herdr, root, "compact", "log", "--project", "b")
	if err != nil || out != "2026-12-06T18:00:00Z b-plan compacted context 10% -> 0% by owner\n" {
		t.Fatalf("log text %q, %v", out, err)
	}
}

func TestAgentCompactRunRefusesAnUnknownRequester(t *testing.T) {
	for name, set := range map[string]func(t *testing.T){
		"loop run not running": func(t *testing.T) {
			writeLoopRun(t, "compact-evening", "ok", true)
			t.Setenv("PLY_LOOP_RUN_ID", loopRunID)
		},
		"loop run left without lock": func(t *testing.T) {
			writeLoopRun(t, "compact-evening", "running", false)
			t.Setenv("PLY_LOOP_RUN_ID", loopRunID)
		},
		"session not registered": func(t *testing.T) { t.Setenv("CLAUDE_CODE_SESSION_ID", "stranger") },
	} {
		t.Run(name, func(t *testing.T) {
			root, herdr := compactWorld(t)
			set(t)
			if _, err := runCompact(t, herdr, root, "compact", "run", "b-plan"); err == nil || len(herdr.sent) != 0 {
				t.Fatalf("err %v, sent %q", err, herdr.sent)
			}
			if log := compactLogJSON(t, herdr, root, "--project", "b"); len(log.Attempts) != 0 {
				t.Fatalf("log %+v", log)
			}
		})
	}
}

func TestAgentCompactRunNeedsARegisteredName(t *testing.T) {
	root, herdr := compactWorld(t)
	_, err := runCompact(t, herdr, root, "compact", "run", "nobody")
	if err == nil || !strings.HasPrefix(err.Error(), agentmessage.ClassRecipientUnknown+": ") || len(herdr.sent) != 0 {
		t.Fatalf("err %v, sent %q", err, herdr.sent)
	}
}

func TestAgentCompactLogRefusesANameThatIsNotAnAgentName(t *testing.T) {
	root, herdr := compactWorld(t)
	_, err := runCompact(t, herdr, root, "compact", "log", "--project", "b", "--name", "../a/data/agent-compact/b-plan")
	if err == nil || !strings.HasPrefix(err.Error(), "assignment_invalid_arguments: ") {
		t.Fatalf("err %v", err)
	}
}
