package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/filelock"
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

// displayFixture registers claude:s-1 (name agent-s-1) with role in Project a
// from pane w1:p1 of the workspace, where Herdr shows it.
func displayFixture(t *testing.T, role string) (string, *fakeAgentHerdr) {
	t.Helper()
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	putDisplayAgent(t, registerSession(t, "s-1", ""), cwd, role, "claude:s-1", "w1:p1", registerNow)
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)},
		tabs: []agentwork.Tab{{Workspace: "w1", ID: "w1:t1", Label: "my tab"}}}
	return root, herdr
}

func putDisplayAgent(t *testing.T, directory, cwd, role, actor, pane string, at time.Time) {
	t.Helper()
	r := agentregister.Record{Actor: actor, Name: "agent-" + strings.TrimPrefix(actor, "claude:"), Role: role, Project: "a", Provider: "claude", Cwd: cwd,
		StartedBy: agentregister.StartedByAgent, RegisteredPane: pane}
	if _, err := agentregister.Open(directory, func() time.Time { return at }).Put(r); err != nil {
		t.Fatal(err)
	}
}

type agentStatusDisplayAnswer struct {
	Item    agentstatus.Item `json:"item"`
	Display *agentDisplay    `json:"display"`
}

func setStatusDisplay(t *testing.T, herdr *fakeAgentHerdr, root, state string) agentStatusDisplayAnswer {
	t.Helper()
	out, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1",
		"--state", state, "--for", "1h", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var answer agentStatusDisplayAnswer
	if err := json.Unmarshal([]byte(out), &answer); err != nil || answer.Item.State != state {
		t.Fatalf("set %s %v", out, err)
	}
	return answer
}

// untilExpiry is the time from the test clock to when item expires.
func untilExpiry(t *testing.T, item agentstatus.Item) time.Duration {
	t.Helper()
	expires, err := time.Parse(time.RFC3339, item.ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	return expires.Sub(registerNow)
}

// set shows the emoji of the owner's table and the agent's name as Herdr's
// display agent of its pane, until the post expires; a state without emoji
// clears Ply's display. The tab label is never touched.
func TestAgentStatusSetShowsTheEmojiOfRoleAndStateAsTheDisplayAgent(t *testing.T) {
	for _, c := range []struct{ role, state, want string }{
		{"developer", "working", "🤖 agent-s-1"},
		{"developer", "done", "✅ agent-s-1"},
		{"developer", "needs_answer", "📣 agent-s-1"},
		{"developer", "failed", "❗ agent-s-1"},
		{"developer", "waiting_background", ""},
		{"planner", "working", gearEmoji + " agent-s-1"},
		{"planner", "waiting_background", "📡 agent-s-1"},
		{"planner", "needs_answer", raisedHand + " agent-s-1"},
		{"planner", "done", "🏁 agent-s-1"},
		{"planner", "restart_ready", "🚨 agent-s-1"},
		{"planner", "failed", "\u203C\uFE0F agent-s-1"},
	} {
		t.Run(c.role+" "+c.state, func(t *testing.T) {
			root, herdr := displayFixture(t, c.role)
			answer := setStatusDisplay(t, herdr, root, c.state)
			want := displayCall{Pane: "w1:p1", Provider: "claude", Cleared: true}
			wantAnswer := agentDisplay{Pane: "w1:p1", Cleared: true}
			if c.want != "" {
				ttl := untilExpiry(t, answer.Item)
				want = displayCall{Pane: "w1:p1", Provider: "claude", Text: c.want, TTL: ttl}
				wantAnswer = agentDisplay{Pane: "w1:p1", Text: c.want, TTLMs: ttl.Milliseconds()}
			}
			if !reflect.DeepEqual(herdr.displays, []displayCall{want}) {
				t.Fatalf("displays %+v, want %+v", herdr.displays, want)
			}
			if answer.Display == nil || *answer.Display != wantAnswer {
				t.Fatalf("display %+v, want %+v", answer.Display, wantAnswer)
			}
		})
	}
}

// A waiting question shows needs_answer without a time limit, whatever the
// post says.
func TestAgentStatusSetDoneKeepsTheEmojiOfAWaitingQuestion(t *testing.T) {
	for _, c := range []struct{ role, want string }{
		{"planner", raisedHand + " agent-s-1"},
		{"developer", "📣 agent-s-1"},
	} {
		t.Run(c.role, func(t *testing.T) {
			root, herdr := displayFixture(t, c.role)
			askAgentQuestion(t, root, "a", "claude", "s-1")
			answer := setStatusDisplay(t, herdr, root, "done")
			if want := []displayCall{{Pane: "w1:p1", Provider: "claude", Text: c.want}}; !reflect.DeepEqual(herdr.displays, want) {
				t.Fatalf("displays %+v, want %+v", herdr.displays, want)
			}
			if answer.Display == nil || answer.Display.TTLMs != 0 {
				t.Fatalf("display %+v", answer.Display)
			}
		})
	}
}

// A question event shows needs_answer while the question waits, and the
// emoji of the post once it is answered.
func TestQuestionEventsShowAndEndNeedsAnswer(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	setStatusDisplay(t, herdr, root, "working")
	herdr.displays = nil
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: herdr, now: func() time.Time { return registerNow }}
	question := askAgentQuestion(t, root, "a", "claude", "s-1")
	d.displayQuestion(io.Discard, root, question)
	answer := "JSON"
	inputs := humaninput.SystemDependencies()
	preview, err := humaninput.PreviewAnswer(inputs, root, question.QuestionID, "answer-display", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: &answer})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := humaninput.Apply(inputs, root, preview.Request); err != nil {
		t.Fatal(err)
	}
	d.displayQuestion(io.Discard, root, question)
	if len(herdr.displays) != 2 || herdr.displays[0] != (displayCall{Pane: "w1:p1", Provider: "claude", Text: "📣 agent-s-1"}) ||
		herdr.displays[1].Text != "🤖 agent-s-1" || herdr.displays[1].TTL <= 0 {
		t.Fatalf("displays %+v", herdr.displays)
	}
}

func TestAgentStatusSetWhenAnotherProjectQuestionInventoryIsUnreadableReportsNothing(t *testing.T) {
	root, herdr := displayFixture(t, "planner")
	breakAgentQuestionInventory(t, root, "b")
	answer := setStatusDisplay(t, herdr, root, "done")
	if len(herdr.displays) != 0 || answer.Display == nil || !strings.Contains(answer.Display.Error, "workflow-input b") {
		t.Fatalf("display %+v displays %+v", answer.Display, herdr.displays)
	}
}

// Without a valid post a planner is idle (🌱) without a time limit, and a
// developer has no emoji, so Ply's display is cleared.
func TestAgentStatusClearShowsTheEmojiOfNoPost(t *testing.T) {
	for _, c := range []struct {
		role string
		want displayCall
	}{
		{"developer", displayCall{Pane: "w1:p1", Provider: "claude", Cleared: true}},
		{"planner", displayCall{Pane: "w1:p1", Provider: "claude", Text: "🌱 agent-s-1"}},
	} {
		t.Run(c.role, func(t *testing.T) {
			root, herdr := displayFixture(t, c.role)
			if _, err := runAgentStatusIn(t, herdr, root, "clear", "--project", "a", "--actor", "claude:s-1", "--format", "json"); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(herdr.displays, []displayCall{c.want}) {
				t.Fatalf("displays %+v, want %+v", herdr.displays, c.want)
			}
		})
	}
}

// An agent without a pane is not reported, and one Ply has no post of is
// never looked up.
func TestAgentStatusSetOutsideHerdrReportsNothing(t *testing.T) {
	t.Run("registered outside Herdr", func(t *testing.T) {
		root, herdr := displayFixture(t, "developer")
		putDisplayAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-1", "", registerNow)
		herdr.agents = nil
		if answer := setStatusDisplay(t, herdr, root, "working"); answer.Display != nil || len(herdr.displays) != 0 {
			t.Fatalf("display %+v displays %+v", answer.Display, herdr.displays)
		}
	})
	t.Run("not registered", func(t *testing.T) {
		root := newAssignmentWorkspace(t)
		registerSession(t, "s-1", "")
		herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", root)}}
		if answer := setStatusDisplay(t, herdr, root, "working"); answer.Display != nil || herdr.reads != 0 || len(herdr.displays) != 0 {
			t.Fatalf("display %+v reads %d displays %+v", answer.Display, herdr.reads, herdr.displays)
		}
	})
}

// A failed report is in the answer and never stops the post.
func TestAgentStatusSetReportsAFailedDisplayAndKeepsThePost(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	herdr.displayErr = errors.New("herdr_source_unavailable")
	answer := setStatusDisplay(t, herdr, root, "working")
	if answer.Display == nil || answer.Display.Error != "herdr_source_unavailable" || answer.Display.Pane != "w1:p1" {
		t.Fatalf("display %+v", answer.Display)
	}
	text, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "done", "--for", "1h")
	if err != nil || !strings.Contains(text, "claude:s-1 done w1:p1 until ") || !strings.Contains(text, "display of pane w1:p1 not set: herdr_source_unavailable\n") {
		t.Fatalf("text %q %v", text, err)
	}
	listed, err := runAgentStatus(t, root, "list", "--project", "a", "--format", "json")
	if err != nil || !strings.Contains(listed, `"state": "done"`) {
		t.Fatalf("list %s %v", listed, err)
	}
}

// When Herdr keeps an older session in the pane the agent registered from,
// the agent's pane is still that pane.
func TestAgentStatusSetReportsToTheRegisteredPaneWhereHerdrShowsAnOlderSession(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	putDisplayAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-old", "w1:p1", registerNow.Add(-time.Hour))
	herdr.agents = []agentwork.Observation{herdrAgent("claude", "s-old", "w1:p1", "w1:t1", root)}
	setStatusDisplay(t, herdr, root, "working")
	if len(herdr.displays) != 1 || herdr.displays[0].Pane != "w1:p1" || herdr.displays[0].Text != "🤖 agent-s-1" {
		t.Fatalf("displays %+v", herdr.displays)
	}
}

// An event of a session the register no longer binds to the pane, because a
// newer post took it, reports nothing there, also while Herdr still shows the
// older session.
func TestAgentStatusSetOfASupersededSessionReportsNothing(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	putDisplayAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-old", "w1:p1", registerNow.Add(-time.Hour))
	herdr.agents = []agentwork.Observation{herdrAgent("claude", "s-old", "w1:p1", "w1:t1", root)}
	out, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-old", "--pane", "w1:p1",
		"--state", "done", "--for", "1h", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var answer agentStatusDisplayAnswer
	if err := json.Unmarshal([]byte(out), &answer); err != nil || answer.Display != nil || len(herdr.displays) != 0 {
		t.Fatalf("set %s displays %+v", out, herdr.displays)
	}
}

// restart_ready is a planner's state: set refuses it for an agent registered
// with another role and writes no post.
func TestAgentStatusSetRefusesRestartReadyForAnotherRole(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	_, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1",
		"--state", "restart_ready", "--for", "1h")
	var e *agentstatus.Error
	if !errors.As(err, &e) || e.Class != agentstatus.ClassInvalidArguments || !strings.Contains(e.Detail, "restart_ready is only for role planner") {
		t.Fatalf("error %v", err)
	}
	listed, err := runAgentStatus(t, root, "list", "--project", "a", "--format", "json")
	if err != nil || !strings.Contains(listed, `"items": []`) || len(herdr.displays) != 0 {
		t.Fatalf("list %s %v displays %+v", listed, err, herdr.displays)
	}
}

func registerDirectory() string { return filepath.Join(os.Getenv("XDG_STATE_HOME"), "ply", "agents") }

// A post registered without a pane, such as one from before registered_pane,
// is reported where Herdr shows its session (review P2-1).
func TestAgentStatusSetReportsAPostWithoutRegisteredPaneWhereHerdrShowsIt(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	putDisplayAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-1", "", registerNow)
	if answer := setStatusDisplay(t, herdr, root, "working"); answer.Display == nil || answer.Display.Pane != "w1:p1" || answer.Display.Text != "🤖 agent-s-1" {
		t.Fatalf("display %+v", answer.Display)
	}
}

// A post whose directory is in another workspace is not known here, also
// when that workspace has a Project with the same ID (review P2-2).
func TestAgentStatusSetInAnotherWorkspaceReportsNothing(t *testing.T) {
	root, herdr := displayFixture(t, "planner")
	other := newAssignmentWorkspace(t)
	if answer := setStatusDisplay(t, herdr, other, "done"); len(herdr.displays) != 0 || answer.Display != nil {
		t.Fatalf("display %+v displays %+v", answer.Display, herdr.displays)
	}
	if answer := setStatusDisplay(t, herdr, root, "done"); answer.Display == nil || answer.Display.Text != "🏁 agent-s-1" {
		t.Fatalf("own workspace %+v", answer.Display)
	}
}

// With a status file that cannot be read, a state is not known: no report
// (review P3-1).
func TestAgentStatusSetWithAnInvalidStatusFileReportsNothing(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	writeInvalidStatusFile(t, root)
	answer := setStatusDisplay(t, herdr, root, "working")
	if len(herdr.displays) != 0 || answer.Display == nil || answer.Display.Error == "" {
		t.Fatalf("display %+v displays %+v", answer.Display, herdr.displays)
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

// With a register file that cannot be read, the agent is not known: set
// reports nothing and says why (P3-1).
func TestAgentStatusSetWithAnInvalidRegisterFileReportsNothing(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	if err := os.WriteFile(filepath.Join(registerDirectory(), "broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	answer := setStatusDisplay(t, herdr, root, "working")
	if len(herdr.displays) != 0 || answer.Display == nil || *answer.Display != (agentDisplay{Error: "agent_register_invalid_files"}) {
		t.Fatalf("display %+v displays %+v", answer.Display, herdr.displays)
	}
}

// lockCheckingHerdr records whether the display lock at path is busy when
// the sync lists Herdr's agents and when it reports.
type lockCheckingHerdr struct {
	*fakeAgentHerdr
	t                        *testing.T
	path                     string
	busyAtList, busyAtReport bool
}

func (h *lockCheckingHerdr) busy() bool {
	lock, err := filelock.Acquire(h.path, filelock.Options{Nonblocking: true})
	if err == nil {
		if err := lock.Release(); err != nil {
			h.t.Fatal(err)
		}
		return false
	}
	if !errors.Is(err, filelock.ErrBusy) {
		h.t.Fatal(err)
	}
	return true
}

func (h *lockCheckingHerdr) List() ([]agentwork.Observation, error) {
	h.busyAtList = h.busy()
	return h.fakeAgentHerdr.List()
}

func (h *lockCheckingHerdr) ReportDisplayAgent(pane, provider, text string, ttl time.Duration) error {
	h.busyAtReport = h.busy()
	return h.fakeAgentHerdr.ReportDisplayAgent(pane, provider, text, ttl)
}

// The sync holds its lock from before it reads the posts until it has
// reported, so a sync that read an older post cannot report after one that
// read the newer: the lock is busy when it lists Herdr's agents and inside the
// report, and free afterwards.
func TestAgentDisplaySyncHoldsTheLockUntilItHasReported(t *testing.T) {
	root, fake := displayFixture(t, "developer")
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "working", "--for", "1h"); err != nil {
		t.Fatal(err)
	}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), now: func() time.Time { return registerNow }}
	state, err := d.state.plyDir()
	if err != nil {
		t.Fatal(err)
	}
	herdr := &lockCheckingHerdr{fakeAgentHerdr: fake, t: t, path: filepath.Join(state, "agent-display.lock")}
	d.herdr = herdr
	if display := d.syncAgentDisplay("claude:s-1", io.Discard); display == nil || display.Text != "🤖 agent-s-1" {
		t.Fatalf("display %+v", display)
	}
	if !herdr.busyAtList || !herdr.busyAtReport || herdr.busy() {
		t.Fatalf("busy at list %t, at report %t, after %t", herdr.busyAtList, herdr.busyAtReport, herdr.busy())
	}
}

func TestAgentStatusSetLeavesThePlanOfTheRegisterPost(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	directory := registerSession(t, "s-1", "")
	putDisplayAgent(t, directory, cwd, "planner", "claude:s-1", "w1:p1", registerNow)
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
	root, herdr := displayFixture(t, "developer")
	t.Setenv("HERDR_PANE_ID", "w9:p9")
	out, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--state", "working", "--for", "1h", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var answer agentStatusDisplayAnswer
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
	root, h := displayFixture(t, "developer")
	t.Setenv("CODEX_THREAD_ID", "ambiguous")
	out, err := runAgentStatusIn(t, h, root, "set", "--project", "a", "--actor", "codex:other", "--pane", "w2:p2", "--state", "done", "--for", "1h", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var result agentStatusDisplayAnswer
	decodeAssignmentJSON(t, out, &result)
	if result.Item.Actor != "codex:other" || result.Item.Pane != "w2:p2" {
		t.Fatal(out)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if _, err := runAgentStatusIn(t, h, root, "set", "--project", "a", "--state", "done", "--for", "1h"); err == nil || !strings.Contains(err.Error(), "--pane") {
		t.Fatalf("missing registered pane: %v", err)
	}
}

func TestAgentDisplayKeepsSuccessfulResultWhenLockReleaseFails(t *testing.T) {
	root, fake := displayFixture(t, "developer")
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "working", "--for", "1h"); err != nil {
		t.Fatal(err)
	}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, herdr: fake, workspace: workspace.SystemDependencies(), now: func() time.Time { return registerNow }}
	d.displayLockOptions.Fail = func(op string) error {
		if op == "lock-close" {
			return errors.New("injected display lock close failure")
		}
		return nil
	}
	for actor, text := range map[string]string{"claude:s-1": "🤖 agent-s-1", "claude:missing": ""} {
		var warning strings.Builder
		display := d.syncAgentDisplayWithWarning(actor, &warning, true)
		switch {
		case text == "" && display != nil:
			t.Fatalf("missing agent gave %+v, want nil", display)
		case text != "" && (display == nil || display.Error != "" || display.Text != text):
			t.Fatalf("display %+v, want %q without error", display, text)
		}
		if got := warning.String(); strings.Count(got, "\n") != 1 || !strings.HasPrefix(got, "warning: ") || !strings.Contains(got, "injected display lock close failure") {
			t.Fatalf("warning %q, want one release warning", got)
		}
	}
}

func TestAgentStatusListOfSeveralProjectsIsTheirSingleListsInTheGivenOrder(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for _, post := range [][]string{
		{"a", "claude:a2", "w1:p2"}, {"a", "claude:a1", "w1:p1"}, {"b", "codex:b1", "w2:p1"},
	} {
		if _, err := runAgentStatus(t, root, "set", "--project", post[0], "--actor", post[1], "--pane", post[2], "--state", "working", "--for", "30m"); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a", "data", "agent-status", "broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "b", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := runAgentStatus(t, root, "list", "--project", "b", "--project", "a", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	if keys := planKeys(t, out); !reflect.DeepEqual(keys, []string{"kind", "schema_version", "projects", "project_outcomes", "observed_at", "items", "invalid"}) {
		t.Fatalf("keys %v", keys)
	}
	order, items := multiProjectRows(t, out, "items")
	_, invalid := multiProjectRows(t, out, "invalid")
	if !reflect.DeepEqual(order, []string{"b", "a"}) {
		t.Fatalf("project order %v in %s", order, out)
	}
	for _, project := range []string{"a", "b"} {
		single, err := runAgentStatus(t, root, "list", "--project", project, "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		if want := singleProjectRows(t, single, "items"); !reflect.DeepEqual(items[project], want) {
			t.Fatalf("%s items %v, want %v", project, items[project], want)
		}
		if want := singleProjectRows(t, single, "invalid"); len(want) != len(invalid[project]) || len(want) > 0 && !reflect.DeepEqual(invalid[project], want) {
			t.Fatalf("%s invalid %v, want %v", project, invalid[project], want)
		}
	}
	if len(invalid["a"]) != 1 {
		t.Fatalf("broken file of a not in invalid: %s", out)
	}
	text, err := runAgentStatus(t, root, "list", "--project", "b", "--project", "a")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "b codex:b1 working w2:p1 until ") || !strings.HasPrefix(lines[1], "a claude:a1 ") ||
		!strings.HasPrefix(lines[2], "a claude:a2 ") || !strings.HasPrefix(lines[3], "a invalid broken.json: ") {
		t.Fatalf("text %q", text)
	}
}

func TestAgentStatusListOfSeveralProjectsReportsAnUnreadableProjectUnderInvalid(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if err := os.MkdirAll(filepath.Join(root, "b", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b", "data", "agent-status"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "codex:fixture", "--pane", "w1:p1", "--state", "working", "--for", "1h"); err != nil {
		t.Fatal(err)
	}
	out, err := runAgentStatus(t, root, "list", "--project", "a", "--project", "b", "--format", "json")
	if err != nil {
		t.Fatalf("list %v", err)
	}
	assertProjectOutcomes(t, out, "items", err)
	_, invalid := multiProjectRows(t, out, "invalid")
	if len(invalid["b"]) != 1 || invalid["b"][0]["file"] != "" || !strings.HasPrefix(invalid["b"][0]["error"].(string), "agent_status_io_error: ") {
		t.Fatalf("list %s", out)
	}
	if _, err := runAgentStatus(t, root, "list", "--project", "a", "--project", "nope"); err == nil {
		t.Fatal("unknown Project accepted")
	}
}

func TestAgentStatusListOfSeveralProjectsRefusesInvalidArguments(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for _, args := range [][]string{{"--format", "yaml"}, {"extra"}} {
		out, err := runAgentStatus(t, root, append([]string{"list", "--project", "a", "--project", "b"}, args...)...)
		var e *agentstatus.Error
		if !errors.As(err, &e) || e.Class != agentstatus.ClassInvalidArguments || out != "" {
			t.Fatalf("%q: %q %v", args, out, err)
		}
	}
}

func TestAgentStatusSetDoneRequestsTheWakeJobOfTheAgent(t *testing.T) {
	root, herdr := displayFixture(t, "planner")
	if out, err := executeLoop(t, `{"id":"wake","type":"wake","owner":"agent-s-1","enabled":true,"schedule":"0 * * * *"}`, "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add wake: %s, %v", out, err)
	}
	for _, state := range []string{"working", "waiting_background", "needs_answer"} {
		if _, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--state", state, "--for", "1h"); err != nil {
			t.Fatal(err)
		}
		assertWakeRequested(t, "a", false)
	}
	if _, err := runAgentStatusIn(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--state", "done", "--for", "1h"); err != nil {
		t.Fatal(err)
	}
	assertWakeRequested(t, "a", true)
}

func TestAgentStatusSetDoneWarnsWhenTheWakeRequestFailsAndKeepsThePost(t *testing.T) {
	root, herdr := displayFixture(t, "planner")
	project, err := resolveAssignmentProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Loop()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "jobs", "wake.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runAgentStatusWithStderr(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--state", "done", "--for", "1h")
	if err != nil || !strings.Contains(stderr, "warning: could not request wake in project a") {
		t.Fatalf("stderr %q, %v", stderr, err)
	}
	out, err := runAgentStatusIn(t, herdr, root, "list", "--project", "a")
	if err != nil || !strings.Contains(out, "done") {
		t.Fatalf("list %q, %v", out, err)
	}
}

func TestAgentStatusSetDoneWarnsWhenThePostOfTheActorIsUnreadable(t *testing.T) {
	root, herdr := displayFixture(t, "planner")
	entries, err := os.ReadDir(registerDirectory())
	if err != nil {
		t.Fatal(err)
	}
	broken := 0
	for _, entry := range entries {
		path := filepath.Join(registerDirectory(), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil || !strings.Contains(string(data), `"claude:s-1"`) {
			continue
		}
		if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		broken++
	}
	if broken != 1 {
		t.Fatalf("broke %d posts", broken)
	}
	_, stderr, err := runAgentStatusWithStderr(t, herdr, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "done", "--for", "1h")
	if err != nil || !strings.Contains(stderr, "warning: could not request wake in project a") {
		t.Fatalf("stderr %q, %v", stderr, err)
	}
	out, err := runAgentStatusIn(t, herdr, root, "list", "--project", "a")
	if err != nil || !strings.Contains(out, "done") {
		t.Fatalf("list %q, %v", out, err)
	}
}
