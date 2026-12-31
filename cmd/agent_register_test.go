package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const startIDForTest = "ABCDEFGHIJKLMNOPQRSTUVWXY2"

var registerNow = time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

// fakeAgentHerdr is Herdr as the register commands see it.
type fakeAgentHerdr struct {
	agents           []agentwork.Observation
	tabs             []agentwork.Tab
	listErr, tabsErr error
	reads            int
	// workspaces answer Workspaces, or workspacesErr; workspaceReads
	// counts the calls.
	workspaces     []agentwork.Workspace
	workspacesErr  error
	workspaceReads int
	// screens are the pane reads by pane; a pane without one fails. A read
	// of a pane in hang waits until the test ends.
	screens map[string]string
	hang    map[string]chan struct{}
	mu      sync.Mutex
	// displays are the display agent reports and clears, in order; each
	// fails with displayErr when it is set.
	displays   []displayCall
	displayErr error
	// panes answer Panes.
	panes         []agentwork.Pane
	freshAgent    *agentwork.Observation
	closedTabs    []string
	keepClosedTab bool
	// beforeCloseTab runs before a tab is closed.
	beforeCloseTab func()
	waitForAgent   func(agentwork.Identity, []string, *uint64) (agentwork.Observation, error)
}

func (f *fakeAgentHerdr) Get(target agentwork.Identity) (agentwork.Observation, error) {
	if f.freshAgent != nil {
		return *f.freshAgent, nil
	}
	for _, agent := range f.agents {
		if agent.Pane == target.Pane {
			return agent, nil
		}
	}
	return agentwork.Observation{}, errors.New("pane_not_found")
}

func (f *fakeAgentHerdr) CloseTab(tab string) error {
	if f.beforeCloseTab != nil {
		f.beforeCloseTab()
	}
	f.closedTabs = append(f.closedTabs, tab)
	if !f.keepClosedTab {
		f.tabs = slices.DeleteFunc(f.tabs, func(t agentwork.Tab) bool { return t.ID == tab })
		f.agents = slices.DeleteFunc(f.agents, func(a agentwork.Observation) bool { return a.Tab == tab })
	}
	return nil
}

func (f *fakeAgentHerdr) Wait(_ context.Context, target agentwork.Identity, until []string, timeout *uint64) (agentwork.Observation, error) {
	return f.waitForAgent(target, until, timeout)
}

func (f *fakeAgentHerdr) Panes() ([]agentwork.Pane, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return append([]agentwork.Pane(nil), f.panes...), nil
}

// displayCall is one display agent call: a report of text with ttl, or a
// clear when Cleared.
type displayCall struct {
	Pane, Provider, Text string
	TTL                  time.Duration
	Cleared              bool
}

func (f *fakeAgentHerdr) ReportDisplayAgent(pane, provider, text string, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.displays = append(f.displays, displayCall{Pane: pane, Provider: provider, Text: text, TTL: ttl})
	return f.displayErr
}

func (f *fakeAgentHerdr) ClearDisplayAgent(pane, provider string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.displays = append(f.displays, displayCall{Pane: pane, Provider: provider, Cleared: true})
	return f.displayErr
}

func (f *fakeAgentHerdr) PaneText(pane string, _ int, _ bool) (string, error) {
	f.mu.Lock()
	f.reads++
	f.mu.Unlock()
	if wait, found := f.hang[pane]; found {
		<-wait
	}
	if screen, found := f.screens[pane]; found {
		return screen, nil
	}
	return "", errors.New("pane_not_found")
}

func (f *fakeAgentHerdr) List() ([]agentwork.Observation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.agents, f.listErr
}

func (f *fakeAgentHerdr) Tabs() ([]agentwork.Tab, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return append([]agentwork.Tab(nil), f.tabs...), f.tabsErr
}

func (f *fakeAgentHerdr) Workspaces() ([]agentwork.Workspace, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workspaceReads++
	return append([]agentwork.Workspace(nil), f.workspaces...), f.workspacesErr
}

func herdrAgent(provider, session, pane, tab, cwd string) agentwork.Observation {
	return agentwork.Observation{Identity: agentwork.Identity{Provider: provider, Session: session, Workspace: "w1", Tab: tab, Pane: pane, Terminal: "term-" + pane},
		Status: "working", ForegroundCwd: cwd}
}

// registerSession gives the test its own register directory and exactly the
// session variables it names, no Herdr pane and no loop run; the variables of
// the session running the tests never leak in.
func registerSession(t *testing.T, claude, codex string) string {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("CLAUDE_CODE_SESSION_ID", claude)
	t.Setenv("CODEX_THREAD_ID", codex)
	t.Setenv("PLY_LOOP_RUN_ID", "")
	t.Setenv("HERDR_PANE_ID", "")
	return filepath.Join(state, "ply", "agents")
}

func runAgentRegister(t *testing.T, herdr *fakeAgentHerdr, cwd string, args ...string) (string, error) {
	t.Helper()
	stdout, _, err := runAgentRegisterWithStderr(t, herdr, cwd, args...)
	return stdout, err
}

func runAgentRegisterWithStderr(t *testing.T, herdr *fakeAgentHerdr, cwd string, args ...string) (string, string, error) {
	t.Helper()
	parent := &cobra.Command{Use: "agent"}
	parent.AddCommand(newAgentRegisterCommands(agentRegisterDependencies{state: systemAbsoluteStateDirectory,
		workspace: workspace.SystemDependenciesAt(cwd), herdr: herdr, lifecycle: herdr, now: func() time.Time { return registerNow },
	})...)
	parent.SilenceUsage, parent.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout, stderr bytes.Buffer
	parent.SetOut(&stdout)
	parent.SetErr(&stderr)
	parent.SetArgs(args)
	err := parent.Execute()
	return stdout.String(), stderr.String(), err
}

type registerHello struct {
	Kind  string              `json:"kind"`
	Agent agentregister.Agent `json:"agent"`
}

type registerList struct {
	Kind       string                      `json:"kind"`
	ObservedAt string                      `json:"observed_at"`
	Sources    []agentListSource           `json:"sources"`
	Agents     []agentregister.Agent       `json:"agents"`
	Invalid    []agentregister.InvalidFile `json:"invalid"`
}

// sources renders the sources of a list as <source>=<status>[:<error>].
func (l registerList) sources() []string {
	var out []string
	for _, source := range l.Sources {
		line := source.Source + "=" + source.Status
		if source.Error != "" {
			line += ":" + source.Error
		}
		out = append(out, line)
	}
	return out
}

func agentHelloJSON(t *testing.T, herdr *fakeAgentHerdr, cwd string, args ...string) registerHello {
	t.Helper()
	out, err := runAgentRegister(t, herdr, cwd, append(append([]string{"hello"}, args...), "--format", "json")...)
	if err != nil {
		t.Fatal(err)
	}
	if keys := planKeys(t, out); !reflect.DeepEqual(keys, []string{"kind", "schema_version", "agent"}) {
		t.Fatalf("hello keys %v", keys)
	}
	var hello registerHello
	if err := json.Unmarshal([]byte(out), &hello); err != nil || hello.Kind != "PlyAgentRegisterReadback@1" {
		t.Fatalf("hello %s %v", out, err)
	}
	// hello reads no status posts, so its answer has no status.
	var raw struct {
		Agent map[string]json.RawMessage `json:"agent"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil || raw.Agent["observed"] == nil || raw.Agent["deviations"] == nil {
		t.Fatalf("hello agent %s %v", out, err)
	}
	if _, found := raw.Agent["status"]; found {
		t.Fatalf("hello answered with a status: %s", out)
	}
	return hello
}

func agentListJSON(t *testing.T, herdr *fakeAgentHerdr, cwd string, args ...string) registerList {
	t.Helper()
	out, err := runAgentRegister(t, herdr, cwd, append(append([]string{"list"}, args...), "--format", "json")...)
	if err != nil {
		t.Fatal(err)
	}
	if keys := planKeys(t, out); !reflect.DeepEqual(keys, []string{"kind", "schema_version", "observed_at", "sources", "agents", "invalid"}) {
		t.Fatalf("list keys %v", keys)
	}
	var list registerList
	if err := json.Unmarshal([]byte(out), &list); err != nil || list.Kind != "PlyAgentList@1" || list.ObservedAt != "2026-12-06T18:00:00Z" {
		t.Fatalf("list %s %v", out, err)
	}
	if list.Sources == nil || list.Agents == nil || list.Invalid == nil {
		t.Fatalf("sources, agents and invalid must be lists: %s", out)
	}
	return list
}

func requireRegisterClass(t *testing.T, err error, class string) {
	t.Helper()
	var typed *agentregister.Error
	if !errors.As(err, &typed) || typed.Class != class {
		t.Fatalf("error %v, want class %s", err, class)
	}
}

func registerAgentWithTab(t *testing.T) (*fakeAgentHerdr, string) {
	t.Helper()
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)},
		tabs:   []agentwork.Tab{{Workspace: "w1", ID: "w1:t1"}, {Workspace: "w1", ID: "w1:t2"}},
		panes:  []agentwork.Pane{{ID: "w1:p1", Tab: "w1:t1"}, {ID: "w1:p2", Tab: "w1:t2"}},
	}
	agentHelloJSON(t, herdr, cwd, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
	return herdr, cwd
}

func TestAgentCloseChecksWorkAndRemovesTheGoneRegistration(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	loopGit(t, cwd, "init")
	adoptAgentWorktree(t, cwd)
	closeAgent := func(wantError string, extra ...string) {
		t.Helper()
		out, err := runAgentRegister(t, herdr, cwd, append([]string{"close", "delegate", "--project", "a"}, extra...)...)
		if wantError == "" {
			if err != nil || out != "delegate closed\n" {
				t.Fatalf("close returned %q, %v", out, err)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), wantError) || len(herdr.closedTabs) != 0 {
			t.Fatalf("close returned %q, %v and closed %v, want error containing %q and no close", out, err, herdr.closedTabs, wantError)
		}
	}
	closeAgent("working")
	herdr.agents[0].Status = "idle"
	if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("work"), 0o644); err != nil {
		t.Fatal(err)
	}
	closeAgent("uncommitted changes")
	herdr.agents[0].Status = "working"
	closeAgent("", "--force")
	if !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) || len(herdr.tabs) != 1 || herdr.tabs[0].ID != "w1:t2" {
		t.Fatalf("closed %v, remaining tabs %v", herdr.closedTabs, herdr.tabs)
	}
	list := agentListJSON(t, herdr, cwd, "--project", "a")
	if len(list.Agents) != 0 {
		t.Fatalf("remaining agents %+v", list.Agents)
	}
}

func TestAgentCloseReleasesPlannerMessageBeforeSuccessorRegisters(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "old", "")
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{herdrAgent("claude", "old", "w1:p1", "w1:t1", cwd)},
		tabs:   []agentwork.Tab{{Workspace: "w1", ID: "w1:t1"}},
	}
	register := func() {
		agentHelloJSON(t, herdr, cwd, "--name", "plan", "--role", "planner", "--project", "a", "--repo", "a-app")
	}
	register()
	store := agentregister.Open(registerDirectory(), time.Now)
	child := agentregister.Record{Actor: "claude:child", Name: "child", Role: "delegate", Cwd: cwd, Provider: "claude", Project: "a", StartedBy: agentregister.StartedByPly, StartedByAgent: new("plan"), ResumeWorkspace: "w1"}
	if _, err := store.Put(child); err != nil {
		t.Fatal(err)
	}
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	msg, err := messages.AddMessage("T", "text", []string{"a-app"}, nil, "plan", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Take(msg.ID, 0, "claude:old"); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgentRegister(t, herdr, cwd, "close", "plan", "--project", "a", "--force"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Find(child.Actor); err != nil || !found {
		t.Fatalf("child after manual close: found=%t, %v", found, err)
	}
	life, err := messages.Lifecycle(msg.ID)
	if err != nil || life.State != assignment.StateAvailable || len(life.Events) != 2 || life.Events[1].Kind != assignment.EventRevoked || life.Events[1].Actor != assignment.AgentCloseActor {
		t.Fatalf("message before successor registers: %+v, %v", life, err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "new")
	herdr.agents = []agentwork.Observation{herdrAgent("claude", "new", "w1:p2", "w1:t2", cwd)}
	register()
	if _, err := messages.Take(msg.ID, life.Revision, "claude:new"); err != nil {
		t.Fatal(err)
	}
}

func TestAgentCloseArchivesLoopMessagesToThePlanner(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "old", "")
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{herdrAgent("claude", "old", "w1:p1", "w1:t1", cwd)},
		tabs:   []agentwork.Tab{{Workspace: "w1", ID: "w1:t1"}},
	}
	agentHelloJSON(t, herdr, cwd, "--name", "plan", "--role", "planner", "--project", "a", "--repo", "a-app")
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	add := func(from string, refs ...string) assignment.Assignment {
		msg, err := messages.AddMessage("T", "text", []string{"a-app"}, nil, "plan", from, append([]string{"loop:a/backlog-round-plan"}, refs...)...)
		if err != nil {
			t.Fatal(err)
		}
		return msg
	}
	taken, untaken, owner := add("loop:backlog-round-plan"), add("loop:backlog-round-plan"), add("owner")
	preparation := add("loop:backlog-round-plan", eveningRef)
	for _, msg := range []assignment.Assignment{taken, owner, preparation} {
		if _, err := messages.Take(msg.ID, 0, "claude:old"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := runAgentRegister(t, herdr, cwd, "close", "plan", "--project", "a", "--force"); err != nil {
		t.Fatal(err)
	}
	for msg, want := range map[string]assignment.State{taken.ID: assignment.StateDone, untaken.ID: assignment.StateDone, owner.ID: assignment.StateAvailable, preparation.ID: assignment.StateAvailable} {
		if life, err := messages.Lifecycle(msg); err != nil || life.State != want {
			t.Fatalf("%s after close: %+v, %v, want %s", msg, life, err, want)
		}
	}
}

func TestAgentCloseRequiresTheTabToBeGone(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	loopGit(t, cwd, "init")
	herdr.agents[0].Status = "done"
	herdr.keepClosedTab = true
	out, err := runAgentRegister(t, herdr, cwd, "close", "delegate")
	if out != "" || err == nil || !strings.Contains(err.Error(), "still present") || !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
		t.Fatalf("close returned %q, %v and called close for %v", out, err, herdr.closedTabs)
	}
}

func requireAgentCloseRefusal(t *testing.T, herdr *fakeAgentHerdr, cwd, reason string, options ...string) {
	t.Helper()
	out, err := runAgentRegister(t, herdr, cwd, append([]string{"close", "delegate"}, options...)...)
	if out != "" || err == nil || !strings.Contains(err.Error(), reason) || len(herdr.closedTabs) != 0 {
		t.Fatalf("close returned %q, %v and closed %v, want refusal mentioning %q", out, err, herdr.closedTabs, reason)
	}
}

func TestAgentCloseRefusesOtherPanesUnlessForced(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	loopGit(t, cwd, "init")
	herdr.agents[0].Status = "idle"
	herdr.panes = append(herdr.panes, agentwork.Pane{ID: "w1:p3", Tab: "w1:t1"})
	requireAgentCloseRefusal(t, herdr, cwd, "other panes")
	out, err := runAgentRegister(t, herdr, cwd, "close", "delegate", "--force")
	if err != nil || out != "delegate closed\n" || !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
		t.Fatalf("forced close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
}

func TestAgentCloseRechecksTheAgentBeforeClosing(t *testing.T) {
	for _, tc := range []struct {
		name, status, session, reason string
		options                       []string
	}{
		{name: "working", status: "working", session: "s-1", reason: "working"},
		{name: "blocked", status: "blocked", session: "s-1", reason: "blocked"},
		{name: "unknown", status: "unknown", session: "s-1", reason: "unknown"},
		{name: "session changed", status: "idle", session: "replacement", reason: "identity changed", options: []string{"--force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			herdr, cwd := registerAgentWithTab(t)
			loopGit(t, cwd, "init")
			herdr.agents[0].Status = "idle"
			current := herdr.agents[0]
			current.Status, current.Session = tc.status, tc.session
			herdr.freshAgent = &current
			requireAgentCloseRefusal(t, herdr, cwd, tc.reason, tc.options...)
		})
	}
}

func requireAgentClosed(t *testing.T, herdr *fakeAgentHerdr, cwd string) {
	t.Helper()
	out, err := runAgentRegister(t, herdr, cwd, "close", "delegate")
	if err != nil || out != "delegate closed\n" || !slices.Equal(herdr.closedTabs, []string{"w1:t1"}) {
		t.Fatalf("close returned %q, %v and closed %v", out, err, herdr.closedTabs)
	}
}

func TestAgentCloseIgnoresATempStartDirectory(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	root := filepath.Dir(filepath.Dir(cwd))
	loopGit(t, root, "init")
	temp := filepath.Join(root, ".build", "tmp", "agent-test")
	if err := os.MkdirAll(temp, 0o755); err != nil {
		t.Fatal(err)
	}
	agentHelloJSON(t, herdr, temp, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
	herdr.agents[0].Status = "done"
	herdr.agents[0].ForegroundCwd = temp
	requireAgentClosed(t, herdr, cwd)
}

func TestAgentCloseIgnoresForegroundWorkAtAWorkspaceRootRegistration(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	root := filepath.Dir(filepath.Dir(cwd))
	loopGit(t, root, "init")
	loopGit(t, cwd, "init")
	if err := os.WriteFile(filepath.Join(cwd, "untracked"), []byte("work"), 0o644); err != nil {
		t.Fatal(err)
	}
	agentHelloJSON(t, herdr, root, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
	herdr.agents[0].Status = "done"
	requireAgentClosed(t, herdr, cwd)
}

func TestAgentCloseIgnoresForegroundAfterAnEpicWorktreeIsRemoved(t *testing.T) {
	w := newInWorkWorld(t)
	if out, err := w.createEpic("work", w.first); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	epic := filepath.Join(w.root, "work")
	herdr := registerWorktreeAgent(t, w, epic)
	w.workspace(t, "epic", "discard", "work", "--repo", "code", "--expected-oid", w.oid, "--actor", "test", "--apply")
	if err := os.WriteFile(filepath.Join(w.repo, "untracked"), []byte("work"), 0o644); err != nil {
		t.Fatal(err)
	}
	herdr.agents[0].ForegroundCwd = w.repo
	requireAgentClosed(t, herdr, w.root)
}

func TestAgentCloseIgnoresADirtyAncestorAfterTheStartDirectoryIsRemoved(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	root := filepath.Dir(filepath.Dir(cwd))
	loopGit(t, root, "init")
	start := filepath.Join(root, "a", "epic")
	if err := os.Mkdir(start, 0o755); err != nil {
		t.Fatal(err)
	}
	agentHelloJSON(t, herdr, start, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
	if err := os.Remove(start); err != nil {
		t.Fatal(err)
	}
	herdr.agents[0].Status = "done"
	herdr.agents[0].ForegroundCwd = filepath.Dir(start)
	requireAgentClosed(t, herdr, cwd)
}

func registerWorktreeAgent(t *testing.T, w inWorkWorld, cwd string) *fakeAgentHerdr {
	t.Helper()
	registerSession(t, "s-1", "")
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)},
		tabs:   []agentwork.Tab{{Workspace: "w1", ID: "w1:t1"}},
		panes:  []agentwork.Pane{{ID: "w1:p1", Tab: "w1:t1"}},
	}
	agentHelloJSON(t, herdr, cwd, "--name", "delegate", "--role", "delegate", "--project", "example", "--repo", "code")
	herdr.agents[0].Status = "done"
	return herdr
}

func TestAgentCloseChecksTheRegisteredWorktreeAboveARemovedDirectory(t *testing.T) {
	for _, kind := range []string{"epic", "task"} {
		t.Run(kind, func(t *testing.T) {
			w := newInWorkWorld(t)
			if out, err := w.createEpic("work", w.first); err != nil {
				t.Fatalf("epic create: %v\n%s", err, out)
			}
			worktree := filepath.Join(w.root, "work")
			if kind == "task" {
				if _, err := taskwork.CreateTask(w.d, taskwork.TaskCreateInput{
					TaskID: "task", Title: "Task", Description: "Fixture", ParentEpicID: "work", ProjectID: "example", RepoID: "code",
				}); err != nil {
					t.Fatal(err)
				}
				worktree = filepath.Join(w.root, "task")
				w.workspace(t, "task", "worktree", "create", "task", "--branch", "task", "--path", worktree, "--expected-parent-oid", w.oid)
			}

			start := filepath.Join(worktree, "sub")
			if err := os.Mkdir(start, 0o755); err != nil {
				t.Fatal(err)
			}
			herdr := registerWorktreeAgent(t, w, start)
			if err := os.Remove(start); err != nil {
				t.Fatal(err)
			}
			dirty := filepath.Join(worktree, "untracked")
			if err := os.WriteFile(dirty, []byte("work"), 0o644); err != nil {
				t.Fatal(err)
			}
			herdr.agents[0].ForegroundCwd = w.repo
			requireAgentCloseRefusal(t, herdr, w.root, "uncommitted changes")
			if err := os.Remove(dirty); err != nil {
				t.Fatal(err)
			}
			requireAgentClosed(t, herdr, w.root)
		})
	}
}

func TestAgentCloseRefusesAnAmbiguousBindingEvenWithForce(t *testing.T) {
	t.Run("one session in two panes", func(t *testing.T) {
		herdr, cwd := registerAgentWithTab(t)
		herdr.agents = append(herdr.agents, herdrAgent("claude", "s-1", "w1:p2", "w1:t2", cwd))
		requireAgentCloseRefusal(t, herdr, cwd, "more than one Herdr agent", "--force")
	})
	t.Run("two sessions with the same name", func(t *testing.T) {
		herdr, cwd := registerAgentWithTab(t)
		herdr.agents = append(herdr.agents, herdrAgent("claude", "s-2", "w1:p2", "w1:t2", cwd))
		t.Setenv("CLAUDE_CODE_SESSION_ID", "s-2")
		agentHelloJSON(t, herdr, cwd, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
		requireAgentCloseRefusal(t, herdr, cwd, "more than one Herdr agent", "--force")
	})
}

func TestAgentWaitCanFollowTheStalePaneThatCloseRefuses(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	herdr.agents[0].Session = "older-session"
	t.Setenv("HERDR_PANE_ID", herdr.agents[0].Pane)
	agentHelloJSON(t, herdr, cwd, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
	requireAgentCloseRefusal(t, herdr, cwd, "current session", "--force")

	target := herdr.agents[0]
	target.Status = "done"
	herdr.waitForAgent = func(identity agentwork.Identity, until []string, timeout *uint64) (agentwork.Observation, error) {
		if identity != target.Identity || len(until) != 0 || timeout != nil {
			t.Fatalf("wait for %+v until %v with timeout %v", identity, until, timeout)
		}
		return target, nil
	}
	if out, err := runAgentRegister(t, herdr, cwd, "wait", "delegate"); err != nil || out != "delegate done\n" {
		t.Fatalf("wait on the stale pane returned %q, %v", out, err)
	}
}

func TestAgentWaitUsesTheRegisteredAgentAndRejectsAReplacement(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	target := herdr.agents[0]
	matched := target
	matched.Status = "done"
	herdr.waitForAgent = func(identity agentwork.Identity, until []string, timeout *uint64) (agentwork.Observation, error) {
		if identity != target.Identity || !slices.Equal(until, []string{"idle", "done"}) || timeout == nil || *timeout != 1500 {
			t.Fatalf("wait for %+v until %v with timeout %v", identity, until, timeout)
		}
		return matched, nil
	}
	wait := func() (string, error) {
		return runAgentRegister(t, herdr, cwd, "wait", "delegate", "--until", "idle", "--until", "done", "--timeout", "1500")
	}
	if out, err := wait(); err != nil || out != "delegate done\n" {
		t.Fatalf("wait returned %q, %v", out, err)
	}
	matched.Session = "replacement"
	if out, err := wait(); out != "" || err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("wait on a replacement returned %q, %v", out, err)
	}
	herdr.waitForAgent = nil // invalid arguments must fail before any wait
	if _, err := runAgentRegister(t, herdr, cwd, "wait", "delegate", "--until", "idle,done"); err == nil || !strings.Contains(err.Error(), "one --until") {
		t.Fatalf("comma-separated states returned %v", err)
	}
}

// hello reports the display of its own pane only and leaves every tab label
// as it is.
func TestAgentHelloRegistersTheSessionAndReportsOnlyItsOwnDisplay(t *testing.T) {
	root := newAssignmentWorkspace(t)
	directory := registerSession(t, "s-1", "")
	cwd := filepath.Join(root, "a", "app")
	markPlanningCompanion(t, root, "a", cwd)
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd), herdrAgent("claude", "s-2", "w1:p2", "w1:t2", cwd)},
		tabs:   []agentwork.Tab{{Workspace: "w1", ID: "w1:t1", Label: "plybuild"}, {Workspace: "w1", ID: "w1:t2", Label: "other"}},
	}
	hello := agentHelloJSON(t, herdr, cwd, "--name", "ply-planner", "--role", "planner", "--project", "a", "--repo", "a-app")
	want := agentregister.Record{Actor: "claude:s-1", Name: "ply-planner", Role: "planner", Project: "a", Repo: "a-app", Cwd: cwd,
		Provider: "claude", RegisteredAt: "2026-12-06T18:00:00Z", StartedBy: "agent"}
	if hello.Agent.Record != want {
		t.Fatalf("post %+v, want %+v", hello.Agent.Record, want)
	}
	observed := agentregister.Observed{Pane: "w1:p1", TabID: "w1:t1", TabLabel: "plybuild", ForegroundCwd: cwd, State: "working"}
	if hello.Agent.Observed != observed || len(hello.Agent.Deviations) != 0 || hello.Agent.Status != nil {
		t.Fatalf("agent %+v", hello.Agent)
	}
	if herdr.tabs[0].Label != "plybuild" || herdr.tabs[1].Label != "other" {
		t.Fatalf("tab labels %+v", herdr.tabs)
	}
	if want := []displayCall{{Pane: "w1:p1", Provider: "claude", Text: "🌱 ply-planner"}}; !reflect.DeepEqual(herdr.displays, want) {
		t.Fatalf("displays %+v, want %+v", herdr.displays, want)
	}
	if entries, err := os.ReadDir(directory); err != nil || len(entries) != 1 {
		t.Fatalf("register files %v %v", entries, err)
	}
	text, err := runAgentRegister(t, herdr, cwd, "hello", "--name", "ply-planner", "--role", "planner", "--project", "a")
	if err != nil || text != "ply-planner claude:s-1 registered\n" {
		t.Fatalf("text %q %v", text, err)
	}
}

func TestAgentHelloRemovesOnlyDeadSessionsWithTheSameNameAndProject(t *testing.T) {
	herdr, cwd := registerAgentWithTab(t)
	other := herdrAgent("claude", "new", "w1:p3", "w1:t3", cwd)
	herdr.agents = append(herdr.agents, other)
	register := func() {
		agentHelloJSON(t, herdr, cwd, "--name", "delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
	}
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	register()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "new")
	t.Setenv("HERDR_PANE_ID", "w1:p3")
	register()
	if list := agentListJSON(t, herdr, cwd); len(list.Agents) != 2 {
		t.Fatalf("live sessions: %+v", list.Agents)
	}
	store := agentregister.Open(registerDirectory(), time.Now)
	old, ok, err := store.Find("claude:s-1")
	if !ok || err != nil {
		t.Fatalf("old post: %+v, %v", old, err)
	}
	for _, other := range []struct{ actor, name, project string }{{"claude:elsewhere", "delegate", "b"}, {"claude:other", "other", "a"}} {
		r := old
		r.Actor, r.Name, r.Project = other.actor, other.name, other.project
		if _, err := store.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	herdr.agents = []agentwork.Observation{other}
	register()
	for actor, want := range map[string]bool{"claude:s-1": false, "claude:new": true, "claude:elsewhere": true, "claude:other": true} {
		if _, found, err := store.Find(actor); err != nil || found != want {
			t.Fatalf("after replacement: %s found=%t, want %t: %v", actor, found, want, err)
		}
	}
}

func TestAgentHelloAgainFromTheSameSessionReplacesThePost(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "", "thread-7")
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("codex", "thread-7", "w1:p1", "w1:t1", cwd)},
		tabs: []agentwork.Tab{{ID: "w1:t1", Label: "first"}}}
	agentHelloJSON(t, herdr, cwd, "--name", "first", "--role", "developer")
	second := agentHelloJSON(t, herdr, cwd, "--name", "second", "--role", "reviewer")
	if second.Agent.Actor != "codex:thread-7" || second.Agent.Provider != "codex" || second.Agent.Project != "" || second.Agent.Observed.TabLabel != "first" {
		t.Fatalf("second %+v", second.Agent)
	}
	list := agentListJSON(t, herdr, cwd)
	if len(list.Agents) != 1 || list.Agents[0].Name != "second" || list.Agents[0].Role != "reviewer" {
		t.Fatalf("agents %+v", list.Agents)
	}
}

func TestAgentHelloOutsideHerdrIsAccepted(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	t.Run("Herdr does not answer", func(t *testing.T) {
		registerSession(t, "s-1", "")
		herdr := &fakeAgentHerdr{listErr: errors.New("herdr_source_unavailable"), tabsErr: errors.New("herdr_source_unavailable")}
		hello := agentHelloJSON(t, herdr, cwd, "--name", "solo", "--role", "developer")
		if (hello.Agent.Observed != agentregister.Observed{Error: "herdr_source_unavailable"}) || len(hello.Agent.Deviations) != 0 {
			t.Fatalf("agent %+v", hello.Agent)
		}
	})
	t.Run("Herdr does not know the session", func(t *testing.T) {
		registerSession(t, "s-1", "")
		herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "other", "w1:p1", "w1:t1", cwd)},
			tabs: []agentwork.Tab{{ID: "w1:t1", Label: "other"}}}
		hello := agentHelloJSON(t, herdr, cwd, "--name", "solo", "--role", "developer")
		if !reflect.DeepEqual(hello.Agent.Deviations, []string{"gone"}) {
			t.Fatalf("agent %+v", hello.Agent)
		}
	})
}

func TestAgentHelloWarnsAboutAWorkingDirectoryOutsideTheRegisteredPaths(t *testing.T) {
	root := newAssignmentWorkspace(t)
	backup := filepath.Join(root, "backups", "a", "app")
	if err := os.MkdirAll(backup, 0o755); err != nil {
		t.Fatal(err)
	}
	elsewhere, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for name, cwd := range map[string]string{"inside the workspace": backup, "outside every workspace": elsewhere} {
		t.Run(name, func(t *testing.T) {
			directory := registerSession(t, "s-1", "")
			herdr := &fakeAgentHerdr{listErr: errors.New("herdr_source_unavailable"), tabsErr: errors.New("herdr_source_unavailable")}
			hello := agentHelloJSON(t, herdr, cwd, "--name", "planner", "--role", "planner", "--project", "a")
			if !reflect.DeepEqual(hello.Agent.Deviations, []string{"cwd_outside_repo"}) || hello.Agent.Cwd != cwd {
				t.Fatalf("agent %+v", hello.Agent)
			}
			if entries, err := os.ReadDir(directory); err != nil || len(entries) != 1 {
				t.Fatalf("the post was not stored: %v %v", entries, err)
			}
			text, err := runAgentRegister(t, herdr, cwd, "hello", "--name", "planner", "--role", "planner")
			if err != nil || !strings.Contains(text, "\ndeviation cwd_outside_repo: the working directory is outside every path of the workspace registry\n") {
				t.Fatalf("text %q %v", text, err)
			}
		})
	}
}

// markPlanningCompanion makes dir a planning companion of project in the
// workspace definitions at root.
func markPlanningCompanion(t *testing.T, root, project, dir string) {
	t.Helper()
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		for i := range defs.Projects {
			if defs.Projects[i].ID == project {
				defs.Projects[i].Companions = append(defs.Projects[i].Companions, workspacedef.Companion{Role: string(workspace.CompanionPlanning), Path: dir})
			}
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestAgentHelloWarnsAPlannerInARepoThatIsNoPlanningCompanion(t *testing.T) {
	root := newAssignmentWorkspace(t)
	repo := filepath.Join(root, "a", "app")
	cwd := filepath.Join(repo, "docs")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	registerSession(t, "s-1", "")
	// Herdr is unavailable, so the post has no other deviation.
	herdr := &fakeAgentHerdr{listErr: errors.New("herdr_source_unavailable"), tabsErr: errors.New("herdr_source_unavailable")}
	fix := "ply workspace project companion add a --role planning --path " + repo

	out, err := runAgentRegister(t, herdr, cwd, "hello", "--name", "plan", "--role", "planner", "--project", "a", "--format", "json")
	var hello struct {
		Agent struct {
			Deviations []string          `json:"deviations"`
			Fixes      map[string]string `json:"fixes"`
		} `json:"agent"`
	}
	if err != nil || json.Unmarshal([]byte(out), &hello) != nil {
		t.Fatalf("hello %q %v", out, err)
	}
	if !reflect.DeepEqual(hello.Agent.Deviations, []string{"planning_companion_missing"}) ||
		!reflect.DeepEqual(hello.Agent.Fixes, map[string]string{"planning_companion_missing": fix}) {
		t.Fatalf("hello agent %+v", hello.Agent)
	}
	text, err := runAgentRegister(t, herdr, cwd, "hello", "--name", "plan", "--role", "planner", "--project", "a")
	if want := "plan claude:s-1 registered\ndeviation planning_companion_missing: the repository of the working directory is not a planning companion of project a; fix: " +
		fix + "\n"; err != nil || text != want {
		t.Fatalf("text %q %v, want %q", text, err, want)
	}
	// Another role, or a planner in another Project, is not judged.
	for _, args := range [][]string{{"--role", "developer", "--project", "a"}, {"--role", "planner", "--project", "b"}, {"--role", "planner"}} {
		if hello := agentHelloJSON(t, herdr, cwd, append([]string{"--name", "plan"}, args...)...); len(hello.Agent.Deviations) != 0 {
			t.Fatalf("hello %v: deviations %v", args, hello.Agent.Deviations)
		}
	}

	markPlanningCompanion(t, root, "a", repo)
	if hello := agentHelloJSON(t, herdr, cwd, "--name", "plan", "--role", "planner", "--project", "a"); len(hello.Agent.Deviations) != 0 {
		t.Fatalf("planner in a planning companion: deviations %v", hello.Agent.Deviations)
	}
}

// The deviation is judged from the same static workspace metadata as the
// registration, so a live repository lookup that would fail, here two
// repositories with one Git common directory, neither refuses the written post
// nor hides the deviation.
func TestAgentHelloJudgesThePlanningCompanionFromStaticMetadata(t *testing.T) {
	root := newAssignmentWorkspace(t)
	repo := filepath.Join(root, "a", "app")
	if out, err := exec.Command("git", "-c", "core.hooksPath=/dev/null", "-C", repo, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("fixture Git: %v: %s", err, out)
	}
	lib := filepath.Join(root, "a", "lib")
	if err := os.Remove(lib); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(repo, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.ShowProjectMember(workspace.SystemDependenciesAt(root), "a", ""); err == nil {
		t.Fatal("fixture: the live lookup does not fail")
	}
	registerSession(t, "s-1", "")
	herdr := &fakeAgentHerdr{listErr: errors.New("herdr_source_unavailable"), tabsErr: errors.New("herdr_source_unavailable")}
	if hello := agentHelloJSON(t, herdr, repo, "--name", "plan", "--role", "planner", "--project", "a"); !reflect.DeepEqual(hello.Agent.Deviations, []string{"planning_companion_missing"}) {
		t.Fatalf("deviations %v", hello.Agent.Deviations)
	}
}

func TestAgentHelloFailsWithoutExactlyOneSessionInTheEnvironment(t *testing.T) {
	root := newAssignmentWorkspace(t)
	for name, session := range map[string][2]string{"none": {"", ""}, "both": {"s-1", "thread-7"}} {
		t.Run(name, func(t *testing.T) {
			directory := registerSession(t, session[0], session[1])
			herdr := &fakeAgentHerdr{}
			_, err := runAgentRegister(t, herdr, root, "hello", "--name", "planner", "--role", "planner")
			requireRegisterClass(t, err, agentregister.ClassInvalidArguments)
			if !strings.Contains(err.Error(), "CLAUDE_CODE_SESSION_ID") || !strings.Contains(err.Error(), "CODEX_THREAD_ID") {
				t.Fatalf("error %v", err)
			}
			if _, statErr := os.Stat(directory); !os.IsNotExist(statErr) || herdr.reads != 0 {
				t.Fatalf("a refused hello wrote or read: %v, %d Herdr reads", statErr, herdr.reads)
			}
		})
	}
}

func TestAgentHelloRefusesInvalidArgumentsBeforeItWrites(t *testing.T) {
	root := newAssignmentWorkspace(t)
	for name, args := range map[string][]string{
		"no name":       {"hello", "--role", "planner"},
		"no role":       {"hello", "--name", "planner"},
		"invalid name":  {"hello", "--name", "Ply Planner", "--role", "planner"},
		"reserved name": {"hello", "--name", "owner", "--role", "planner"},
		"positional":    {"hello", "planner", "--name", "planner", "--role", "planner"},
		"format":        {"hello", "--name", "planner", "--role", "planner", "--format", "yaml"},
		"unknown flag":  {"hello", "--name", "planner", "--role", "planner", "--pane", "w1:p1"},
	} {
		t.Run(name, func(t *testing.T) {
			directory := registerSession(t, "s-1", "")
			herdr := &fakeAgentHerdr{}
			_, err := runAgentRegister(t, herdr, root, args...)
			requireRegisterClass(t, err, agentregister.ClassInvalidArguments)
			if _, statErr := os.Stat(directory); !os.IsNotExist(statErr) {
				t.Fatalf("a refused hello wrote: %v", statErr)
			}
		})
	}
}

func TestAgentListJoinsRegisterHerdrAndStatusPosts(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	other := filepath.Join(root, "b", "app")
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{
			herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd),
			herdrAgent("claude", "s-2", "w1:p2", "w1:t2", other),
			herdrAgent("codex", "stranger", "w1:p3", "w1:t3", filepath.Join(root, "backups")),
		},
		// Another label than the name is no deviation.
		tabs: []agentwork.Tab{{ID: "w1:t1", Label: "🟢 working"}, {ID: "w1:t2", Label: "b-dev"}, {ID: "w1:t3", Label: "x"}},
	}
	registerSession(t, "s-1", "")
	agentHelloJSON(t, herdr, cwd, "--name", "a-dev", "--role", "developer", "--project", "a", "--repo", "a-app")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-2")
	agentHelloJSON(t, herdr, other, "--name", "b-dev", "--role", "developer", "--project", "b")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-3")
	agentHelloJSON(t, herdr, cwd, "--name", "left", "--role", "developer", "--project", "a")
	for _, set := range [][]string{
		{"--project", "a", "--actor", "claude:s-1", "--state", "needs_answer", "--ref", "PLAN-340/l1"},
		// A post in another Project than the registered one loses to the registered one.
		{"--project", "a", "--actor", "claude:s-2", "--state", "working"},
		{"--project", "b", "--actor", "claude:s-2", "--state", "waiting_background"},
	} {
		if _, err := runAgentStatus(t, root, append([]string{"set", "--pane", "w1:p1", "--for", "30m"}, set...)...); err != nil {
			t.Fatal(err)
		}
	}

	list := agentListJSON(t, herdr, root)
	var summary []string
	for _, a := range list.Agents {
		line := a.Name + "|" + a.Actor + "|" + a.Observed.Pane + "|" + strings.Join(a.Deviations, ",") + "|"
		if a.Status != nil {
			line += a.Status.Project + ":" + a.Status.State + ":" + a.Status.Ref
		}
		summary = append(summary, line)
	}
	want := []string{
		"a-dev|claude:s-1|w1:p1|needs_answer_without_question|a:needs_answer:PLAN-340/l1",
		"b-dev|claude:s-2|w1:p2||b:waiting_background:",
		"left|claude:s-3||gone|",
		"|codex:stranger|w1:p3|cwd_outside_repo,unregistered|",
	}
	if !reflect.DeepEqual(summary, want) {
		t.Fatalf("agents\n%s\nwant\n%s", strings.Join(summary, "\n"), strings.Join(want, "\n"))
	}
	if want := []string{"herdr=ok", "workspace=ok", "agent-status:a=ok", "agent-status:b=ok", "workflow-input:a=ok", "workflow-input:b=ok"}; !reflect.DeepEqual(list.sources(), want) {
		t.Fatalf("sources %v, want %v", list.sources(), want)
	}

	inProject := agentListJSON(t, herdr, root, "--project", "a")
	if len(inProject.Agents) != 2 || inProject.Agents[0].Name != "a-dev" || inProject.Agents[1].Name != "left" {
		t.Fatalf("agents of project a %+v", inProject.Agents)
	}
	if empty := agentListJSON(t, herdr, root, "--project", "nobody"); len(empty.Agents) != 0 {
		t.Fatalf("agents of an unused project %+v", empty.Agents)
	}

	text, err := runAgentRegister(t, herdr, root, "list")
	wantText := "a-dev claude:s-1 developer a working w1:p1 - - needs_answer_without_question\n" +
		"b-dev claude:s-2 developer b working w1:p2 - -\n" +
		"left claude:s-3 developer a - - - - gone\n" +
		"- codex:stranger - - working w1:p3 - - cwd_outside_repo,unregistered\n"
	if err != nil || text != wantText {
		t.Fatalf("text %q %v", text, err)
	}
}

func TestAgentListProjectsWorkspaceFromTheObservedPane(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	directory := registerSession(t, "new", "")
	old := agentRecordForTest(root)
	old.Actor = "claude:old"
	if _, err := agentregister.Open(directory, func() time.Time { return registerNow.Add(-time.Hour) }).Put(old); err != nil {
		t.Fatal(err)
	}
	live := herdrAgent("codex", "live", "w1:p2", "w1:t2", cwd)
	sessionless := herdrAgent("codex", "", "w1:p3", "w1:t3", cwd)
	invalid := herdrAgent("codex", "invalid", "w1:p4", "w1:t4", cwd)
	invalid.Workspace = "invalid workspace"
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{
		herdrAgent("claude", "old", "w1:p1", "w1:t1", cwd), live, sessionless, invalid, live, sessionless,
	}}
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	agentHelloJSON(t, herdr, cwd, "--name", "new", "--role", "developer")
	out, err := runAgentRegister(t, herdr, root, "list", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Agents []struct {
			agentregister.Agent
			Observation struct {
				Workspace string `json:"workspace"`
				Pane      string `json:"pane"`
			} `json:"observed"`
			Work json.RawMessage `json:"agent_work"`
		} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Agents) != 6 {
		t.Fatalf("list: %s; %v", out, err)
	}
	// The stale row claude:new has the pane where Herdr shows claude:old.
	expected := map[string]agentwork.Observation{"claude:new": herdr.agents[0], "codex:live": live, "codex:invalid": invalid}
	for _, row := range list.Agents {
		if row.Work != nil {
			t.Errorf("%q agent_work = %s, want field absent", row.Actor, row.Work)
		}
		if observation, ok := expected[row.Actor]; ok {
			if row.Observation.Pane != observation.Pane || row.Observation.Workspace != observation.Workspace {
				t.Errorf("%s observed = %+v, want pane %q and workspace %q", row.Actor, row.Observation, observation.Pane, observation.Workspace)
			}
			delete(expected, row.Actor)
		}
	}
	if len(expected) != 0 {
		t.Errorf("missing rows with an observed workspace: %v", expected)
	}
}

func TestAgentListGivesTheHerdrLabelOfTheObservedWorkspace(t *testing.T) {
	for _, scenario := range []string{"answered", "failed"} {
		t.Run(scenario, func(t *testing.T) {
			root := newAssignmentWorkspace(t)
			cwd := filepath.Join(root, "a", "app")
			registerSession(t, "", "")
			other := herdrAgent("codex", "other", "w2:p1", "w2:t1", cwd)
			other.Workspace = "w2"
			herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("codex", "one", "w1:p1", "w1:t1", cwd), other},
				workspaces: []agentwork.Workspace{{ID: "w1", Label: "plybuild"}, {ID: "w2", Label: "plyapp-utvikling"}}}
			want := map[string]string{"codex:one": "plybuild", "codex:other": "plyapp-utvikling"}
			if scenario == "failed" {
				herdr.workspacesErr = errors.New("herdr_response_invalid")
				want = map[string]string{"codex:one": "", "codex:other": ""}
			}
			out, err := runAgentRegister(t, herdr, root, "list", "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			var list struct {
				Agents []struct {
					Actor    string                     `json:"actor"`
					Observed map[string]json.RawMessage `json:"observed"`
				} `json:"agents"`
			}
			if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Agents) != 2 {
				t.Fatalf("list: %s; %v", out, err)
			}
			for _, row := range list.Agents {
				raw, found := row.Observed["workspace_label"]
				var label string
				if found && json.Unmarshal(raw, &label) != nil {
					t.Fatalf("%s workspace_label = %s", row.Actor, raw)
				}
				if label != want[row.Actor] || found != (want[row.Actor] != "") {
					t.Errorf("%s workspace_label = %s (present %v), want %q", row.Actor, raw, found, want[row.Actor])
				}
			}
			if herdr.workspaceReads != 1 {
				t.Errorf("workspace reads = %d, want 1 per run", herdr.workspaceReads)
			}
		})
	}
}

func TestAgentListReadsQuestionsInEveryProject(t *testing.T) {
	for _, scenario := range []string{"waiting", "expired", "working", "unreadable"} {
		t.Run(scenario, func(t *testing.T) {
			root := newAssignmentWorkspace(t)
			cwd := filepath.Join(root, "a", "app")
			herdr := &fakeAgentHerdr{agents: []agentwork.Observation{
				herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd),
			}}
			registerSession(t, "s-1", "")
			agentHelloJSON(t, herdr, cwd, "--name", "dev", "--role", "developer", "--project", "a")
			state := "needs_answer"
			if scenario == "working" {
				state = "working"
			}
			if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", state, "--for", "30m"); err != nil {
				t.Fatal(err)
			}
			if scenario == "expired" {
				expireStatusPosts(t, root)
			}
			if scenario == "waiting" {
				askAgentQuestion(t, root, "a", "claude", "s-1")
			} else {
				breakAgentQuestionInventory(t, root, "a")
			}
			breakAgentQuestionInventory(t, root, "b")
			list := agentListJSON(t, herdr, root)
			if len(list.Agents) != 1 || list.Agents[0].Status == nil || len(list.Agents[0].Deviations) != 0 {
				t.Fatalf("agents %+v", list.Agents)
			}
			want := []string{"herdr=ok", "workspace=ok", "agent-status:a=ok", "agent-status:b=ok"}
			if scenario == "waiting" {
				want = append(want, "workflow-input:a=ok")
			} else {
				want = append(want, "workflow-input:a=unavailable:human_input_state_invalid: the question inventory is not a private directory; nothing was repaired or changed")
			}
			want = append(want, "workflow-input:b=unavailable:human_input_state_invalid: the question inventory is not a private directory; nothing was repaired or changed")
			if got := list.sources(); !reflect.DeepEqual(got, want) {
				t.Fatalf("sources %v, want %v", got, want)
			}
		})
	}
}

func recordTestClaudeContext(t *testing.T, session string, percent *int, at time.Time) {
	t.Helper()
	root, err := systemAbsoluteStateDirectory()
	if err != nil {
		t.Fatal(err)
	}
	if err := agentregister.OpenState(root, time.Now).RecordClaudeContext(session, percent, at); err != nil {
		t.Fatal(err)
	}
}

// Each Claude context belongs to a session; only Codex needs a pane read.
func TestAgentListShowsTheContextUseOfEachPane(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{
			herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd),
			herdrAgent("codex", "t-1", "w1:p2", "w1:t2", cwd),
			herdrAgent("claude", "s-3", "w1:p3", "w1:t3", cwd),
			herdrAgent("claude", "s-4", "w1:p4", "w1:t4", cwd),
		},
		screens: map[string]string{
			"w1:p1": messageFieldEmpty + "\r\n  Opus 5.5 · ~/a/app · ctx 15%",
			"w1:p2": "› Ask Codex to do anything\n\n  Context 88% left · GPT · ~/a/app\n",
			"w1:p3": messageFieldEmpty + "\r\n  Opus 5.5 · ~/a/app · ctx 91%",
		},
	}
	registerSession(t, "s-1", "")
	agentHelloJSON(t, herdr, cwd, "--name", "a-dev", "--role", "developer", "--project", "a")
	// Two reads for the answer and one for the display sync; no pane is read.
	if herdr.reads != 3 {
		t.Fatalf("hello read Herdr %d times", herdr.reads)
	}
	fresh, stale := 42, 91
	recordTestClaudeContext(t, "s-1", &fresh, registerNow)
	recordTestClaudeContext(t, "s-3", &stale, registerNow.Add(-agentregister.ClaudeContextMaxAge-time.Second))
	list := agentListJSON(t, herdr, root)
	var got []string
	for _, a := range list.Agents {
		line := a.Observed.Pane + "="
		if a.Observed.ContextUsedPercent != nil {
			line += strconv.Itoa(*a.Observed.ContextUsedPercent)
		}
		got = append(got, line)
	}
	if want := []string{"w1:p1=42", "w1:p3=", "w1:p4=", "w1:p2=12"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("context %v, want %v", got, want)
	}
	text, err := runAgentRegister(t, herdr, root, "list")
	if err != nil || !strings.HasPrefix(text, "a-dev claude:s-1 developer a working w1:p1 42% -\n- claude:s-3 - - working w1:p3 - - unregistered\n") ||
		!strings.HasSuffix(text, "- codex:t-1 - - working w1:p2 12% - unregistered\n") {
		t.Fatalf("text %q %v", text, err)
	}
}

// A pane read that hangs leaves only that pane's context unknown: the list
// does not wait for it.
func TestAgentListDoesNotWaitForAPaneThatHangs(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{
			herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd),
			herdrAgent("codex", "t-2", "w1:p2", "w1:t2", cwd),
			herdrAgent("codex", "t-3", "w1:p3", "w1:t3", cwd),
		},
		screens: map[string]string{
			"w1:p1": messageFieldEmpty + "\r\n  Opus 5.5 · ~/a/app · ctx 42%",

			"w1:p3": "› Ask Codex to do anything\n\n  Context 88% left · GPT · ~/a/app\n",
		},
		hang: map[string]chan struct{}{"w1:p2": stuck},
	}
	registerSession(t, "s-1", "")
	fresh := 42
	recordTestClaudeContext(t, "s-1", &fresh, registerNow)
	list := agentListJSON(t, herdr, root)
	got := map[string]string{}
	for _, a := range list.Agents {
		got[a.Observed.Pane] = "-"
		if a.Observed.ContextUsedPercent != nil {
			got[a.Observed.Pane] = strconv.Itoa(*a.Observed.ContextUsedPercent)
		}
	}
	if want := map[string]string{"w1:p1": "42", "w1:p2": "-", "w1:p3": "12"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("context %v, want %v", got, want)
	}
}

func TestAgentListShowsAHerdrFailureAsObservedErrorNotAsGone(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	cwd := filepath.Join(root, "a", "app")
	working := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)}, tabs: []agentwork.Tab{{ID: "w1:t1", Label: "dev"}}}
	agentHelloJSON(t, working, cwd, "--name", "dev", "--role", "developer")

	down := &fakeAgentHerdr{listErr: errors.New("herdr_source_unavailable"), tabsErr: errors.New("herdr_source_unavailable")}
	list := agentListJSON(t, down, root)
	if got := list.sources()[0]; got != "herdr=unavailable:herdr_source_unavailable" {
		t.Fatalf("herdr source %q", got)
	}
	if len(list.Agents) != 1 || (list.Agents[0].Observed != agentregister.Observed{Error: "herdr_source_unavailable"}) || len(list.Agents[0].Deviations) != 0 {
		t.Fatalf("agents %+v", list.Agents)
	}

	working.tabs, working.tabsErr = nil, errors.New("herdr_tabs_invalid")
	list = agentListJSON(t, working, root)
	want := agentregister.Observed{Workspace: "w1", Pane: "w1:p1", TabID: "w1:t1", ForegroundCwd: cwd, State: "working", Error: "herdr_tabs_invalid"}
	if len(list.Agents) != 1 || list.Agents[0].Observed != want || len(list.Agents[0].Deviations) != 0 {
		t.Fatalf("agents without tab labels %+v", list.Agents)
	}
}

func TestAgentListReportsAnUnreadablePostAndKeepsTheOthers(t *testing.T) {
	root := newAssignmentWorkspace(t)
	directory := registerSession(t, "s-1", "")
	herdr := &fakeAgentHerdr{}
	agentHelloJSON(t, herdr, filepath.Join(root, "a", "app"), "--name", "dev", "--role", "developer")
	if err := os.WriteFile(filepath.Join(directory, "00000000000000000000000000000001.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	list := agentListJSON(t, herdr, root)
	if len(list.Agents) != 1 || list.Agents[0].Name != "dev" ||
		!reflect.DeepEqual(list.Invalid, []agentregister.InvalidFile{{File: "register/00000000000000000000000000000001.json", Error: "invalid JSON"}}) {
		t.Fatalf("list %+v", list)
	}
	text, err := runAgentRegister(t, herdr, root, "list")
	if err != nil || !strings.HasSuffix(text, "invalid register/00000000000000000000000000000001.json: invalid JSON\n") {
		t.Fatalf("text %q %v", text, err)
	}
}

func TestAgentListOutsideAWorkspaceShowsRegisterAndHerdrAndSaysWhatIsMissing(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	cwd := filepath.Join(root, "backups")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	herdr := &fakeAgentHerdr{
		agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd), herdrAgent("codex", "stranger", "w1:p2", "w1:t2", "/nowhere")},
		tabs:   []agentwork.Tab{{ID: "w1:t1", Label: "dev"}, {ID: "w1:t2", Label: "x"}},
	}
	if hello := agentHelloJSON(t, herdr, cwd, "--name", "dev", "--role", "developer", "--project", "a"); !reflect.DeepEqual(hello.Agent.Deviations, []string{"cwd_outside_repo"}) {
		t.Fatalf("hello deviations %v", hello.Agent.Deviations)
	}
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "working", "--for", "30m"); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()

	list := agentListJSON(t, herdr, outside)
	if want := []string{"herdr=ok", "workspace=unavailable:workspace_not_found"}; !reflect.DeepEqual(list.sources(), want) {
		t.Fatalf("sources %v, want %v", list.sources(), want)
	}
	if len(list.Agents) != 2 {
		t.Fatalf("agents %+v", list.Agents)
	}
	dev, stranger := list.Agents[0], list.Agents[1]
	// Without a workspace no directory can be judged and no status post is read.
	if dev.Name != "dev" || dev.Observed.Pane != "w1:p1" || len(dev.Deviations) != 0 || dev.Status != nil {
		t.Fatalf("registered agent %+v", dev)
	}
	if stranger.Actor != "codex:stranger" || !reflect.DeepEqual(stranger.Deviations, []string{"unregistered"}) {
		t.Fatalf("unregistered agent %+v", stranger)
	}
	text, err := runAgentRegister(t, herdr, outside, "list")
	want := "dev claude:s-1 developer a working w1:p1 - -\n- codex:stranger - - working w1:p2 - - unregistered\nunavailable workspace: workspace_not_found\n"
	if err != nil || text != want {
		t.Fatalf("text %q %v", text, err)
	}
	if inside := agentListJSON(t, herdr, root); !reflect.DeepEqual(inside.Agents[0].Deviations, []string{"cwd_outside_repo"}) || inside.Agents[0].Status == nil {
		t.Fatalf("the same agent listed from the workspace %+v", inside.Agents[0])
	}
}

// brokenStatusSource makes the agent-status directory of project unreadable.
func brokenStatusSource(t *testing.T, root, project string) {
	t.Helper()
	data := filepath.Join(root, project, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "agent-status"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgentListReportsAnUnreadableStatusSourceAndShowsTheRest(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)}, tabs: []agentwork.Tab{{ID: "w1:t1", Label: "dev"}}}
	brokenStatusSource(t, root, "b")

	// hello reads no status posts, so the broken source of another Project does not stop it.
	agentHelloJSON(t, herdr, cwd, "--name", "dev", "--role", "developer", "--project", "a")
	if _, err := runAgentStatus(t, root, "set", "--project", "a", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "needs_answer", "--for", "30m"); err != nil {
		t.Fatal(err)
	}

	list := agentListJSON(t, herdr, root)
	want := []string{"herdr=ok", "workspace=ok", "agent-status:a=ok", "agent-status:b=unavailable:agent_status_io_error: read agent-status directory: failed", "workflow-input:a=ok", "workflow-input:b=ok"}
	if !reflect.DeepEqual(list.sources(), want) {
		t.Fatalf("sources %v, want %v", list.sources(), want)
	}
	if len(list.Agents) != 1 || list.Agents[0].Status == nil || list.Agents[0].Status.State != "needs_answer" ||
		!reflect.DeepEqual(list.Agents[0].Deviations, []string{"needs_answer_without_question"}) {
		t.Fatalf("agents %+v", list.Agents)
	}
	text, err := runAgentRegister(t, herdr, root, "list")
	if err != nil || text != "dev claude:s-1 developer a working w1:p1 - - needs_answer_without_question\nunavailable agent-status:b: agent_status_io_error: read agent-status directory: failed\n" {
		t.Fatalf("text %q %v", text, err)
	}
}

func TestAgentListShowsUnreadableStatusPostsUnderInvalid(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	herdr := &fakeAgentHerdr{}
	agentHelloJSON(t, herdr, filepath.Join(root, "a", "app"), "--name", "dev", "--role", "developer", "--project", "a")
	if _, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", "claude:s-1", "--pane", "w1:p1", "--state", "working", "--for", "30m"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b", "data", "agent-status", "00000000000000000000000000000002.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	list := agentListJSON(t, herdr, root)
	if !reflect.DeepEqual(list.Invalid, []agentregister.InvalidFile{{File: "agent-status/b/00000000000000000000000000000002.json", Error: "invalid JSON"}}) {
		t.Fatalf("invalid %+v", list.Invalid)
	}
	if len(list.Agents) != 1 || list.Agents[0].Status == nil || list.Agents[0].Status.Project != "b" {
		t.Fatalf("agents %+v", list.Agents)
	}
	if got := list.sources()[3]; got != "agent-status:b=ok" {
		t.Fatalf("source %q", got)
	}
}

func TestAgentHelloChecksProjectAndRepoAgainstTheWorkspace(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"unknown project":          {[]string{"--project", "nope"}, "agent_register_invalid_arguments: project nope is not registered in the workspace"},
		"repo of another project":  {[]string{"--project", "a", "--repo", "b-app"}, "agent_register_invalid_arguments: repo b-app is not a repository of project a"},
		"unknown repo":             {[]string{"--repo", "nope"}, "agent_register_invalid_arguments: repo nope is not registered in the workspace"},
		"unknown repo and project": {[]string{"--project", "nope", "--repo", "a-app"}, "agent_register_invalid_arguments: project nope is not registered in the workspace"},
	} {
		t.Run(name, func(t *testing.T) {
			directory := registerSession(t, "s-1", "")
			herdr := &fakeAgentHerdr{}
			_, err := runAgentRegister(t, herdr, cwd, append([]string{"hello", "--name", "dev", "--role", "developer"}, c.args...)...)
			if err == nil || err.Error() != c.want {
				t.Fatalf("error %v, want %s", err, c.want)
			}
			if _, statErr := os.Stat(directory); !os.IsNotExist(statErr) || herdr.reads != 0 {
				t.Fatalf("a refused hello wrote or read: %v, %d Herdr reads", statErr, herdr.reads)
			}
		})
	}
	registerSession(t, "s-1", "")
	herdr := &fakeAgentHerdr{}
	if hello := agentHelloJSON(t, herdr, cwd, "--name", "dev", "--role", "developer", "--repo", "b-app"); hello.Agent.Repo != "b-app" || hello.Agent.Project != "" {
		t.Fatalf("a registered repo without a project %+v", hello.Agent.Record)
	}
	// Outside a workspace there is no registry to check against: a valid ID is accepted.
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if hello := agentHelloJSON(t, herdr, outside, "--name", "dev", "--role", "developer", "--project", "nope", "--repo", "nope"); hello.Agent.Project != "nope" || hello.Agent.Repo != "nope" {
		t.Fatalf("outside a workspace %+v", hello.Agent.Record)
	}
	_, err = runAgentRegister(t, herdr, outside, "hello", "--name", "dev", "--role", "developer", "--project", "not valid")
	requireRegisterClass(t, err, agentregister.ClassInvalidArguments)
}

func TestAgentForgetRemovesThePostOfTheSession(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	herdr := &fakeAgentHerdr{}
	agentHelloJSON(t, herdr, filepath.Join(root, "a", "app"), "--name", "dev", "--role", "developer", "--project", "a", "--model", "dev-model")
	if err := os.MkdirAll(filepath.Join(root, "a", "data", "inbox", "owner-1"), 0700); err != nil {
		t.Fatal(err)
	}

	out, err := runAgentRegister(t, herdr, root, "forget", "--actor", "claude:s-1", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	if keys := planKeys(t, out); !reflect.DeepEqual(keys, []string{"kind", "schema_version", "actor", "removed"}) {
		t.Fatalf("forget keys %v", keys)
	}
	if !strings.Contains(out, `"kind": "PlyAgentForget@1"`) || !strings.Contains(out, `"removed": true`) {
		t.Fatalf("forget %s", out)
	}
	if list := agentListJSON(t, herdr, root); len(list.Agents) != 0 {
		t.Fatalf("agents after forget %+v", list.Agents)
	}
	var names inbox.NameList
	inboxV2JSON(t, root, "", &names, "name", "list")
	want := inbox.ConversationName{
		ConversationID: agentregister.ActorConversationID("claude:s-1"),
		AgentMetadata:  inbox.AgentMetadata{AgentName: "dev", AgentProject: "a", Model: "dev-model"},
	}
	if len(names.Names) != 1 || names.Names[0] != want {
		t.Fatalf("name list after forget: %+v, want %+v", names, want)
	}
	text, err := runAgentRegister(t, herdr, root, "forget", "--actor", "claude:s-1")
	if err != nil || text != "claude:s-1 removed: false\n" {
		t.Fatalf("second forget %q %v", text, err)
	}
	_, err = runAgentRegister(t, herdr, root, "forget")
	requireRegisterClass(t, err, agentregister.ClassInvalidArguments)
	_, err = runAgentRegister(t, herdr, root, "forget", "--actor", "s-1")
	requireRegisterClass(t, err, agentregister.ClassInvalidArguments)
}

func TestAgentWithoutSubcommandIsStillTheQuotaView(t *testing.T) {
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return codexOK(), nil }, claude: func() (*quota.Snapshot, error) { return claudeOK(), nil }}
	command := newAgentCommand(fakes.readers(t))
	var names []string
	for _, sub := range command.Commands() {
		names = append(names, sub.Name())
	}
	if !reflect.DeepEqual(names, []string{"assignment", "choose", "close", "compact", "define", "definition", "forget", "hello", "learning", "list", "message", "plan", "policy", "profile", "rename", "start", "stop", "usage", "wait"}) {
		t.Fatalf("subcommands %v", names)
	}
	out, _, err := runAgent(t, fakes, "agent")
	if err != nil || !strings.HasPrefix(out, "Codex ") || fakes.codexCalls != 1 || fakes.claudeCalls != 1 {
		t.Fatalf("quota view %q %v", out, err)
	}
}

func TestAgentHelloRecordsSelectedModelAndEffort(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-model", "")
	h := agentHelloJSON(t, &fakeAgentHerdr{}, filepath.Join(root, "a/app"), "--name", "planner", "--role", "planner", "--model", "native-model", "--effort", "high")
	raw, _ := json.Marshal(h.Agent)
	if !strings.Contains(string(raw), `"model":"native-model"`) || !strings.Contains(string(raw), `"effort":"high"`) {
		t.Fatalf("hello %s", raw)
	}
}

func TestAgentHelloBindsSessionWithoutChangingThePlyStart(t *testing.T) {
	root := newAssignmentWorkspace(t)
	directory := registerSession(t, "s-live", "")
	store := agentregister.Open(directory, func() time.Time { return registerNow })
	r := agentRecordForTest(root)
	r.Task, r.Model, r.Effort = "task-one", "original-model", "high"
	r.Role = "reviewer"
	r.Plan = &agentregister.Plan{Project: "a", ID: "PLAN-1"}
	r.QuotaOverride = &agentregister.QuotaOverride{Reason: "owner chose this", Code: "quota_floor"}
	starter := "caller"
	for _, entry := range append(plyAgentEnv(r.Name), r.StartEnv(&starter, startIDForTest)) {
		key, value, _ := strings.Cut(entry, "=")
		t.Setenv(key, value)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	elsewhere := filepath.Join(root, "b/app")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "", "w1:p2", "w1:t2", r.Cwd)}}

	_, err := runAgentRegister(t, herdr, elsewhere, "hello", "--name", "another")
	if err == nil || !strings.Contains(err.Error(), `registered "planner"`) {
		t.Fatalf("want name from the start, got %v", err)
	}
	if _, found, err := store.Find(r.Actor); err != nil || found {
		t.Fatalf("found post after refused hello: %t, %v", found, err)
	}

	first := agentHelloJSON(t, herdr, elsewhere).Agent
	want := r
	want.StartedByAgent, want.RegisteredAt = &starter, first.RegisteredAt
	if !reflect.DeepEqual(first.Record, want) {
		t.Fatalf("hello before Herdr knows the session: got %+v, want %+v", first.Record, want)
	}
	if _, err := store.SetPlan(r.Actor, nil, "a"); err != nil {
		t.Fatal(err)
	}
	herdr.agents[0].Session = "s-live"
	bound := agentHelloJSON(t, herdr, elsewhere, "--role", "reviewer").Agent
	want.Plan, want.RegisteredPane = nil, "w1:p2"
	if !reflect.DeepEqual(bound.Record, want) {
		t.Fatalf("bound post %+v, want %+v", bound.Record, want)
	}
	t.Setenv("HERDR_PANE_ID", "")
	if got := agentHelloJSON(t, herdr, elsewhere).Agent.Record; !reflect.DeepEqual(got, want) {
		t.Fatalf("hello outside Herdr: got %+v, want %+v", got, want)
	}
}

func TestAgentHelloRequiresStartRecordForAnUnregisteredPlySession(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	t.Setenv("PLY_AGENT_STARTED_BY", "ply")
	t.Setenv(agentregister.StartRecordEnv, "")
	_, err := runAgentRegister(t, &fakeAgentHerdr{}, root, "hello", "--name", "another", "--role", "developer")
	if err == nil || !strings.Contains(err.Error(), "start record is missing") {
		t.Fatalf("want missing start record, got %v", err)
	}
	if _, found, err := agentregister.Open(dir, time.Now).Find("claude:s-live"); err != nil || found {
		t.Fatalf("found a fabricated start post: %t, %v", found, err)
	}
}

func TestAgentListAdviceUsesAssessmentAndOnlyKnownLiveModels(t *testing.T) {
	for _, tc := range []struct {
		name             string
		codex, claude    float64
		model, reason    string
		live, preference bool
		role             string
	}{
		{"skew", 5, 90, "gpt-6-astra", "provider_not_advised", true, false, "developer"},
		{"skewed reviewer", 5, 90, "gpt-6-astra", "", true, false, "reviewer"},
		{"reviewer at the floor", 0, 90, "gpt-6-astra", "model_not_advised", true, false, "reviewer"},
		{"floor", 0, 90, "gpt-6-astra", "model_not_advised", true, false, ""},
		{"unknown model", 5, 90, "", "", true, false, ""},
		{"gone", 5, 90, "gpt-6-astra", "", false, false, ""},
		{"preference", 60, 60, "gpt-6-astra", "provider_not_advised", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := newAssignmentWorkspace(t)
			directory := registerSession(t, "", "s-live")
			r := agentRecordForTest(root)
			r.Actor = "codex:s-live"
			r.Provider = "codex"
			r.Model = tc.model
			if tc.role != "" {
				r.Role = tc.role
			}
			if _, err := agentregister.Open(directory, func() time.Time { return agentNow }).Put(r); err != nil {
				t.Fatal(err)
			}
			h := &fakeAgentHerdr{}
			if tc.live {
				h.agents = []agentwork.Observation{herdrAgent("codex", "s-live", "w1:p1", "w1:t1", r.Cwd)}
			}
			if tc.preference {
				if err := quota.SystemState().WritePreference(quota.Preference{Kind: quota.PreferenceKind, Provider: quota.SourceClaude, Until: agentNow.Add(time.Hour), SetAt: agentNow, Reason: "owner choice"}); err != nil {
					t.Fatal(err)
				}
			}
			fakes := goalQuota(tc.codex, tc.claude)
			fakes.claudeModels = measuredFable(40)
			readers := fakes.readers(t)
			d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: h, now: func() time.Time { return agentNow }, quota: &readers}
			c := &cobra.Command{Use: "agent"}
			c.AddCommand(newAgentRegisterCommands(d)...)
			var out bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&bytes.Buffer{})
			c.SetArgs([]string{"list", "--advice", "--format", "json"})
			if err := c.Execute(); err != nil {
				t.Fatal(err)
			}
			var result registerList
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if tc.reason != "" && (!strings.Contains(out.String(), tc.reason) || !strings.Contains(out.String(), `"advice"`)) {
				t.Fatalf("missing advice %s", out.String())
			}
			if tc.reason == "" && strings.Contains(out.String(), "_not_advised") {
				t.Fatalf("unexpected advice %s", out.String())
			}
			if (tc.reason != "" && len(fakes.measures) != 1) || slices.ContainsFunc(fakes.measures, func(m quota.ClaudeMeasure) bool { return m != quota.ClaudeMeasureNever }) {
				t.Fatalf("measures %v, want one that never measures", fakes.measures)
			}
		})
	}
}

func TestAgentListDoesNotReadQuotaWithoutAdvice(t *testing.T) {
	root, d, h := planAgentFixture(t)
	store, _ := d.register.store()
	r := agentRecordForTest(root)
	r.Model = "claude-fable-5-2"
	if _, err := store.Put(r); err != nil {
		t.Fatal(err)
	}
	h.agents = []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p1", "w1:t1", r.Cwd)}
	reads := 0
	readers := agentQuotaReaders{state: quota.SystemState, codex: func(context.Context) (*quota.Snapshot, error) { reads++; return nil, quota.ErrNotConfigured }, claude: func() (*quota.Snapshot, error) { reads++; return nil, quota.ErrNotConfigured }, now: func() time.Time { return registerNow }}
	d.register.quota = &readers
	c := &cobra.Command{Use: "agent"}
	c.AddCommand(newAgentRegisterCommands(d.register)...)
	c.SetOut(&bytes.Buffer{})
	c.SetErr(&bytes.Buffer{})
	c.SetArgs([]string{"list"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	if reads != 0 {
		t.Fatalf("read quota %d times", reads)
	}
}

// A restarted planner keeps its conversation in the list; a second live
// planner of the same repo makes both duplicate_planner with their own.
func TestAgentListGivesThePlannerOfARepoOneConversation(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)}}
	registerSession(t, "s-1", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	agentHelloJSON(t, herdr, cwd, "--name", "a-plan", "--role", "planner", "--project", "a", "--repo", "a-app")
	conversation := func(list registerList, actor string) string {
		for _, a := range list.Agents {
			if a.Actor == actor {
				return a.ConversationID
			}
		}
		t.Fatalf("no agent %s", actor)
		return ""
	}
	before := conversation(agentListJSON(t, herdr, root), "claude:s-1")
	if !regexp.MustCompile(`^conv_[0-9a-f]{32}$`).MatchString(before) {
		t.Fatalf("planner conversation %q", before)
	}

	// Restart: the old session is gone and a new one says hello as planner.
	herdr.agents = []agentwork.Observation{herdrAgent("claude", "s-2", "w1:p2", "w1:t1", cwd)}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-2")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	agentHelloJSON(t, herdr, cwd, "--name", "a-plan", "--role", "planner", "--project", "a", "--repo", "a-app")
	list := agentListJSON(t, herdr, root)
	if after := conversation(list, "claude:s-2"); after != before {
		t.Fatalf("conversation after restart %q, before %q", after, before)
	}
	if len(list.Agents) != 1 {
		t.Fatalf("sessions after restart: %+v", list.Agents)
	}

	// A second live planner of the repo.
	herdr.agents = append(herdr.agents, herdrAgent("codex", "x-3", "w1:p3", "w1:t3", cwd))
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "x-3")
	t.Setenv("HERDR_PANE_ID", "w1:p3")
	out, err := runAgentRegister(t, herdr, cwd, "hello", "--name", "a-plan-2", "--role", "planner", "--project", "a", "--repo", "a-app")
	if err != nil || !strings.Contains(out, "deviation duplicate_planner: another live session is registered as planner of this project and repo\n") {
		t.Fatalf("hello %q %v", out, err)
	}
	list = agentListJSON(t, herdr, root)
	for _, actor := range []string{"claude:s-2", "codex:x-3"} {
		if got := conversation(list, actor); got == before || got == "" {
			t.Errorf("%s conversation %q while two planners live", actor, got)
		}
	}
	text, err := runAgentRegister(t, herdr, root, "list")
	if err != nil || !strings.Contains(text, "a-plan claude:s-2 planner a working w1:p2 - - duplicate_planner\n") {
		t.Fatalf("text %q %v", text, err)
	}
}

// The pane a session registers from is the Herdr pane of its own environment,
// and hello outside Herdr clears the pane an earlier hello stored.
func TestAgentHelloStoresItsOwnPaneAndClearsItOutsideHerdr(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	directory := registerSession(t, "s-1", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)}}
	if hello := agentHelloJSON(t, herdr, cwd, "--name", "solo", "--role", "developer"); hello.Agent.RegisteredPane != "w1:p1" {
		t.Fatalf("agent %+v", hello.Agent)
	}
	t.Setenv("HERDR_PANE_ID", "")
	if hello := agentHelloJSON(t, &fakeAgentHerdr{}, cwd, "--name", "solo", "--role", "developer"); hello.Agent.RegisteredPane != "" {
		t.Fatalf("agent %+v", hello.Agent)
	}
	records, _, err := agentregister.Open(directory, func() time.Time { return registerNow }).List()
	if err != nil || len(records) != 1 || records[0].RegisteredPane != "" {
		t.Fatalf("records %+v %v", records, err)
	}
}

func TestAgentHelloRecordsTheHerdrSessionInItsPane(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	directory := registerSession(t, "s-new", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	stale := &fakeAgentHerdr{agents: []agentwork.Observation{
		herdrAgent("claude", "s-other-pane", "w1:p2", "w1:t2", cwd),
		herdrAgent("claude", "s-old", "w1:p1", "w1:t1", cwd),
	}}
	for _, tc := range []struct {
		name  string
		herdr *fakeAgentHerdr
	}{
		{"own session", &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-new", "w1:p1", "w1:t1", cwd)}}},
		{"Herdr list failed", &fakeAgentHerdr{agents: stale.agents, listErr: errors.New("herdr_source_unavailable")}},
		{"Herdr tabs failed", &fakeAgentHerdr{agents: stale.agents, tabsErr: errors.New("herdr_source_unavailable")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check := func(herdr *fakeAgentHerdr, want json.RawMessage) {
				t.Helper()
				out, err := runAgentRegister(t, herdr, cwd, "hello", "--name", "planner", "--role", "planner", "--format", "json")
				if err != nil {
					t.Fatal(err)
				}
				var hello struct{ Agent map[string]json.RawMessage }
				if err := json.Unmarshal([]byte(out), &hello); err != nil {
					t.Fatal(err)
				}
				const field = "herdr_session_at_register"
				if got := hello.Agent[field]; !bytes.Equal(got, want) {
					t.Errorf("hello %s = %s, want %s", field, got, want)
				}
				entries, err := os.ReadDir(directory)
				if err != nil || len(entries) != 1 {
					t.Fatalf("register files %v %v", entries, err)
				}
				raw, err := os.ReadFile(filepath.Join(directory, entries[0].Name()))
				if err != nil {
					t.Fatal(err)
				}
				var post map[string]json.RawMessage
				if err := json.Unmarshal(raw, &post); err != nil {
					t.Fatal(err)
				}
				if got := post[field]; !bytes.Equal(got, want) {
					t.Errorf("stored %s = %s, want %s", field, got, want)
				}
			}
			check(stale, json.RawMessage(`"claude:s-old"`))
			check(tc.herdr, nil)
		})
	}
}

// hello in the pane where Herdr still shows the stopped session answers with
// that pane and the stale deviation, not gone.
func TestAgentHelloInAPaneWhereHerdrShowsAnOlderSessionTakesThePane(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	directory := registerSession(t, "s-new", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	old := agentRecordForTest(root)
	old.Actor = "claude:s-old"
	if _, err := agentregister.Open(directory, func() time.Time { return registerNow.Add(-time.Hour) }).Put(old); err != nil {
		t.Fatal(err)
	}
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-old", "w1:p1", "w1:t1", cwd)}}
	hello := agentHelloJSON(t, herdr, cwd, "--name", "planner", "--role", "planner")
	if hello.Agent.Observed.Pane != "w1:p1" || !reflect.DeepEqual(hello.Agent.Deviations, []string{agentregister.DeviationHerdrSessionStale}) {
		t.Fatalf("agent %+v", hello.Agent)
	}
	out, err := runAgentRegister(t, herdr, cwd, "hello", "--name", "planner", "--role", "planner")
	if err != nil || !strings.Contains(out, "deviation herdr_session_stale: "+agentDeviationText[agentregister.DeviationHerdrSessionStale]) || agentDeviationText[agentregister.DeviationHerdrSessionStale] == "" {
		t.Fatalf("text %q %v", out, err)
	}
	older, current := 81, 0
	recordTestClaudeContext(t, "s-old", &older, registerNow)
	recordTestClaudeContext(t, "s-new", &current, registerNow)
	for _, agent := range agentListJSON(t, herdr, cwd).Agents {
		switch agent.Actor {
		case "claude:s-new":
			if got := agent.Observed.ContextUsedPercent; got == nil || *got != current {
				t.Fatalf("new session context = %v, want 0%%", got)
			}
		case "claude:s-old":
			if agent.Observed.ContextUsedPercent != nil {
				t.Fatalf("gone session shows context: %+v", agent)
			}
		}
	}
}

// expireStatusPosts lets every status post below root expire an hour ago.
func expireStatusPosts(t *testing.T, root string) {
	t.Helper()
	expires := regexp.MustCompile(`"expires_at": "[^"]*"`)
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Base(filepath.Dir(path)) != "agent-status" || filepath.Ext(path) != ".json" {
			return err
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		past := time.Now().UTC().Add(-time.Hour).Format("2006-01-02T15:04:05Z")
		return os.WriteFile(path, expires.ReplaceAll(contents, []byte(`"expires_at": "`+past+`"`)), 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// list writes nothing to Herdr, also when a post expired or a question
// waits: Ply reports the display only on its own events.
func TestAgentListReportsNoDisplay(t *testing.T) {
	root, herdr := displayFixture(t, "planner")
	setStatusDisplay(t, herdr, root, "working")
	expireStatusPosts(t, root)
	askAgentQuestion(t, root, "b", "claude", "s-1")
	herdr.displays = nil
	list := agentListJSON(t, herdr, root)
	if len(herdr.displays) != 0 || len(list.Agents) != 1 || list.Agents[0].Observed.TabLabel != "my tab" {
		t.Fatalf("agents %+v displays %+v", list.Agents, herdr.displays)
	}
}

// hello shows the emoji of a planner without a post without a time limit;
// forget clears Ply's display of the pane.
func TestAgentHelloAndForgetReportAndClearTheDisplay(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)},
		tabs: []agentwork.Tab{{Workspace: "w1", ID: "w1:t1", Label: "plan"}}}
	agentHelloJSON(t, herdr, cwd, "--name", "a-plan", "--role", "planner", "--project", "a")
	if want := []displayCall{{Pane: "w1:p1", Provider: "claude", Text: "🌱 a-plan"}}; !reflect.DeepEqual(herdr.displays, want) {
		t.Fatalf("displays %+v, want %+v", herdr.displays, want)
	}
	if _, err := runAgentRegister(t, herdr, cwd, "forget", "--actor", "claude:s-1"); err != nil {
		t.Fatal(err)
	}
	if want := []displayCall{{Pane: "w1:p1", Provider: "claude", Text: "🌱 a-plan"}, {Pane: "w1:p1", Provider: "claude", Cleared: true}}; !reflect.DeepEqual(herdr.displays, want) {
		t.Fatalf("displays %+v, want %+v", herdr.displays, want)
	}
	if herdr.tabs[0].Label != "plan" {
		t.Fatalf("tab %+v", herdr.tabs[0])
	}
}

// A failed report never stops hello; it is reported on stderr.
func TestAgentHelloReportsAFailedDisplayAndRegisters(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "s-1", "")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	cwd := filepath.Join(root, "a", "app")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-1", "w1:p1", "w1:t1", cwd)},
		tabs: []agentwork.Tab{{Workspace: "w1", ID: "w1:t1", Label: "plan"}}, displayErr: errors.New("herdr_source_unavailable")}
	if hello := agentHelloJSON(t, herdr, cwd, "--name", "a-plan", "--role", "planner"); hello.Agent.Actor != "claude:s-1" || len(herdr.displays) != 1 {
		t.Fatalf("hello %+v displays %+v", hello.Agent, herdr.displays)
	}
}

// forget clears the display only when the register, with the post still in
// it, binds the forgotten session to the pane: not when a newer post took the
// pane, also while Herdr still shows the older session and the newer post has
// no herdr_session_at_register.
func TestAgentForgetLeavesADisplayThatIsNotItsOwn(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	putDisplayAgent(t, registerDirectory(), filepath.Join(root, "a", "app"), "developer", "claude:s-old", "w1:p1", registerNow.Add(-time.Hour))
	herdr.agents = []agentwork.Observation{herdrAgent("claude", "s-old", "w1:p1", "w1:t1", root)}
	if _, err := runAgentRegister(t, herdr, root, "forget", "--actor", "claude:s-old"); err != nil {
		t.Fatal(err)
	}
	if len(herdr.displays) != 0 {
		t.Fatalf("displays %+v", herdr.displays)
	}
}

// forget removes the post also when the register cannot be listed (P3-8).
func TestAgentForgetRemovesThePostWhenTheRegisterCannotBeListed(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	directory := registerDirectory()
	if err := os.Chmod(directory, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0o755) })
	out, err := runAgentRegister(t, herdr, root, "forget", "--actor", "claude:s-1", "--format", "json")
	if err != nil || !strings.Contains(out, `"removed": true`) {
		t.Fatalf("forget %s %v", out, err)
	}
}

// forget of an agent Herdr no longer shows leaves the display: no post is
// bound to the pane, and Herdr ends the value with its time limit or when no
// agent of the provider is in the pane.
func TestAgentForgetLeavesTheDisplayWhenTheAgentLeftItsPane(t *testing.T) {
	root, herdr := displayFixture(t, "developer")
	herdr.agents = nil
	out, err := runAgentRegister(t, herdr, root, "forget", "--actor", "claude:s-1", "--format", "json")
	if err != nil || !strings.Contains(out, `"removed": true`) || len(herdr.displays) != 0 {
		t.Fatalf("forget %s %v displays %+v", out, err, herdr.displays)
	}
}

// addAgentPlan adds PLAN-1 to project of the workspace at root.
func addAgentPlan(t *testing.T, root, project string) {
	t.Helper()
	if _, err := runPlan(t, root, planV1Snapshot, "add", "--project", project, "--actor", "tester", "--reason", "test"); err != nil {
		t.Fatal(err)
	}
}

func TestAgentListShowsThePlanOfThePost(t *testing.T) {
	root := newAssignmentWorkspace(t)
	directory := registerSession(t, "s-live", "")
	cwd := filepath.Join(root, "a", "app")
	store := agentregister.Open(directory, func() time.Time { return registerNow })
	with := agentRecordForTest(root)
	with.Plan = &agentregister.Plan{Project: "b", ID: "PLAN-4"}
	without := agentRecordForTest(root)
	without.Actor, without.Name = "claude:s-other", "other"
	for _, r := range []agentregister.Record{with, without} {
		if _, err := store.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p1", "w1:t1", cwd),
		herdrAgent("claude", "s-other", "w1:p2", "w1:t2", cwd), herdrAgent("codex", "t-none", "w1:p3", "w1:t3", cwd)}}
	out, err := runAgentRegister(t, herdr, cwd, "list", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Agents []map[string]json.RawMessage `json:"agents"`
	}
	if err := json.Unmarshal([]byte(out), &raw); err != nil || len(raw.Agents) != 3 {
		t.Fatalf("list %s %v", out, err)
	}
	plans := map[string]string{}
	for _, agent := range raw.Agents {
		var actor string
		_ = json.Unmarshal(agent["actor"], &actor)
		plan, found := agent["plan"]
		if !found {
			t.Fatalf("agent without plan field: %s", out)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, plan); err != nil {
			t.Fatal(err)
		}
		plans[actor] = compact.String()
	}
	want := map[string]string{"claude:s-live": `{"project":"b","id":"PLAN-4"}`, "claude:s-other": "null", "codex:t-none": "null"}
	if !reflect.DeepEqual(plans, want) {
		t.Fatalf("plans %v, want %v", plans, want)
	}
}

func TestAgentPlanSetAndClearChangeOnlyThePlanOfThisSession(t *testing.T) {
	root := newAssignmentWorkspace(t)
	directory := registerSession(t, "s-new", "")
	cwd := filepath.Join(root, "a", "app")
	addAgentPlan(t, root, "a")
	addAgentPlan(t, root, "b")
	store := agentregister.Open(directory, func() time.Time { return registerNow.Add(-time.Hour) })
	// Herdr still shows the older session s-old in w1:p1, which s-new took.
	old := agentRecordForTest(root)
	old.Actor, old.RegisteredPane = "claude:s-old", "w1:p1"
	if _, err := store.Put(old); err != nil {
		t.Fatal(err)
	}
	// Registered half an hour before the CLI's clock, so a rewrite of
	// registered_at would show.
	post := agentRecordForTest(root)
	post.Actor, post.RegisteredPane = "claude:s-new", "w1:p1"
	stored, err := agentregister.Open(directory, func() time.Time { return registerNow.Add(-30 * time.Minute) }).Put(post)
	if err != nil {
		t.Fatal(err)
	}
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-old", "w1:p1", "w1:t1", cwd)}}
	before := agentListJSON(t, herdr, cwd)
	requireStaleBinding := func(list registerList) {
		t.Helper()
		for _, agent := range list.Agents {
			switch agent.Actor {
			case "claude:s-new":
				if agent.Observed.Pane != "w1:p1" || !slices.Contains(agent.Deviations, agentregister.DeviationHerdrSessionStale) {
					t.Fatalf("s-new does not hold the stale pane: %+v", agent)
				}
			case "claude:s-old":
				if agent.Observed.Pane != "" || !slices.Contains(agent.Deviations, agentregister.DeviationGone) {
					t.Fatalf("s-old still bound: %+v", agent)
				}
			}
		}
	}
	requireStaleBinding(before)
	for _, c := range []struct {
		args []string
		want *agentregister.Plan
		text string
	}{
		{[]string{"set", "PLAN-1"}, &agentregister.Plan{Project: "a", ID: "PLAN-1"}, "planner claude:s-new plan a:PLAN-1\n"},
		{[]string{"set", "b:PLAN-1"}, &agentregister.Plan{Project: "b", ID: "PLAN-1"}, "planner claude:s-new plan b:PLAN-1\n"},
		{[]string{"clear"}, nil, "planner claude:s-new plan -\n"},
	} {
		out, err := runAgentRegister(t, herdr, cwd, append([]string{"plan"}, c.args...)...)
		if err != nil || out != c.text {
			t.Fatalf("%v: %q %v", c.args, out, err)
		}
		records, _, err := store.List()
		if err != nil || len(records) != 2 {
			t.Fatalf("records %+v %v", records, err)
		}
		want := stored
		want.Plan = c.want
		if got := records[0]; !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: post %+v, want %+v", c.args, got, want)
		}
		after := agentListJSON(t, herdr, cwd)
		requireStaleBinding(after)
		for i := range after.Agents {
			after.Agents[i].Plan = before.Agents[i].Plan
		}
		if !reflect.DeepEqual(after.Agents, before.Agents) {
			t.Fatalf("%v: binding changed: %+v, before %+v", c.args, after.Agents, before.Agents)
		}
	}
	out, err := runAgentRegister(t, herdr, cwd, "plan", "set", "b:PLAN-1", "--format", "json")
	if keys := planKeys(t, out); err != nil || !reflect.DeepEqual(keys, []string{"kind", "schema_version", "actor", "name", "plan"}) {
		t.Fatalf("json keys %v %v", keys, err)
	}
	var answer struct {
		Kind, Actor, Name string
		Plan              agentregister.Plan
	}
	if err = json.Unmarshal([]byte(out), &answer); err != nil || answer.Kind != "PlyAgentPlan@1" || answer.Actor != "claude:s-new" || answer.Name != "planner" || answer.Plan.String() != "b:PLAN-1" {
		t.Fatalf("json %s %v", out, err)
	}
}

func TestAgentPlanSetRefusesAnUnknownPlanAndASessionWithoutPost(t *testing.T) {
	root := newAssignmentWorkspace(t)
	directory := registerSession(t, "s-live", "")
	cwd := filepath.Join(root, "a", "app")
	addAgentPlan(t, root, "a")
	_, err := runAgentRegister(t, &fakeAgentHerdr{}, cwd, "plan", "set", "PLAN-1")
	requireRegisterClass(t, err, agentregister.ClassInvalidArguments)
	if !strings.Contains(err.Error(), "ply agent hello") {
		t.Fatalf("no way forward: %v", err)
	}
	if _, err = runAgentRegister(t, &fakeAgentHerdr{}, cwd, "plan", "clear"); err == nil || !strings.Contains(err.Error(), "ply agent hello") {
		t.Fatalf("clear without post: %v", err)
	}
	if _, err = agentregister.Open(directory, func() time.Time { return registerNow }).Put(agentRecordForTest(root)); err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"PLAN-2", "b:PLAN-1", "zz:PLAN-1"} {
		if _, err = runAgentRegister(t, &fakeAgentHerdr{}, cwd, "plan", "set", value); err == nil || !strings.Contains(err.Error(), "not") {
			t.Fatalf("%s: %v", value, err)
		}
	}
	for _, value := range []string{"PLAN-1/impl", "PLAN-0", "plan-1"} {
		_, err = runAgentRegister(t, &fakeAgentHerdr{}, cwd, "plan", "set", value)
		requireRegisterClass(t, err, agentregister.ClassInvalidArguments)
	}
	records, _, _ := agentregister.Open(directory, time.Now).List()
	if len(records) != 1 || records[0].Plan != nil {
		t.Fatalf("refused set wrote %+v", records)
	}
}

func TestAgentHelloUpdatesTheModelAndEffortOfAPlySession(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	store := agentregister.Open(dir, func() time.Time { return registerNow })
	r := agentRecordForTest(root)
	r.Model, r.Effort = "launch-model", "high"
	want, err := store.RegisterStart(r, false, startIDForTest)
	if err != nil {
		t.Fatal(err)
	}
	for _, update := range []struct {
		flags         []string
		model, effort string
	}{
		{[]string{"--model", "switched-model", "--effort", "medium"}, "switched-model", "medium"},
		{[]string{"--effort", ""}, "switched-model", ""},
		{nil, "switched-model", ""},
	} {
		args := append([]string{"--name", r.Name, "--role", r.Role}, update.flags...)
		hello := agentHelloJSON(t, &fakeAgentHerdr{}, r.Cwd, args...).Agent
		want.Model, want.Effort = update.model, update.effort
		stored, err := agentPost(store, r.Actor)
		if err != nil || !reflect.DeepEqual(stored, want) || !reflect.DeepEqual(hello.Record, want) {
			t.Fatalf("stored %+v, hello %+v, want %+v (%v)", stored, hello.Record, want, err)
		}
	}
}

func TestAgentHelloRepeatsMatchingStartFlagsToBindThePane(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	store := agentregister.Open(dir, func() time.Time { return registerNow })
	want, err := store.RegisterStart(agentRecordForTest(root), false, startIDForTest)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p2", "w1:t2", want.Cwd)}}
	hello := agentHelloJSON(t, herdr, want.Cwd, "--name", want.Name, "--role", want.Role, "--project", want.Project, "--repo", want.Repo).Agent
	want.RegisteredPane = "w1:p2"
	stored, err := agentPost(store, want.Actor)
	if err != nil || !reflect.DeepEqual(stored, want) || !reflect.DeepEqual(hello.Record, want) {
		t.Fatalf("stored %+v, hello %+v, want %+v (%v)", stored, hello.Record, want, err)
	}
}

func TestAgentHelloRefusesChangesToThePlyStart(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	t.Setenv("PLY_AGENT_STARTED_BY", "ply")
	t.Setenv("PLY_ACTOR", "planner")
	store := agentregister.Open(dir, func() time.Time { return registerNow })
	record := agentRecordForTest(root)
	record.Model, record.Effort = "launch-model", "high"
	record, err := store.RegisterStart(record, false, startIDForTest)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ flag, other, started string }{
		{"name", "another", record.Name},
		{"role", "delegate", record.Role},
		{"project", "b", record.Project},
		{"repo", "a-lib", record.Repo},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			args := []string{"hello", "--name", record.Name, "--role", record.Role, "--" + tc.flag, tc.other}
			_, err := runAgentRegister(t, &fakeAgentHerdr{}, record.Cwd, args...)
			if err == nil || !strings.Contains(err.Error(), "--"+tc.flag) || !strings.Contains(err.Error(), tc.started) {
				t.Errorf("want conflict with start %q, got %v", tc.started, err)
			}
			got, err := agentPost(store, record.Actor)
			if err != nil || !reflect.DeepEqual(got, record) {
				t.Errorf("stored %+v, want %+v (%v)", got, record, err)
			}
		})
	}
}

func TestAgentHelloRefusesAnUnrelatedPaneForAPlyStart(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	store := agentregister.Open(dir, func() time.Time { return registerNow })
	record := agentRecordForTest(root)
	record.RegisteredPane = "w1:p1"
	if _, err := store.RegisterStart(record, false, startIDForTest); err != nil {
		t.Fatal(err)
	}
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{
		{Identity: agentwork.Identity{Pane: "w1:p1", Provider: "claude", Session: "s-live"}},
		{Identity: agentwork.Identity{Pane: "w1:p2", Provider: "claude", Session: "s-other"}},
	}}
	_, err := runAgentRegister(t, herdr, record.Cwd, "hello", "--name", record.Name, "--role", record.Role)
	if err == nil || !strings.Contains(err.Error(), "w1:p2") {
		t.Errorf("want a pane refusal, got %v", err)
	}
	got, err := agentPost(store, record.Actor)
	if err != nil || got.RegisteredPane != record.RegisteredPane {
		t.Errorf("stored pane %q, want %q (%v)", got.RegisteredPane, record.RegisteredPane, err)
	}
}

func TestAgentHelloRegistersWhenHerdrHasNotConfirmedItsPane(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(strconv.FormatBool(offline), func(t *testing.T) {
			root := newAssignmentWorkspace(t)
			dir := registerSession(t, "s-live", "")
			t.Setenv("HERDR_PANE_ID", "w1:p2")
			want := agentRecordForTest(root)
			for _, entry := range append(plyAgentEnv(want.Name), want.StartEnv(nil, startIDForTest)) {
				key, value, _ := strings.Cut(entry, "=")
				t.Setenv(key, value)
			}
			herdr := &fakeAgentHerdr{}
			if offline {
				herdr.listErr = errors.New("offline")
			}
			hello := agentHelloJSON(t, herdr, want.Cwd).Agent
			want.RegisteredAt = hello.RegisteredAt
			stored, err := agentPost(agentregister.Open(dir, time.Now), want.Actor)
			if err != nil || !reflect.DeepEqual(stored, want) || !reflect.DeepEqual(hello.Record, want) {
				t.Fatalf("stored %+v, hello %+v, want %+v (%v)", stored, hello.Record, want, err)
			}
		})
	}
}

func TestAgentHelloFillsAnEmptyRepoOfAPlyStart(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	started := agentRecordForTest(root)
	wantRepo := started.Repo
	started.Repo = ""
	store := agentregister.Open(dir, func() time.Time { return registerNow })
	started, err := store.RegisterStart(started, false, startIDForTest)
	if err != nil {
		t.Fatal(err)
	}
	herdr := &fakeAgentHerdr{}
	args := []string{"--name", started.Name, "--role", started.Role, "--project", started.Project, "--repo"}
	for _, repo := range []string{"nonexistent", wantRepo} {
		_, err := runAgentRegister(t, herdr, started.Cwd, append(append([]string{"hello"}, args...), repo)...)
		if repo == wantRepo && err != nil {
			t.Fatal(err)
		}
		if repo != wantRepo && (err == nil || !strings.Contains(err.Error(), "is not a repository of project a")) {
			t.Fatalf("want invalid repo error, got %v", err)
		}
	}
	want := started
	want.Repo = wantRepo
	hello := agentHelloJSON(t, herdr, started.Cwd, append(args, wantRepo)...).Agent
	stored, err := agentPost(store, started.Actor)
	if err != nil || !reflect.DeepEqual(stored, want) || !reflect.DeepEqual(hello.Record, want) {
		t.Fatalf("stored %+v, hello %+v, want %+v (%v)", stored, hello.Record, want, err)
	}
}

func TestAgentHelloIgnoresAStartAlreadyBoundToAnotherSession(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	started := agentRecordForTest(root)
	for _, entry := range append(plyAgentEnv(started.Name), started.StartEnv(nil, startIDForTest)) {
		key, value, _ := strings.Cut(entry, "=")
		t.Setenv(key, value)
	}
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p2", "w1:t2", started.Cwd)}}
	original := agentHelloJSON(t, herdr, started.Cwd).Agent.Record
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-new")
	herdr.agents[0].Session = "s-new"
	store := agentregister.Open(dir, time.Now)

	for _, afterHandRegistration := range []bool{false, true} {
		if afterHandRegistration {
			hand := agentHelloJSON(t, herdr, started.Cwd, "--name", "hand", "--role", "developer").Agent
			if hand.Actor != "claude:s-new" || hand.Name != "hand" || hand.StartedBy != agentregister.StartedByAgent {
				t.Fatalf("hand hello registered %+v", hand)
			}
		}
		if _, err := runAgentRegister(t, herdr, started.Cwd, "hello"); err == nil || !strings.Contains(err.Error(), "--name is required") {
			t.Errorf("bare hello with inherited start: %v", err)
		}
		record, found, err := store.Find("claude:s-new")
		if err != nil || found != afterHandRegistration || (found && record.Name != "hand") {
			t.Errorf("new session post %+v, found %t (%v)", record, found, err)
		}
	}
	if record, err := agentPost(store, original.Actor); err != nil || !reflect.DeepEqual(record, original) {
		t.Fatalf("original session post %+v, want %+v (%v)", record, original, err)
	}
}

func TestAgentHelloRefusesToUseAnOldPlyPostAsStart(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	store := agentregister.Open(dir, func() time.Time { return registerNow })
	want, err := store.Put(agentRecordForTest(root))
	if err != nil {
		t.Fatal(err)
	}
	_, err = runAgentRegister(t, &fakeAgentHerdr{}, want.Cwd, "hello", "--name", want.Name, "--role", want.Role)
	if err == nil || !strings.Contains(err.Error(), "registered Ply session has no start ID") {
		t.Fatalf("legacy post: %v", err)
	}
	if got, err := agentPost(store, want.Actor); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy post changed: %+v (%v)", got, err)
	}
}

func TestAgentHelloBindsTheNewStartOfAnExistingPlySession(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "s-live", "")
	started := agentRecordForTest(root)
	started.RegisteredPane = "w1:p1"
	store := agentregister.Open(dir, func() time.Time { return registerNow })
	if _, err := store.RegisterStart(started, false, startIDForTest); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	freshID := strings.Repeat("B", 26)
	t.Setenv("PLY_AGENT_STARTED_BY", agentregister.StartedByPly)
	t.Setenv(agentregister.StartRecordEnv, strings.TrimPrefix(started.StartEnv(nil, freshID), agentregister.StartRecordEnv+"="))
	herdr := &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p2", "w1:t2", started.Cwd)}}
	if got := agentHelloJSON(t, herdr, started.Cwd).Agent; got.RegisteredPane != "w1:p2" {
		t.Fatalf("resumed session %+v", got)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-new")
	herdr.agents[0].Session = "s-new"
	got := agentHelloJSON(t, herdr, started.Cwd, "--name", "hand", "--role", "developer").Agent
	if got.Name != "hand" || got.StartedBy != agentregister.StartedByAgent {
		t.Fatalf("new session inherited the resumed start: %+v", got)
	}
}

func writeInvalidAgentPost(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := "00000000000000000000000000000000.json"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestAgentHelloWarnsWhenConversationMetadataCannotBeRead(t *testing.T) {
	root := newAssignmentWorkspace(t)
	file := writeInvalidAgentPost(t, registerSession(t, "session", ""))
	cwd := filepath.Join(root, "a", "app")
	out, stderr, err := runAgentRegisterWithStderr(t, &fakeAgentHerdr{}, cwd, "hello", "--name", "reader", "--role", "delegate", "--project", "a", "--format", "json")
	var hello registerHello
	if err != nil || json.Unmarshal([]byte(out), &hello) != nil || hello.Agent.Actor != "claude:session" || !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, file+": invalid JSON") {
		t.Fatalf("hello = %s, stderr = %s, error = %v", out, stderr, err)
	}
}
