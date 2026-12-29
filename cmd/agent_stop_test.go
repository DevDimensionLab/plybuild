package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// agentStopOutput is the JSON of ply agent stop, with the fields that are
// null as nil.
type agentStopOutput struct {
	Kind          string                       `json:"kind"`
	SchemaVersion int                          `json:"schema_version"`
	Name          string                       `json:"name"`
	Project       string                       `json:"project"`
	Running       bool                         `json:"running"`
	Request       *projectRefreshRequestOutput `json:"request"`
	Close         *struct {
		Outcome string  `json:"outcome"`
		Reason  *string `json:"reason"`
		Detail  *string `json:"detail"`
		At      string  `json:"at"`
	} `json:"close"`
}

// stopPlanner is doneAgent as a planner defined in Project a under the name
// delegate, which Herdr shows idle.
func stopPlanner(t *testing.T) (herdr *fakeMessageHerdr, root, actor string) {
	t.Helper()
	herdr, root, actor = doneAgent(t, "claude", "planner")
	defineAgents(t, root, "a", "a-app", "delegate")
	herdr.agents[0].Status = "idle"
	herdr.screens = map[string]string{"w1:p1": messageFieldEmpty}
	return herdr, root, actor
}

// stopStart is the close restart_ready starts for the stop message id.
func stopStart(root, actor, id string) []detachedStart {
	return []detachedStart{{root, []string{"agent", "close", "delegate", "--when-idle", "--project", "a", "--actor", actor, "--stop-message", id}}}
}

// closeStop runs the close of delegate as restart_ready starts it for the
// stop message id, as actor.
func closeStop(t *testing.T, herdr *fakeMessageHerdr, root, actor, id string) (string, error) {
	t.Helper()
	return runDetached(t, herdr, stopStart(root, actor, id)[0])
}

// runStop runs ply agent stop with args from root at now and decodes the
// JSON when args ask for it.
func runStop(t *testing.T, herdr *fakeMessageHerdr, root string, now time.Time, args ...string) (agentStopOutput, string, error) {
	t.Helper()
	d := messageDependencies(herdr, workspace.SystemDependenciesAt(root))
	clock := now
	d.now = func() time.Time { return clock }
	d.sleep = func(x time.Duration) { clock = clock.Add(x) }
	parent := &cobra.Command{Use: "agent"}
	parent.AddCommand(newAgentStopCommand(d))
	parent.SilenceUsage, parent.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	parent.SetOut(&stdout)
	parent.SetErr(&bytes.Buffer{})
	parent.SetArgs(append([]string{"stop"}, args...))
	err := parent.Execute()
	var out agentStopOutput
	if err == nil && slices.Contains(args, "json") {
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
			t.Fatalf("stop %v = %s: %v", args, stdout.String(), err)
		}
	}
	return out, stdout.String(), err
}

// stopJSON is runStop that must succeed with JSON.
func stopJSON(t *testing.T, herdr *fakeMessageHerdr, root string, now time.Time, args ...string) agentStopOutput {
	t.Helper()
	out, _, err := runStop(t, herdr, root, now, append(append([]string{"delegate", "--project", "a"}, args...), "--format", "json")...)
	if err != nil {
		t.Fatalf("stop %v: %v", args, err)
	}
	if out.Kind != "PlyAgentStop@1" || out.SchemaVersion != 1 || out.Name != "delegate" || out.Project != "a" {
		t.Fatalf("stop %v = %+v", args, out)
	}
	return out
}

// stopMessages are the stored stop messages of Project a.
func stopMessages(t *testing.T) []assignment.ViewItem {
	t.Helper()
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	list, err := assignment.Open(dir).ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{"agent-stop:delegate"}})
	if err != nil {
		t.Fatal(err)
	}
	return list.Items
}

// asAgent runs ply assignment with args as the session s of the agent.
func asAgent(t *testing.T, herdr *fakeMessageHerdr, root, session string, args ...string) {
	t.Helper()
	t.Setenv("CLAUDE_CODE_SESSION_ID", session)
	if out, err := runMessage(t, herdr, root, "", append([]string{"assignment"}, append(args, "--project", "a")...)...); err != nil {
		t.Fatalf("assignment %v: %q, %v", args, out, err)
	}
}

// stopRequested is stopPlanner after ply agent stop --request, which the
// agent has taken.
func stopRequested(t *testing.T) (herdr *fakeMessageHerdr, root, actor, id string) {
	t.Helper()
	herdr, root, actor = stopPlanner(t)
	id = stopJSON(t, herdr, root, registerNow, "--request").Request.Assignment
	asAgent(t, herdr, root, "s-1", "take", id, "--revision", "0")
	return herdr, root, actor, id
}

// A read sends nothing; the request sends one message to the agent from Ply,
// and a second request while it is open gives the same message.
func TestAgentStopRequestSendsOnePreparationMessage(t *testing.T) {
	herdr, root, _ := stopPlanner(t)
	read := stopJSON(t, herdr, root, registerNow)
	if !read.Running || read.Request != nil || read.Close != nil || len(stopMessages(t)) != 0 || len(herdr.sent) != 0 {
		t.Fatalf("read = %+v, sent %v", read, herdr.sent)
	}

	out := stopJSON(t, herdr, root, registerNow, "--request")
	r := out.Request
	if !out.Running || out.Close != nil || r == nil || !r.Created || r.State != "available" || r.RequestedAt == "" || r.TakenAt != nil || r.DoneAt != nil ||
		r.Delivery.Outcome != "delivered" || r.Delivery.Reason != nil {
		t.Fatalf("request = %+v %+v", out, r)
	}
	items := stopMessages(t)
	if len(items) != 1 || items[0].ID != r.Assignment || items[0].To != "delegate" || items[0].From != "ply:agent-stop" ||
		items[0].Title != "Forbered stopp: lagre og meld klar" || !reflect.DeepEqual(items[0].Refs, []string{"agent-stop:delegate", "agent-stop-session:claude:s-1"}) ||
		!reflect.DeepEqual(items[0].Repos, []string{"a-app"}) || len(herdr.sent) != 1 {
		t.Fatalf("stored %+v, sent %v", items, herdr.sent)
	}
	message := messagesTo(t, "delegate")
	if len(message) != 1 {
		t.Fatalf("messages %+v", message)
	}
	for _, part := range []string{"«Stop requested by Ply»", "agent-restart", "restart_ready", "done", "lukker fanen"} {
		if !strings.Contains(message[0].Text, part) {
			t.Fatalf("text %q lacks %q", message[0].Text, part)
		}
	}

	again := stopJSON(t, herdr, root, registerNow, "--request")
	if again.Request == nil || again.Request.Created || again.Request.Assignment != r.Assignment || again.Request.RequestedAt != r.RequestedAt ||
		len(stopMessages(t)) != 1 || len(herdr.sent) != 1 {
		t.Fatalf("second request = %+v, sent %v", again.Request, herdr.sent)
	}
	if _, text, err := runStop(t, herdr, root, registerNow, "delegate", "--project", "a"); err != nil ||
		text != "Running: true\nRequest: "+r.Assignment+" available, delivery delivered\nClose: none\n" {
		t.Fatalf("text %q, %v", text, err)
	}
}

// An agent that does not run gets no message: it would wait for the next
// session.
func TestAgentStopOfAnAgentThatDoesNotRunSendsNothing(t *testing.T) {
	herdr, root, _ := stopPlanner(t)
	herdr.agents = nil
	out := stopJSON(t, herdr, root, registerNow, "--request")
	if out.Running || out.Request != nil || out.Close != nil || len(stopMessages(t)) != 0 || len(herdr.sent) != 0 {
		t.Fatalf("stop = %+v, sent %v", out, herdr.sent)
	}
}

// The command is for agents defined in the Project.
func TestAgentStopRefusesAnAgentWithoutDefinition(t *testing.T) {
	herdr, root, _ := doneAgent(t, "claude", "planner")
	defineAgents(t, root, "a", "a-app", "other")
	_, _, err := runStop(t, herdr, root, registerNow, "delegate", "--project", "a", "--request", "--format", "json")
	if err == nil || !strings.Contains(err.Error(), "agent delegate not found in Project a") || len(stopMessages(t)) != 0 || len(herdr.sent) != 0 {
		t.Fatalf("stop of an undefined agent: %v, sent %v", err, herdr.sent)
	}
}

// The agent takes the message, reports restart_ready and marks the message
// done; Ply closes its tab when Herdr shows it idle. The agent is gone, not
// one a message starts again, and the read says closed.
func TestAgentStopClosesThePlannerWhenItIsReady(t *testing.T) {
	herdr, root, actor, id := stopRequested(t)
	if err := os.WriteFile(filepath.Join(root, "a", "app", "untracked"), []byte("work"), 0o644); err != nil {
		t.Fatal(err)
	}
	taken := stopJSON(t, herdr, root, registerNow)
	if taken.Request == nil || taken.Request.State != "taken" || taken.Request.TakenAt == nil || taken.Close != nil || !taken.Running {
		t.Fatalf("taken = %+v", taken)
	}
	store := agentregister.Open(registerDirectory(), func() time.Time { return registerNow })
	child := agentregister.Record{Name: "review", Actor: "codex:review", Role: "reviewer", Project: "a", Provider: "codex", Cwd: root, StartedBy: agentregister.StartedByPly, StartedByAgent: new("delegate"), ResumeWorkspace: "w1"}
	if _, err := store.Put(child); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetResume(actor, "w1"); err != nil {
		t.Fatal(err)
	}
	starts := setAgentState(t, herdr, root, actor, "restart_ready")
	if want := stopStart(root, actor, id); !reflect.DeepEqual(starts, want) {
		t.Fatalf("started %+v, want %+v", starts, stopStart(root, actor, id))
	}
	// The skill marks the message done after restart_ready, while the close
	// waits for the turn to end.
	waits := idleWhenWaitedFor(herdr, func() { asAgent(t, herdr, root, "s-1", "done", id) })
	if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "delegate closed\n" || *waits != 1 || !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
		t.Fatalf("close returned %q, %v after %d waits and closed %v", out, err, *waits, herdr.closedTabs)
	}
	log := closeLog(t, root)
	if len(log) != 1 || log[0].Code != "closed" || log[0].ReasonCode != "closed" || log[0].Message != id || log[0].Reason != "" {
		t.Fatalf("close log %+v", log)
	}
	if _, found, err := store.Find(actor); err != nil || found {
		t.Fatalf("planner post after close: found=%t, %v", found, err)
	}

	if _, found, err := store.Find(child.Actor); err != nil || !found {
		t.Fatalf("reviewer after planner stop: found=%t, %v", found, err)
	}
	closed := stopJSON(t, herdr, root, registerNow)
	if closed.Running || closed.Request == nil || closed.Request.Assignment != id || closed.Request.State != "done" || closed.Request.DoneAt == nil ||
		closed.Close == nil || closed.Close.Outcome != "closed" || closed.Close.Reason == nil || *closed.Close.Reason != "closed" || closed.Close.Detail != nil || closed.Close.At != log[0].At {
		t.Fatalf("closed = %+v %+v", closed, closed.Close)
	}
}

func TestAgentStopReportsAClosedTabWithAWarning(t *testing.T) {
	herdr, root, actor, id := stopRequested(t)
	setAgentState(t, herdr, root, actor, "restart_ready")
	asAgent(t, herdr, root, "s-1", "done", id)
	idleWhenWaitedFor(herdr, nil)
	d := agentRegisterDependencies{
		state: func() (string, error) {
			if len(herdr.closedTabs) != 0 {
				return "", errors.New("register unavailable after close")
			}
			return systemAbsoluteStateDirectory()
		},
		workspace: workspace.SystemDependenciesAt(root),
		herdr:     herdr,
		lifecycle: herdr,
		now:       func() time.Time { return registerNow },
	}
	cmd := newAgentCloseCommand(d)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs(stopStart(root, actor, id)[0].args[2:])
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "the tab is closed, but the agent post could not be retired") {
		t.Fatalf("close error = %v", err)
	}
	log := closeLog(t, root)
	out := stopJSON(t, herdr, root, registerNow)
	if len(log) != 1 || out.Running || out.Close == nil || out.Close.Outcome != "closed" ||
		out.Close.Reason == nil || *out.Close.Reason != "closed" || out.Close.Detail == nil || *out.Close.Detail != log[0].Reason {
		t.Fatalf("log %+v, close %+v", log, out.Close)
	}
}

func TestAgentStopRefusesLoggedCloseWithoutAReasonCode(t *testing.T) {
	herdr, root, _, id := stopRequested(t)
	logCloseWithoutReasonCode(t, root, id)
	_, stdout, err := runStop(t, herdr, root, registerNow, "delegate", "--project", "a", "--format", "json")
	if stdout != "" || err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "reason_code") {
		t.Fatalf("stop = %q, %v", stdout, err)
	}
}

func logCloseWithoutReasonCode(t *testing.T, root, id string) {
	t.Helper()
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	log, err := project.Data().AgentChoice()
	if err != nil {
		t.Fatal(err)
	}
	if err := agentchoice.Append(log, agentchoice.Entry{
		At: registerNow.Format(time.RFC3339), Event: agentchoice.EventAgentClose,
		Target: "delegate", Code: "declined", Reason: "the agent has no status post", Message: id,
	}); err != nil {
		t.Fatal(err)
	}
}

// A message delivered after the agent reported ready sets it working: the
// close leaves the tab and the read says why.
func TestAgentStopLeavesThePlannerWhenAMessageArrivesAfterItIsReady(t *testing.T) {
	herdr, root, actor, id := stopRequested(t)
	starts := setAgentState(t, herdr, root, actor, "restart_ready")
	asAgent(t, herdr, root, "s-1", "done", id)
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	idleWhenWaitedFor(herdr, func() {
		t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
		if out, stderr, err := runMessageWithStderr(t, herdr, root, "text", "agent", "message", "send", "delegate", "--title", "T"); err != nil || !strings.HasSuffix(out, "\ndelivered\n") || stderr != "" {
			t.Fatalf("send %q, stderr %q, error %v", out, stderr, err)
		}
	})
	if out, err := runDetached(t, herdr, starts[0]); out != "" || err == nil || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "status_not_ready", "working")
	out := stopJSON(t, herdr, root, registerNow)
	if !out.Running || out.Close == nil || out.Close.Outcome != "not_closed" ||
		out.Close.Reason == nil || *out.Close.Reason != "status_not_ready" ||
		out.Close.Detail == nil || *out.Close.Detail != "the agent's status is working, not restart_ready" {
		t.Fatalf("read = %+v %+v", out, out.Close)
	}
}

// A request is bound to the session that ran when it was made: a session
// started again with the name may take it and report ready, but nothing
// closes it. A new request is made for the new session.
func TestAgentStopLeavesASessionTheRequestWasNotFor(t *testing.T) {
	herdr, root, actor := stopPlanner(t)
	id := stopJSON(t, herdr, root, registerNow, "--request").Request.Assignment

	store := agentregister.Open(registerDirectory(), func() time.Time { return registerNow })
	post, err := agentPost(store, actor)
	if err != nil {
		t.Fatal(err)
	}
	post.Actor = "claude:s-2"
	if _, err := store.Put(post); err != nil {
		t.Fatal(err)
	}
	herdr.agents[0].Session = "s-2"
	asAgent(t, herdr, root, "s-2", "take", id, "--revision", "0")
	if starts := setAgentState(t, herdr, root, "claude:s-2", "restart_ready"); len(starts) != 0 {
		t.Fatalf("restart_ready of another session started %+v", starts)
	}
	asAgent(t, herdr, root, "s-2", "done", id)
	idleWhenWaitedFor(herdr, nil)
	if out, err := closeStop(t, herdr, root, "claude:s-2", id); out != "" || err == nil || !strings.Contains(err.Error(), "for claude:s-1") || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	if log := closeLog(t, root); len(log) != 1 || log[0].Code != "declined" || log[0].Message != id {
		t.Fatalf("close log %+v", log)
	}

	again := stopJSON(t, herdr, root, registerNow, "--request")
	if again.Request == nil || !again.Request.Created || again.Request.Assignment == id {
		t.Fatalf("request for the new session = %+v", again.Request)
	}
	if items := stopMessages(t); len(items) != 2 || !slices.Contains(items[1].Refs, "agent-stop-session:claude:s-2") {
		t.Fatalf("stored %+v", items)
	}
}

// A stop request the agent answered (the stop is blocked) closes nothing,
// also when the session later reports restart_ready for a restart of its own.
func TestAgentStopRequestAnsweredByTheAgentClosesNothing(t *testing.T) {
	herdr, root, actor, id := stopRequested(t)
	if out, err := runMessage(t, herdr, root, "Kan ikke stoppe: ucommittet arbeid uten fullmakt.\n", "agent", "message", "reply", id, "--project", "a"); err != nil {
		t.Fatalf("reply %q, %v", out, err)
	}
	if starts := setAgentState(t, herdr, root, actor, "restart_ready"); len(starts) != 0 {
		t.Fatalf("restart_ready after the answer started %+v", starts)
	}
	idleWhenWaitedFor(herdr, nil)
	if out, err := closeStop(t, herdr, root, actor, id); out != "" || err == nil || !strings.Contains(err.Error(), "answered") || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	if log := closeLog(t, root); len(log) != 1 || log[0].Code != "declined" || log[0].Message != id {
		t.Fatalf("close log %+v", log)
	}
}

// A request the agent answered reads at once as not closed, answered, at the
// time of the answer; a logged close of the request goes before it.
func TestAgentStopReadsAnAnsweredRequestAsNotClosed(t *testing.T) {
	herdr, root, _, id := stopRequested(t)
	if out, err := runMessage(t, herdr, root, "Kan ikke stoppe: ucommittet arbeid uten fullmakt.\n", "agent", "message", "reply", id, "--project", "a"); err != nil {
		t.Fatalf("reply %q, %v", out, err)
	}
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	list, err := assignment.Open(dir).ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{id}})
	if err != nil || len(list.Items) != 2 || list.Items[1].To != "ply:agent-stop" {
		t.Fatalf("request and reply %+v, %v", list.Items, err)
	}
	answeredAt := list.Items[1].CreatedAt
	out := stopJSON(t, herdr, root, registerNow)
	if !out.Running || out.Close == nil || out.Close.Outcome != "not_closed" || out.Close.Reason == nil || *out.Close.Reason != "answered" || out.Close.Detail != nil || out.Close.At != answeredAt {
		t.Fatalf("read = %+v %+v", out, out.Close)
	}
	herdr.agents = nil
	if gone := stopJSON(t, herdr, root, registerNow); gone.Close == nil || *gone.Close.Reason != "answered" {
		t.Fatalf("read of a gone agent = %+v", gone.Close)
	}

	herdr, root, actor, id := stopRequested(t)
	setAgentState(t, herdr, root, actor, "restart_ready")
	asAgent(t, herdr, root, "s-1", "done", id)
	if _, err := runMessage(t, herdr, root, "Blokkert.\n", "agent", "message", "reply", id, "--project", "a"); err != nil {
		t.Fatal(err)
	}
	idleWhenWaitedFor(herdr, nil)
	if _, err := closeStop(t, herdr, root, actor, id); err == nil {
		t.Fatal("the close of an answered request closed")
	}
	log := closeLog(t, root)
	if out := stopJSON(t, herdr, root, registerNow); len(log) != 1 || out.Close == nil || out.Close.At != log[0].At ||
		out.Close.Reason == nil || *out.Close.Reason != "stop_blocked" || out.Close.Detail == nil || *out.Close.Detail != log[0].Reason {
		t.Fatalf("logged %+v, read %+v", log, out.Close)
	}
}

// A stop request is used once: after its close is logged as not closed, a
// later restart_ready of the same session closes nothing.
func TestAgentStopRequestWithALoggedCloseClosesNothingMore(t *testing.T) {
	herdr, root, actor, id := stopRequested(t)
	starts := setAgentState(t, herdr, root, actor, "restart_ready")
	asAgent(t, herdr, root, "s-1", "done", id)
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	herdr.screens["w1:p1"] = messageFieldTyped
	idleWhenWaitedFor(herdr, nil)
	if out, err := runDetached(t, herdr, starts[0]); out != "" || err == nil || len(herdr.closedTabs) != 0 {
		t.Fatalf("first close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	herdr.screens["w1:p1"] = messageFieldEmpty
	if starts := setAgentState(t, herdr, root, actor, "restart_ready"); len(starts) != 0 {
		t.Fatalf("a later restart_ready started %+v", starts)
	}
	if out, err := closeStop(t, herdr, root, actor, id); out != "" || err == nil || !strings.Contains(err.Error(), "already") || len(herdr.closedTabs) != 0 {
		t.Fatalf("second close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	if log := closeLog(t, root); len(log) != 2 || log[1].Message != id || log[1].Code != "declined" {
		t.Fatalf("close log %+v", log)
	}
}

// The close is of the request that started it: a newer request made while
// it waits is not chosen, and the outcome is logged with the first one, so
// the read of the newer request has no close yet.
func TestAgentStopCloseIsOfTheRequestThatStartedIt(t *testing.T) {
	herdr, root, actor, id := stopRequested(t)
	starts := setAgentState(t, herdr, root, actor, "restart_ready")
	asAgent(t, herdr, root, "s-1", "done", id)
	if !reflect.DeepEqual(starts, stopStart(root, actor, id)) {
		t.Fatalf("started %+v", starts)
	}
	newer := ""
	idleWhenWaitedFor(herdr, func() {
		t.Setenv("CLAUDE_CODE_SESSION_ID", "")
		newer = stopJSON(t, herdr, root, registerNow, "--request").Request.Assignment
	})
	if out, err := runDetached(t, herdr, starts[0]); out != "" || err == nil || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	if log := closeLog(t, root); newer == id || len(log) != 1 || log[0].Message != id {
		t.Fatalf("close log %+v, newer %s", log, newer)
	}
	if out := stopJSON(t, herdr, root, registerNow); out.Request == nil || out.Request.Assignment != newer || out.Close != nil {
		t.Fatalf("read = %+v %+v", out.Request, out.Close)
	}
}

// Every outcome is logged with the stop message, also a decline before the
// wait.
func TestAgentStopEarlyDeclineIsLoggedWithTheRequest(t *testing.T) {
	herdr, root, _, id := stopRequested(t)
	waits := idleWhenWaitedFor(herdr, nil)
	if out, err := closeStop(t, herdr, root, "claude:earlier", id); out != "" || err == nil || *waits != 0 {
		t.Fatalf("close returned %q, %v after %d waits", out, err, *waits)
	}
	if log := closeLog(t, root); len(log) != 1 || log[0].Code != "declined" || log[0].Message != id {
		t.Fatalf("close log %+v", log)
	}
	if out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--project", "a", "--stop-message", id); out != "" || err == nil || !strings.Contains(err.Error(), "--stop-message") {
		t.Fatalf("--stop-message without --when-idle: %q, %v", out, err)
	}
}

// Text the owner has typed into the planner's field is not lost: the tab
// stays and the log says why.
func TestAgentStopLeavesAPlannerWithTextInItsField(t *testing.T) {
	herdr, root, actor, id := stopRequested(t)
	starts := setAgentState(t, herdr, root, actor, "restart_ready")
	asAgent(t, herdr, root, "s-1", "done", id)
	herdr.screens["w1:p1"] = messageFieldTyped
	idleWhenWaitedFor(herdr, nil)
	if out, err := runDetached(t, herdr, starts[0]); out != "" || err == nil || !strings.Contains(err.Error(), "input field has text") || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	requireCloseLog(t, root, "stopped", "stopped", "input field has text")
}

// A request done without a close Ply logged is not closed once the close
// would have ended: the read says so without storing anything. An agent
// that is gone without a logged close has no close.
func TestAgentStopReportsACloseThatWasNotObserved(t *testing.T) {
	herdr, root, _, id := stopRequested(t)
	asAgent(t, herdr, root, "s-1", "done", id)
	done := stopJSON(t, herdr, root, registerNow)
	if done.Request == nil || done.Request.DoneAt == nil || done.Close != nil {
		t.Fatalf("done = %+v", done)
	}
	doneAt, err := time.Parse(time.RFC3339, *done.Request.DoneAt)
	if err != nil {
		t.Fatal(err)
	}
	if soon := stopJSON(t, herdr, root, doneAt.Add(30*time.Minute)); soon.Close != nil {
		t.Fatalf("within the wait = %+v", soon.Close)
	}
	late := stopJSON(t, herdr, root, doneAt.Add(36*time.Minute))
	if !late.Running || late.Close == nil || late.Close.Outcome != "not_closed" || late.Close.Reason == nil || *late.Close.Reason != "close_not_observed" ||
		late.Close.Detail != nil || late.Close.At != doneAt.Add(35*time.Minute).UTC().Format(time.RFC3339) {
		t.Fatalf("after the wait = %+v %+v", late, late.Close)
	}
	if len(closeLog(t, root)) != 0 || len(stopMessages(t)) != 1 {
		t.Fatal("the read stored something")
	}
	herdr.agents = nil
	if gone := stopJSON(t, herdr, root, doneAt.Add(36*time.Minute)); gone.Running || gone.Close != nil || gone.Request == nil {
		t.Fatalf("gone = %+v", gone)
	}
}

// restart_ready closes a planner only after a stop message the same session
// has taken or done; an ordinary restart_ready starts nothing.
func TestAgentStatusRestartReadyStartsTheCloseOnlyAfterAStopRequest(t *testing.T) {
	for _, c := range []struct {
		name   string
		before func(t *testing.T, herdr *fakeMessageHerdr, root, id string)
		starts bool
	}{
		{"no request", nil, false},
		{"open request", func(*testing.T, *fakeMessageHerdr, string, string) {}, false},
		{"taken by another session", func(t *testing.T, herdr *fakeMessageHerdr, root, id string) {
			asAgent(t, herdr, root, "other", "take", id, "--revision", "0")
		}, false},
		{"taken by the agent", func(t *testing.T, herdr *fakeMessageHerdr, root, id string) {
			asAgent(t, herdr, root, "s-1", "take", id, "--revision", "0")
		}, true},
		{"done by the agent", func(t *testing.T, herdr *fakeMessageHerdr, root, id string) {
			asAgent(t, herdr, root, "s-1", "take", id, "--revision", "0")
			asAgent(t, herdr, root, "s-1", "done", id)
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor := stopPlanner(t)
			if c.before != nil {
				c.before(t, herdr, root, stopJSON(t, herdr, root, registerNow, "--request").Request.Assignment)
			}
			id := ""
			if c.before != nil {
				id = stopMessages(t)[0].ID
			}
			t.Setenv("CLAUDE_CODE_SESSION_ID", "s-1")
			var want []detachedStart
			if c.starts {
				want = stopStart(root, actor, id)
			}
			if starts := setAgentState(t, herdr, root, actor, "restart_ready"); !reflect.DeepEqual(starts, want) {
				t.Fatalf("started %+v, want %+v", starts, want)
			}
		})
	}
}

// The close of a planner needs its restart_ready post and the stop message
// done by its session; otherwise the tab is left and the log says why.
func TestCloseWhenIdleLeavesAPlannerThatIsNotReady(t *testing.T) {
	for _, c := range []struct {
		name, state, reason string
		done                bool
	}{
		{"the message is not done", "restart_ready", "not done", false},
		{"the post is not restart_ready", "done", "not restart_ready", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor, id := stopRequested(t)
			if c.done {
				asAgent(t, herdr, root, "s-1", "done", id)
			}
			setAgentState(t, herdr, root, actor, c.state)
			idleWhenWaitedFor(herdr, nil)
			out, err := closeStop(t, herdr, root, actor, id)
			if out != "" || err == nil || !strings.Contains(err.Error(), c.reason) || len(herdr.closedTabs) != 0 {
				t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
			}
			if log := closeLog(t, root); len(log) != 1 || log[0].Code != "declined" || log[0].Message != id {
				t.Fatalf("close log %+v", log)
			}
		})
	}
}

// A planner closed without its stop message is left without waiting.
func TestCloseWhenIdleLeavesAPlannerWithoutAStopMessage(t *testing.T) {
	herdr, root, actor := stopPlanner(t)
	setAgentState(t, herdr, root, actor, "restart_ready")
	waits := idleWhenWaitedFor(herdr, nil)
	out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--when-idle", "--project", "a", "--actor", actor)
	if out != "" || err == nil || !strings.Contains(err.Error(), "--stop-message") || *waits != 0 || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v after %d waits and closed %v", out, err, *waits, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "stop_request_missing", "--stop-message")
}

// sendToDelegateAt sends a message from the owner to delegate with the
// delivery clock at at and returns its ID.
func sendToDelegateAt(t *testing.T, herdr *fakeMessageHerdr, root string, at time.Time) string {
	t.Helper()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
	d := messageDependencies(herdr, workspace.SystemDependenciesAt(root))
	d.now = func() time.Time { return at }
	agent := &cobra.Command{Use: "agent"}
	agent.AddCommand(newAgentMessageCommand(d))
	agent.SilenceUsage, agent.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	agent.SetOut(&stdout)
	agent.SetErr(&bytes.Buffer{})
	agent.SetIn(strings.NewReader("text"))
	agent.SetArgs([]string{"message", "send", "delegate", "--title", "T"})
	if err := agent.Execute(); err != nil || !strings.HasSuffix(stdout.String(), "\ndelivered\n") {
		t.Fatalf("send %q, error %v", stdout.String(), err)
	}
	id, _, _ := strings.Cut(stdout.String(), "\n")
	return id
}

// Only a message delivered after the stop request was made holds a planner
// that is ready: an older one, delivered and never taken, waits in Ply for
// the next start.
func TestAgentStopCountsOnlyMessagesDeliveredAfterTheRequest(t *testing.T) {
	for _, c := range []struct {
		name       string
		offset     time.Duration
		corrupt    bool
		wantReason string
	}{
		{"an older message", -24 * time.Hour, false, "closed"},
		{"a message after the request", time.Second, false, "message_not_taken"},
		{"a message with an unreadable delivery time", time.Second, true, "delivery_unreadable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor, id := stopRequested(t)
			requests := stopMessages(t)
			if len(requests) != 1 {
				t.Fatalf("stop messages %+v", requests)
			}
			created, err := time.Parse(time.RFC3339, requests[0].CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			message := sendToDelegateAt(t, herdr, root, created.Add(c.offset))
			if c.corrupt {
				corruptMessageDeliveryTime(t, root, message)
			}
			starts := setAgentState(t, herdr, root, actor, "restart_ready")
			asAgent(t, herdr, root, "s-1", "done", id)
			idleWhenWaitedFor(herdr, nil)
			out, err := runDetached(t, herdr, starts[0])
			if c.wantReason == "closed" {
				if err != nil || out != "delegate closed\n" || !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
					t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
				}
				return
			}
			if out != "" || err == nil || !strings.Contains(err.Error(), message) || len(herdr.closedTabs) != 0 {
				t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
			}
			read := stopJSON(t, herdr, root, registerNow)
			log := closeLog(t, root)
			if len(log) != 1 || read.Close == nil || read.Close.Outcome != "not_closed" || read.Close.Reason == nil ||
				*read.Close.Reason != c.wantReason || read.Close.Detail == nil || *read.Close.Detail != log[0].Reason {
				t.Fatalf("log %+v, close %+v, want %s with logged detail", log, read.Close, c.wantReason)
			}
		})
	}
}
