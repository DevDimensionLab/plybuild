package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func runAgentStatus(t *testing.T, cwd string, args ...string) (string, error) {
	t.Helper()
	return runAgentStatusIn(t, &fakeAgentHerdr{}, cwd, args...)
}

// runAgentStatusIn runs agent-status with herdr as Herdr.
func runAgentStatusIn(t *testing.T, herdr *fakeAgentHerdr, cwd string, args ...string) (string, error) {
	t.Helper()
	stdout, _, err := runAgentStatusWithStderr(t, herdr, cwd, args...)
	return stdout, err
}

func runAgentStatusWithStderr(t *testing.T, herdr *fakeAgentHerdr, cwd string, args ...string) (string, string, error) {
	t.Helper()
	command := newAgentStatusCommand(agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependenciesAt(cwd), herdr: herdr, now: func() time.Time { return registerNow }})
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), stderr.String(), err
}

func askAgentQuestion(t *testing.T, root, project, provider, session string, backlogItems ...string) humaninput.Question {
	t.Helper()
	for _, repo := range []string{"a/app", "a/lib", "b/app"} {
		gitInit(t, filepath.Join(root, repo))
	}
	q, err := humaninput.AskDraft(humaninput.SystemDependencies(), root, humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion,
		PublicationKey: "export-format", ActivityID: "export", ActivityTitle: "Export format",
		ProjectID: project, Provider: provider, SessionID: &session, OriginCWD: filepath.Join(root, project),
		Text: "What format should the export use?", Reason: "The format affects readers.",
		AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{}, BacklogItems: backlogItems,
	})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func breakAgentQuestionInventory(t *testing.T, root, project string) {
	t.Helper()
	work, err := workspace.DefinedProjectWork(root, workspace.ProjectID(project))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(work.HumanInput(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work.HumanInput(), "questions"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAgentStatusChecksWaitingQuestions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, format, project, provider, session, state, warning string
		answered, unreadable                                     bool
	}{
		{name: "missing-text", format: "text", warning: "ply-human-input"},
		{name: "missing-json", warning: "ply-human-input"},
		{name: "waiting", project: "a", provider: "claude", session: "s-1"},
		{name: "other-session", project: "a", provider: "claude", session: "s-2", warning: "ply-human-input"},
		{name: "other-provider", project: "a", provider: "codex", session: "s-1", warning: "ply-human-input"},
		{name: "other-project", project: "b", provider: "claude", session: "s-1", warning: "ply-human-input"},
		{name: "answered", project: "a", provider: "claude", session: "s-1", answered: true, warning: "ply-human-input"},
		{name: "unreadable", unreadable: true, warning: "question inventory is not a private directory"},
		{name: "working", unreadable: true, state: "working"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := createAssignmentWorkspace(t)
			if tt.project != "" {
				q := askAgentQuestion(t, root, tt.project, tt.provider, tt.session)
				if tt.answered {
					d := humaninput.SystemDependencies()
					answer := "JSON"
					p, err := humaninput.PreviewAnswer(d, root, q.QuestionID, "answer-export", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: &answer})
					if err != nil {
						t.Fatal(err)
					}
					if _, err := humaninput.Apply(d, root, p.Request); err != nil {
						t.Fatal(err)
					}
				}
			}
			if tt.unreadable {
				breakAgentQuestionInventory(t, root, "a")
			}
			state, format := tt.state, tt.format
			if state == "" {
				state = "needs_answer"
			}
			if format == "" {
				format = "json"
			}
			out, stderr, err := runAgentStatusWithStderr(t, &fakeAgentHerdr{}, root, "set", "--project", "a", "--actor", "claude:s-1",
				"--pane", "w1:p1", "--state", state, "--for", "30m", "--format", format)
			if err != nil {
				t.Fatal(err)
			}
			if tt.warning == "" {
				if stderr != "" {
					t.Errorf("unexpected stderr: %q", stderr)
				}
			} else if !strings.HasPrefix(stderr, "warning: ") || !strings.Contains(stderr, tt.warning) || strings.Count(stderr, "\n") != 1 {
				t.Errorf("stderr %q, want one warning containing %q", stderr, tt.warning)
			}
			listed, err := runAgentStatus(t, root, "list", "--project", "a", "--format", format)
			if err != nil {
				t.Fatal(err)
			}
			if format == "text" {
				if !strings.HasPrefix(out, "claude:s-1 needs_answer w1:p1 until ") || out != listed {
					t.Fatalf("set stdout %q, saved post %q", out, listed)
				}
				return
			}
			var post struct{ Item agentstatus.Item }
			var saved struct{ Items []agentstatus.Item }
			decodeAssignmentJSON(t, out, &post)
			decodeAssignmentJSON(t, listed, &saved)
			if !reflect.DeepEqual(planKeys(t, out), []string{"kind", "schema_version", "project", "item"}) ||
				post.Item.State != state || post.Item.Actor != "claude:s-1" || !reflect.DeepEqual(saved.Items, []agentstatus.Item{post.Item}) {
				t.Fatalf("set stdout %q, saved post %q", out, listed)
			}
		})
	}
}

func TestAgentStatusSetListClearPerProject(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	set, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:aa24", "--pane", "w7:pCY",
		"--state", "waiting_background", "--ref", "PLAN-36/arch", "--for", "30m", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	if keys := planKeys(t, set); !reflect.DeepEqual(keys, []string{"kind", "schema_version", "project", "item"}) {
		t.Fatalf("set keys %v", keys)
	}
	var readback struct {
		Kind string           `json:"kind"`
		Item agentstatus.Item `json:"item"`
	}
	if err := json.Unmarshal([]byte(set), &readback); err != nil || readback.Kind != "PlyAgentStatusReadback@1" ||
		readback.Item.Actor != "claude:aa24" || readback.Item.Pane != "w7:pCY" || readback.Item.Ref != "PLAN-36/arch" || readback.Item.Expired {
		t.Fatalf("set %s %v", set, err)
	}

	listed, err := runAgentStatus(t, root, "list", "--project", "a", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	if keys := planKeys(t, listed); !reflect.DeepEqual(keys, []string{"kind", "schema_version", "project", "observed_at", "items", "invalid"}) {
		t.Fatalf("list keys %v", keys)
	}
	var list struct {
		Kind  string             `json:"kind"`
		Items []agentstatus.Item `json:"items"`
	}
	if err := json.Unmarshal([]byte(listed), &list); err != nil || list.Kind != "PlyAgentStatusList@1" || len(list.Items) != 1 || list.Items[0] != readback.Item {
		t.Fatalf("list %s %v", listed, err)
	}
	text, err := runAgentStatus(t, root, "list", "--project", "a")
	if err != nil || !strings.Contains(text, "claude:aa24 waiting_background w7:pCY PLAN-36/arch until ") {
		t.Fatalf("text %q %v", text, err)
	}

	other, err := runAgentStatus(t, root, "list", "--project", "b", "--format", "json")
	if err != nil || !strings.Contains(other, `"items": []`) {
		t.Fatalf("other project %s %v", other, err)
	}

	cleared, err := runAgentStatus(t, root, "clear", "--project", "a", "--actor", "claude:aa24", "--format", "json")
	if err != nil || !strings.Contains(cleared, `"removed": true`) {
		t.Fatalf("clear %s %v", cleared, err)
	}
	if listed, _ = runAgentStatus(t, root, "list", "--project", "a", "--format", "json"); !strings.Contains(listed, `"items": []`) {
		t.Fatalf("after clear %s", listed)
	}
}

func TestAgentStatusRefusesInvalidInput(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	root := createAssignmentWorkspace(t)
	for _, args := range [][]string{
		{"set", "--project", "a", "--actor", "claude:a", "--pane", "w1:p1", "--state", "working"},
		{"set", "--project", "a", "--actor", "claude:a", "--pane", "w1:p1", "--state", "working", "--for", "soon"},
		{"set", "--project", "a", "--actor", "claude:a", "--pane", "w1:p1", "--state", "idle", "--for", "1m"},
		{"clear", "--project", "a"},
		{"list", "--project", "a", "--format", "yaml"},
	} {
		_, err := runAgentStatus(t, root, args...)
		var e *agentstatus.Error
		if !errors.As(err, &e) || e.Class != agentstatus.ClassInvalidArguments {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

const (
	raisedHand = "\U0001F64B\u200D\u2642\uFE0F"
	gearEmoji  = "\u2699\uFE0F"
)

// tabFixture registers claude:s-1 with role in Project a from pane w1:p1 of
// the workspace, where Herdr shows it in tab w1:t1 with label. Tab w1:t2 has
// a prefix and no agent.
func tabFixture(t *testing.T, role, label string) (string, *fakeAgentHerdr) {
	t.Helper()
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	putTabAgent(t, registerSession(t, "s-1", ""), cwd, role, "claude:s-1", "w1:p1", registerNow)
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)},
		tabs: []agentwork.Tab{{Workspace: "w1", ID: "w1:t1", Label: label}, {Workspace: "w1", ID: "w1:t2", Label: "🤖 other"}}}
	return root, herdr
}

func putTabAgent(t *testing.T, directory, cwd, role, actor, pane string, at time.Time) {
	t.Helper()
	r := agentregister.Record{Actor: actor, Name: "agent-" + strings.TrimPrefix(actor, "claude:"), Role: role, Project: "a", Provider: "claude", Cwd: cwd,
		StartedBy: agentregister.StartedByAgent, RegisteredPane: pane}
	if _, err := agentregister.Open(directory, func() time.Time { return at }).Put(r); err != nil {
		t.Fatal(err)
	}
}

type agentStatusTabAnswer struct {
	Item agentstatus.Item `json:"item"`
	Tab  *agentTab        `json:"tab"`
}

func setStatusTab(t *testing.T, herdr *fakeAgentHerdr, root, state string) agentStatusTabAnswer {
	t.Helper()
	out, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1",
		"--state", state, "--for", "1h", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var answer agentStatusTabAnswer
	if err := json.Unmarshal([]byte(out), &answer); err != nil || answer.Item.State != state {
		t.Fatalf("set %s %v", out, err)
	}
	return answer
}

// set puts the prefix of the owner's table in front of the tab label and
// keeps the rest of the label, also a name the human chose.
func TestAgentStatusSetPutsThePrefixOfRoleAndStateInFrontOfTheTabLabel(t *testing.T) {
	for _, c := range []struct{ role, state, label, want string }{
		{"developer", "working", "dev", "🤖 dev"},
		{"developer", "done", "🤖 my own name", "✅ my own name"},
		{"developer", "needs_answer", "🤖 dev", "📣 dev"},
		{"developer", "failed", "🤖 dev", "❗ dev"},
		{"developer", "waiting_background", "🤖 dev", "dev"},
		{"planner", "working", "plan", gearEmoji + " plan"},
		{"planner", "waiting_background", gearEmoji + " plan", "📡 plan"},
		{"planner", "needs_answer", "📡 plan", raisedHand + " plan"},
		{"planner", "done", "\U0001F64B\u200D\u2642 plan", "🏁 plan"},
		{"planner", "restart_ready", "🏁 plan", "🚨 plan"},
		{"planner", "failed", "\u2699 plan", "\u203C\uFE0F plan"},
	} {
		t.Run(c.role+" "+c.state, func(t *testing.T) {
			root, herdr := tabFixture(t, c.role, c.label)
			answer := setStatusTab(t, herdr, root, c.state)
			if want := [][2]string{{"w1:t1", c.want}}; !reflect.DeepEqual(herdr.renames, want) {
				t.Fatalf("renames %q, want %q", herdr.renames, want)
			}
			if want := (agentTab{TabID: "w1:t1", Label: c.want, Renamed: true}); answer.Tab == nil || *answer.Tab != want {
				t.Fatalf("tab %+v, want %+v", answer.Tab, want)
			}
		})
	}
}

func TestAgentStatusSetLeavesAnUnchangedLabel(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "🤖 dev")
	answer := setStatusTab(t, herdr, root, "working")
	if len(herdr.renames) != 0 || answer.Tab == nil || *answer.Tab != (agentTab{TabID: "w1:t1", Label: "🤖 dev"}) {
		t.Fatalf("renames %q tab %+v", herdr.renames, answer.Tab)
	}
}

func TestAgentStatusSetDoneKeepsThePrefixOfAWaitingQuestion(t *testing.T) {
	for _, c := range []struct{ role, want string }{
		{"planner", raisedHand + " agent"},
		{"developer", "📣 agent"},
	} {
		t.Run(c.role, func(t *testing.T) {
			root, herdr := tabFixture(t, c.role, "agent")
			askAgentQuestion(t, root, "a", "claude", "s-1")
			setStatusTab(t, herdr, root, "working")
			answer := setStatusTab(t, herdr, root, "done")
			if answer.Tab == nil || answer.Tab.Label != c.want || answer.Tab.Renamed {
				t.Fatalf("tab %+v, want unchanged %q", answer.Tab, c.want)
			}
		})
	}
}

func TestAgentStatusSetWhenAnotherProjectQuestionInventoryIsUnreadableRenamesNothing(t *testing.T) {
	root, herdr := tabFixture(t, "planner", "plan")
	breakAgentQuestionInventory(t, root, "b")
	answer := setStatusTab(t, herdr, root, "done")
	if len(herdr.renames) != 0 || answer.Tab == nil || !strings.Contains(answer.Tab.Error, "workflow-input b") {
		t.Fatalf("tab %+v renames %q", answer.Tab, herdr.renames)
	}
}

// Without a valid post a planner is idle (🌱) and a developer has no prefix.
func TestAgentStatusClearLeavesThePrefixOfNoPost(t *testing.T) {
	for _, c := range []struct{ role, label, want string }{
		{"developer", "✅ dev", "dev"},
		{"planner", gearEmoji + " plan", "🌱 plan"},
	} {
		t.Run(c.role, func(t *testing.T) {
			root, herdr := tabFixture(t, c.role, c.label)
			out, err := runAgentStatusIn(t, herdr, root, "clear", "--project", "a", "--actor", "claude:s-1", "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			var answer struct {
				Tab *agentTab `json:"tab"`
			}
			if err := json.Unmarshal([]byte(out), &answer); err != nil || answer.Tab == nil || *answer.Tab != (agentTab{TabID: "w1:t1", Label: c.want, Renamed: true}) {
				t.Fatalf("clear %s %v", out, err)
			}
		})
	}
}

// A tab with more than one registered agent shown in it gets no prefix.
func TestAgentStatusSetRemovesThePrefixOfATabWithTwoRegisteredAgents(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "🤖 pair")
	putTabAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-2", "w1:p2", registerNow)
	herdr.agents = append(herdr.agents, herdrAgent("claude", "s-2", "w1:p2", "w1:t1", root))
	setStatusTab(t, herdr, root, "working")
	if want := [][2]string{{"w1:t1", "pair"}}; !reflect.DeepEqual(herdr.renames, want) {
		t.Fatalf("renames %q, want %q", herdr.renames, want)
	}
}

// An agent Herdr does not show is not renamed, and one Ply has no post of is
// never looked up.
func TestAgentStatusSetOutsideHerdrRenamesNothing(t *testing.T) {
	t.Run("registered outside Herdr", func(t *testing.T) {
		root, herdr := tabFixture(t, "developer", "dev")
		putTabAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-1", "", registerNow)
		herdr.agents = nil
		if answer := setStatusTab(t, herdr, root, "working"); answer.Tab != nil || len(herdr.renames) != 0 {
			t.Fatalf("tab %+v renames %q", answer.Tab, herdr.renames)
		}
	})
	t.Run("not registered", func(t *testing.T) {
		root := newAssignmentWorkspace(t)
		registerSession(t, "s-1", "")
		herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", root)},
			tabs: []agentwork.Tab{{ID: "w1:t1", Label: "🤖 dev"}}}
		if answer := setStatusTab(t, herdr, root, "working"); answer.Tab != nil || herdr.reads != 0 || len(herdr.renames) != 0 {
			t.Fatalf("tab %+v reads %d renames %q", answer.Tab, herdr.reads, herdr.renames)
		}
	})
}

// A failed rename is reported in the answer and never stops the post.
func TestAgentStatusSetReportsAFailedRenameAndKeepsThePost(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "dev")
	herdr.renameErr = errors.New("herdr_response_invalid")
	answer := setStatusTab(t, herdr, root, "working")
	if answer.Tab == nil || *answer.Tab != (agentTab{TabID: "w1:t1", Label: "dev", Error: "herdr_response_invalid"}) {
		t.Fatalf("tab %+v", answer.Tab)
	}
	text, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "done", "--for", "1h")
	if err != nil || !strings.Contains(text, "claude:s-1 done w1:p1 until ") || !strings.Contains(text, "tab w1:t1 not renamed: herdr_response_invalid\n") {
		t.Fatalf("text %q %v", text, err)
	}
	listed, err := runAgentStatus(t, root, "list", "--project", "a", "--format", "json")
	if err != nil || !strings.Contains(listed, `"state": "done"`) {
		t.Fatalf("list %s %v", listed, err)
	}
}

// When Herdr keeps an older session in the pane the agent registered from,
// the agent's tab is the tab of that pane.
func TestAgentStatusSetFindsTheTabWhereHerdrShowsAnOlderSession(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "dev")
	putTabAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-old", "w1:p1", registerNow.Add(-time.Hour))
	herdr.agents = []agentwork.Observation{herdrAgent("claude", "s-old", "w1:p1", "w1:t1", root)}
	setStatusTab(t, herdr, root, "working")
	if want := [][2]string{{"w1:t1", "🤖 dev"}}; !reflect.DeepEqual(herdr.renames, want) {
		t.Fatalf("renames %q, want %q", herdr.renames, want)
	}
}

// restart_ready is a planner's state: set refuses it for an agent registered
// with another role and writes no post.
func TestAgentStatusSetRefusesRestartReadyForAnotherRole(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "dev")
	_, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1",
		"--state", "restart_ready", "--for", "1h")
	var e *agentstatus.Error
	if !errors.As(err, &e) || e.Class != agentstatus.ClassInvalidArguments || !strings.Contains(e.Detail, "restart_ready is only for role planner") {
		t.Fatalf("error %v", err)
	}
	listed, err := runAgentStatus(t, root, "list", "--project", "a", "--format", "json")
	if err != nil || !strings.Contains(listed, `"items": []`) || len(herdr.renames) != 0 {
		t.Fatalf("list %s %v renames %q", listed, err, herdr.renames)
	}
}

func registerDirectory() string { return filepath.Join(os.Getenv("XDG_STATE_HOME"), "ply", "agents") }

// A post registered without a pane, such as one from before registered_pane,
// is synced where Herdr shows its session (review P2-1).
func TestAgentStatusSetSyncsAPostWithoutRegisteredPane(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "dev")
	putTabAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-1", "", registerNow)
	if answer := setStatusTab(t, herdr, root, "working"); answer.Tab == nil || *answer.Tab != (agentTab{TabID: "w1:t1", Label: "🤖 dev", Renamed: true}) {
		t.Fatalf("tab %+v", answer.Tab)
	}
}

// A post whose directory is in another workspace is not known here, also
// when that workspace has a Project with the same ID (review P2-2).
func TestAgentStatusSetInAnotherWorkspaceLeavesTheTab(t *testing.T) {
	root, herdr := tabFixture(t, "planner", gearEmoji+" plan")
	other := newAssignmentWorkspace(t)
	answer := setStatusTab(t, herdr, other, "done")
	if len(herdr.renames) != 0 || answer.Tab == nil || *answer.Tab != (agentTab{TabID: "w1:t1", Label: gearEmoji + " plan"}) {
		t.Fatalf("tab %+v renames %q", answer.Tab, herdr.renames)
	}
	if answer := setStatusTab(t, herdr, root, "done"); answer.Tab == nil || answer.Tab.Label != "🏁 plan" {
		t.Fatalf("own workspace %+v", answer.Tab)
	}
}

// An agent that is gone from a pane Herdr still has loses its prefix, and
// the prefix of a tab without a registered pane stays (review P2-3).
func TestAgentStatusSetRemovesThePrefixOfAPaneWhoseAgentIsGone(t *testing.T) {
	root, herdr := tabFixture(t, "planner", gearEmoji+" plan")
	herdr.agents = nil
	herdr.panes = []agentwork.Pane{{ID: "w1:p1", Tab: "w1:t1"}, {ID: "w1:p2", Tab: "w1:t2"}}
	if answer := setStatusTab(t, herdr, root, "working"); answer.Tab == nil || *answer.Tab != (agentTab{TabID: "w1:t1", Label: "plan", Renamed: true}) {
		t.Fatalf("tab %+v", answer.Tab)
	}
	if want := [][2]string{{"w1:t1", "plan"}}; !reflect.DeepEqual(herdr.renames, want) {
		t.Fatalf("renames %q, want %q", herdr.renames, want)
	}
}

// With a status file that cannot be read, a state is not known: no rename
// (review P3-1).
func TestAgentStatusSetWithAnInvalidStatusFileRenamesNothing(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "dev")
	writeInvalidStatusFile(t, root)
	answer := setStatusTab(t, herdr, root, "working")
	if len(herdr.renames) != 0 || answer.Tab == nil || answer.Tab.Error == "" {
		t.Fatalf("tab %+v renames %q", answer.Tab, herdr.renames)
	}
}

// writeInvalidStatusFile puts a file that cannot be read among the status
// posts of Project a.
func writeInvalidStatusFile(t *testing.T, root string) {
	t.Helper()
	t.Chdir(root)
	project, err := resolveAgentStatusProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	directory, err := project.Data().AgentStatus()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// With a register file that cannot be read, which agents a tab has is not
// known: set renames nothing and says why (P3-1).
func TestAgentStatusSetWithAnInvalidRegisterFileRenamesNothing(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "dev")
	if err := os.WriteFile(filepath.Join(registerDirectory(), "broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	answer := setStatusTab(t, herdr, root, "working")
	if len(herdr.renames) != 0 || answer.Tab == nil || *answer.Tab != (agentTab{Error: "agent_register_invalid_files"}) {
		t.Fatalf("tab %+v renames %q", answer.Tab, herdr.renames)
	}
}

// gatedHerdr holds the first tab read until gate is closed.
type gatedHerdr struct {
	*fakeAgentHerdr
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
}

func (g *gatedHerdr) Tabs() ([]agentwork.Tab, error) {
	first := false
	g.once.Do(func() { first = true })
	if first {
		close(g.entered)
		<-g.gate
	}
	return g.fakeAgentHerdr.Tabs()
}

// The lock makes reading the post, reading the label and renaming one step:
// a sync that read an older post cannot rename after one that read the newer.
func TestAgentTabSyncsOneAtATime(t *testing.T) {
	root, fake := tabFixture(t, "developer", "dev")
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "working", "--for", "1h"); err != nil {
		t.Fatal(err)
	}
	herdr := &gatedHerdr{fakeAgentHerdr: fake, entered: make(chan struct{}), gate: make(chan struct{})}
	locking := make(chan struct{}, 2)
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: herdr, now: func() time.Time { return registerNow },
		beforeTabLock: func() { locking <- struct{}{} }}
	first, second := make(chan *agentTab, 1), make(chan *agentTab, 1)
	go func() { first <- d.syncAgentTab("claude:s-1", nil) }()
	<-locking
	<-herdr.entered
	project, err := resolveAgentStatusProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	directory, err := project.Data().AgentStatus()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := agentstatus.Open(directory).Set("claude:s-1", "w1:p1", "done", "", time.Hour); err != nil {
		t.Fatal(err)
	}
	go func() { second <- d.syncAgentTab("claude:s-1", nil) }()
	<-locking
	select {
	case tab := <-second:
		t.Fatalf("second sync finished while the first held the lock: %+v", tab)
	case <-time.After(100 * time.Millisecond):
	}
	close(herdr.gate)
	<-first
	<-second
	if want := [][2]string{{"w1:t1", "🤖 dev"}, {"w1:t1", "✅ dev"}}; !reflect.DeepEqual(fake.renames, want) {
		t.Fatalf("renames %q, want %q", fake.renames, want)
	}
}

func TestAgentStatusSetLeavesThePlanOfTheRegisterPost(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	directory := registerSession(t, "s-1", "")
	putTabAgent(t, directory, cwd, "planner", "claude:s-1", "w1:p1", registerNow)
	store := agentregister.Open(directory, func() time.Time { return registerNow })
	plan := agentregister.Plan{Project: "b", ID: "PLAN-2"}
	if _, err := store.SetPlan("claude:s-1", &plan, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "working", "--for", "1h", "--ref", "PLAN-1"); err != nil {
		t.Fatal(err)
	}
	records, _, err := store.List()
	if err != nil || len(records) != 1 || records[0].Plan == nil || *records[0].Plan != plan {
		t.Fatalf("post %+v %v", records, err)
	}
}

func runAgentStatusTurnEnd(t *testing.T, cwd, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newAgentStatusCommand(agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependenciesAt(cwd), herdr: &fakeAgentHerdr{}, now: func() time.Time { return registerNow }})
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(append([]string{"turn-end"}, args...))
	err := command.Execute()
	return stdout.String(), err
}

func TestAgentStatusTurnEndAsksForAReportWhileThePostSaysWorking(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:aa24", "--pane", "w7:pCY",
		"--state", "working", "--ref", "ASSIGNMENT-61", "--for", "4h"); err != nil {
		t.Fatal(err)
	}
	out, err := runAgentStatusTurnEnd(t, root, `{"session_id":"aa24","stop_hook_active":false}`, "--project", "a", "--provider", "claude")
	if err != nil {
		t.Fatal(err)
	}
	var answer struct{ Decision, Reason string }
	if err := json.Unmarshal([]byte(out), &answer); err != nil || answer.Decision != "block" {
		t.Fatalf("answer %q %v", out, err)
	}
	for _, want := range []string{"working", "waiting_background", "needs_answer", "done",
		"ply agent-status set --project a --actor claude:aa24 --pane w7:pCY --state "} {
		if !strings.Contains(answer.Reason, want) {
			t.Errorf("reason %q lacks %q", answer.Reason, want)
		}
	}
}

func TestAgentStatusTurnEndLetsTheTurnEnd(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for actor, state := range map[string]string{"claude:dd01": "done", "claude:ww01": "working", "codex:cc01": "working"} {
		if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", actor, "--pane", "w7:pCY",
			"--state", state, "--for", "4h"); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, cwd, stdin string
		args             []string
	}{
		{"post done", root, `{"session_id":"dd01","stop_hook_active":false}`, []string{"--project", "a"}},
		{"no post", root, `{"session_id":"nn01","stop_hook_active":false}`, []string{"--project", "a"}},
		{"second stop of the turn", root, `{"session_id":"ww01","stop_hook_active":true}`, []string{"--project", "a"}},
		{"post in another Project", root, `{"session_id":"ww01","stop_hook_active":false}`, []string{"--project", "b"}},
		{"no Project", t.TempDir(), `{"session_id":"ww01","stop_hook_active":false}`, nil},
		{"unreadable input", root, `not json`, []string{"--project", "a"}},
		{"no session", root, `{"stop_hook_active":false}`, []string{"--project", "a"}},
		{"working post of another provider", root, `{"session_id":"cc01","stop_hook_active":false}`, []string{"--project", "a"}},
	} {
		out, err := runAgentStatusTurnEnd(t, c.cwd, c.stdin, append(c.args, "--provider", "claude")...)
		if err != nil || out != "" {
			t.Errorf("%s: %q %v", c.name, out, err)
		}
	}
}

func TestAgentStatusTurnEndWithoutRefNamesNoRef(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:nr01", "--pane", "w7:pCY", "--state", "working", "--for", "4h"); err != nil {
		t.Fatal(err)
	}
	out, err := runAgentStatusTurnEnd(t, root, `{"session_id":"nr01","stop_hook_active":false}`, "--project", "a", "--provider", "claude")
	if err != nil || !strings.Contains(out, `"block"`) || strings.Contains(out, "(ref") {
		t.Fatalf("%q %v", out, err)
	}
}

func TestAgentStatusTurnEndRefusesAnotherProvider(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runAgentStatusTurnEnd(t, root, `{"session_id":"x","stop_hook_active":false}`, "--project", "a", "--provider", "codex"); err == nil {
		t.Fatal("codex accepted")
	}
}

func TestAgentStatusTurnEndSkipsTheRootInitializer(t *testing.T) {
	t.Parallel()
	command := newAgentStatusCommand(agentRegisterDependencies{})
	turnEnd, _, err := command.Find([]string{"turn-end"})
	if err != nil || turnEnd.Name() != "turn-end" || turnEnd.PersistentPreRunE == nil || turnEnd.PersistentPreRunE(turnEnd, nil) != nil {
		t.Fatalf("%v %v", turnEnd, err)
	}
}

func TestAgentStatusUsesSessionAndRegisteredPane(t *testing.T) {
	root, herdr := tabFixture(t, "developer", "dev")
	t.Setenv("HERDR_PANE_ID", "w9:p9")
	out, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--state", "working", "--for", "1h", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var answer agentStatusTabAnswer
	decodeAssignmentJSON(t, out, &answer)
	if answer.Item.Actor != "claude:s-1" || answer.Item.Pane != "w1:p1" {
		t.Fatal(out)
	}
	out, err = runAgentStatusIn(t, herdr, root, "clear", "--project", "a")
	if err != nil || !strings.Contains(out, "claude:s-1 removed: true") {
		t.Fatal(out, err)
	}
}

func TestAgentStatusTurnEndInfersClaudeProvider(t *testing.T) {
	root := createAssignmentWorkspace(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "session")
	t.Setenv("CODEX_THREAD_ID", "")
	out, err := runAgentStatusTurnEnd(t, root, `{"session_id":"session"}`, "--project", "a")
	if err != nil || out != "" {
		t.Fatal(out, err)
	}
}

func TestAgentStatusExplicitActorAndPaneOverrideSession(t *testing.T) {
	root, h := tabFixture(t, "developer", "dev")
	t.Setenv("CODEX_THREAD_ID", "ambiguous")
	out, err := runAgentStatusIn(t, h, root, "set", "--project", "a", "--actor", "codex:other", "--pane", "w2:p2", "--state", "done", "--for", "1h", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var result agentStatusTabAnswer
	decodeAssignmentJSON(t, out, &result)
	if result.Item.Actor != "codex:other" || result.Item.Pane != "w2:p2" {
		t.Fatal(out)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if _, err := runAgentStatusIn(t, h, root, "set", "--project", "a", "--state", "done", "--for", "1h"); err == nil || !strings.Contains(err.Error(), "--pane") {
		t.Fatalf("missing registered pane: %v", err)
	}
}
