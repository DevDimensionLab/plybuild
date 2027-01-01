package cmd

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// detachedStart is one Ply command a status command started detached.
type detachedStart struct {
	dir  string
	args []string
}

// doneAgent registers this session, of provider, as delegate with role in
// Project a from a clean Git worktree, where Herdr shows it working alone in
// its tab, with an empty input field.
func doneAgent(t *testing.T, provider, role string) (herdr *fakeMessageHerdr, root, actor string) {
	t.Helper()
	root = newAssignmentWorkspace(t)
	claude, codex := "s-1", ""
	if provider == "codex" {
		claude, codex = "", "s-1"
	}
	registerSession(t, claude, codex)
	cwd := filepath.Join(root, "a", "app")
	loopGit(t, cwd, "init")
	herdr = &fakeMessageHerdr{screen: messageFieldEmpty, fakeAgentHerdr: fakeAgentHerdr{
		agents: []agentwork.Observation{herdrAgent(provider, "s-1", "w1:p1", "w1:t1", cwd)},
		tabs:   []agentwork.Tab{{Workspace: "w1", ID: "w1:t1"}, {Workspace: "w1", ID: "w1:t2"}},
		panes:  []agentwork.Pane{{ID: "w1:p1", Tab: "w1:t1"}, {ID: "w1:p2", Tab: "w1:t2"}},
	}}
	agentHelloJSON(t, &herdr.fakeAgentHerdr, cwd, "--name", "delegate", "--role", role, "--project", "a", "--repo", "a-app")
	return herdr, root, provider + ":s-1"
}

func adoptAgentWorktree(t *testing.T, cwd string) {
	t.Helper()
	loopGit(t, cwd, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"-c", "commit.gpgSign=false", "commit", "--allow-empty", "-m", "Fixture")
	oid := loopGit(t, cwd, "rev-parse", "HEAD")
	ref := loopGit(t, cwd, "symbolic-ref", "HEAD")
	out, err := runWorkspaceView(t, taskwork.SystemDependencies(), "epic", "adopt", "work",
		"--title", "Work", "--project", "a", "--repo", "a-app", "--worktree", cwd, "--ref", ref, "--expected-oid", oid)
	if err != nil {
		t.Fatalf("epic adopt: %v\n%s", err, out)
	}
}

// setAgentState runs ply agent-status set for actor from the agent's worktree
// and returns the commands it started detached.
func setAgentState(t *testing.T, herdr *fakeMessageHerdr, root, actor, state string) []detachedStart {
	t.Helper()
	starts, stderr, err := setAgentStateWith(t, herdr, root, actor, state, nil)
	if err != nil || stderr != "" {
		t.Fatalf("set %s: stderr %q, error %v", state, stderr, err)
	}
	return starts
}

func setAgentStateWith(t *testing.T, herdr *fakeMessageHerdr, root, actor, state string, startErr error) ([]detachedStart, string, error) {
	t.Helper()
	var starts []detachedStart
	command := newAgentStatusCommand(agentRegisterDependencies{state: systemAbsoluteStateDirectory,
		workspace: workspace.SystemDependenciesAt(filepath.Join(root, "a", "app")), herdr: &herdr.fakeAgentHerdr, now: func() time.Time { return registerNow },
		detach: func(dir string, args ...string) error {
			starts = append(starts, detachedStart{dir, args})
			return startErr
		}})
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"set", "--project", "a", "--actor", actor, "--pane", "w1:p1", "--state", state, "--for", "1h"})
	err := command.Execute()
	if err == nil && !strings.HasPrefix(stdout.String(), actor+" "+state+" w1:p1 ") {
		t.Fatalf("set %s printed %q", state, stdout.String())
	}
	return starts, stderr.String(), err
}

// runDetached runs a command done started, as the detached process would:
// from its directory, with the same Herdr.
func runDetached(t *testing.T, herdr *fakeMessageHerdr, start detachedStart) (string, error) {
	t.Helper()
	if len(start.args) == 0 || start.args[0] != "agent" {
		t.Fatalf("detached command %v is no ply agent command", start.args)
	}
	parent := &cobra.Command{Use: "agent"}
	d := workspace.SystemDependenciesAt(start.dir)
	parent.AddCommand(newAgentRegisterCommands(agentRegisterDependencies{state: systemAbsoluteStateDirectory,
		workspace: d, herdr: &herdr.fakeAgentHerdr, lifecycle: &herdr.fakeAgentHerdr, now: func() time.Time { return registerNow },
		messages: func() agentMessageDependencies { return messageDependencies(herdr, d) },
	})...)
	parent.SilenceUsage, parent.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	parent.SetOut(&stdout)
	parent.SetErr(io.Discard)
	parent.SetArgs(start.args[1:])
	err := parent.Execute()
	return stdout.String(), err
}

// startedBy registers starter as a live agent of Project a in the pane of tab
// w1:t2 and the delegate's post as started by it, then gives the session back
// to the delegate.
func startedBy(t *testing.T, herdr *fakeMessageHerdr, root, actor, starter string) {
	t.Helper()
	cwd := filepath.Join(root, "a", "app")
	herdr.agents = append(herdr.agents, herdrAgent("claude", "s-0", "w1:p2", "w1:t2", cwd))
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-0")
	t.Setenv("CODEX_THREAD_ID", "")
	agentHelloJSON(t, &herdr.fakeAgentHerdr, cwd, "--name", starter, "--role", "planner", "--project", "a", "--repo", "a-app")
	store := agentregister.Open(registerDirectory(), func() time.Time { return registerNow })
	post, err := agentPost(store, actor)
	if err != nil {
		t.Fatal(err)
	}
	post.StartedByAgent = &starter
	if _, err := store.Put(post); err != nil {
		t.Fatal(err)
	}
	provider, session, _ := strings.Cut(actor, ":")
	if provider == "claude" {
		t.Setenv("CLAUDE_CODE_SESSION_ID", session)
	} else {
		t.Setenv("CLAUDE_CODE_SESSION_ID", "")
		t.Setenv("CODEX_THREAD_ID", session)
	}
}

// messagesTo are the messages to name stored in Project a.
func messagesTo(t *testing.T, name string) []assignment.Assignment {
	t.Helper()
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	view, err := assignment.Open(dir).ListAll(assignment.Filter{View: assignment.ViewAvailable})
	if err != nil {
		t.Fatal(err)
	}
	var to []assignment.Assignment
	for _, item := range view.Items {
		if item.To != name {
			continue
		}
		message, err := assignment.Open(dir).Read(item.ID)
		if err != nil {
			t.Fatal(err)
		}
		to = append(to, message)
	}
	return to
}

// closeLog is what ply agent choose log --name delegate shows of closes in
// Project a.
func closeLog(t *testing.T, root string) []agentchoice.Entry {
	t.Helper()
	return delegateLog(t, root, agentchoice.EventAgentClose)
}

// delegateLog is what ply agent choose log --name delegate shows of event in
// Project a.
func delegateLog(t *testing.T, root, event string) []agentchoice.Entry {
	t.Helper()
	command := newAgentChooseLogCommand(workspace.SystemDependenciesAt(root))
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetArgs([]string{"--project", "a", "--name", "delegate", "--format", "json"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var log struct {
		Entries []agentchoice.Entry      `json:"entries"`
		Invalid []agentchoice.InvalidLog `json:"invalid"`
	}
	decodeAssignmentJSON(t, stdout.String(), &log)
	if len(log.Invalid) != 0 {
		t.Fatalf("invalid log %+v", log.Invalid)
	}
	return slices.DeleteFunc(log.Entries, func(e agentchoice.Entry) bool { return e.Event != event })
}

// requireResumeMark requires the post of actor to carry the mark of a closed
// session with workspace, or none when workspace is "".
func requireResumeMark(t *testing.T, actor, workspace string) {
	t.Helper()
	post, err := agentPost(agentregister.Open(registerDirectory(), func() time.Time { return registerNow }), actor)
	if err != nil || post.ResumeWorkspace != workspace {
		t.Fatalf("post %+v, %v, want the resume mark %q", post, err, workspace)
	}
}

// requireCloseLog requires one logged close of delegate with code and a
// reason that contains reason.
func requireCloseLog(t *testing.T, root, code, reasonCode, reason string) {
	t.Helper()
	log := closeLog(t, root)
	if len(log) != 1 || log[0].Target != "delegate" || log[0].Code != code || log[0].ReasonCode != reasonCode || !strings.Contains(log[0].Reason, reason) || (reason == "") != (log[0].Reason == "") {
		t.Fatalf("close log %+v, want one %s of delegate with reason code %q and reason containing %q", log, code, reasonCode, reason)
	}
}

// idleWhenWaitedFor makes Herdr show the agent idle when Ply waits for it and
// returns the waits made.
func idleWhenWaitedFor(herdr *fakeMessageHerdr, before func()) *int {
	waits := 0
	herdr.waitForAgent = func(agentwork.Identity, []string, *uint64) (agentwork.Observation, error) {
		waits++
		if before != nil {
			before()
		}
		herdr.agents[0].Status = "idle"
		return herdr.agents[0], nil
	}
	return &waits
}

// done from a delegate or a reviewer starts one detached close of that agent
// from the workspace root; another role or state starts nothing.
func TestAgentStatusDoneStartsTheCloseOfADelegateOrReviewer(t *testing.T) {
	for _, c := range []struct {
		role, state string
		starts      bool
	}{
		{"delegate", "done", true},
		{"reviewer", "done", true},
		{"planner", "done", false},
		{"developer", "done", false},
		{"delegate", "working", false},
		{"delegate", "waiting_background", false},
		{"reviewer", "failed", false},
	} {
		t.Run(c.role+" "+c.state, func(t *testing.T) {
			herdr, root, actor := doneAgent(t, "claude", c.role)
			starts := setAgentState(t, herdr, root, actor, c.state)
			var want []detachedStart
			if c.starts {
				want = []detachedStart{{root, []string{"agent", "close", "delegate", "--when-idle", "--project", "a", "--actor", actor}}}
			}
			if !reflect.DeepEqual(starts, want) {
				t.Fatalf("started %+v, want %+v", starts, want)
			}
			if len(herdr.closedTabs) != 0 || len(closeLog(t, root)) != 0 {
				t.Fatalf("set closed %v and logged %+v itself", herdr.closedTabs, closeLog(t, root))
			}
		})
	}
}

// A post in another Project than the agent's own says nothing about the
// agent's work there, so it starts no close.
func TestAgentStatusDoneInAnotherProjectStartsNoClose(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	records, _, err := agentregister.Open(registerDirectory(), func() time.Time { return registerNow }).List()
	if err != nil || len(records) != 1 {
		t.Fatalf("register %+v, %v", records, err)
	}
	records[0].Project, records[0].Repo = "b", "b-app"
	if _, err := agentregister.Open(registerDirectory(), func() time.Time { return registerNow }).Put(records[0]); err != nil {
		t.Fatal(err)
	}
	if starts := setAgentState(t, herdr, root, actor, "done"); len(starts) != 0 {
		t.Fatalf("started %+v", starts)
	}
}

// A close that cannot be started is a warning: the post stands.
func TestAgentStatusDoneWarnsWhenTheCloseCannotStart(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	starts, stderr, err := setAgentStateWith(t, herdr, root, actor, "done", errors.New("no process"))
	if err != nil || len(starts) != 1 || stderr != "warning: could not start the close of delegate: no process\n" {
		t.Fatalf("starts %+v, stderr %q, error %v", starts, stderr, err)
	}
	if posts := messageStatusPosts(t, root, "a"); len(posts) != 1 || posts[0].State != "done" {
		t.Fatalf("posts %+v", posts)
	}
}

// The close a done post started waits until Herdr shows the agent idle or
// done, for at most half an hour, then closes the tab and logs it. The
// registration stays as gone.
func TestDoneAgentIsClosedWhenHerdrShowsItIdle(t *testing.T) {
	for _, c := range []struct{ name, provider, role, shown string }{
		{"Claude delegate whose turn has ended", "claude", "delegate", "idle"},
		{"Claude delegate still in its turn", "claude", "delegate", "working"},
		{"Codex delegate still in its turn", "codex", "delegate", "working"},
		{"Claude reviewer Herdr shows done", "claude", "reviewer", "done"},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor := doneAgent(t, c.provider, c.role)
			agentHelloJSON(t, &herdr.fakeAgentHerdr, filepath.Join(root, "a", "app"), "--name", "delegate", "--role", c.role, "--project", "a", "--model", "review-model")
			dir, err := inboxV2Directory(workspace.SystemDependenciesAt(root), "a")
			if err != nil {
				t.Fatal(err)
			}
			chat, err := inbox.OpenConversations(dir, "a", "owner")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "owner"), 0700); err != nil {
				t.Fatal(err)
			}
			starts := setAgentState(t, herdr, root, actor, "done")
			if len(starts) != 1 {
				t.Fatalf("started %+v", starts)
			}
			herdr.agents[0].Status = c.shown
			waited := 0
			herdr.waitForAgent = func(target agentwork.Identity, until []string, timeout *uint64) (agentwork.Observation, error) {
				waited++
				if target != herdr.agents[0].Identity || !slices.Equal(until, []string{"idle", "done"}) || timeout == nil || *timeout != 30*60*1000 {
					t.Errorf("waited for %+v until %v with timeout %v", target, until, timeout)
				}
				// Nothing is closed while Herdr still shows the turn.
				if len(herdr.closedTabs) != 0 {
					t.Errorf("closed %v before Herdr showed the agent idle", herdr.closedTabs)
				}
				if c.shown == "working" {
					herdr.agents[0].Status = "idle"
				}
				return herdr.agents[0], nil
			}
			out, err := runDetached(t, herdr, starts[0])
			if err != nil || out != "delegate closed\n" || waited != 1 {
				t.Fatalf("close returned %q, %v after %d waits", out, err, waited)
			}
			if !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) || len(herdr.tabs) != 1 || herdr.tabs[0].ID != "w1:t2" {
				t.Fatalf("closed %v, remaining tabs %+v", herdr.closedTabs, herdr.tabs)
			}
			requireCloseLog(t, root, "closed", "closed", "")
			list := agentListJSON(t, &herdr.fakeAgentHerdr, root, "--project", "a")
			if len(list.Agents) != 1 || list.Agents[0].Name != "delegate" || !slices.Contains(list.Agents[0].Deviations, agentregister.DeviationGone) {
				t.Fatalf("remaining agents %+v", list.Agents)
			}
			// The post says where a new message starts the session again;
			// the list does not show it.
			requireResumeMark(t, actor, "w1")
			names, err := chat.NameList()
			want := inbox.AgentMetadata{AgentName: "delegate", AgentProject: "a", Model: "review-model"}
			if err != nil || len(names.Names) != 1 || names.Names[0].AgentMetadata != want {
				t.Fatalf("conversation after close: %+v, %v, want %+v", names, err, want)
			}
			if out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "list", "--project", "a", "--format", "json"); err != nil || strings.Contains(out, "resume_workspace") {
				t.Fatalf("list %s, %v", out, err)
			}
		})
	}
}

// A post that no longer says done when Herdr shows the agent idle leaves the
// tab: a message delivered to the agent, or the agent itself, set working.
func TestDoneAgentThatWorksAgainIsNotClosed(t *testing.T) {
	for _, c := range []struct {
		name  string
		again func(t *testing.T, herdr *fakeMessageHerdr, root, actor string)
	}{
		{"a message was delivered", func(t *testing.T, herdr *fakeMessageHerdr, root, _ string) {
			t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
			out, stderr, err := runMessageWithStderr(t, herdr, root, "text", "agent", "message", "send", "delegate", "--title", "T")
			if err != nil || !strings.HasSuffix(out, "\ndelivered\n") || stderr != "" {
				t.Fatalf("send %q, stderr %q, error %v", out, stderr, err)
			}
		}},
		{"the agent set working", func(t *testing.T, herdr *fakeMessageHerdr, root, actor string) {
			if starts := setAgentState(t, herdr, root, actor, "working"); len(starts) != 0 {
				t.Fatalf("working started %+v", starts)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor := doneAgent(t, "claude", "delegate")
			starts := setAgentState(t, herdr, root, actor, "done")
			if len(starts) != 1 {
				t.Fatalf("started %+v", starts)
			}
			herdr.agents[0].Status = "idle"
			waits := idleWhenWaitedFor(herdr, func() { c.again(t, herdr, root, actor) })
			out, err := runDetached(t, herdr, starts[0])
			if out != "" || err == nil || !strings.Contains(err.Error(), "working") || *waits != 1 || len(herdr.closedTabs) != 0 || len(herdr.tabs) != 2 {
				t.Fatalf("close returned %q, %v after %d waits and closed %v", out, err, *waits, herdr.closedTabs)
			}
			requireCloseLog(t, root, "declined", "status_not_ready", "working")
			requireResumeMark(t, actor, "")
		})
	}
}

// A delegate's delivered message holds the tab whatever time its delivery
// log holds, also one that cannot be read: the close is declined, as before
// only a planner's close compared the times.
func TestDoneAgentWithADeliveredMessageOfAnUnreadableTimeIsDeclined(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	line := "owner: message ASSIGNMENT-1: T. Run: ply assignment show ASSIGNMENT-1 --project a"
	herdr.afterSend = []string{messageFieldEmpty + "\r\n" + line}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
	if out, stderr, err := runMessageWithStderr(t, herdr, root, "text", "agent", "message", "send", "delegate", "--title", "T"); err != nil || !strings.HasSuffix(out, "\ndelivered\n") {
		t.Fatalf("send %q, stderr %q, error %v", out, stderr, err)
	}
	corruptMessageDeliveryTime(t, root, "ASSIGNMENT-1")
	starts := setAgentState(t, herdr, root, actor, "done")
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	idleWhenWaitedFor(herdr, nil)
	if out, err := runDetached(t, herdr, starts[0]); out != "" || err == nil || !strings.Contains(err.Error(), "ASSIGNMENT-1 is delivered") || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "message_not_taken", "ASSIGNMENT-1")
}

func corruptMessageDeliveryTime(t *testing.T, root, message string) {
	t.Helper()
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".delivery", message+".json")
	log, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unreadable := regexp.MustCompile(`"at": "[^"]*"`).ReplaceAll(log, []byte(`"at": "an older form"`))
	if err := os.WriteFile(path, unreadable, 0o644); err != nil {
		t.Fatal(err)
	}
}

// A follow-up queued to a working Claude is delivered and sets working; done
// from the turn that was running then replaces that post. The message is
// still not taken, so the tab stays until the agent has taken it.
func TestDoneAgentWithADeliveredMessageItHasNotTakenIsNotClosed(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	line := "owner: message ASSIGNMENT-1: T. Run: ply assignment show ASSIGNMENT-1 --project a"
	herdr.afterSend = []string{messageFieldEmpty + "\r\n" + line}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
	out, stderr, err := runMessageWithStderr(t, herdr, root, "text", "agent", "message", "send", "delegate", "--title", "T")
	if err != nil || !strings.HasSuffix(out, "\ndelivered\n") || stderr != "" || !slices.Equal(herdr.sent, []string{line}) {
		t.Fatalf("send %q, stderr %q, error %v, submitted %q", out, stderr, err, herdr.sent)
	}
	if posts := messageStatusPosts(t, root, "a"); len(posts) != 1 || posts[0].State != "working" || posts[0].Ref != "ASSIGNMENT-1" {
		t.Fatalf("posts after the delivery %+v", posts)
	}
	starts := setAgentState(t, herdr, root, actor, "done")
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	waits := idleWhenWaitedFor(herdr, nil)
	out, err = runDetached(t, herdr, starts[0])
	if out != "" || err == nil || !strings.Contains(err.Error(), "ASSIGNMENT-1") || *waits != 1 || len(herdr.closedTabs) != 0 || len(herdr.tabs) != 2 {
		t.Fatalf("close returned %q, %v after %d waits and closed %v", out, err, *waits, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "message_not_taken", "ASSIGNMENT-1")

	// The agent takes the message and reports done when it has handled it.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-1")
	if out, err := runMessage(t, herdr, root, "", "assignment", "take", "ASSIGNMENT-1", "--revision", "0", "--project", "a"); err != nil {
		t.Fatalf("take %q, %v", out, err)
	}
	starts = setAgentState(t, herdr, root, actor, "done")
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "delegate closed\n" || !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
		t.Fatalf("close after the take returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	if log := closeLog(t, root); len(log) != 2 || log[1].Code != "closed" {
		t.Fatalf("close log %+v", log)
	}
}

// The role is read again when the tab is to be closed: an agent that
// registered with another role while the close waited is left.
func TestDoneAgentThatRegisteredWithAnotherRoleIsNotClosed(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	starts := setAgentState(t, herdr, root, actor, "done")
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	waits := idleWhenWaitedFor(herdr, func() {
		agentHelloJSON(t, &herdr.fakeAgentHerdr, filepath.Join(root, "a", "app"), "--name", "delegate", "--role", "planner", "--project", "a", "--repo", "a-app")
	})
	out, err := runDetached(t, herdr, starts[0])
	if out != "" || err == nil || !strings.Contains(err.Error(), "planner") || *waits != 1 || len(herdr.closedTabs) != 0 || len(herdr.tabs) != 2 {
		t.Fatalf("close returned %q, %v after %d waits and closed %v", out, err, *waits, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "role_not_closable", "planner")
}

func TestCloseWhenIdleRefusesUnsupportedRoles(t *testing.T) {
	for _, c := range []struct {
		name, role, reason string
		args               []string
	}{
		{"ineligible role", "developer", "the agent's role is developer", nil},
		{"stop request for a delegate", "delegate", "--stop-message is only for a planner", []string{"--stop-message", "ASSIGNMENT-1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, _ := doneAgent(t, "claude", c.role)
			waits := idleWhenWaitedFor(herdr, nil)
			args := append([]string{"close", "delegate", "--when-idle", "--project", "a"}, c.args...)
			out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, args...)
			if out != "" || err == nil || !strings.Contains(err.Error(), c.reason) || *waits != 0 || len(herdr.closedTabs) != 0 {
				t.Fatalf("close returned %q, %v after %d waits and closed %v", out, err, *waits, herdr.closedTabs)
			}
			requireCloseLog(t, root, "declined", "role_not_closable", c.reason)
		})
	}
}

// The close is of the session whose done post started it: when the name is
// registered by another session, nothing is waited for and nothing is closed.
func TestCloseWhenIdleLeavesAnAgentOfAnotherSessionThanTheOneThatReportedDone(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	setAgentState(t, herdr, root, actor, "done")
	waits := idleWhenWaitedFor(herdr, nil)
	out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--when-idle", "--project", "a", "--actor", "claude:earlier")
	if out != "" || err == nil || !strings.Contains(err.Error(), "claude:earlier") || *waits != 0 || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v after %d waits and closed %v", out, err, *waits, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "other_session", "claude:earlier")
	out, err = runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--project", "a", "--actor", actor)
	if out != "" || err == nil || !strings.Contains(err.Error(), "--actor") || len(herdr.closedTabs) != 0 {
		t.Fatalf("close with --actor alone returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
}

// A done post that has expired says nothing about the agent now: the tab is
// left.
func TestDoneAgentWhosePostHasExpiredIsNotClosed(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	// A post of under a second has expired when it is stored.
	if out, stderr, err := runAgentStatusWithStderr(t, &herdr.fakeAgentHerdr, filepath.Join(root, "a", "app"),
		"set", "--project", "a", "--actor", actor, "--pane", "w1:p1", "--state", "done", "--for", "1ns"); err != nil || stderr != "" {
		t.Fatalf("set %q, stderr %q, error %v", out, stderr, err)
	}
	if posts := messageStatusPosts(t, root, "a"); len(posts) != 1 || posts[0].State != "done" || !posts[0].Expired {
		t.Fatalf("posts %+v", posts)
	}
	idleWhenWaitedFor(herdr, nil)
	out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--when-idle", "--project", "a", "--actor", actor)
	if out != "" || err == nil || !strings.Contains(err.Error(), "expired") || len(herdr.closedTabs) != 0 || len(herdr.tabs) != 2 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "status_expired", "expired")
}

// The checks of ply agent close hold: uncommitted work, another pane in the
// tab or a wait that ends without idle leaves the tab, and the log says why.
func TestDoneAgentIsNotClosedWhenACheckStopsIt(t *testing.T) {
	for _, c := range []struct {
		name, reason, reasonCode string
		arrange                  func(t *testing.T, herdr *fakeMessageHerdr, root string)
	}{
		{"uncommitted work", "uncommitted changes", "stopped", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			cwd := filepath.Join(root, "a", "app")
			adoptAgentWorktree(t, cwd)
			if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("work"), 0o644); err != nil {
				t.Fatal(err)
			}
			idleWhenWaitedFor(herdr, nil)
		}},
		{"another pane in the tab", "other panes", "stopped", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			herdr.panes = append(herdr.panes, agentwork.Pane{ID: "w1:p3", Tab: "w1:t1"})
			idleWhenWaitedFor(herdr, nil)
		}},
		{"the wait ended without idle", "timed out waiting for agent state", "wait_failed", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			herdr.waitForAgent = func(agentwork.Identity, []string, *uint64) (agentwork.Observation, error) {
				return agentwork.Observation{}, errors.New("timed out waiting for agent state")
			}
		}},
		{"Herdr shows another session in the pane when the wait ends", "identity changed", "identity_changed", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			herdr.waitForAgent = func(agentwork.Identity, []string, *uint64) (agentwork.Observation, error) {
				other := herdr.agents[0]
				other.Session, other.Status = "replacement", "idle"
				return other, nil
			}
		}},
		{"Herdr shows another session in the final pane check", "identity changed", "identity_changed", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			idleWhenWaitedFor(herdr, func() {
				other := herdr.agents[0]
				other.Session, other.Status = "replacement", "idle"
				herdr.freshAgent = &other
			})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor := doneAgent(t, "claude", "delegate")
			starts := setAgentState(t, herdr, root, actor, "done")
			if len(starts) != 1 {
				t.Fatalf("started %+v", starts)
			}
			c.arrange(t, herdr, root)
			out, err := runDetached(t, herdr, starts[0])
			if out != "" || err == nil || !strings.Contains(err.Error(), c.reason) || len(herdr.closedTabs) != 0 || len(herdr.tabs) != 2 {
				t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
			}
			requireCloseLog(t, root, "stopped", c.reasonCode, c.reason)
			requireResumeMark(t, actor, "")
		})
	}
}

// A close a check stops is told to the agent that started the delegate, as a
// message from the delegate with the reason and what the starter can do; the
// close is stopped and logged as before. A declined close is the usual flow
// and tells nobody, and neither does a stop of a delegate no agent started.
func TestStoppedCloseOfADelegateIsToldToItsStarter(t *testing.T) {
	for _, c := range []struct {
		name, starter, code, reason, reasonCode string
		arrange                                 func(t *testing.T, herdr *fakeMessageHerdr, root, actor string)
		told                                    bool
	}{
		{"stopped by uncommitted work", "starter", "stopped", "uncommitted changes", "stopped", func(t *testing.T, herdr *fakeMessageHerdr, root, _ string) {
			cwd := filepath.Join(root, "a", "app")
			adoptAgentWorktree(t, cwd)
			if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("work"), 0o644); err != nil {
				t.Fatal(err)
			}
			idleWhenWaitedFor(herdr, nil)
		}, true},
		{"stopped without a starter", "", "stopped", "uncommitted changes", "stopped", func(t *testing.T, herdr *fakeMessageHerdr, root, _ string) {
			cwd := filepath.Join(root, "a", "app")
			adoptAgentWorktree(t, cwd)
			if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("work"), 0o644); err != nil {
				t.Fatal(err)
			}
			idleWhenWaitedFor(herdr, nil)
		}, false},
		{"declined because the agent works again", "starter", "declined", "working", "status_not_ready", func(t *testing.T, herdr *fakeMessageHerdr, root, actor string) {
			idleWhenWaitedFor(herdr, func() { setAgentState(t, herdr, root, actor, "working") })
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor := doneAgent(t, "claude", "delegate")
			if c.starter != "" {
				startedBy(t, herdr, root, actor, c.starter)
			}
			starts := setAgentState(t, herdr, root, actor, "done")
			if len(starts) != 1 {
				t.Fatalf("started %+v", starts)
			}
			c.arrange(t, herdr, root, actor)
			out, err := runDetached(t, herdr, starts[0])
			if out != "" || err == nil || len(herdr.closedTabs) != 0 {
				t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
			}
			requireCloseLog(t, root, c.code, c.reasonCode, c.reason)
			told := messagesTo(t, "starter")
			if !c.told {
				if len(told) != 0 || len(herdr.sent) != 0 {
					t.Fatalf("told %+v and typed %q", told, herdr.sent)
				}
				return
			}
			if len(told) != 1 {
				t.Fatalf("messages to the starter %+v", told)
			}
			m := told[0]
			if m.From != "delegate" || m.Title != "Ply lukket ikke delegate" || !slices.Equal(m.Repos, []string{"a-app"}) ||
				!strings.Contains(m.Text, "uncommitted changes") || !strings.Contains(m.Text, "ply agent close delegate --project a") {
				t.Fatalf("message to the starter %+v", m)
			}
			line := "delegate: message " + m.ID + ": Ply lukket ikke delegate. Run: ply assignment show " + m.ID + " --project a"
			if !slices.Equal(herdr.sent, []string{line}) {
				t.Fatalf("typed %q, want %q", herdr.sent, line)
			}
		})
	}
}

// A stopped close tells the starter of the registration it closed, also
// without --actor: an older post with the same name, of a session that is
// gone, and its starter are not read.
func TestStoppedCloseIsToldToTheStarterOfTheClosedRegistration(t *testing.T) {
	for _, c := range []struct {
		name, starter string
	}{
		{"the live post has no starter", ""},
		{"the live post has its own starter", "starter"},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor := doneAgent(t, "claude", "delegate")
			cwd := filepath.Join(root, "a", "app")
			// The older post of a gone session, started by old-starter.
			t.Setenv("CLAUDE_CODE_SESSION_ID", "s-8")
			agentHelloJSON(t, &herdr.fakeAgentHerdr, cwd, "--name", "old-starter", "--role", "planner", "--project", "a", "--repo", "a-app")
			t.Setenv("CLAUDE_CODE_SESSION_ID", "s-9")
			agentHelloJSON(t, &herdr.fakeAgentHerdr, cwd, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
			store := agentregister.Open(registerDirectory(), func() time.Time { return registerNow })
			old, err := agentPost(store, "claude:s-9")
			if err != nil {
				t.Fatal(err)
			}
			oldStarter := "old-starter"
			old.StartedByAgent = &oldStarter
			if _, err := store.Put(old); err != nil {
				t.Fatal(err)
			}
			t.Setenv("CLAUDE_CODE_SESSION_ID", "s-1")
			if c.starter != "" {
				startedBy(t, herdr, root, actor, c.starter)
			}
			if starts := setAgentState(t, herdr, root, actor, "done"); len(starts) != 1 {
				t.Fatalf("started %+v", starts)
			}
			adoptAgentWorktree(t, cwd)
			if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("work"), 0o644); err != nil {
				t.Fatal(err)
			}
			idleWhenWaitedFor(herdr, nil)
			out, err := runDetached(t, herdr, detachedStart{root, []string{"agent", "close", "delegate", "--when-idle", "--project", "a"}})
			if out != "" || err == nil || !strings.Contains(err.Error(), "uncommitted changes") || len(herdr.closedTabs) != 0 {
				t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
			}
			requireCloseLog(t, root, "stopped", "stopped", "uncommitted changes")
			if told := messagesTo(t, "old-starter"); len(told) != 0 {
				t.Fatalf("told the starter of the older post %+v", told)
			}
			told := messagesTo(t, "starter")
			if want := map[bool]int{true: 1, false: 0}[c.starter != ""]; len(told) != want {
				t.Fatalf("messages to the starter %+v, want %d", told, want)
			}
		})
	}
}

// Two done posts in a row start two closes. The first closes the tab; the
// second finds the agent gone and logs nothing.
func TestSecondCloseOfADoneAgentLogsNothing(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	starts := append(setAgentState(t, herdr, root, actor, "done"), setAgentState(t, herdr, root, actor, "done")...)
	if len(starts) != 2 {
		t.Fatalf("started %+v", starts)
	}
	idleWhenWaitedFor(herdr, nil)
	if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "delegate closed\n" {
		t.Fatalf("first close returned %q, %v", out, err)
	}
	out, err := runDetached(t, herdr, starts[1])
	if out != "" || err == nil || !strings.Contains(err.Error(), "no live registered agent") || !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
		t.Fatalf("second close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	requireCloseLog(t, root, "closed", "closed", "")
}

// A second close that already waits when the first closes the tab also ends
// without a log line: its wait fails and the agent is gone.
func TestCloseThatLosesTheAgentWhileItWaitsLogsNothing(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	starts := setAgentState(t, herdr, root, actor, "done")
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	herdr.waitForAgent = func(agentwork.Identity, []string, *uint64) (agentwork.Observation, error) {
		if err := herdr.CloseTab("w1:t1"); err != nil { // another close got there first
			t.Fatal(err)
		}
		return agentwork.Observation{}, errors.New("agent is gone")
	}
	out, err := runDetached(t, herdr, starts[0])
	if out != "" || err == nil || !strings.Contains(err.Error(), "no live registered agent") || len(closeLog(t, root)) != 0 {
		t.Fatalf("close returned %q, %v and logged %+v", out, err, closeLog(t, root))
	}
}

// The close holds the lock a delivery to the agent takes from before it reads
// the post until the tab is closed, so no message is sent into a closing tab.
func TestDoneAgentIsClosedUnderTheRecipientsDeliveryLock(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	assignments := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	work, err := assignments.Add("Work", "Text", []string{"a-app"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.SetStartedAgent(work.ID, assignment.StartedAgent{Name: "delegate", Project: "a", Actor: actor}); err != nil {
		t.Fatal(err)
	}
	taken, err := assignments.Take(work.ID, 0, actor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.Done(work.ID, taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	starts := setAgentState(t, herdr, root, actor, "done")
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	idleWhenWaitedFor(herdr, nil)
	sent := ""
	herdr.beforeCloseTab = func() {
		t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
		out, _, err := runMessageWithStderr(t, herdr, root, "text", "agent", "message", "send", "delegate", "--title", "T")
		if err != nil {
			t.Error(err)
		}
		sent = out
	}
	if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "delegate closed\n" {
		t.Fatalf("close returned %q, %v", out, err)
	}
	if sent != "ASSIGNMENT-2\nnot_delivered delivery_in_progress retry\n" || len(herdr.sent) != 0 {
		t.Fatalf("a message sent while the tab closed answered %q and submitted %q", sent, herdr.sent)
	}
	requireResumeMark(t, actor, "w1")
	lifecycle, err := assignments.Lifecycle("ASSIGNMENT-2")
	if err != nil || lifecycle.State != assignment.StateAvailable {
		t.Fatalf("message after close: %s, %v", lifecycle.State, err)
	}
}

// --when-idle is the close of a done agent only: an agent whose post does not
// say done is left, whatever Herdr shows.
func TestCloseWhenIdleLeavesAnAgentWithoutADonePost(t *testing.T) {
	herdr, root, _ := doneAgent(t, "claude", "delegate")
	idleWhenWaitedFor(herdr, nil)
	out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--when-idle", "--project", "a")
	if out != "" || err == nil || !strings.Contains(err.Error(), "no status post") || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
	requireCloseLog(t, root, "declined", "no_status", "no status post")
	out, err = runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--when-idle", "--force")
	if out != "" || err == nil || !strings.Contains(err.Error(), "--when-idle") || len(herdr.closedTabs) != 0 {
		t.Fatalf("forced close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
}

// doneStartingAssignment gives the delegate actor a starting Assignment that
// it holds, marks it done as its starter does from the workspace root and
// returns the commands done started detached.
func doneStartingAssignment(t *testing.T, herdr *fakeMessageHerdr, root, actor string) []detachedStart {
	t.Helper()
	startedBy(t, herdr, root, actor, "starter")
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	work, err := messages.Add("Work", "Body", []string{"a-app"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle, err := messages.SetStartedAgent(work.ID, assignment.StartedAgent{Actor: actor, Name: "delegate", Project: "a", By: "starter"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Take(work.ID, lifecycle.Revision, actor); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-0")
	t.Setenv("CODEX_THREAD_ID", "")
	var starts []detachedStart
	command := newAssignmentCommand(agentRegisterDependencies{state: systemAbsoluteStateDirectory,
		workspace: workspace.SystemDependenciesAt(root), herdr: &herdr.fakeAgentHerdr, now: func() time.Time { return registerNow },
		detach: func(dir string, args ...string) error {
			starts = append(starts, detachedStart{dir, args})
			return nil
		}})
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs([]string{"done", work.ID, "--project", "a"})
	if err := command.Execute(); err != nil || stdout.String() != work.ID+" done revision 2\n" || stderr.String() != "" {
		t.Fatalf("done: %q, stderr %q, %v", stdout.String(), stderr.String(), err)
	}
	if len(starts) > 1 {
		t.Fatalf("started %+v", starts)
	}
	return starts
}

// When the starter marks the starting Assignment done, Ply closes the
// delegate as after its own done, whatever its post says: the delegate may
// have reported that it waits, or nothing at all.
func TestDoneStartingAssignmentClosesItsDelegate(t *testing.T) {
	for _, state := range []string{"", "waiting_background", "working"} {
		t.Run("post "+cmp.Or(state, "missing"), func(t *testing.T) {
			herdr, root, actor := doneAgent(t, "claude", "delegate")
			if state != "" {
				if starts := setAgentState(t, herdr, root, actor, state); len(starts) != 0 {
					t.Fatalf("%s started %+v", state, starts)
				}
			}
			starts := doneStartingAssignment(t, herdr, root, actor)
			want := []detachedStart{{root, []string{"agent", "close", "delegate", "--when-idle", "--project", "a", "--actor", actor}}}
			if !reflect.DeepEqual(starts, want) {
				t.Fatalf("started %+v, want %+v", starts, want)
			}
			idleWhenWaitedFor(herdr, nil)
			if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "delegate closed\n" {
				t.Fatalf("close returned %q, %v", out, err)
			}
			if !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
				t.Fatalf("closed %v", herdr.closedTabs)
			}
			requireCloseLog(t, root, "closed", "closed", "")
		})
	}
}

// A close the done of the starting Assignment started keeps the other checks:
// a stop is told to the starter, and a message the delegate has not taken
// leaves it open.
func TestDoneStartingAssignmentKeepsTheChecksOfTheClose(t *testing.T) {
	t.Run("uncommitted work", func(t *testing.T) {
		herdr, root, actor := doneAgent(t, "claude", "delegate")
		cwd := filepath.Join(root, "a", "app")
		adoptAgentWorktree(t, cwd)
		if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("work"), 0o644); err != nil {
			t.Fatal(err)
		}
		starts := doneStartingAssignment(t, herdr, root, actor)
		if len(starts) != 1 {
			t.Fatalf("started %+v", starts)
		}
		idleWhenWaitedFor(herdr, nil)
		if out, err := runDetached(t, herdr, starts[0]); out != "" || err == nil || !strings.Contains(err.Error(), "uncommitted changes") || len(herdr.closedTabs) != 0 {
			t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
		}
		requireCloseLog(t, root, "stopped", "stopped", "uncommitted changes")
		if told := messagesTo(t, "starter"); len(told) != 1 || told[0].Title != "Ply lukket ikke delegate" {
			t.Fatalf("messages to the starter %+v", told)
		}
	})
	t.Run("message not taken", func(t *testing.T) {
		herdr, root, actor := doneAgent(t, "claude", "delegate")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "")
		herdr.afterSend = []string{messageFieldEmpty + "\r\nowner: message ASSIGNMENT-1: T. Run: ply assignment show ASSIGNMENT-1 --project a"}
		if out, stderr, err := sendToDelegate(t, herdr, root); err != nil || out != "ASSIGNMENT-1\ndelivered\n" {
			t.Fatalf("send: %q %q %v", out, stderr, err)
		}
		t.Setenv("CLAUDE_CODE_SESSION_ID", "s-1")
		starts := doneStartingAssignment(t, herdr, root, actor)
		if len(starts) != 1 {
			t.Fatalf("started %+v", starts)
		}
		idleWhenWaitedFor(herdr, nil)
		if out, err := runDetached(t, herdr, starts[0]); out != "" || err == nil || !strings.Contains(err.Error(), "not yet taken") || len(herdr.closedTabs) != 0 {
			t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
		}
		requireCloseLog(t, root, "declined", "message_not_taken", "not yet taken")
	})
}

// A delivery removes the Epic worktree the delegate started in. There is no
// worktree left that could hold uncommitted work, so the close goes ahead.
func TestDoneStartingAssignmentClosesADelegateWhoseWorktreeIsGone(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	cwd := filepath.Join(root, "a", "app")
	adoptAgentWorktree(t, cwd)
	starts := doneStartingAssignment(t, herdr, root, actor)
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	if err := os.RemoveAll(cwd); err != nil {
		t.Fatal(err)
	}
	idleWhenWaitedFor(herdr, nil)
	if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "delegate closed\n" {
		t.Fatalf("close returned %q, %v", out, err)
	}
	requireCloseLog(t, root, "closed", "closed", "")
}

// Done of an Assignment that started no agent, or whose agent is a planner,
// starts no close.
func TestDoneOfAnAssignmentWithoutAStartedDelegateStartsNoClose(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "planner")
	if starts := doneStartingAssignment(t, herdr, root, actor); len(starts) != 0 {
		t.Fatalf("started %+v", starts)
	}
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	plain, err := messages.Add("Plain", "Body", []string{"a-app"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	taken, err := messages.Take(plain.ID, 0, "claude:s-0")
	if err != nil {
		t.Fatal(err)
	}
	var starts []detachedStart
	command := newAssignmentCommand(agentRegisterDependencies{state: systemAbsoluteStateDirectory,
		workspace: workspace.SystemDependenciesAt(root), herdr: &herdr.fakeAgentHerdr, now: func() time.Time { return registerNow },
		detach: func(dir string, args ...string) error {
			starts = append(starts, detachedStart{dir, args})
			return nil
		}})
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"done", plain.ID, "--project", "a", "--claim", taken.Holder.Claim})
	if err := command.Execute(); err != nil || len(starts) != 0 {
		t.Fatalf("done: %v, started %+v", err, starts)
	}
}

// closedDelegate is doneAgent registered with a model and an effort, after it
// reported done and Ply closed its tab. The caller is then the owner in a
// Herdr pane, and a start of the session answers as Herdr would: the agent
// working in the new pane w1:p9.
func closedDelegate(t *testing.T, provider string) (herdr *fakeMessageHerdr, root, actor string) {
	t.Helper()
	herdr, root, actor = doneAgent(t, provider, "delegate")
	cwd := filepath.Join(root, "a", "app")
	agentHelloJSON(t, &herdr.fakeAgentHerdr, cwd, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app", "--model", "model-1", "--effort", "low")
	starts := setAgentState(t, herdr, root, actor, "done")
	if len(starts) != 1 {
		t.Fatalf("started %+v", starts)
	}
	idleWhenWaitedFor(herdr, nil)
	if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "delegate closed\n" || len(herdr.agents) != 0 {
		t.Fatalf("close returned %q, %v with agents %+v", out, err, herdr.agents)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_SOCKET_PATH", "")
	herdr.launch = func(in agentlaunch.Request) (agentlaunch.Result, error) {
		started := herdrAgent(provider, "s-1", "w1:p9", "w1:t9", cwd)
		herdr.agents = []agentwork.Observation{started}
		return agentlaunch.Result{State: agentlaunch.StateAgentObserved, Pane: started.Pane, Tab: started.Tab, Terminal: started.Terminal, Agent: provider, Session: started.Session, AgentStatus: started.Status}, nil
	}
	return herdr, root, actor
}

const closedDelegateLine = "owner: message ASSIGNMENT-1: T. Run: ply assignment show ASSIGNMENT-1 --project a"

// sendToDelegate sends one message from the owner to delegate.
func sendToDelegate(t *testing.T, herdr *fakeMessageHerdr, root string) (out, stderr string, err error) {
	t.Helper()
	return runMessageWithStderr(t, herdr, root, "text", "agent", "message", "send", "delegate", "--title", "T")
}

// A new message to a delegate Ply closed when it was done starts its session
// again in a new tab of the same Herdr workspace and directory, with the
// message line as the prompt and the flags of a start, and is delivered.
func TestMessageToAClosedDelegateStartsItsSessionAgain(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	model, effort := "model-1", "low"
	for provider, resume := range map[string][]string{"claude": {"--resume", "s-1"}, "codex": {"resume", "s-1"}} {
		t.Run(provider, func(t *testing.T) {
			herdr, root, actor := closedDelegate(t, provider)
			cwd := filepath.Join(root, "a", "app")
			out, stderr, err := sendToDelegate(t, herdr, root)
			if err != nil || out != "ASSIGNMENT-1\ndelivered\n" {
				t.Fatalf("send %q, stderr %q, error %v", out, stderr, err)
			}
			if len(herdr.launched) != 1 || len(herdr.sent) != 0 {
				t.Fatalf("starts %+v, submitted %q", herdr.launched, herdr.sent)
			}
			in := herdr.launched[0]
			if in.Agent != provider || in.Executable != exe || in.Herdr != exe || in.Cwd != cwd || in.Workspace != "w1" || in.Label != "delegate" ||
				in.InitialPrompt != closedDelegateLine || !in.WaitForSession || in.WaitForStatus != "working" || in.Timeout != agentResumeBudget ||
				!slices.Equal(in.Args, append(resume, agentstart.AgentFlags(provider, &model, &effort)...)) {
				t.Fatalf("start %+v", in)
			}
			r := readStartRecord(t, in.Env)
			if !slices.Contains(in.Env, "PLY_ACTOR=delegate") || !slices.Contains(in.Env, "PLY_AGENT_STARTED_BY=ply") ||
				r.Name != "delegate" || r.Model != model || r.Effort != effort || r.Cwd != cwd || r.StartedByAgent != nil {
				t.Fatalf("start record %+v, env %q", r, in.Env)
			}
			// The session is registered in its new pane, without the mark.
			records, invalid, err := agentregister.Open(registerDirectory(), func() time.Time { return registerNow }).List()
			if err != nil || len(invalid) != 0 || len(records) != 1 {
				t.Fatalf("register %+v, invalid %+v, %v", records, invalid, err)
			}
			if r := records[0]; r.Actor != actor || r.Name != "delegate" || r.Role != "delegate" || r.Project != "a" || r.Repo != "a-app" || r.Cwd != cwd ||
				r.Model != "model-1" || r.Effort != "low" || r.RegisteredPane != "w1:p9" || r.ResumeWorkspace != "" {
				t.Fatalf("post %+v", r)
			}
			if posts := messageStatusPosts(t, root, "a"); len(posts) != 1 || posts[0].State != "working" || posts[0].Ref != "ASSIGNMENT-1" || posts[0].Pane != "w1:p9" {
				t.Fatalf("status posts %+v", posts)
			}
			log := delegateLog(t, root, agentchoice.EventAgentResume)
			if len(log) != 1 || log[0].Target != "delegate" || log[0].Provider != provider || log[0].Model != "model-1" || log[0].Effort != "low" || log[0].Message != "ASSIGNMENT-1" {
				t.Fatalf("resume log %+v", log)
			}
			text := newAgentChooseLogCommand(workspace.SystemDependenciesAt(root))
			var lines bytes.Buffer
			text.SetOut(&lines)
			text.SetArgs([]string{"--project", "a", "--name", "delegate"})
			if err := text.Execute(); err != nil || !strings.Contains(lines.String(), " agent_resume "+log[0].ID+" "+provider+" model-1 low for delegate message ASSIGNMENT-1 by ") {
				t.Fatalf("log text %q, %v", lines.String(), err)
			}
			// The next message goes to the running session; the field of the
			// fixture is Claude's.
			if provider != "claude" {
				return
			}
			herdr.agents[0].Status = "idle"
			if out, _, err := sendToDelegate(t, herdr, root); err != nil || out != "ASSIGNMENT-2\ndelivered\n" || len(herdr.launched) != 1 || len(herdr.sent) != 1 {
				t.Fatalf("second send %q, %v, starts %d, submitted %q", out, err, len(herdr.launched), herdr.sent)
			}
		})
	}
}

// Only the close of a done agent leaves the mark: a delegate someone closed
// with ply agent close is gone, as before.
func TestMessageToADelegateClosedByHandStartsNothing(t *testing.T) {
	herdr, root, _ := doneAgent(t, "claude", "delegate")
	herdr.agents[0].Status = "idle"
	if out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--project", "a"); err != nil || out != "delegate closed\n" {
		t.Fatalf("close returned %q, %v", out, err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner sends
	t.Setenv("HERDR_ENV", "1")
	out, _, err := sendToDelegate(t, herdr, root)
	var unknown *assignment.Error
	if !errors.As(err, &unknown) || unknown.Class != agentmessage.ClassRecipientUnknown || out != "" || len(herdr.launched) != 0 {
		t.Fatalf("send %q, %v, starts %+v", out, err, herdr.launched)
	}
}

// onRead is stdin that runs change once, when the command reads it: send
// reads the text after it has read the register and before it delivers.
type onRead struct {
	change func()
	text   io.Reader
}

func (r *onRead) Read(p []byte) (int, error) {
	if r.change != nil {
		r.change()
		r.change = nil
	}
	return r.text.Read(p)
}

// The delivery of a send reads the register under the recipient's lock, not
// the one send read first: a close that marked the post in between starts the
// session, and a session registered with the name in between holds it back.
func TestMessageToAClosedDelegateReadsTheRegisterUnderTheDeliveryLock(t *testing.T) {
	store := func() agentregister.Store {
		return agentregister.Open(registerDirectory(), func() time.Time { return registerNow.Add(time.Minute) })
	}
	for name, tc := range map[string]struct {
		before, between func(t *testing.T, actor string)
		answer          string
		starts          int
	}{
		"the close marks the post": {
			before: func(t *testing.T, actor string) {
				if _, err := store().SetResume(actor, ""); err != nil {
					t.Fatal(err)
				}
			},
			between: func(t *testing.T, actor string) {
				if _, err := store().SetResume(actor, "w1"); err != nil {
					t.Error(err)
				}
			},
			answer: "delivered", starts: 1,
		},
		"a newer session registers": {
			between: func(t *testing.T, actor string) {
				post, err := agentPost(store(), actor)
				if err == nil {
					post.Actor, post.ResumeWorkspace = "claude:s-2", ""
					_, err = store().Put(post)
				}
				if err != nil {
					t.Error(err)
				}
			},
			answer: "not_delivered recipient_gone", starts: 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			herdr, root, actor := closedDelegate(t, "claude")
			if tc.before != nil {
				tc.before(t, actor)
			}
			out, stderr, _ := runMessageWithInput(t, herdr, root, &onRead{func() { tc.between(t, actor) }, strings.NewReader("text")},
				"agent", "message", "send", "delegate", "--title", "T")
			if out != "ASSIGNMENT-1\n"+tc.answer+"\n" || len(herdr.launched) != tc.starts {
				t.Fatalf("send %q, stderr %q, starts %+v", out, stderr, herdr.launched)
			}
		})
	}
}

// A session someone opens again by hand after Ply closed it, and closes with
// ply agent close, is gone: the close removes the mark under the recipient's
// delivery lock, and a new message starts nothing.
func TestManualCloseOfAReopenedDelegateRemovesTheMark(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "claude")
	cwd := filepath.Join(root, "a", "app")
	reopened := herdrAgent("claude", "s-1", "w1:p2", "w1:t2", cwd)
	reopened.Status = "idle"
	herdr.agents = []agentwork.Observation{reopened}
	herdr.tabs = []agentwork.Tab{{Workspace: "w1", ID: "w1:t2"}}
	herdr.panes = []agentwork.Pane{{ID: "w1:p2", Tab: "w1:t2"}}
	requireResumeMark(t, actor, "w1")
	sent := ""
	herdr.beforeCloseTab = func() {
		out, _, err := sendToDelegate(t, herdr, root)
		if err != nil {
			t.Error(err)
		}
		sent = out
	}
	if out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--project", "a"); err != nil || out != "delegate closed\n" {
		t.Fatalf("close returned %q, %v", out, err)
	}
	if sent != "ASSIGNMENT-1\nnot_delivered delivery_in_progress retry\n" {
		t.Fatalf("a message sent while the tab closed answered %q", sent)
	}
	if _, found, err := agentregister.Open(registerDirectory(), time.Now).Find(actor); err != nil || found {
		t.Fatalf("closed post found=%t: %v", found, err)
	}
	herdr.beforeCloseTab = nil
	out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "a")
	if err != nil || !strings.HasPrefix(out, "ASSIGNMENT-1 not sent (done)") || len(herdr.launched) != 0 {
		t.Fatalf("deliver %q, %v, starts %+v", out, err, herdr.launched)
	}

}

// A session whose directory is gone cannot start again.
func TestMessageToAClosedDelegateWhoseDirectoryIsGoneStartsNothing(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "claude")
	if err := os.Rename(filepath.Join(root, "a", "app"), filepath.Join(root, "a", "moved")); err != nil {
		t.Fatal(err)
	}
	out, _, err := sendToDelegate(t, herdr, root)
	if err == nil || out != "ASSIGNMENT-1\nnot_delivered recipient_gone\n" || len(herdr.launched) != 0 {
		t.Fatalf("send %q, %v, starts %+v", out, err, herdr.launched)
	}
	if !strings.Contains(err.Error(), "resolve the delegate's working directory") || strings.Contains(err.Error(), "message deliver") {
		t.Fatalf("send should explain the missing directory: %v", err)
	}
	requireResumeMark(t, actor, "w1")
}

func TestSystemMessageSendResumesOutsideHerdrAndCloseRemovesItsTempDir(t *testing.T) {
	herdr, root, _ := closedDelegate(t, "claude")
	ignoreBuildDir(t, root)
	cwd := filepath.Join(root, "a", "app")
	t.Setenv("HERDR_ENV", "")
	t.Setenv("HERDR_SOCKET_PATH", "")
	t.Setenv("PLY_TEST_RESUME_CWD", cwd)
	fake := filepath.Join(t.TempDir(), "herdr")
	t.Setenv("PLY_TEST_RESUME_COMMAND", filepath.Join(filepath.Dir(fake), "command"))
	script := `#!/bin/sh
set -eu
case "$1 $2" in
  'status server') printf '%s\n' '{"running":true,"socket":"/herdr/test.sock"}' ;;
  'pane list') printf '%s\n' '{"result":{"panes":[]}}' ;;
  'tab create')
    test "$4" = w1
    printf '%s\n' '{"result":{"root_pane":{"pane_id":"w1:p9","tab_id":"w1:t9","terminal_id":"term-w1:p9","workspace_id":"w1"}}}' ;;
  'pane run') printf '%s\n' "$4" > "$PLY_TEST_RESUME_COMMAND" ;;
  'pane current')
    printf '%s' '{"result":{"pane":{"pane_id":"w1:p9","tab_id":"w1:t9","terminal_id":"term-w1:p9","workspace_id":"w1"'
    if [ -f "$PLY_TEST_RESUME_COMMAND" ]; then
      printf ',"agent":"claude","agent_status":"working","foreground_cwd":"%s","agent_session":{"agent":"claude","kind":"id","value":"s-1"}' "$PLY_TEST_RESUME_CWD"
    fi
    printf '%s\n' '}}}' ;;
  'pane process-info')
    printf '%s\n' '{"result":{"process_info":{"pane_id":"w1:p9","shell_pid":42,"foreground_process_group_id":42,"foreground_processes":[{"pid":42,"name":"sh"}]}}}' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(fake)+string(os.PathListSeparator)+os.Getenv("PATH"))
	d := systemAgentMessageDependencies()
	d.herdr = herdr
	d.register.herdr = &herdr.fakeAgentHerdr
	d.executable = func(name string) (string, error) {
		if name == "herdr" {
			return fake, nil
		}
		return os.Executable()
	}
	var out, stderr bytes.Buffer
	send := newAgentMessageCommand(d)
	send.SetOut(&out)
	send.SetErr(&stderr)
	send.SetIn(strings.NewReader("text"))
	send.SetArgs([]string{"send", "delegate", "--title", "T"})
	if err := send.Execute(); err != nil || out.String() != "ASSIGNMENT-1\ndelivered\n" {
		t.Fatalf("send %q, stderr %q, error %v", out.String(), stderr.String(), err)
	}
	command, err := os.ReadFile(os.Getenv("PLY_TEST_RESUME_COMMAND"))
	if err != nil || !strings.Contains(string(command), "'--resume' 's-1'") || !strings.Contains(string(command), closedDelegateLine) {
		t.Fatalf("resume command %q, error %v", command, err)
	}
	temp := agentTempRoot(root)
	markers, err := filepath.Glob(filepath.Join(temp, "*.json"))
	if err != nil || len(markers) != 1 {
		t.Fatalf("temp markers %v, error %v", markers, err)
	}
	marker, err := readAgentTempMarker(markers[0])
	resumed := herdrAgent("claude", "s-1", "w1:p9", "w1:t9", cwd)
	if err != nil || marker.Terminal != resumed.Terminal || marker.HerdrSocket != testHerdrSocket {
		t.Fatalf("marker %+v, error %v", marker, err)
	}
	resumed.Status = "done"
	herdr.agents = []agentwork.Observation{resumed}
	herdr.tabs = []agentwork.Tab{{Workspace: "w1", ID: resumed.Tab}}
	herdr.panes = []agentwork.Pane{{ID: resumed.Pane, Tab: resumed.Tab, Terminal: resumed.Terminal}}
	herdr.beforeCloseTab = func() { herdr.panes = nil }
	t.Setenv("HERDR_SOCKET_PATH", testHerdrSocket)
	if out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--project", "a"); err != nil || out != "delegate closed\n" {
		t.Fatalf("close %q, error %v", out, err)
	}
	for _, path := range []string{markers[0], strings.TrimSuffix(markers[0], ".json")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("temp path %s was not removed: %v", path, err)
		}
	}
}

func TestPendingMessageResumesAClosedDelegateOutsideHerdr(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "claude")
	project, err := resolveAssignmentProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	lock, err := agentmessage.LockRecipient(dir, "delegate")
	if err != nil {
		t.Fatal(err)
	}
	out, _, sendErr := sendToDelegate(t, herdr, root)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if sendErr != nil || out != "ASSIGNMENT-1\nnot_delivered delivery_in_progress retry\n" || len(herdr.launched) != 0 {
		t.Fatalf("send %q, %v, starts %+v", out, sendErr, herdr.launched)
	}
	requireResumeMark(t, actor, "w1")
	t.Setenv("HERDR_ENV", "") // ply loop removes the Herdr environment.
	if out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "a"); err != nil || out != "a ASSIGNMENT-1 to:delegate delivered\n" || len(herdr.launched) != 1 {
		t.Fatalf("pending outside Herdr %q, %v, starts %+v", out, err, herdr.launched)
	}
	requireResumeMark(t, actor, "")
	if posts := messageStatusPosts(t, root, "a"); len(posts) != 1 || posts[0].State != "working" || posts[0].Ref != "ASSIGNMENT-1" {
		t.Fatalf("status posts %+v", posts)
	}
}

func TestMessageToAnUnboundClosedPlyDelegateExplainsTheFailure(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "claude")
	store := agentregister.Open(registerDirectory(), func() time.Time { return registerNow })
	post, err := agentPost(store, actor)
	if err != nil {
		t.Fatal(err)
	}
	post.StartedBy = agentregister.StartedByPly
	if _, err := store.Put(post); err != nil {
		t.Fatal(err)
	}
	out, _, err := sendToDelegate(t, herdr, root)
	if out != "ASSIGNMENT-1\nnot_delivered recipient_gone\n" || len(herdr.launched) != 0 {
		t.Fatalf("send %q, %v, starts %+v", out, err, herdr.launched)
	}
	if err == nil || !strings.Contains(err.Error(), "the registered Ply session has no start ID") || strings.Contains(err.Error(), "message deliver") {
		t.Fatalf("send should explain the failed reopen: %v", err)
	}
	requireResumeMark(t, actor, "w1")
}

// The mark is used by the first start, also one that fails: a later attempt
// never opens another tab. A start that failed before the command was given
// to the tab sent nothing and the sender is told why; after that the session
// may have got the line, and Ply repeats the message once by itself.
func TestMessageToAClosedDelegateWhoseStartFailsStartsItOnce(t *testing.T) {
	for _, c := range []struct{ name, state, answer, error string }{
		{"the tab did not get the command", "tab_created", "not_delivered recipient_gone", "the tab did not get the line: herdr failed"},
		{"the tab could not be created", "tab_create_unknown", "not_delivered recipient_gone", "the tab did not get the line: herdr failed"},
		{"the command may have been given to the tab", "submission_unknown", "unknown working_not_observed retry", "herdr failed"},
		{"the agent was not observed", "command_submitted", "unknown working_not_observed retry", "herdr failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr, root, actor := closedDelegate(t, "claude")
			herdr.launch = func(agentlaunch.Request) (agentlaunch.Result, error) {
				return agentlaunch.Result{State: c.state, Pane: "w1:p9", Tab: "w1:t9"}, errors.New("herdr failed")
			}
			out, _, err := sendToDelegate(t, herdr, root)
			repeated := strings.HasSuffix(c.answer, " retry")
			if (err == nil) != repeated || out != "ASSIGNMENT-1\n"+c.answer+"\n" || len(herdr.launched) != 1 {
				t.Fatalf("send %q, %v, starts %+v", out, err, herdr.launched)
			}
			if !repeated && (!strings.Contains(err.Error(), c.error) || strings.Contains(err.Error(), "message deliver")) {
				t.Fatalf("send should explain the failed reopen: %v", err)
			}
			requireResumeMark(t, actor, "")
			// The attempt keeps why the start failed and the pane of the tab.
			shown, err := runMessage(t, herdr, root, "", "assignment", "show", "ASSIGNMENT-1", "--project", "a", "--format", "json")
			var view struct{ Delivery []agentmessage.Attempt }
			if err != nil || json.Unmarshal([]byte(shown), &view) != nil || len(view.Delivery) != 1 ||
				view.Delivery[0].Pane != "w1:p9" || view.Delivery[0].Error != c.error {
				t.Fatalf("show %s, %v", shown, err)
			}
			if len(delegateLog(t, root, agentchoice.EventAgentResume)) != 0 {
				t.Fatalf("a failed start is logged as a resume: %+v", delegateLog(t, root, agentchoice.EventAgentResume))
			}
			out, err = runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "a")
			if err == nil || out != "ASSIGNMENT-1 not_delivered recipient_gone\n" || len(herdr.launched) != 1 {
				t.Fatalf("deliver again %q, %v, starts %+v", out, err, herdr.launched)
			}
		})
	}
}

// Herdr may show a started Codex without its session ID within the budget.
// The message is delivered, as at an Assignment start, and the post is left
// for the agent's own hello.
func TestMessageToAClosedDelegateStartedWithoutASessionIDIsDelivered(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "codex")
	herdr.launch = func(agentlaunch.Request) (agentlaunch.Result, error) {
		return agentlaunch.Result{State: agentlaunch.StateAgentObserved, Pane: "w1:p9", Tab: "w1:t9", Agent: "codex", AgentStatus: "working"}, nil
	}
	out, stderr, err := sendToDelegate(t, herdr, root)
	if err != nil || out != "ASSIGNMENT-1\ndelivered\n" || !strings.Contains(stderr, "delegate has no session ID from Herdr") {
		t.Fatalf("send %q, stderr %q, error %v", out, stderr, err)
	}
	post, err := agentPost(agentregister.Open(registerDirectory(), func() time.Time { return registerNow }), actor)
	if err != nil || post.RegisteredPane != "" || post.ResumeWorkspace != "" {
		t.Fatalf("post %+v, %v", post, err)
	}
	if len(delegateLog(t, root, agentchoice.EventAgentResume)) != 1 {
		t.Fatalf("resume log %+v", delegateLog(t, root, agentchoice.EventAgentResume))
	}
}

// A started session Herdr does not show working within the budget may stand
// at a dialog of its own with the line not taken: the message is unknown
// working_not_observed, repeated once by Ply, and the session is registered
// and its start logged.
func TestMessageToAClosedDelegateNotSeenWorkingIsUnknown(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "codex")
	cwd := filepath.Join(root, "a", "app")
	herdr.launch = func(in agentlaunch.Request) (agentlaunch.Result, error) {
		started := herdrAgent("codex", "s-1", "w1:p9", "w1:t9", cwd)
		started.Status = "idle"
		herdr.agents = []agentwork.Observation{started}
		return agentlaunch.Result{State: agentlaunch.StateAgentObserved, Pane: started.Pane, Tab: started.Tab, Terminal: started.Terminal, Agent: "codex", Session: started.Session, AgentStatus: started.Status}, nil
	}
	out, stderr, err := sendToDelegate(t, herdr, root)
	if err != nil || out != "ASSIGNMENT-1\nunknown working_not_observed retry\n" || len(herdr.launched) != 1 {
		t.Fatalf("send %q, stderr %q, error %v", out, stderr, err)
	}
	post, err := agentPost(agentregister.Open(registerDirectory(), func() time.Time { return registerNow }), actor)
	if err != nil || post.RegisteredPane != "w1:p9" || post.ResumeWorkspace != "" {
		t.Fatalf("post %+v, %v", post, err)
	}
	if len(delegateLog(t, root, agentchoice.EventAgentResume)) != 1 {
		t.Fatalf("resume log %+v", delegateLog(t, root, agentchoice.EventAgentResume))
	}
}

// A session started again for a message that takes it, marks it done and
// reports done before the start returns keeps its own done post: the
// delivery does not set it working.
func TestMessageToAClosedDelegateKeepsTheStatusItReportsDuringTheStart(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "claude")
	cwd := filepath.Join(root, "a", "app")
	herdr.launch = func(in agentlaunch.Request) (agentlaunch.Result, error) {
		started := herdrAgent("claude", "s-1", "w1:p9", "w1:t9", cwd)
		started.Status = "idle"
		herdr.agents = []agentwork.Observation{started}
		asAgent(t, herdr, root, "s-1", "take", "ASSIGNMENT-1", "--revision", "0")
		asAgent(t, herdr, root, "s-1", "done", "ASSIGNMENT-1")
		t.Setenv("CLAUDE_CODE_SESSION_ID", "") // the owner's send goes on
		if _, stderr, err := setAgentStateWith(t, herdr, root, actor, "done", nil); err != nil {
			t.Fatalf("done: %q, %v", stderr, err)
		}
		return agentlaunch.Result{State: agentlaunch.StateAgentObserved, Pane: started.Pane, Tab: started.Tab, Terminal: started.Terminal, Agent: "claude", Session: started.Session, AgentStatus: started.Status}, nil
	}
	if out, stderr, err := sendToDelegate(t, herdr, root); err != nil || out != "ASSIGNMENT-1\ndelivered\n" {
		t.Fatalf("send %q, stderr %q, error %v", out, stderr, err)
	}
	if posts := messageStatusPosts(t, root, "a"); len(posts) != 1 || posts[0].State != "done" {
		t.Fatalf("status posts %+v, want the agent's own done", posts)
	}
}

func TestAgentCloseWarnsWhenMetadataCannotBeSaved(t *testing.T) {
	for _, idle := range []bool{false, true} {
		t.Run(fmt.Sprintf("when-idle=%t", idle), func(t *testing.T) {
			herdr, root, actor := doneAgent(t, "claude", "delegate")
			args := []string{"close", "delegate", "--project", "a", "--force"}
			if idle {
				starts := setAgentState(t, herdr, root, actor, "done")
				args = starts[0].args[1:]
				idleWhenWaitedFor(herdr, nil)
			}
			herdr.beforeCloseTab = func() { writeInvalidAgentPost(t, registerDirectory()) }
			out, stderr, err := runAgentRegisterWithStderr(t, &herdr.fakeAgentHerdr, root, args...)
			if err != nil || out != "delegate closed\n" || !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, "invalid JSON") {
				t.Fatalf("close = %q, stderr = %q, error = %v", out, stderr, err)
			}
			if idle {
				requireResumeMark(t, actor, "w1")
			}
		})
	}
}

func TestCloseWhenIdleRetiresDelegateWithFinishedAssignment(t *testing.T) {
	post, cwd, live, _ := startAssignment(t, nil, "", "child")
	root := filepath.Dir(filepath.Dir(cwd))
	dir, err := inboxV2Directory(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "owner"), 0700); err != nil {
		t.Fatal(err)
	}
	chat, err := inbox.OpenConversations(dir, "a", "owner")
	if err != nil {
		t.Fatal(err)
	}
	store := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	taken, err := store.Take("ASSIGNMENT-1", 0, post.Actor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Done("ASSIGNMENT-1", taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	herdr := &fakeMessageHerdr{}
	herdr.agents = live.agents
	herdr.tabs = []agentwork.Tab{{Workspace: "w1", ID: "w1:t2"}}
	herdr.panes = []agentwork.Pane{{ID: "w1:p2", Tab: "w1:t2"}}
	starts := setAgentState(t, herdr, root, post.Actor, "done")
	idleWhenWaitedFor(herdr, nil)
	if len(starts) != 1 {
		t.Fatalf("close commands: %v", starts)
	}
	if out, err := runDetached(t, herdr, starts[0]); err != nil || out != "my-delegate closed\n" {
		t.Fatalf("close: %q, %v", out, err)
	}
	if _, found, err := agentregister.Open(registerDirectory(), time.Now).Find(post.Actor); err != nil || found {
		t.Fatalf("delegate post after its tab closed: found=%t, %v", found, err)
	}

	names, err := chat.NameList()
	want := inbox.AgentMetadata{AgentName: post.Name, AgentProject: post.Project, Model: post.Model}
	if err != nil || len(names.Names) != 1 || names.Names[0].ConversationID != agentregister.ActorConversationID(post.Actor) || names.Names[0].AgentMetadata != want {
		t.Fatalf("conversation after retirement: %+v, %v, want %+v", names, err, want)
	}
}

func TestManualCloseRetiresAbsentDelegateWithOpenMessage(t *testing.T) {
	herdr, root, actor := closedDelegate(t, "claude")
	dir, err := inboxV2Directory(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "owner"), 0700); err != nil {
		t.Fatal(err)
	}
	chat, err := inbox.OpenConversations(dir, "a", "owner")
	if err != nil {
		t.Fatal(err)
	}
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	pending, err := messages.AddMessage("Follow-up", "Body", []string{"a-app"}, nil, "delegate", "owner")
	if err != nil {
		t.Fatal(err)
	}
	closed := len(herdr.closedTabs)
	out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--project", "a")
	if err != nil || out != "delegate closed\n" || len(herdr.closedTabs) != closed {
		t.Fatalf("manual close: %q, %v, closed tabs %v", out, err, herdr.closedTabs)
	}
	if _, found, err := agentregister.Open(registerDirectory(), time.Now).Find(actor); err != nil || found {
		t.Fatalf("post after manual close: found=%t, %v", found, err)
	}
	if life, err := messages.Lifecycle(pending.ID); err != nil || life.State != assignment.StateDone {
		t.Fatalf("message after manual close: %+v, %v", life, err)
	}
	names, err := chat.NameList()
	want := inbox.AgentMetadata{AgentName: "delegate", AgentProject: "a", Model: "model-1"}
	if err != nil || len(names.Names) != 1 || names.Names[0].ConversationID != agentregister.ActorConversationID(actor) || names.Names[0].AgentMetadata != want {
		t.Fatalf("saved conversation: %+v, %v, want %+v", names, err, want)
	}
}

func TestManualCloseKeepsAbsentPostNeededByLiveSuccessor(t *testing.T) {
	herdr, root, actor := doneAgent(t, "claude", "delegate")
	store := agentregister.Open(registerDirectory(), func() time.Time { return registerNow.Add(time.Minute) })
	old, found, err := store.Find(actor)
	if err != nil || !found {
		t.Fatalf("delegate post: found=%t, %v", found, err)
	}
	next := old
	next.Actor, next.Name, next.RegisteredPane = "claude:next", "successor", herdr.agents[0].Pane
	if _, err := store.Put(next); err != nil {
		t.Fatal(err)
	}
	out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", old.Name, "--project", old.Project, "--force")
	if err == nil || !strings.Contains(err.Error(), "could not confirm") || out != "" || len(herdr.closedTabs) != 0 {
		t.Fatalf("close while the successor needs the post: %q, %v, closed %v", out, err, herdr.closedTabs)
	}
	for _, actor := range []string{old.Actor, next.Actor} {
		if _, found, err := store.Find(actor); err != nil || !found {
			t.Fatalf("post for %s: found=%t, %v", actor, found, err)
		}
	}
}
