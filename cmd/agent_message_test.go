package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const (
	messageRule        = "\x1b[0m\x1b[38;2;136;136;136m────────────────────\x1b[0m"
	messageFieldEmpty  = messageRule + "\r\n❯ \r\n" + messageRule
	messageFieldTyped  = messageRule + "\r\n❯ hei verden\r\n" + messageRule
	messageSenderID    = "sender-session"
	messageRecipientID = "recipient-session"
)

// fakeMessageHerdr is Herdr with the recipient's pane: its state, its screen
// and the lines submitted to it.
type fakeMessageHerdr struct {
	fakeAgentHerdr
	screen    string
	afterSend []string
	sent      []string
	promptErr error
	// beforeSend runs before each line is submitted.
	beforeSend func()
	// launch answers the start of an agent in a new tab, which fails without
	// it; launched are the starts asked for.
	launch   func(agentlaunch.Request) (agentlaunch.Result, error)
	launched []agentlaunch.Request
}

func (f *fakeMessageHerdr) Get(i agentwork.Identity) (agentwork.Observation, error) {
	for _, a := range f.agents {
		if a.Pane == i.Pane {
			return a, nil
		}
	}
	return agentwork.Observation{}, errors.New("agent_not_found")
}
func (f *fakeMessageHerdr) PaneText(string, int, bool) (string, error) {
	if len(f.sent) == 0 || len(f.afterSend) == 0 {
		return f.screen, nil
	}
	screen := f.afterSend[0]
	if len(f.afterSend) > 1 {
		f.afterSend = f.afterSend[1:]
	}
	return screen, nil
}
func (f *fakeMessageHerdr) Prompt(_ agentwork.Identity, message string) error {
	f.sent = append(f.sent, message)
	return nil
}
func (f *fakeMessageHerdr) PromptUntilWorking(_ agentwork.Identity, message string) error {
	if f.beforeSend != nil {
		f.beforeSend()
	}
	f.sent = append(f.sent, message)
	return f.promptErr
}
func (f *fakeMessageHerdr) SendText(string, string) error { panic("unexpected pane text send") }
func (f *fakeMessageHerdr) SendKey(string, string) error  { panic("unexpected pane key send") }

// messageWorld is a workspace where this session is registered as a-plan in
// Project a, and b-plan, an idle Claude with an empty field, in Project b.
func messageWorld(t *testing.T) (string, *fakeMessageHerdr) {
	t.Helper()
	root := newAssignmentWorkspace(t)
	registerSession(t, messageSenderID, "")
	registerPost(t, agentregister.Record{Actor: "claude:" + messageSenderID, Name: "a-plan", Project: "a", Repo: "a-app", Cwd: filepath.Join(root, "a", "app")})
	registerPost(t, agentregister.Record{Actor: "claude:" + messageRecipientID, Name: "b-plan", Project: "b", Repo: "b-app", Cwd: filepath.Join(root, "b", "app")})
	recipient := herdrAgent("claude", messageRecipientID, "w1:p2", "w1:t2", root)
	recipient.Status = "idle"
	return root, &fakeMessageHerdr{fakeAgentHerdr: fakeAgentHerdr{agents: []agentwork.Observation{recipient}}, screen: messageFieldEmpty}
}

func registerPost(t *testing.T, r agentregister.Record) {
	t.Helper()
	state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if err != nil {
		t.Fatal(err)
	}
	r.Provider, _, _ = strings.Cut(r.Actor, ":")
	r.Role, r.StartedBy = "planner", agentregister.StartedByAgent
	if r.Cwd == "" {
		r.Cwd = t.TempDir()
	}
	if _, err := agentregister.Open(state+"/agents", func() time.Time { return registerNow }).Put(r); err != nil {
		t.Fatal(err)
	}
}

func runMessage(t *testing.T, herdr *fakeMessageHerdr, cwd, stdin string, args ...string) (string, error) {
	t.Helper()
	out, _, err := runMessageWithStderr(t, herdr, cwd, stdin, args...)
	return out, err
}

func runMessageWithStderr(t *testing.T, herdr *fakeMessageHerdr, cwd, stdin string, args ...string) (string, string, error) {
	t.Helper()
	return runMessageWithInput(t, herdr, cwd, strings.NewReader(stdin), args...)
}

func runMessageWithInput(t *testing.T, herdr *fakeMessageHerdr, cwd string, stdin io.Reader, args ...string) (string, string, error) {
	t.Helper()
	// The message commands and the Assignment commands that show a message.
	command := &cobra.Command{Use: "ply"}
	agent := &cobra.Command{Use: "agent"}
	d := workspace.SystemDependenciesAt(cwd)
	deps := messageDependencies(herdr, d)
	agent.AddCommand(newAgentMessageCommand(deps))
	command.AddCommand(agent, newAssignmentCommand(d, deps.now))
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetIn(stdin)
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), stderr.String(), err
}

// messageDependencies is what the message commands read and write in a test:
// the system workspace, herdr and a clock that only sleep moves.
func messageDependencies(herdr *fakeMessageHerdr, d workspace.Dependencies) agentMessageDependencies {
	register := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: d, herdr: herdr, now: func() time.Time { return registerNow }}
	now := registerNow
	return agentMessageDependencies{
		register: register, herdr: herdr,
		now: func() time.Time { return now }, sleep: func(d time.Duration) { now = now.Add(d) },
		launch: func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
			herdr.launched = append(herdr.launched, in)
			if herdr.launch == nil {
				return agentlaunch.Result{State: "not_started"}, errors.New("the test expects no start")
			}
			return herdr.launch(in)
		},
		trust: systemFolderTrustConfig, executable: func(string) (string, error) { return os.Executable() },
	}
}

func messageStatusPosts(t *testing.T, root, project string) []agentstatus.Item {
	t.Helper()
	out, err := runAgentStatus(t, root, "list", "--project", project, "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var result agentstatus.ListResult
	decodeAssignmentJSON(t, out, &result)
	return result.Items
}

func TestAgentMessageDeliveryUpdatesTheRecipientStatus(t *testing.T) {
	for _, scenario := range []string{"send", "retry", "stale binding", "not delivered", "unknown", "status write failed"} {
		t.Run(scenario, func(t *testing.T) {
			root, herdr := messageWorld(t)
			actor := "claude:" + messageRecipientID
			state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
			if err != nil {
				t.Fatal(err)
			}
			post := agentregister.Record{
				Actor: actor, Name: "b-plan", Project: "b", Repo: "b-app", Role: "planner",
				Provider: "claude", Cwd: filepath.Join(root, "b", "app"),
				RegisteredPane: "w1:p2", StartedBy: agentregister.StartedByAgent,
			}
			if _, err := agentregister.Open(filepath.Join(state, "agents"), func() time.Time { return registerNow }).Put(post); err != nil {
				t.Fatal(err)
			}
			herdr.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "🚨 plan"}}
			if scenario == "stale binding" {
				herdr.agents[0].Session = "previous-session"
				old := post
				old.Actor, old.Name = "claude:previous-session", "old-plan"
				if _, err := agentregister.Open(filepath.Join(state, "agents"), func() time.Time { return registerNow.Add(-time.Minute) }).Put(old); err != nil {
					t.Fatal(err)
				}
			}
			if scenario == "status write failed" {
				brokenStatusSource(t, root, "b")
			} else if _, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", actor,
				"--pane", "w1:p9", "--state", "restart_ready", "--for", "1h"); err != nil {
				t.Fatal(err)
			}
			if scenario == "retry" || scenario == "not delivered" {
				herdr.screen = messageFieldTyped
			}
			if scenario == "unknown" {
				herdr.promptErr = errors.New("working not observed")
			}
			out, stderr, err := runMessageWithStderr(t, herdr, root+"/a/app", "text", "agent", "message", "send", "b-plan", "--title", "T")
			if scenario == "retry" || scenario == "not delivered" || scenario == "unknown" {
				outcome := agentmessage.OutcomeNotDelivered
				if scenario == "unknown" {
					outcome = agentmessage.OutcomeUnknown
				}
				if (err == nil) != (scenario != "unknown") || !strings.Contains(out, "\n"+outcome+" ") || stderr != "" || len(herdr.displays) != 0 {
					t.Fatalf("delivery %q, stderr %q, error %v, displays %+v", out, stderr, err, herdr.displays)
				}
				if posts := messageStatusPosts(t, root, "b"); len(posts) != 1 || posts[0].State != "restart_ready" || posts[0].Pane != "w1:p9" {
					t.Fatalf("status after %s: %+v", outcome, posts)
				}
				if scenario != "retry" {
					return
				}
				herdr.screen = messageFieldEmpty
				out, stderr, err = runMessageWithStderr(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b")
			}
			if err != nil || !strings.HasSuffix(out, "\ndelivered\n") && out != "ASSIGNMENT-1 delivered\n" {
				t.Fatalf("delivery %q, stderr %q, error %v", out, stderr, err)
			}
			if scenario == "status write failed" {
				if !strings.HasPrefix(stderr, "warning: ") || !strings.Contains(stderr, "agent_status_io_error") || len(herdr.displays) != 0 {
					t.Fatalf("stderr %q, displays %+v", stderr, herdr.displays)
				}
				return
			}
			posts := messageStatusPosts(t, root, "b")
			if len(posts) != 1 || posts[0].Actor != actor || posts[0].State != "working" || posts[0].Ref != "ASSIGNMENT-1" || posts[0].Pane != "w1:p2" {
				t.Fatalf("recipient status %+v", posts)
			}
			reported, err := time.Parse(time.RFC3339Nano, posts[0].ReportedAt)
			if err != nil {
				t.Fatal(err)
			}
			if expires, err := time.Parse(time.RFC3339Nano, posts[0].ExpiresAt); err != nil || expires.Sub(reported) != 4*time.Hour {
				t.Fatalf("expiry %s, reported %s, error %v", posts[0].ExpiresAt, reported, err)
			}
			if posts := messageStatusPosts(t, root, "a"); len(posts) != 0 {
				t.Fatalf("sender Project status %+v", posts)
			}
			if stderr != "" || len(herdr.displays) != 1 || herdr.displays[0].Pane != "w1:p2" || herdr.displays[0].Text != gearEmoji+" b-plan" || herdr.displays[0].TTL <= 0 {
				t.Fatalf("stderr %q, displays %+v", stderr, herdr.displays)
			}
		})
	}
}

func requireNoMessages(t *testing.T, herdr *fakeMessageHerdr, root string) {
	t.Helper()
	for _, project := range []string{"a", "b"} {
		out, err := runMessage(t, herdr, root, "", "assignment", "list", "--project", project, "--view", "all")
		if err != nil || out != "" {
			t.Fatalf("list %s: %q, %v", project, out, err)
		}
	}
	if len(herdr.sent) != 0 {
		t.Fatalf("sent %q", herdr.sent)
	}
}

func TestAgentMessageSendStoresInTheRecipientsProjectAndDelivers(t *testing.T) {
	root, herdr := messageWorld(t)
	out, err := runMessage(t, herdr, root+"/a/app", "Kan du se på planen?\n", "agent", "message", "send", "b-plan", "--title", "Spørsmål om plan")
	if err != nil || out != "ASSIGNMENT-1\ndelivered\n" {
		t.Fatalf("add %q, %v", out, err)
	}
	if want := []string{"a-plan: message ASSIGNMENT-1: Spørsmål om plan. Run: ply assignment show ASSIGNMENT-1 --project b"}; !reflect.DeepEqual(herdr.sent, want) {
		t.Fatalf("sent %q", herdr.sent)
	}
	var shown struct {
		Project    string
		Assignment assignment.Assignment
		Delivery   []agentmessage.Attempt
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	decodeAssignmentJSON(t, out, &shown)
	a := shown.Assignment
	if shown.Project != "b" || a.To != "b-plan" || a.From != "a-plan" || !reflect.DeepEqual(a.Repos, []string{"b-app"}) || a.Text != "Kan du se på planen?\n" {
		t.Fatalf("shown %+v", shown)
	}
	if want := []agentmessage.Attempt{{At: "2026-12-06T18:00:00Z", Session: "claude:" + messageRecipientID, Pane: "w1:p2", State: "idle", Outcome: agentmessage.OutcomeDelivered}}; !reflect.DeepEqual(shown.Delivery, want) {
		t.Fatalf("delivery %+v", shown.Delivery)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b")
	if err != nil || !strings.Contains(out, "\nto: b-plan\nfrom: a-plan\n") || !strings.Contains(out, "\ndelivery: 2026-12-06T18:00:00Z delivered\n") {
		t.Fatalf("show %q, %v", out, err)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b")
	if err != nil || !strings.HasSuffix(out, " b-app to:b-plan from:a-plan Spørsmål om plan\n") {
		t.Fatalf("list %q, %v", out, err)
	}
	var listed struct{ Items []assignment.ViewItem }
	out, _ = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--format", "json")
	decodeAssignmentJSON(t, out, &listed)
	if len(listed.Items) != 1 || listed.Items[0].To != "b-plan" || listed.Items[0].From != "a-plan" {
		t.Fatalf("listed %+v", listed)
	}
	// Nothing is stored in the sender's Project.
	if out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "a", "--view", "all"); err != nil || out != "" {
		t.Fatalf("list a %q, %v", out, err)
	}
}

func TestAssignmentShowIncludesLastFieldReadAfterUncertainSubmission(t *testing.T) {
	unreadable := "\x1b[2K"
	emptyScreen := ""
	for _, tc := range []struct {
		name, outcome, reason string
		reads                 []string
		wantScreen            *string
	}{
		{"still typed", agentmessage.OutcomeUnknown, agentmessage.ReasonInputStillHasMessage, []string{messageFieldTyped, messageFieldTyped + "\r\n"}, new(messageFieldTyped + "\r\n")},
		{"unreadable", agentmessage.OutcomeUnknown, agentmessage.ReasonInputUnreadable, []string{messageFieldTyped, unreadable}, &unreadable},
		{"blank read", agentmessage.OutcomeUnknown, agentmessage.ReasonInputUnreadable, []string{emptyScreen}, &emptyScreen},
		{"delivered", agentmessage.OutcomeDelivered, "", []string{messageFieldTyped, messageFieldEmpty}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, herdr := messageWorld(t)
			herdr.afterSend = tc.reads
			out, err := runMessage(t, herdr, root, "Melding", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
			if tc.outcome == agentmessage.OutcomeUnknown {
				requireAssignmentError(t, err, "message_not_delivered: ASSIGNMENT-1 unknown "+tc.reason+"; run ply agent message deliver ASSIGNMENT-1 --project b")
			} else if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(out, "input_screen_ansi") {
				t.Fatal("send printed the recipient's screen")
			}

			out, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b", "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			var shown struct {
				Delivery []struct {
					Outcome         string
					Reason          string
					InputScreenANSI *string `json:"input_screen_ansi"`
				}
			}
			decodeAssignmentJSON(t, out, &shown)
			if len(shown.Delivery) != 1 {
				t.Fatalf("got %d delivery attempts, want 1", len(shown.Delivery))
			}
			attempt := shown.Delivery[0]
			if attempt.Outcome != tc.outcome || attempt.Reason != tc.reason {
				t.Fatalf("got %s %s, want %s %s", attempt.Outcome, attempt.Reason, tc.outcome, tc.reason)
			}
			switch {
			case tc.wantScreen == nil:
				if attempt.InputScreenANSI != nil {
					t.Fatalf("unexpected saved screen %q", *attempt.InputScreenANSI)
				}
			case attempt.InputScreenANSI == nil:
				t.Fatal("the last screen read is missing from the delivery log")
			case *attempt.InputScreenANSI != *tc.wantScreen:
				t.Fatalf("saved screen %q, want %q", *attempt.InputScreenANSI, *tc.wantScreen)
			}
		})
	}
}

func TestAgentMessageSendPrintsTheDeliveryAsJSON(t *testing.T) {
	root, herdr := messageWorld(t)
	out, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var added struct {
		Project    string
		Assignment assignment.Assignment
		Delivery   agentmessage.Result
	}
	decodeAssignmentJSON(t, out, &added)
	if added.Project != "b" || added.Assignment.ID != "ASSIGNMENT-1" || added.Delivery.Outcome != agentmessage.OutcomeDelivered || !added.Delivery.Attempted {
		t.Fatalf("added %+v", added)
	}
}

// A pane named like the recipient whose session the register does not know
// is named in the failure; nothing is typed.
func TestAgentMessageSendNamesThePaneOfAnUnboundSession(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.agents[0].Session, herdr.agents[0].Name = "other-session", "b-plan"
	out, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T")
	if err != nil || out != "ASSIGNMENT-1\nnot_delivered session_not_bound w1:p2 retry\n" || len(herdr.sent) != 0 {
		t.Fatalf("out %q, sent %q", out, herdr.sent)
	}
}

func TestAgentMessageDeliveryTextOmitsEmptyPane(t *testing.T) {
	attempt := agentmessage.Attempt{Outcome: agentmessage.OutcomeNotDelivered, Reason: agentmessage.ReasonSessionNotBound}
	if got := deliveryText(attempt); got != "not_delivered session_not_bound" {
		t.Fatalf("deliveryText %q", got)
	}
	if got := pendingText(agentmessage.Pending{Attempted: true, Outcome: attempt.Outcome, Reason: attempt.Reason, Retry: true}); got != "not_delivered session_not_bound retry" {
		t.Fatalf("pendingText %q", got)
	}
}

// A send that is not delivered for a reason that passes succeeds and says
// that Ply tries again; the message stays stored.
func TestAgentMessageSendThatWaitsSucceedsWithTheReasonAndKeepsTheMessage(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.screen = messageFieldTyped
	out, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T")
	if err != nil || out != "ASSIGNMENT-1\nnot_delivered input_has_text retry\n" || len(herdr.sent) != 0 {
		t.Fatalf("add %q, %v, sent %q", out, err, herdr.sent)
	}
	// The same message is delivered when the cause is gone; nothing is added.
	herdr.screen = messageFieldEmpty
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b")
	if err != nil || out != "ASSIGNMENT-1 delivered\n" || len(herdr.sent) != 1 {
		t.Fatalf("deliver %q, %v, sent %q", out, err, herdr.sent)
	}
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b")
	if err != nil || out != "ASSIGNMENT-1 not sent (available): delivered\n" || len(herdr.sent) != 1 {
		t.Fatalf("deliver again %q, %v, sent %q", out, err, herdr.sent)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b")
	if err != nil || !strings.Contains(out, "\ndelivery: 2026-12-06T18:00:00Z not_delivered input_has_text\ndelivery: 2026-12-06T18:00:00Z delivered\n") {
		t.Fatalf("show %q, %v", out, err)
	}
	if out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--view", "all"); err != nil || strings.Count(out, "\n") != 1 {
		t.Fatalf("list %q, %v", out, err)
	}
}

func TestAgentMessageDeliverFailsWhenItIsNotDeliveredAndAnswersForATakenMessage(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.agents[0].Status = "blocked"
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
		t.Fatal(err)
	}
	out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b", "--format", "json")
	requireAssignmentError(t, err, "message_not_delivered: ASSIGNMENT-1 not_delivered recipient_blocked; run ply agent message deliver ASSIGNMENT-1 --project b")
	var delivered struct {
		Project, ID string
		Delivery    agentmessage.Result
	}
	decodeAssignmentJSON(t, out, &delivered)
	if delivered.Project != "b" || delivered.ID != "ASSIGNMENT-1" || delivered.Delivery.Reason != agentmessage.ReasonRecipientBlocked || !delivered.Delivery.Attempted || !delivered.Delivery.Retry {
		t.Fatalf("delivered %+v", delivered)
	}
	if _, err = runMessage(t, herdr, root, "", "assignment", "take", "ASSIGNMENT-1", "--project", "b", "--revision", "0", "--as", "claude:"+messageRecipientID); err != nil {
		t.Fatal(err)
	}
	herdr.agents[0].Status = "idle"
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b")
	if err != nil || out != "ASSIGNMENT-1 not sent (taken): not_delivered recipient_blocked\n" || len(herdr.sent) != 0 {
		t.Fatalf("deliver taken %q, %v, sent %q", out, err, herdr.sent)
	}
}

func TestAgentMessageSendRefusesBeforeItStores(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(t *testing.T)
		args    []string
		want    string
	}{
		"unknown name": {nil, []string{"nobody", "--title", "T"}, "recipient_unknown: no agent is registered as nobody"},
		"control character in the title": {nil, []string{"b-plan", "--title", "a\x1b[2Jb"},
			"assignment_invalid_arguments: the title of a message must not contain control characters"},
		"sender not registered": {func(t *testing.T) { t.Setenv("CLAUDE_CODE_SESSION_ID", "unregistered") }, []string{"b-plan", "--title", "T"},
			"assignment_invalid_arguments: this session is not in the agent register; run ply agent hello first"},
		"repo of another project": {nil, []string{"b-plan", "--title", "T", "--repo", "a-app"},
			"assignment_invalid_arguments: --repo must be a repo ID of project b"},
		"name in two projects": {func(t *testing.T) {
			registerPost(t, agentregister.Record{Actor: "codex:other", Name: "b-plan", Project: "a", Repo: "a-app"})
		}, []string{"b-plan", "--title", "T"}, "recipient_project_invalid: the agents registered as b-plan are in several Projects"},
		"project not in the workspace": {func(t *testing.T) {
			registerPost(t, agentregister.Record{Actor: "codex:far", Name: "far-plan", Project: "elsewhere"})
		}, []string{"far-plan", "--title", "T", "--repo", "b-app"}, "workspace_project_not_found: project elsewhere is not registered"},
		"post without repo": {func(t *testing.T) {
			registerPost(t, agentregister.Record{Actor: "codex:norepo", Name: "c-plan", Project: "b"})
		}, []string{"c-plan", "--title", "T"}, "assignment_invalid_arguments: --repo is required: c-plan is not registered with one repo"},
		"no title": {nil, []string{"b-plan"}, "assignment_invalid_arguments: --title is required"},
		"ref on two lines": {nil, []string{"b-plan", "--title", "T", "--ref", "a\nb"},
			"assignment_invalid_arguments: refs must be at most 32 distinct one-line references of at most 200 characters without control characters"},
	} {
		t.Run(name, func(t *testing.T) {
			root, herdr := messageWorld(t)
			if tc.prepare != nil {
				tc.prepare(t)
			}
			out, err := runMessage(t, herdr, root, "tekst\n", append([]string{"agent", "message", "send"}, tc.args...)...)
			requireAssignmentError(t, err, tc.want)
			if out != "" {
				t.Fatalf("out %q", out)
			}
			requireNoMessages(t, herdr, root)
		})
	}
}

// Refs tie a message to what it answers; the line typed into the recipient's
// tab is the same with and without them.
func TestAgentMessageSendWithRefsStoresThemAndTypesTheSameLine(t *testing.T) {
	root, herdr := messageWorld(t)
	out, err := runMessage(t, herdr, root+"/a/app", "Svar.\n", "agent", "message", "send", "b-plan", "--title", "Svar om plan", "--ref", " a:ASSIGNMENT-7 ", "--ref", "PLAN-352 c3", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var added struct {
		Assignment assignment.Assignment
		Delivery   agentmessage.Result
	}
	decodeAssignmentJSON(t, out, &added)
	refs := []string{"a:ASSIGNMENT-7", "PLAN-352 c3"}
	if a := added.Assignment; !reflect.DeepEqual(a.Refs, refs) || a.To != "b-plan" || a.From != "a-plan" || added.Delivery.Outcome != agentmessage.OutcomeDelivered {
		t.Fatalf("added %+v", added)
	}
	if out, err = runMessage(t, herdr, root+"/a/app", "Svar.\n", "agent", "message", "send", "b-plan", "--title", "Svar om plan"); err != nil || out != "ASSIGNMENT-2\ndelivered\n" {
		t.Fatalf("send without refs %q, %v", out, err)
	}
	want := []string{
		"a-plan: message ASSIGNMENT-1: Svar om plan. Run: ply assignment show ASSIGNMENT-1 --project b",
		"a-plan: message ASSIGNMENT-2: Svar om plan. Run: ply assignment show ASSIGNMENT-2 --project b",
	}
	if !reflect.DeepEqual(herdr.sent, want) {
		t.Fatalf("sent %q", herdr.sent)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b")
	if err != nil || !strings.Contains(out, "\nto: b-plan\nfrom: a-plan\nrefs: a:ASSIGNMENT-7, PLAN-352 c3\ncreated: ") {
		t.Fatalf("show %q, %v", out, err)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--ref", "PLAN-352 c3")
	if err != nil || strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, " b-app to:b-plan from:a-plan refs:a:ASSIGNMENT-7,PLAN-352 c3 Svar om plan\n") {
		t.Fatalf("list %q, %v", out, err)
	}
	// The message without refs has the file a message always had.
	raw, err := os.ReadFile(root + "/b/data/assignments/ASSIGNMENT-2.json")
	if err != nil || strings.Contains(string(raw), "refs") || !strings.HasSuffix(string(raw), "  \"to\": \"b-plan\",\n  \"from\": \"a-plan\"\n}\n") {
		t.Fatalf("file %s, %v", raw, err)
	}
}

// The owner chose ply agent message as the surface (7.12.2026): add has no --to.
func TestAssignmentAddHasNoRecipientFlag(t *testing.T) {
	root, herdr := messageWorld(t)
	_, err := runMessage(t, herdr, root, "tekst\n", "assignment", "add", "--to", "b-plan", "--title", "T", "--repo", "b-app", "--project", "b")
	requireAssignmentError(t, err, "assignment_invalid_arguments: unknown flag: --to")
	requireNoMessages(t, herdr, root)
}

// A flag error names the flag, as for --project, which send does not have.
func TestAgentMessageSendFlagErrorNamesTheFlag(t *testing.T) {
	root, herdr := messageWorld(t)
	_, err := runMessage(t, herdr, root+"/a/app", "tekst\n", "agent", "message", "send", "b-plan", "--title", "T", "--project", "b")
	requireAssignmentError(t, err, "assignment_invalid_arguments: unknown flag: --project")
	requireNoMessages(t, herdr, root)
}

func TestAgentMessageSendTakesTheRepoFromTheFlagWhenThePostHasNone(t *testing.T) {
	root, herdr := messageWorld(t)
	defineMessageTestAgent(t, root, "b", "b-app", "c-plan")
	registerPost(t, agentregister.Record{Actor: "codex:norepo", Name: "c-plan", Project: "b"})
	out, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "c-plan", "--title", "T", "--repo", "b-app")
	// c-plan has no live session: stored, delivered when it runs again.
	if err != nil || out != "ASSIGNMENT-1\nnot_delivered recipient_not_running retry\n" {
		t.Fatalf("out %q, %v", out, err)
	}
}

// A defined agent that never registered gets the message stored in the
// Project of its definition, and Ply delivers it when the agent runs.
func TestAgentMessageSendToADefinedAgentWithoutRegisterPostStoresItForLater(t *testing.T) {
	root, herdr := messageWorld(t)
	defineMessageTestAgent(t, root, "b", "b-app", "c-plan")
	out, err := runMessage(t, herdr, root+"/a/app", "tekst\n", "agent", "message", "send", "c-plan", "--title", "T")
	if err != nil || out != "ASSIGNMENT-1\nnot_delivered recipient_not_running retry\n" {
		t.Fatalf("out %q, %v", out, err)
	}
	if out, err := runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b", "--format", "json"); err != nil || !strings.Contains(out, `"b-app"`) || !strings.Contains(out, `"to": "c-plan"`) {
		t.Fatalf("show %q, %v", out, err)
	}
	const session = "c-plan-session"
	registerPost(t, agentregister.Record{Actor: "claude:" + session, Name: "c-plan", Project: "b", Repo: "b-app", Cwd: filepath.Join(root, "b", "app")})
	started := herdrAgent("claude", session, "w1:p3", "w1:t3", root)
	started.Status = "idle"
	herdr.agents = []agentwork.Observation{started}
	if out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "b"); err != nil || len(herdr.sent) != 1 {
		t.Fatalf("pending %q, %v, sent %q", out, err, herdr.sent)
	}
}

func TestAgentMessageSendRefusesAnUnregisteredNameDefinedInSeveralProjects(t *testing.T) {
	root, herdr := messageWorld(t)
	defineMessageTestAgent(t, root, "a", "a-app", "c-plan")
	defineMessageTestAgent(t, root, "b", "b-app", "c-plan")
	_, err := runMessage(t, herdr, root+"/a/app", "tekst\n", "agent", "message", "send", "c-plan", "--title", "T")
	requireAssignmentError(t, err, "recipient_project_invalid: c-plan is registered nowhere and defined in several Projects: a, b")
	requireNoMessages(t, herdr, root)
}

// A register post decides the Project before a definition in another one.
func TestAgentMessageSendPrefersTheRegisterPostToTheDefinition(t *testing.T) {
	root, herdr := messageWorld(t)
	defineMessageTestAgent(t, root, "a", "a-app", "b-plan")
	out, err := runMessage(t, herdr, root+"/a/app", "tekst\n", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
	if err != nil || !strings.Contains(out, `"project": "b"`) {
		t.Fatalf("out %q, %v", out, err)
	}
}

func TestAgentMessageDeliverRefusesAnAssignmentWithoutRecipient(t *testing.T) {
	root, herdr := messageWorld(t)
	if _, err := runMessage(t, herdr, root, "tekst\n", "assignment", "add", "--title", "Vanlig", "--repo", "b-app", "--project", "b"); err != nil {
		t.Fatal(err)
	}
	_, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b")
	requireAssignmentError(t, err, "assignment_invalid_arguments: ASSIGNMENT-1 is not a message: it has no recipient")
	out, err := runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b")
	if err != nil || strings.Contains(out, "to:") || strings.Contains(out, "delivery:") {
		t.Fatalf("show %q, %v", out, err)
	}
}

func TestAssignmentShowFailsOnAnUnreadableDeliveryLogButListDoesNot(t *testing.T) {
	root, herdr := messageWorld(t)
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
		t.Fatal(err)
	}
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	directory, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(directory+"/.delivery/ASSIGNMENT-1.json", []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b")
	requireAssignmentError(t, err, "assignment_delivery_invalid: the delivery log of ASSIGNMENT-1 cannot be read")
	out, err := runMessage(t, herdr, root, "", "assignment", "list", "--project", "b")
	if err != nil || !strings.Contains(out, "ASSIGNMENT-1 ") || strings.Contains(out, "invalid") || !strings.Contains(out, " delivery:log_unreadable to:b-plan ") {
		t.Fatalf("list %q, %v", out, err)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--undelivered", "--format", "json")
	if err != nil || !strings.Contains(out, `"outcome": "log_unreadable"`) || !strings.Contains(out, `"retry": false`) {
		t.Fatalf("json list %q, %v", out, err)
	}
}

// The register changes between send and deliver: the name is now also
// registered in Project a, so a new send would be refused, and so is deliver.
func TestAgentMessageDeliverRechecksTheRecipientsProject(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.agents[0].Status = "blocked"
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
		t.Fatal(err)
	}
	herdr.agents[0].Status = "idle"
	registerPost(t, agentregister.Record{Actor: "codex:other", Name: "b-plan", Project: "a", Repo: "a-app"})
	out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b")
	requireAssignmentError(t, err, "message_not_delivered: ASSIGNMENT-1 not_delivered recipient_project_changed; run ply agent message deliver ASSIGNMENT-1 --project b")
	if out != "ASSIGNMENT-1 not_delivered recipient_project_changed\n" || len(herdr.sent) != 0 {
		t.Fatalf("deliver %q, sent %q", out, herdr.sent)
	}
}

// The Assignment is stored before the delivery starts. When the delivery
// cannot start, the sender still gets the ID and the Project to deliver with.
func TestAgentMessageSendShowsTheStoredIDWhenTheDeliveryCannotStart(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			root, herdr := messageWorld(t)
			project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "b")
			if err != nil {
				t.Fatal(err)
			}
			directory, err := project.Data().Assignments()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(directory, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(directory+"/.delivery", []byte("not a directory"), 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T", "--format", format)
			requireAssignmentError(t, err, "assignment_io_error: create the delivery directory; ASSIGNMENT-1 is stored in project b: run ply agent message deliver ASSIGNMENT-1 --project b")
			var class *assignment.Error
			if !errors.As(err, &class) || class.Class != assignment.ClassIOError {
				t.Fatalf("class of %v", err)
			}
			if format == "text" {
				if out != "ASSIGNMENT-1\n" {
					t.Fatalf("out %q", out)
				}
				return
			}
			var added struct {
				Project    string
				Assignment assignment.Assignment
			}
			keys := decodeAssignmentJSON(t, out, &added)
			if _, has := keys["delivery"]; has || added.Project != "b" || added.Assignment.ID != "ASSIGNMENT-1" || added.Assignment.To != "b-plan" {
				t.Fatalf("added %+v, keys %v", added, keys)
			}
		})
	}
}

func TestAgentMessageDeliveryKeepsTheEmojiOfAWaitingQuestion(t *testing.T) {
	root, herdr := messageWorld(t)
	askAgentQuestion(t, root, "b", "claude", messageRecipientID)
	if out, err := runMessage(t, herdr, root+"/a/app", "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil || out != "ASSIGNMENT-1\ndelivered\n" {
		t.Fatalf("send %q, %v", out, err)
	}
	if want := []displayCall{{Pane: "w1:p2", Provider: "claude", Text: raisedHand + " b-plan"}}; !reflect.DeepEqual(herdr.displays, want) {
		t.Fatalf("displays %+v, want %+v", herdr.displays, want)
	}
	if posts := messageStatusPosts(t, root, "b"); len(posts) != 1 || posts[0].State != "working" {
		t.Fatalf("recipient status %+v", posts)
	}
}

func TestAgentMessageDeliveryWithUnreadableQuestionInventoryWarnsAndKeepsDelivered(t *testing.T) {
	root, herdr := messageWorld(t)
	breakAgentQuestionInventory(t, root, "b")
	out, stderr, err := runMessageWithStderr(t, herdr, root+"/a/app", "tekst\n", "agent", "message", "send", "b-plan", "--title", "T")
	if err != nil || out != "ASSIGNMENT-1\ndelivered\n" || !strings.Contains(stderr, "workflow-input b") || len(herdr.displays) != 0 {
		t.Fatalf("send %q, stderr %q, error %v, displays %+v", out, stderr, err, herdr.displays)
	}
	if posts := messageStatusPosts(t, root, "b"); len(posts) != 1 || posts[0].State != "working" {
		t.Fatalf("recipient status %+v", posts)
	}
}

func TestAgentMessageHelpNamesAnAgentThatExists(t *testing.T) {
	_, herdr := messageWorld(t)
	ws := workspace.SystemDependencies()
	register := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: herdr, now: time.Now}
	command := newAgentMessageCommand(agentMessageDependencies{register: register, herdr: herdr, now: time.Now})
	if strings.Contains(command.Example, "ply-planner") || !strings.Contains(command.Example, "send plybuild-plan ") {
		t.Fatalf("example %q", command.Example)
	}
}

const loopRunID = "abcdefghijklmnopqrstuvwxyz"

// writeLoopRun stores a loop run record of job in Project a, as ply loop run
// writes it before it starts the job's agent, and with held holds the job's
// run lock until the test ends, as ply loop run does while the agent runs.
func writeLoopRun(t *testing.T, job string, status loop.Status, held bool) {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Loop()
	if err != nil {
		t.Fatal(err)
	}
	run := loop.Run{Kind: loop.RunKind, SchemaVersion: 1, ID: loopRunID, Project: "a", Job: job, Status: status, StartedAt: registerNow, Trigger: "schedule"}
	contents, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "runs", job), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runs", job, loopRunID+".json"), contents, 0o644); err != nil {
		t.Fatal(err)
	}
	if !held {
		return
	}
	if err := os.MkdirAll(filepath.Join(dir, "locks"), 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(filepath.Join(dir, "locks", job+".lock"), filelock.Options{Nonblocking: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Release() })
}

// A run of a ply loop job sends as loop:<job>, found from PLY_LOOP_RUN_ID in
// Ply's own run records, also when the agent of the run has a registered
// session.
func TestAgentMessageSendFromALoopRunIsSentByTheJob(t *testing.T) {
	root, herdr := messageWorld(t)
	writeLoopRun(t, "compact-evening", loop.Running, true)
	t.Setenv("PLY_LOOP_RUN_ID", loopRunID)
	out, err := runMessage(t, herdr, root, "Forbered komprimering.\n", "agent", "message", "send", "b-plan", "--title", "Forbered komprimering")
	if err != nil || out != "ASSIGNMENT-1\ndelivered\n" {
		t.Fatalf("send %q, %v", out, err)
	}
	if want := []string{"loop:compact-evening: message ASSIGNMENT-1: Forbered komprimering. Run: ply assignment show ASSIGNMENT-1 --project b"}; !reflect.DeepEqual(herdr.sent, want) {
		t.Fatalf("sent %q", herdr.sent)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b")
	if err != nil || !strings.HasSuffix(out, " to:b-plan from:loop:compact-evening Forbered komprimering\n") {
		t.Fatalf("list %q, %v", out, err)
	}
}

// A run ID Ply cannot resolve to a running run whose job holds its run lock
// is refused before anything is stored, also when the session is registered.
func TestAgentMessageSendRefusesALoopRunThatIsNotRunning(t *testing.T) {
	for name, tc := range map[string]struct {
		status loop.Status
		held   bool
	}{
		"finished":          {loop.OK, true},
		"left without lock": {loop.Running, false},
		"unknown":           {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			root, herdr := messageWorld(t)
			if tc.status != "" {
				writeLoopRun(t, "compact-evening", tc.status, tc.held)
			}
			t.Setenv("PLY_LOOP_RUN_ID", loopRunID)
			_, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T")
			requireAssignmentError(t, err, "assignment_invalid_arguments: PLY_LOOP_RUN_ID names no running ply loop run in this workspace")
			requireNoMessages(t, herdr, root)
		})
	}
}

func TestAgentCanSendMultipleRepliesToOwner(t *testing.T) {
	root, herdr := messageWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	run := func(body string, args ...string) string {
		t.Helper()
		out, err := runMessage(t, herdr, root+"/b/app", body, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	title := strings.Repeat("Æ", 200)
	out := run("Spørsmål", "agent", "message", "send", "b-plan", "--title", title, "--format", "json")
	var sent sentMessage
	decodeAssignmentJSON(t, out, &sent)
	if sent.Assignment.From != "owner" || sent.Delivery.Outcome != agentmessage.OutcomeDelivered {
		t.Fatal(out)
	}
	id := sent.Assignment.ID
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	run("", "assignment", "take", id, "--revision", "0")
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageSenderID)
	if _, err := runMessage(t, herdr, root+"/b/app", "wrong", "agent", "message", "reply", id); err == nil {
		t.Fatal("another holder replied")
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	out = run("Svar\n", "agent", "message", "reply", id, "--format", "json")
	var reply sentMessage
	decodeAssignmentJSON(t, out, &reply)
	a := reply.Assignment
	if reply.Project != "b" || a.From != "b-plan" || a.To != "owner" || a.Text != "Svar\n" || a.Title != "Svar: "+strings.Repeat("Æ", 194) || !reflect.DeepEqual(a.Refs, []string{id}) || reply.Delivery.Outcome != "stored_for_owner" || len(herdr.sent) != 1 {
		t.Fatal(out, herdr.sent)
	}
	var shown struct{ Lifecycle assignment.Lifecycle }
	decodeAssignmentJSON(t, run("", "assignment", "show", id, "--format", "json"), &shown)
	if shown.Lifecycle.State != assignment.StateDone {
		t.Fatal(shown)
	}
	choiceArgs := []string{"agent", "message", "reply", id, "--format", "json",
		"--question", "Skal jeg levere?", "--choice", "Ja", "--choice", "Vent"}
	var followUp, changedChoice, repeatedChoice, retriedChoice, repeatedText, retriedText sentMessage
	decodeAssignmentJSON(t, run("", choiceArgs...), &followUp)
	if followUp.Assignment.ID == a.ID || followUp.Assignment.To != "owner" ||
		!slices.Equal(followUp.Assignment.Refs, []string{id}) ||
		!strings.Contains(followUp.Assignment.Text, "Skal jeg levere?") ||
		followUp.Delivery.Outcome != "stored_for_owner" || len(herdr.sent) != 1 {
		t.Fatalf("follow-up: %+v, sent %v", followUp, herdr.sent)
	}
	changedArgs := slices.Clone(choiceArgs)
	changedArgs[len(changedArgs)-1] = "Avbryt"
	decodeAssignmentJSON(t, run("", changedArgs...), &changedChoice)
	if changedChoice.Assignment.ID == followUp.Assignment.ID || !slices.Equal(changedChoice.Assignment.Refs, []string{id}) ||
		!strings.Contains(changedChoice.Assignment.Text, "Avbryt") {
		t.Fatalf("changed choices: %+v", changedChoice)
	}
	decodeAssignmentJSON(t, run("", choiceArgs...), &repeatedChoice)
	if repeatedChoice.Assignment.ID == followUp.Assignment.ID || repeatedChoice.Assignment.ID == changedChoice.Assignment.ID ||
		repeatedChoice.Assignment.Text == followUp.Assignment.Text ||
		!agentmessage.SameChoiceReplyText(repeatedChoice.Assignment.Text, followUp.Assignment.Text) {
		t.Fatalf("repeated question must create a new card: %+v", repeatedChoice)
	}
	decodeAssignmentJSON(t, run("", choiceArgs...), &retriedChoice)
	decodeAssignmentJSON(t, run("Svar\n", "agent", "message", "reply", id, "--format", "json"), &repeatedText)
	if repeatedText.Assignment.ID == a.ID || repeatedText.Assignment.Text != a.Text {
		t.Fatalf("repeated text must create a new reply: %+v", repeatedText)
	}
	decodeAssignmentJSON(t, run("Svar\n", "agent", "message", "reply", id, "--format", "json"), &retriedText)
	if !reflect.DeepEqual(retriedChoice.Assignment, repeatedChoice.Assignment) || !reflect.DeepEqual(retriedText.Assignment, repeatedText.Assignment) {
		t.Fatalf("retries: %+v, %+v", retriedChoice, retriedText)
	}

	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	var taken struct{ Lifecycle assignment.Lifecycle }
	decodeAssignmentJSON(t, run("", "assignment", "take", a.ID, "--revision", "0", "--as", "owner", "--format", "json"), &taken)
	if taken.Lifecycle.Holder == nil || taken.Lifecycle.Holder.Actor != "owner" {
		t.Fatal(taken)
	}
	run("", "assignment", "done", a.ID, "--claim", taken.Lifecycle.Holder.Claim)
	var archive struct{ Items []assignment.ViewItem }
	decodeAssignmentJSON(t, run("", "assignment", "list", "--view", "archive", "--to", "owner", "--format", "json"), &archive)
	if len(archive.Items) != 1 || archive.Items[0].ID != a.ID || archive.Items[0].State != assignment.StateDone || archive.Items[0].Actor != "owner" {
		t.Fatal(archive)
	}
}

func TestAgentReplyWithTitle(t *testing.T) {
	root, herdr := messageWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	original, err := runMessage(t, herdr, root, "question", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var sent sentMessage
	decodeAssignmentJSON(t, original, &sent)
	id := sent.Assignment.ID
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	if _, err := runMessage(t, herdr, root, "", "assignment", "take", id, "--project", "b", "--as", "claude:"+messageRecipientID, "--revision", "0"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ title, detail string }{
		{"", "title must be one non-empty line of at most 200 characters"},
		{"invalid\nline", "the title of a message must not contain control characters"},
		{strings.Repeat("Æ", 201), "title must be one non-empty line of at most 200 characters"},
	} {
		_, err := runMessage(t, herdr, root, "answer", "agent", "message", "reply", id, "--project", "b", "--title", tc.title)
		requireAssignmentError(t, err, "assignment_invalid_arguments: "+tc.detail)
	}
	out, err := runMessage(t, herdr, root, "answer", "agent", "message", "reply", id, "--project", "b", "--title", " An explicit title ", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var reply sentMessage
	decodeAssignmentJSON(t, out, &reply)
	if reply.Assignment.Title != "An explicit title" || reply.Assignment.ID != "ASSIGNMENT-2" {
		t.Fatal(out)
	}
}

func TestAgentReplyWithChoices(t *testing.T) {
	root, herdr := messageWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	var sent sentMessage
	out, err := runMessage(t, herdr, root, "question", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	decodeAssignmentJSON(t, out, &sent)
	id := sent.Assignment.ID
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	if _, err := runMessage(t, herdr, root, "", "assignment", "take", id, "--project", "b", "--as", "claude:"+messageRecipientID, "--revision", "0"); err != nil {
		t.Fatal(err)
	}

	for _, flags := range [][]string{
		{"--question", "x"},
		{"--choice", "a", "--choice", "b"},
		{"--question", "", "--choice", "a", "--choice", "b"},
		{"--question", " x", "--choice", "a", "--choice", "b"},
		{"--question", "x", "--choice", "same", "--choice", "same"},
		{"--question", "x", "--choice", "only"},
		{"--question", "x", "--choice", "a", "--choice", "b", "--choice", "c", "--choice", "d", "--choice", "e"},
		{"--question", strings.Repeat("x", 241), "--choice", "a", "--choice", "b"},
		{"--question", "x", "--choice", strings.Repeat("x", 121), "--choice", "b"},
		{"--question", strings.Repeat("😀", 240), "--choice", strings.Repeat("😀", 120), "--choice", strings.Repeat("b", 120)},
		{"--question", "x", "--choice", "a", "--choice", "a\ufeff"},
	} {
		_, err := runMessage(t, herdr, root, "", append([]string{"agent", "message", "reply", id, "--project", "b"}, flags...)...)
		if err == nil || !strings.HasPrefix(err.Error(), "assignment_invalid_arguments: ") {
			t.Fatalf("reply with %q: %v", flags, err)
		}
	}
	for _, character := range []string{"\x00", "\u0085", "\ufffd", "\xed\xa0\x80", "\n"} {
		_, err := runMessage(t, herdr, root, "", "agent", "message", "reply", id, "--project", "b", "--question", "a"+character+"b", "--choice", "a", "--choice", "b")
		if err == nil || !strings.HasPrefix(err.Error(), "assignment_invalid_arguments: ") {
			t.Fatalf("reply with %q: %v", character, err)
		}
	}

	out, err = runMessage(t, herdr, root, "", "agent", "message", "reply", id, "--project", "b", "--format", "json",
		"--question", "Use the server workspace?", "--choice", "Yes, use server", "--choice", "No, use frontend")
	if err != nil {
		t.Fatal(err)
	}
	var reply sentMessage
	decodeAssignmentJSON(t, out, &reply)
	want := "^PLYAPP_REPLY_V1\n" + regexp.QuoteMeta(`{"id":"`) + "[a-z][a-z0-9-]{0,31}" +
		regexp.QuoteMeta(`","question":"Use the server workspace?","options":["Yes, use server","No, use frontend"]}`) +
		"\nEND_PLYAPP_REPLY_V1$"
	if reply.Assignment.ID != "ASSIGNMENT-2" || !regexp.MustCompile(want).MatchString(reply.Assignment.Text) {
		t.Fatal(out)
	}
}

// Text on stdin is not sent with the choices, so the reply is refused and
// nothing is stored.
func TestAgentReplyWithChoicesRefusesTextOnStdin(t *testing.T) {
	root, herdr := messageWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	var sent sentMessage
	out, err := runMessage(t, herdr, root, "question", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	decodeAssignmentJSON(t, out, &sent)
	id := sent.Assignment.ID
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	if _, err := runMessage(t, herdr, root, "", "assignment", "take", id, "--project", "b", "--as", "claude:"+messageRecipientID, "--revision", "0"); err != nil {
		t.Fatal(err)
	}
	_, err = runMessage(t, herdr, root, " The explanation\n", "agent", "message", "reply", id, "--project", "b",
		"--question", "Use the server workspace?", "--choice", "Yes", "--choice", "No")
	if err == nil || !strings.HasPrefix(err.Error(), "assignment_invalid_arguments: ") || !strings.Contains(err.Error(), "without --question") {
		t.Fatalf("reply with text on stdin: %v", err)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--view", "all", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var list struct{ Items []map[string]any }
	decodeAssignmentJSON(t, out, &list)
	if len(list.Items) != 1 || list.Items[0]["state"] != "taken" {
		t.Fatal(out)
	}
	if _, err := runMessage(t, herdr, root, " \n", "agent", "message", "reply", id, "--project", "b",
		"--question", "Use the server workspace?", "--choice", "Yes", "--choice", "No"); err != nil {
		t.Fatalf("reply with blank stdin: %v", err)
	}
}

func TestAssignmentListBySenderRecipientAndChange(t *testing.T) {
	root, herdr := messageWorld(t)
	if _, err := runMessage(t, herdr, root, "body", "agent", "message", "send", "b-plan", "--title", "T", "--ref", "PLAN-1"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		to, from, since string
		count           int
	}{
		{"b-plan", "a-plan", "2000-01-01T01:00:00+01:00", 1},
		{"other", "a-plan", "2000-01-01T00:00:00Z", 0},
		{"b-plan", "other", "2000-01-01T00:00:00Z", 0},
		{"b-plan", "a-plan", "2999-01-01T00:00:00Z", 0},
	} {
		out, err := runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--to", tc.to, "--from", tc.from, "--since", tc.since, "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		var list struct{ Items []map[string]any }
		decodeAssignmentJSON(t, out, &list)
		if len(list.Items) != tc.count {
			t.Fatal(out)
		}
		if tc.count > 0 {
			for _, key := range []string{"to", "from", "title", "refs", "state", "created_at", "taken_at", "done_at", "updated_at"} {
				if _, ok := list.Items[0][key]; !ok {
					t.Fatal("missing", key, out)
				}
			}
		}
	}
}

func TestAgentCanStoreMultipleRepliesForPly(t *testing.T) {
	for _, sender := range []string{"loop:wake-b-plan", "ply:backlog"} {
		t.Run(sender, func(t *testing.T) {
			root, herdr := messageWorld(t)
			project, err := resolveAssignmentProject(workspace.SystemDependenciesAt(root), "b")
			if err != nil {
				t.Fatal(err)
			}
			dir, err := project.Data().Assignments()
			if err != nil {
				t.Fatal(err)
			}
			store := assignment.Open(dir)
			original, err := store.AddMessage("Backlogrunde", "Ta neste sak", []string{"b-app"}, nil, "b-plan", sender)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
			if _, err := runMessage(t, herdr, root, "", "assignment", "take", original.ID, "--project", "b", "--revision", "0"); err != nil {
				t.Fatal(err)
			}
			var latest assignment.Assignment
			for _, body := range []string{"Ingen sak klar.\n", "Nå er en sak klar.\n"} {
				out, err := runMessage(t, herdr, root, body, "agent", "message", "reply", original.ID, "--project", "b", "--format", "json")
				if err != nil {
					t.Fatalf("reply %s, %v", out, err)
				}
				var reply sentMessage
				decodeAssignmentJSON(t, out, &reply)
				if reply.Assignment.ID == latest.ID || reply.Assignment.To != sender || reply.Assignment.Text != body ||
					!slices.Equal(reply.Assignment.Refs, []string{original.ID}) ||
					reply.Delivery == nil || reply.Delivery.Outcome != agentmessage.OutcomeStoredForPly || len(herdr.sent) != 0 {
					t.Fatalf("reply %s, sent %v", out, herdr.sent)
				}
				latest = reply.Assignment
			}
			items, err := store.ListAll(assignment.Filter{})
			if err != nil || len(items.Items) != 3 {
				t.Fatalf("stored messages: %+v, %v", items, err)
			}
			text, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", latest.ID, "--project", "b")
			if err != nil || !strings.Contains(text, agentmessage.OutcomeStoredForPly) {
				t.Fatalf("deliver %q, %v", text, err)
			}
		})
	}
}

func TestAgentReplyUsesMessageDeliveryInOriginalProject(t *testing.T) {
	for _, tc := range []struct{ project, outcome, reason string }{
		{"b", agentmessage.OutcomeDelivered, ""},
	} {
		t.Run(tc.project, func(t *testing.T) {
			root, herdr := messageWorld(t)
			registerPost(t, agentregister.Record{Actor: "claude:" + messageSenderID, Name: "a-plan", Project: tc.project, Repo: tc.project + "-app", Cwd: root + "/" + tc.project + "/app"})
			original, err := runMessage(t, herdr, root, "question", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			var sent sentMessage
			decodeAssignmentJSON(t, original, &sent)
			t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
			if _, err := runMessage(t, herdr, root, "", "assignment", "take", sent.Assignment.ID, "--project", "b", "--as", "claude:"+messageRecipientID, "--revision", "0"); err != nil {
				t.Fatal(err)
			}
			agent := herdrAgent("claude", messageSenderID, "w1:p3", "w1:t3", root)
			agent.Status = "idle"
			herdr.agents = append(herdr.agents, agent)
			out, err := runMessage(t, herdr, root, "answer", "agent", "message", "reply", sent.Assignment.ID, "--project", "b", "--format", "json")
			if (err != nil) != (tc.reason != "") {
				t.Fatal(out, err)
			}
			var reply sentMessage
			decodeAssignmentJSON(t, out, &reply)
			if reply.Project != "b" || reply.Assignment.To != "a-plan" || reply.Delivery.Outcome != tc.outcome || reply.Delivery.Reason != tc.reason {
				t.Fatal(out)
			}
		})
	}
}

// A reply to a sender registered in another Project is stored there, as send
// stores a message, with the original's Project before its ID in the ref
// (backlog 20261223-7521b07c, owner hiq_1553c75c).
func TestAgentReplyToASenderInAnotherProjectIsStoredInTheSendersProject(t *testing.T) {
	root, herdr := messageWorld(t)
	original, err := runMessage(t, herdr, root, "question", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var sent sentMessage
	decodeAssignmentJSON(t, original, &sent)
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	if _, err := runMessage(t, herdr, root, "", "assignment", "take", sent.Assignment.ID, "--project", "b", "--as", "claude:"+messageRecipientID, "--revision", "0"); err != nil {
		t.Fatal(err)
	}
	agent := herdrAgent("claude", messageSenderID, "w1:p3", "w1:t3", root)
	agent.Status = "idle"
	herdr.agents = append(herdr.agents, agent)
	out, err := runMessage(t, herdr, root, "answer", "agent", "message", "reply", sent.Assignment.ID, "--project", "b", "--format", "json")
	if err != nil {
		t.Fatal(out, err)
	}
	var reply sentMessage
	decodeAssignmentJSON(t, out, &reply)
	if reply.Project != "a" || reply.Assignment.To != "a-plan" || reply.Assignment.From != "b-plan" ||
		!slices.Equal(reply.Assignment.Refs, []string{"b:" + sent.Assignment.ID}) || !slices.Equal(reply.Assignment.Repos, []string{"a-app"}) ||
		reply.Delivery.Outcome != agentmessage.OutcomeDelivered {
		t.Fatal(out)
	}
	shown, err := runMessage(t, herdr, root, "", "assignment", "show", sent.Assignment.ID, "--project", "b")
	if err != nil || !strings.Contains(shown, "state: done") {
		t.Fatalf("original %q, %v", shown, err)
	}
	stored, err := runMessage(t, herdr, root, "", "assignment", "show", reply.Assignment.ID, "--project", "a")
	if err != nil || !strings.Contains(stored, "answer") {
		t.Fatalf("reply %q, %v", stored, err)
	}
}

// A sender in another Project that send could not address without --repo
// gets no reply stored anywhere: reply stops before it writes.
func TestAgentReplyToASenderInAnotherProjectWithoutOneRepoStoresNothing(t *testing.T) {
	for _, repo := range []string{"", "c-app"} {
		t.Run(repo, func(t *testing.T) {
			root, herdr := messageWorld(t)
			original, err := runMessage(t, herdr, root, "question", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			var sent sentMessage
			decodeAssignmentJSON(t, original, &sent)
			registerPost(t, agentregister.Record{Actor: "claude:" + messageSenderID, Name: "a-plan", Project: "a", Repo: repo, Cwd: root + "/a/app"})
			t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
			if _, err := runMessage(t, herdr, root, "", "assignment", "take", sent.Assignment.ID, "--project", "b", "--as", "claude:"+messageRecipientID, "--revision", "0"); err != nil {
				t.Fatal(err)
			}
			out, err := runMessage(t, herdr, root, "answer", "agent", "message", "reply", sent.Assignment.ID, "--project", "b")
			var failure *assignment.Error
			if !errors.As(err, &failure) || failure.Class != assignment.ClassInvalidArguments {
				t.Fatalf("reply %q, %v", out, err)
			}
			shown, err := runMessage(t, herdr, root, "", "assignment", "show", sent.Assignment.ID, "--project", "b")
			if err != nil || !strings.Contains(shown, "state: taken") {
				t.Fatalf("original %q, %v", shown, err)
			}
			if listed, err := runMessage(t, herdr, root, "", "assignment", "list", "--project", "a"); err != nil || strings.Contains(listed, "ASSIGNMENT-") {
				t.Fatalf("project a %q, %v", listed, err)
			}
		})
	}
}

// A ref without a prefix is read in the recipient's Project, so a send across
// Projects warns once per such ref (backlog 20261209-2209ed5e).
func TestAgentMessageSendWarnsOnAnUnprefixedRefToAnotherProject(t *testing.T) {
	root, herdr := messageWorld(t)
	out, stderr, err := runMessageWithStderr(t, herdr, root+"/a/app", "Svar.\n", "agent", "message", "send", "b-plan", "--title", "Svar", "--ref", "ASSIGNMENT-58", "--ref", "PLAN-3", "--ref", "a:ASSIGNMENT-7")
	if err != nil || out != "ASSIGNMENT-1\ndelivered\n" {
		t.Fatalf("send %q, %v", out, err)
	}
	want := "ply: warning: ref ASSIGNMENT-58 has no prefix and is read in project b; use a:ASSIGNMENT-58\n" +
		"ply: warning: ref PLAN-3 has no prefix and is read in project b; use a:PLAN-3\n"
	if got := refWarnings(stderr); got != want {
		t.Fatalf("stderr %q", stderr)
	}
}

func TestAgentMessageSendDoesNotWarnOnAPrefixedRef(t *testing.T) {
	root, herdr := messageWorld(t)
	_, stderr, err := runMessageWithStderr(t, herdr, root+"/a/app", "Svar.\n", "agent", "message", "send", "b-plan", "--title", "Svar", "--ref", "a:ASSIGNMENT-58")
	if err != nil || refWarnings(stderr) != "" {
		t.Fatalf("stderr %q, %v", stderr, err)
	}
}

func TestAgentMessageSendDoesNotWarnWithinOneProject(t *testing.T) {
	root, herdr := messageWorld(t)
	registerPost(t, agentregister.Record{Actor: "codex:other-a", Name: "a-other", Project: "a", Repo: "a-app"})
	_, stderr, _ := runMessageWithStderr(t, herdr, root+"/a/app", "Svar.\n", "agent", "message", "send", "a-other", "--title", "Svar", "--ref", "ASSIGNMENT-58")
	if refWarnings(stderr) != "" {
		t.Fatalf("stderr %q", stderr)
	}
}

func refWarnings(stderr string) string {
	var out string
	for _, line := range strings.SplitAfter(stderr, "\n") {
		if strings.HasPrefix(line, "ply: warning: ref ") {
			out += line
		}
	}
	return out
}

// send --format json says whether Ply tries again by itself.
func TestAgentMessageSendPrintsRetryAsJSON(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.agents[0].Status = "blocked"
	out, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var added struct{ Delivery map[string]any }
	decodeAssignmentJSON(t, out, &added)
	if added.Delivery["retry"] != true || added.Delivery["outcome"] != agentmessage.OutcomeNotDelivered || added.Delivery["reason"] != agentmessage.ReasonRecipientBlocked {
		t.Fatalf("delivery %v", added.Delivery)
	}
}

type pendingAnswer struct {
	Projects []struct {
		Project  string
		Messages []agentmessage.Pending
	}
}

// deliver --pending tries the waiting messages of every Project, oldest
// first, sets the recipient's status as deliver does, and exits 0 also when
// messages still wait.
func TestAgentMessageDeliverPendingTriesTheWaitingMessagesOfEveryProject(t *testing.T) {
	root, herdr := messageWorld(t)
	defineMessageTestAgent(t, root, "a", "a-app", "a-reviewer")
	registerPost(t, agentregister.Record{Actor: "codex:stopped", Name: "a-reviewer", Project: "a", Repo: "a-app"})
	herdr.screen = messageFieldTyped
	for _, to := range []string{"b-plan", "b-plan", "a-reviewer"} {
		if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", to, "--title", "T"); err != nil {
			t.Fatal(err)
		}
	}
	out, stderr, err := runMessageWithStderr(t, herdr, root, "", "agent", "message", "deliver", "--pending")
	want := "a ASSIGNMENT-1 to:a-reviewer not_delivered recipient_not_running retry\n" +
		"b ASSIGNMENT-1 to:b-plan not_delivered input_has_text retry\n" +
		"b ASSIGNMENT-2 to:b-plan waits\n"
	if err != nil || out != want || stderr != "" || len(herdr.sent) != 0 {
		t.Fatalf("pending %q, stderr %q, %v, sent %q", out, stderr, err, herdr.sent)
	}

	herdr.screen = messageFieldEmpty
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var answer pendingAnswer
	decodeAssignmentJSON(t, out, &answer)
	if len(answer.Projects) != 2 || answer.Projects[0].Project != "a" || answer.Projects[1].Project != "b" || len(answer.Projects[1].Messages) != 2 {
		t.Fatalf("answer %+v", answer)
	}
	for i, message := range answer.Projects[1].Messages {
		if message.ID != []string{"ASSIGNMENT-1", "ASSIGNMENT-2"}[i] || !message.Attempted || message.Outcome != agentmessage.OutcomeDelivered || message.Retry || message.To != "b-plan" || message.From != "a-plan" {
			t.Fatalf("message %+v", message)
		}
	}
	if len(herdr.sent) != 2 || !strings.Contains(herdr.sent[0], "ASSIGNMENT-1") || !strings.Contains(herdr.sent[1], "ASSIGNMENT-2") {
		t.Fatalf("sent %q", herdr.sent)
	}
	if posts := messageStatusPosts(t, root, "b"); len(posts) != 1 || posts[0].State != "working" || posts[0].Ref != "ASSIGNMENT-2" {
		t.Fatalf("recipient status %+v", posts)
	}

	// Only what still waits is listed; --project limits the run to one Project.
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "b")
	if err != nil || out != "" {
		t.Fatalf("pending in b %q, %v", out, err)
	}
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "a")
	if err != nil || out != "a ASSIGNMENT-1 to:a-reviewer not_delivered recipient_not_running retry\n" {
		t.Fatalf("pending in a %q, %v", out, err)
	}
}

// In a run of a ply loop job deliver --pending writes a receipt of the
// messages it delivered to the file Ply names.
func TestAgentMessageDeliverPendingWritesAReceiptInALoopRun(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.screen = messageFieldTyped
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
		t.Fatal(err)
	}
	herdr.screen = messageFieldEmpty
	result := loopResultFile(t)
	out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending")
	if err != nil || out != "b ASSIGNMENT-1 to:b-plan delivered\n" {
		t.Fatalf("pending %q, %v", out, err)
	}
	want := `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Leverte meldinger","value":1,"effect":"changed"}]}` + "\n"
	if got := readLoopResult(t, result); got != want {
		t.Fatalf("receipt %q", got)
	}
}

func TestAgentMessageDeliverTakesAnIDOrPending(t *testing.T) {
	root, herdr := messageWorld(t)
	_, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--pending", "--project", "b")
	requireAssignmentError(t, err, "assignment_invalid_arguments: --pending takes no Assignment ID")
	_, err = runMessage(t, herdr, root, "", "agent", "message", "deliver")
	requireAssignmentError(t, err, "assignment_invalid_arguments: expected 1 positional argument, got 0")
}

// A delivery log that cannot be read fails the run after the other messages
// were tried, so the loop job reports it.
func TestAgentMessageDeliverPendingFailsOnAnUnreadableLogAfterTheOthers(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.screen = messageFieldTyped
	for range 2 {
		if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
			t.Fatal(err)
		}
	}
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	directory, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(directory+"/.delivery/ASSIGNMENT-1.json", []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	herdr.screen = messageFieldEmpty
	out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending")
	requireAssignmentError(t, err, "assignment_delivery_invalid: the delivery log of ASSIGNMENT-1 cannot be read")
	if out != "b ASSIGNMENT-2 to:b-plan delivered\n" || len(herdr.sent) != 1 {
		t.Fatalf("pending %q, sent %q", out, herdr.sent)
	}
}

// list shows the delivery of each message, and --undelivered keeps what has
// not reached its recipient's terminal.
func TestAssignmentListShowsTheDeliveryOfAMessage(t *testing.T) {
	root, herdr := messageWorld(t)
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "Levert"); err != nil {
		t.Fatal(err)
	}
	herdr.screen = messageFieldTyped
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "Venter"); err != nil {
		t.Fatal(err)
	}
	if _, err := runMessage(t, herdr, root, "tekst\n", "assignment", "add", "--title", "Vanlig", "--repo", "b-app", "--project", "b"); err != nil {
		t.Fatal(err)
	}
	type item struct {
		ID       string
		Delivery *agentmessage.Status
	}
	list := func(args ...string) []item {
		t.Helper()
		out, err := runMessage(t, herdr, root, "", append([]string{"assignment", "list", "--project", "b", "--format", "json"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		var listed struct{ Items []item }
		keys := decodeAssignmentJSON(t, out, &listed)
		if !strings.Contains(string(keys["items"]), `"delivery": null`) && len(args) == 0 {
			t.Fatalf("an Assignment that is not a message has no delivery key: %s", keys["items"])
		}
		return listed.Items
	}
	at := "2026-12-06T18:00:00Z"
	want := []item{
		{"ASSIGNMENT-1", &agentmessage.Status{Outcome: agentmessage.OutcomeDelivered, At: at, LastCheckedAt: at, Attempts: 1}},
		{"ASSIGNMENT-2", &agentmessage.Status{Outcome: agentmessage.OutcomeNotDelivered, Reason: agentmessage.ReasonInputHasText, At: at, LastCheckedAt: at, Attempts: 1, Retry: true}},
		{"ASSIGNMENT-3", nil},
	}
	if got := list(); !reflect.DeepEqual(got, want) {
		t.Fatalf("list %+v", got)
	}
	if got := list("--undelivered", "--from", "a-plan"); !reflect.DeepEqual(got, want[1:2]) {
		t.Fatalf("undelivered %+v", got)
	}
	out, err := runMessage(t, herdr, root, "", "assignment", "list", "--project", "b")
	if err != nil || !strings.Contains(out, " b-app to:b-plan from:a-plan Levert\n") || !strings.Contains(out, " b-app delivery:not_delivered:input_has_text to:b-plan from:a-plan Venter\n") {
		t.Fatalf("text list %q, %v", out, err)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--undelivered")
	if err != nil || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "ASSIGNMENT-2 ") {
		t.Fatalf("text undelivered %q, %v", out, err)
	}
	// A taken message is no longer undelivered: its recipient has it.
	if _, err := runMessage(t, herdr, root, "", "assignment", "take", "ASSIGNMENT-2", "--project", "b", "--revision", "0", "--as", "claude:"+messageRecipientID); err != nil {
		t.Fatal(err)
	}
	if got := list("--undelivered", "--view", "all"); len(got) != 0 {
		t.Fatalf("undelivered after take %+v", got)
	}
	if got := list("--view", "taken"); len(got) != 1 || got[0].Delivery.Retry {
		t.Fatalf("taken %+v", got)
	}
}

// A message sent with --approval is an order: it is stored and delivered only
// when the owner answered the card with the option the sender names.
func TestAgentMessageSendWithApprovalNeedsTheOwnersYes(t *testing.T) {
	root, herdr := messageWorld(t)
	rejected := ownerCard(t, root, "rejected", "avvis", "")
	_, err := runMessage(t, herdr, root, "Bygg det.\n", "agent", "message", "send", "b-plan", "--title", "Bygg", "--approval", rejected+"=godta")
	requireAssignmentError(t, err, "approval_not_accepted: question "+rejected+" is answered with avvis, not godta")
	_, err = runMessage(t, herdr, root, "Bygg det.\n", "agent", "message", "send", "b-plan", "--title", "Bygg", "--approval", "godta")
	requireAssignmentError(t, err, "assignment_invalid_arguments: --approval must be <hiq_id>=<option-id>: a question ID and the option that is the yes")
	requireNoMessages(t, herdr, root)

	accepted := ownerCard(t, root, "accepted", "godta", "")
	out, err := runMessage(t, herdr, root, "Bygg det.\n", "agent", "message", "send", "b-plan", "--title", "Bygg", "--approval", accepted+"=godta")
	if err != nil || out != "ASSIGNMENT-1\ndelivered\n" || len(herdr.sent) != 1 {
		t.Fatalf("send %q, %v, sent %q", out, err, herdr.sent)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b")
	if err != nil || !strings.Contains(out, "\napproval: "+accepted+" godta accepted ") {
		t.Fatalf("show %q, %v", out, err)
	}
}

// messageDirectory is the assignments directory of Project b.
func messageDirectory(t *testing.T) (workspace.ProjectRecord, string) {
	t.Helper()
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	directory, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	return project, directory
}

// The first delivery of a send does not repeat a line another delivery may
// have sent: when deliver --pending got to the stored message first and ended
// unknown, send submits nothing and fails so the sender looks.
func TestAgentMessageSendDoesNotRepeatAnUnknownDeliveryThatGotThereFirst(t *testing.T) {
	root, herdr := messageWorld(t)
	t.Chdir(root)
	project, directory := messageDirectory(t)
	message, err := assignment.Open(directory).AddMessage("T", "tekst\n", []string{"b-app"}, nil, "b-plan", "a-plan")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory+"/.delivery", 0o755); err != nil {
		t.Fatal(err)
	}
	log := `{"attempts": [{"at": "2026-12-06T18:00:00Z", "outcome": "unknown", "reason": "working_not_observed"}]}`
	if err := os.WriteFile(directory+"/.delivery/"+message.ID+".json", []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	d := messageDependencies(herdr, workspace.SystemDependenciesAt(root))
	sent, err := d.deliverStoredMessage(io.Discard, project, message)
	if err != nil || sent.Delivery.Attempted || sent.Delivery.Retry || sent.Delivery.Outcome != agentmessage.OutcomeUnknown || len(herdr.sent) != 0 {
		t.Fatalf("sent %+v, %v, submitted %q", sent.Delivery, err, herdr.sent)
	}
	command := &cobra.Command{}
	var out bytes.Buffer
	command.SetOut(&out)
	err = writeSentMessage(command, "text", sent, nil)
	requireAssignmentError(t, err, "message_not_delivered: ASSIGNMENT-1 unknown working_not_observed; run ply agent message deliver ASSIGNMENT-1 --project b")
	if out.String() != "ASSIGNMENT-1\nunknown working_not_observed\n" {
		t.Fatalf("out %q", out.String())
	}
	// Someone who looked delivers it by hand.
	if result, err := d.deliver(io.Discard, project, message.ID, false); err != nil || result.Outcome != agentmessage.OutcomeDelivered || len(herdr.sent) != 1 {
		t.Fatalf("by hand %+v, %v, submitted %q", result, err, herdr.sent)
	}
}

// A delivery attempt changes what a reader sees of a message, so it moves
// updated_at and --since finds the message.
func TestAssignmentListSinceFollowsTheLastDeliveryAttempt(t *testing.T) {
	root, herdr := messageWorld(t)
	t.Chdir(root)
	_, directory := messageDirectory(t)
	if err := os.MkdirAll(directory+"/.delivery", 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(directory, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Both messages were created at 10:00 and first tried at 10:01.
	for _, id := range []string{"ASSIGNMENT-1", "ASSIGNMENT-2"} {
		write(id+".json", `{"id":"`+id+`","title":"T","text":"x","created_at":"2026-12-06T10:00:00Z","repos":["b-app"],"to":"b-plan","from":"a-plan"}`)
	}
	first := `{"at": "2026-12-06T10:01:00Z", "outcome": "not_delivered", "reason": "input_has_text"}`
	write(".delivery/ASSIGNMENT-1.json", `{"attempts": [`+first+`, {"at": "2026-12-06T10:15:00Z", "outcome": "delivered"}]}`)
	// A run that only checked ASSIGNMENT-2 again changed nothing a reader acts on.
	write(".delivery/ASSIGNMENT-2.json", `{"attempts": [`+first+`], "last_checked_at": "2026-12-06T10:30:00Z"}`)
	type item struct {
		ID        string
		UpdatedAt string `json:"updated_at"`
		Delivery  agentmessage.Status
	}
	list := func(since string) []item {
		t.Helper()
		out, err := runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--view", "all", "--since", since, "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		var listed struct{ Items []item }
		decodeAssignmentJSON(t, out, &listed)
		return listed.Items
	}
	got := list("2026-12-06T10:10:00Z")
	if len(got) != 1 || got[0].ID != "ASSIGNMENT-1" || got[0].UpdatedAt != "2026-12-06T10:15:00Z" || got[0].Delivery.Outcome != agentmessage.OutcomeDelivered {
		t.Fatalf("since before the attempt %+v", got)
	}
	if got := list("2026-12-06T10:15:00Z"); len(got) != 0 {
		t.Fatalf("since the attempt %+v", got)
	}
	if got := list("2026-12-06T10:00:30Z"); len(got) != 2 || got[1].ID != "ASSIGNMENT-2" || got[1].UpdatedAt != "2026-12-06T10:01:00Z" {
		t.Fatalf("since before the first attempts %+v", got)
	}
}

// A send or reply that finds the recipient's lock held by another delivery
// answers from the log: when the message already stands as unknown, the
// sender is told so and to look, not that Ply tries again.
func TestAgentMessageSendAnswersUnknownWhenTheRecipientsLockIsHeld(t *testing.T) {
	root, herdr := messageWorld(t)
	t.Chdir(root)
	project, directory := messageDirectory(t)
	message, err := assignment.Open(directory).AddMessage("T", "tekst\n", []string{"b-app"}, nil, "b-plan", "a-plan")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory+"/.delivery", 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(directory+"/.delivery/b-plan.lock", filelock.Options{Nonblocking: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Release() }()
	d := messageDependencies(herdr, workspace.SystemDependenciesAt(root))
	send := func() (string, error) {
		t.Helper()
		sent, err := d.deliverStoredMessage(io.Discard, project, message)
		if err != nil {
			t.Fatal(err)
		}
		command := &cobra.Command{}
		var out bytes.Buffer
		command.SetOut(&out)
		err = writeSentMessage(command, "text", sent, nil)
		return out.String(), err
	}
	// Nothing is logged yet: the message waits for the delivery in progress.
	if out, err := send(); err != nil || out != "ASSIGNMENT-1\nnot_delivered delivery_in_progress retry\n" {
		t.Fatalf("without a log %q, %v", out, err)
	}
	log := `{"attempts": [{"at": "2026-12-06T18:00:00Z", "outcome": "unknown", "reason": "working_not_observed"}]}`
	if err := os.WriteFile(directory+"/.delivery/"+message.ID+".json", []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := send()
	requireAssignmentError(t, err, "message_not_delivered: ASSIGNMENT-1 unknown working_not_observed; run ply agent message deliver ASSIGNMENT-1 --project b")
	if out != "ASSIGNMENT-1\nunknown working_not_observed\n" || len(herdr.sent) != 0 {
		t.Fatalf("out %q, submitted %q", out, herdr.sent)
	}
}

// A register with a post that cannot be read cannot say who a recipient is:
// deliver --pending fails for the messages it would have tried and sends
// nothing.
func TestAgentMessageDeliverPendingFailsWhenARegisterPostCannotBeRead(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.screen = messageFieldTyped
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
		t.Fatal(err)
	}
	herdr.screen = messageFieldEmpty
	state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "agents", "broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending")
	if err == nil || !strings.HasPrefix(err.Error(), "read agent register: broken.json: ") || out != "" || len(herdr.sent) != 0 {
		t.Fatalf("pending %q, %v, sent %q", out, err, herdr.sent)
	}
	out, err = runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "b")
	if err != nil || strings.Count(out, "\ndelivery: ") != 1 {
		t.Fatalf("show %q, %v", out, err)
	}
	if err := os.Remove(filepath.Join(state, "agents", "broken.json")); err != nil {
		t.Fatal(err)
	}
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending")
	if err != nil || out != "b ASSIGNMENT-1 to:b-plan delivered\n" || len(herdr.sent) != 1 {
		t.Fatalf("pending with a readable register %q, %v, sent %q", out, err, herdr.sent)
	}
}

// The recipient's status is set when its message is delivered, before the
// run tries the next message.
func TestAgentMessageDeliverPendingSetsTheStatusAtEachDelivery(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.screen = messageFieldTyped
	for range 2 {
		if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
			t.Fatal(err)
		}
	}
	herdr.screen = messageFieldEmpty
	var refs []string
	herdr.beforeSend = func() {
		ref := ""
		if posts := messageStatusPosts(t, root, "b"); len(posts) == 1 {
			ref = posts[0].State + " " + posts[0].Ref
		}
		refs = append(refs, ref)
	}
	if _, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"", "working ASSIGNMENT-1"}; !reflect.DeepEqual(refs, want) {
		t.Fatalf("status before each submission %q, want %q", refs, want)
	}
	if posts := messageStatusPosts(t, root, "b"); len(posts) != 1 || posts[0].Ref != "ASSIGNMENT-2" {
		t.Fatalf("status after the run %+v", posts)
	}
}

// A recipient whose post is gone is a lasting reason: the run, the list and a
// later run agree that Ply does not try again, also once the name is
// registered again.
func TestAgentMessageDeliverPendingDoesNotTryAnUnregisteredRecipientAgain(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.screen = messageFieldTyped
	if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
		t.Fatal(err)
	}
	herdr.screen = messageFieldEmpty
	state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if err != nil {
		t.Fatal(err)
	}
	store := agentregister.Open(filepath.Join(state, "agents"), func() time.Time { return registerNow })
	if removed, err := store.Forget("claude:" + messageRecipientID); err != nil || !removed {
		t.Fatalf("forget: %v, %v", removed, err)
	}
	herdr.agents[0].Name = ""
	out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending")
	if err != nil || out != "b ASSIGNMENT-1 to:b-plan not_delivered recipient_not_registered\n" {
		t.Fatalf("pending %q, %v", out, err)
	}
	registerPost(t, agentregister.Record{Actor: "claude:" + messageRecipientID, Name: "b-plan", Project: "b", Repo: "b-app", Cwd: filepath.Join(root, "b", "app")})
	out, err = runMessage(t, herdr, root, "", "assignment", "list", "--project", "b", "--undelivered", "--format", "json")
	if err != nil || !strings.Contains(out, `"reason": "recipient_not_registered"`) || !strings.Contains(out, `"retry": false`) {
		t.Fatalf("list %q, %v", out, err)
	}
	out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending")
	if err != nil || out != "" || len(herdr.sent) != 0 {
		t.Fatalf("pending after the name registered %q, %v, sent %q", out, err, herdr.sent)
	}
}

func TestAgentMessageDeliverPendingStopsRetryingAnAbsentRecipientWithoutADefinition(t *testing.T) {
	for _, tc := range []struct {
		name, reason   string
		defined, retry bool
	}{
		{name: "delegate has left", reason: "recipient_gone"},
		{name: "agent can be restarted", defined: true, reason: "recipient_not_running", retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, herdr := messageWorld(t)
			if tc.defined {
				defineMessageTestAgent(t, root, "b", "b-app", "b-plan")
			}
			herdr.screen = messageFieldTyped
			if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
				t.Fatal(err)
			}
			herdr.agents = nil
			out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "b", "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			var answer pendingAnswer
			decodeAssignmentJSON(t, out, &answer)
			if len(answer.Projects) != 1 || len(answer.Projects[0].Messages) != 1 {
				t.Fatalf("pending %s", out)
			}
			got := answer.Projects[0].Messages[0]
			if !got.Attempted || got.Outcome != agentmessage.OutcomeNotDelivered || got.Reason != tc.reason || got.Retry != tc.retry || len(herdr.sent) != 0 {
				t.Fatalf("pending %+v, sent %q", got, herdr.sent)
			}
		})
	}
}

func defineMessageTestAgent(t *testing.T, root, project, repo, name string) {
	t.Helper()
	editFolderAgentDefinitions(t, root, func(defs *workspacedef.Definitions) {
		for i := range defs.Projects {
			if p := &defs.Projects[i]; p.ID == project {
				p.Agents = append(p.Agents, folderAgent(name, repo))
			}
		}
	})
}

// deliver --pending keeps the post the recipient wrote while the run
// delivered to it: a later message of the same run does not set it working
// either.
func TestAgentMessageDeliverPendingKeepsTheStatusTheRecipientWritesDuringTheRun(t *testing.T) {
	root, herdr := messageWorld(t)
	herdr.screen = messageFieldTyped
	for range 2 {
		if _, err := runMessage(t, herdr, root, "tekst\n", "agent", "message", "send", "b-plan", "--title", "T"); err != nil {
			t.Fatal(err)
		}
	}
	herdr.screen = messageFieldEmpty
	herdr.beforeSend = func() {
		herdr.beforeSend = nil
		if out, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", "claude:"+messageRecipientID, "--pane", "w1:p2", "--state", "done", "--for", "1h"); err != nil {
			t.Fatalf("done %q, %v", out, err)
		}
	}
	out, stderr, err := runMessageWithStderr(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "b")
	if err != nil || len(herdr.sent) != 2 {
		t.Fatalf("pending %q, stderr %q, %v, sent %q", out, stderr, err, herdr.sent)
	}
	if posts := messageStatusPosts(t, root, "b"); len(posts) != 1 || posts[0].State != "done" {
		t.Fatalf("status posts %+v, want the recipient's own done", posts)
	}
}
