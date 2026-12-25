package cmd

import (
	"bytes"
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
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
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
	return runAgentRegister(t, &herdr.fakeAgentHerdr, start.dir, start.args[1:]...)
}

// closeLog is what ply agent choose log --name delegate shows of closes in
// Project a.
func closeLog(t *testing.T, root string) []agentchoice.Entry {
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
	return slices.DeleteFunc(log.Entries, func(e agentchoice.Entry) bool { return e.Event != agentchoice.EventAgentClose })
}

// requireCloseLog requires one logged close of delegate with code and a
// reason that contains reason.
func requireCloseLog(t *testing.T, root, code, reason string) {
	t.Helper()
	log := closeLog(t, root)
	if len(log) != 1 || log[0].Target != "delegate" || log[0].Code != code || !strings.Contains(log[0].Reason, reason) || (reason == "") != (log[0].Reason == "") {
		t.Fatalf("close log %+v, want one %s of delegate with reason containing %q", log, code, reason)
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
			requireCloseLog(t, root, "closed", "")
			list := agentListJSON(t, &herdr.fakeAgentHerdr, root, "--project", "a")
			if len(list.Agents) != 1 || list.Agents[0].Name != "delegate" || !slices.Contains(list.Agents[0].Deviations, agentregister.DeviationGone) {
				t.Fatalf("remaining agents %+v", list.Agents)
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
			requireCloseLog(t, root, "declined", "working")
		})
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
	requireCloseLog(t, root, "declined", "ASSIGNMENT-1")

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
	requireCloseLog(t, root, "declined", "planner")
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
	requireCloseLog(t, root, "declined", "claude:earlier")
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
	requireCloseLog(t, root, "declined", "expired")
}

// The checks of ply agent close hold: uncommitted work, another pane in the
// tab or a wait that ends without idle leaves the tab, and the log says why.
func TestDoneAgentIsNotClosedWhenACheckStopsIt(t *testing.T) {
	for _, c := range []struct {
		name, reason string
		arrange      func(t *testing.T, herdr *fakeMessageHerdr, root string)
	}{
		{"uncommitted work", "uncommitted changes", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			if err := os.WriteFile(filepath.Join(root, "a", "app", "untracked"), []byte("work"), 0o644); err != nil {
				t.Fatal(err)
			}
			idleWhenWaitedFor(herdr, nil)
		}},
		{"another pane in the tab", "other panes", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			herdr.panes = append(herdr.panes, agentwork.Pane{ID: "w1:p3", Tab: "w1:t1"})
			idleWhenWaitedFor(herdr, nil)
		}},
		{"the wait ended without idle", "timed out waiting for agent state", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			herdr.waitForAgent = func(agentwork.Identity, []string, *uint64) (agentwork.Observation, error) {
				return agentwork.Observation{}, errors.New("timed out waiting for agent state")
			}
		}},
		{"Herdr shows another session in the pane when the wait ends", "identity changed", func(t *testing.T, herdr *fakeMessageHerdr, root string) {
			herdr.waitForAgent = func(agentwork.Identity, []string, *uint64) (agentwork.Observation, error) {
				other := herdr.agents[0]
				other.Session, other.Status = "replacement", "idle"
				return other, nil
			}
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
			requireCloseLog(t, root, "stopped", c.reason)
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
	requireCloseLog(t, root, "closed", "")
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
	if sent != "ASSIGNMENT-1\nnot_delivered delivery_in_progress retry\n" || len(herdr.sent) != 0 {
		t.Fatalf("a message sent while the tab closed answered %q and submitted %q", sent, herdr.sent)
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
	requireCloseLog(t, root, "declined", "no status post")
	out, err = runAgentRegister(t, &herdr.fakeAgentHerdr, root, "close", "delegate", "--when-idle", "--force")
	if out != "" || err == nil || !strings.Contains(err.Error(), "--when-idle") || len(herdr.closedTabs) != 0 {
		t.Fatalf("forced close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
}
