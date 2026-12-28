package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

func profileCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	c := newAgentCommand(systemAgentQuotaReaders())
	c.SilenceUsage, c.SilenceErrors = true, true
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SetArgs(append([]string{"profile"}, args...))
	err := c.Execute()
	return out.String(), err
}

func TestProfileSavesMembersAcrossProjectsAndTracksDefinitions(t *testing.T) {
	root := newAssignmentWorkspace(t)
	defineAgents(t, root, "a", "a-app", "first")
	defineAgents(t, root, "b", "b-app", "second")
	file := filepath.Join(root, "profile.json")
	save := func(members string) error {
		t.Helper()
		if err := os.WriteFile(file, []byte(`{"id":"day","name":"Day","agents":`+members+`}`), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := profileCommand(t, "save", "--file", file)
		return err
	}
	if err := save(`["first","second"]`); err != nil {
		t.Fatal(err)
	}
	if err := save(`["missing"]`); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("unknown member: %v", err)
	}
	if _, err := runAgentDefinition(t, "definition", "remove", "first"); err != nil {
		t.Fatal(err)
	}
	out, err := profileCommand(t, "show", "day")
	var profile struct{ Agents []string }
	if err != nil || json.Unmarshal([]byte(out), &profile) != nil || strings.Join(profile.Agents, ",") != "second" {
		t.Fatalf("show = %s, %v", out, err)
	}
	if _, err = profileCommand(t, "remove", "day"); err != nil {
		t.Fatal(err)
	}
	if out, err = profileCommand(t, "list"); err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("list = %s, %v", out, err)
	}
}

func TestAgentProfileStatusBeforeFirstSwitch(t *testing.T) {
	newAssignmentWorkspace(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	out, err := profileCommand(t, "status", "--format", "json")
	var result map[string]any
	if err != nil || json.Unmarshal([]byte(out), &result) != nil || result["kind"] != "PlyAgentProfileStatus@1" || result["switch"] != nil || result["active"] != nil {
		t.Fatalf("status = %s, %v", out, err)
	}
}

func fixtureProfileRuntime(t *testing.T, root string, h *fakeMessageHerdr) profileRuntime {
	t.Helper()
	m := messageDependencies(h, workspace.SystemDependenciesAt(root))
	m.register.lifecycle = &h.fakeAgentHerdr
	return profileRuntime{messages: m, detach: func(dir string, args ...string) (int, error) {
		if dir != root || !slices.Equal(args, []string{"agent", "profile", "use", "--continue"}) {
			t.Fatalf("detached %s %q", dir, args)
		}
		return os.Getpid(), nil
	}}
}

func runProfile(t *testing.T, s profileRuntime, args ...string) (string, error) {
	t.Helper()
	c := newAgentProfileCommand(s)
	var out bytes.Buffer
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetOut(&out)
	c.SetErr(io.Discard)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func selectFixtureProfile(t *testing.T, s profileRuntime, id string, names ...string) profileStore {
	t.Helper()
	if err := updateProfiles(s.messages.register.workspace, func(d *workspacedef.Definitions) (bool, error) {
		return d.SaveProfile(workspacedef.Profile{ID: id, Name: id, Agents: append([]string{}, names...)})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := runProfile(t, s, "use", id); err != nil {
		t.Fatal(err)
	}
	store, err := s.store()
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestProfileSwitchRecoversASavedRequestAndRejectsCompetingSelections(t *testing.T) {
	h, root, _ := doneAgent(t, "claude", "developer")
	s := fixtureProfileRuntime(t, root, h)
	calls := 0
	detach := s.detach
	s.detach = func(d string, args ...string) (int, error) { calls++; return detach(d, args...) }
	store := selectFixtureProfile(t, s, "weekend")
	before, err := store.status()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runProfile(t, s, "use", "another"); err == nil || !strings.Contains(err.Error(), "switch_in_progress") {
		t.Fatal(err)
	}
	if _, err := runProfile(t, s, "use", "weekend"); err != nil || calls != 1 {
		t.Fatalf("same selection started %d processes: %v", calls, err)
	}
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	// A runner that exited after claiming the request no longer holds its lock.
	req.Running = true
	if err := store.save(req); err != nil {
		t.Fatal(err)
	}
	stalled, err := store.status()
	if err != nil || stalled.Switch.State != "stalled" || stalled.Switch.Reason == nil || *stalled.Switch.Reason != "runner_gone" {
		t.Fatalf("%+v %v", stalled, err)
	}
	if _, err := runProfile(t, s, "use", "weekend"); err != nil || calls != 2 {
		t.Fatalf("retry %d: %v", calls, err)
	}
	if _, err := runProfile(t, s, "use", "--continue"); err != nil {
		t.Fatal(err)
	}
	end, err := store.status()
	if err != nil || end.Switch.State != "done" || end.Switch.Reason != nil || !end.Switch.RequestedAt.Equal(before.Switch.RequestedAt) || end.Switch.EndedAt == nil || *end.Active != "weekend" {
		t.Fatalf("%+v %v", end, err)
	}
}

func TestProfileClosesOnlyLiveWorkersWithCurrentDonePostsAndSafeTabs(t *testing.T) {
	for _, tc := range []struct {
		role, post, want string
		dirty            bool
	}{
		{"delegate", "done", "closed", false}, {"reviewer", "done", "closed", false}, {"delegate", "", "left", false}, {"reviewer", "done", "left", true},
	} {
		t.Run(tc.role+tc.post+tc.want, func(t *testing.T) {
			h, root, actor := doneAgent(t, "claude", tc.role)
			h.agents[0].Status = "idle"
			idleWhenWaitedFor(h, func() {})
			if tc.post != "" {
				setAgentState(t, h, root, actor, tc.post)
			}
			if tc.dirty {
				cwd := filepath.Join(root, "a", "app")
				adoptAgentWorktree(t, cwd)
				if err := os.WriteFile(filepath.Join(cwd, "unfinished"), []byte("work"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			s := fixtureProfileRuntime(t, root, h)
			store := selectFixtureProfile(t, s, "quiet")
			if _, err := runProfile(t, s, "use", "--continue"); err != nil {
				t.Fatal(err)
			}
			result, err := store.status()
			if err != nil || result.Switch.State != "done" || len(result.Switch.Workers) != 1 {
				t.Fatalf("%+v %v", result, err)
			}
			if tc.want == "closed" {
				if result.Switch.Workers[0].Reason != nil {
					t.Fatalf("closed worker reason: %q", *result.Switch.Workers[0].Reason)
				}
				if log := closeLog(t, root); len(log) != 1 || log[0].Code != agentCloseClosed {
					t.Fatalf("close log = %+v", log)
				}
			}
			worker := result.Switch.Workers[0]
			if worker.Name != "delegate" || worker.State != tc.want || (len(h.closedTabs) == 1) != (tc.want == "closed") || tc.want == "left" && worker.Reason == nil {
				t.Fatalf("worker %+v, closed %v", worker, h.closedTabs)
			}
		})
	}
}

func TestProfileContinuesAnOpenStopWithoutSendingItAgainAfterAnAnswer(t *testing.T) {
	h, root, _, id := stopRequested(t)
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "quiet")
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(req, root); err != nil {
		t.Fatal(err)
	}
	req.Initialized = true
	if err := s.advance(&cobra.Command{}, store, req, &req.Switch.Agents[0]); err != nil {
		t.Fatal(err)
	}
	if n := len(stopMessages(t)); n != 1 {
		t.Fatalf("%d stop requests", n)
	}
	// Model losing the response of the idempotent stop command. Its own
	// request was already open when the switch began.
	req.Steps["delegate"].StopID = ""
	if err := store.save(req); err != nil {
		t.Fatal(err)
	}
	if _, err := runMessage(t, h, root, "An existing task must finish.", "agent", "message", "reply", id, "--title", "Cannot stop", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	before := stopJSON(t, h, root, registerNow)
	if before.Close == nil || before.Close.Reason == nil || *before.Close.Reason != "answered" {
		t.Fatalf("reply did not block stop: %+v", before)
	}
	if err := s.advance(&cobra.Command{}, store, req, &req.Switch.Agents[0]); err != nil {
		t.Fatal(err)
	}
	row := req.Switch.Agents[0]
	if len(stopMessages(t)) != 1 || row.State != "failed" || row.Reason == nil || *row.Reason != "answered" {
		t.Fatalf("row %+v, requests %d", row, len(stopMessages(t)))
	}
}

func TestProfileReportsLoggedCloseWithoutAReasonCode(t *testing.T) {
	h, root, _, id := stopRequested(t)
	logCloseWithoutReasonCode(t, root, id)
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "quiet")
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(req, root); err != nil {
		t.Fatal(err)
	}
	req.Initialized = true
	row := &req.Switch.Agents[0]
	if err := s.advance(&cobra.Command{}, store, req, row); err != nil {
		t.Fatal(err)
	}
	want := "logged close of delegate for " + id + " has no valid reason_code"
	if row.State != "failed" || row.Reason == nil || *row.Reason != want {
		t.Fatalf("profile agent = %+v, want failure %q", row, want)
	}
}

func TestProfileStartsTheNextMemberAfterAStartFailure(t *testing.T) {
	root, start, h := planAgentFixture(t)
	editFolderAgentDefinitions(t, root, func(d *workspacedef.Definitions) {
		a := d.Projects[0].Agents[0]
		a.Name, a.Enabled = "disabled", false
		d.Projects[0].Agents = append(d.Projects[0].Agents, a)
		d.Projects[0].Agents[0].Space = "Shared"
	})
	binary, log := fakeHerdrBinary(t)
	start.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	start.start = agentstart.StartAgent
	if err := os.WriteFile(filepath.Join(filepath.Dir(binary.Path), "workspaces"), []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"Shared"}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s := fixtureProfileRuntime(t, root, &fakeMessageHerdr{})
	s.start = start
	s.messages.register.herdr = h
	store := selectFixtureProfile(t, s, "work", "disabled", "planner")
	// A Herdr read in the start command can still fail after the inventory.
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(req, root); err != nil {
		t.Fatal(err)
	}
	req.Initialized = true
	h.tabsErr = errors.New("Herdr tabs unavailable")
	c := &cobra.Command{}
	c.SetContext(t.Context())
	row := &req.Switch.Agents[1]
	if err := s.advance(c, store, req, row); err != nil {
		t.Fatal(err)
	}
	if row.State != profileWaiting || req.Steps[row.Name].Begun {
		t.Fatalf("retry after preflight: %+v", row)
	}
	h.tabsErr = nil
	if _, err := runProfile(t, s, "use", "--continue"); err != nil {
		t.Fatal(err)
	}
	report, err := store.status()
	if err != nil {
		t.Fatal(err)
	}
	rows := report.Switch.Agents
	if report.Active != nil || report.Switch.State != "failed" || len(rows) != 2 || rows[0].State != "failed" || (rows[0].Reason == nil || !strings.Contains(*rows[0].Reason, "agent_disabled")) || rows[1] != (profileAgent{Name: "planner", Action: "start", State: "done"}) {
		t.Fatalf("switch %+v", report.Switch)
	}
	if calls := planAgentCalls(t, log); !strings.Contains(calls, "tab create --workspace w1 ") || !strings.Contains(calls, "--label planner ") || strings.Contains(calls, "workspace create") {
		t.Fatalf("Herdr calls %s", calls)
	}
}

func TestProfileExpiresAnUnansweredStopWithoutSendingItAgain(t *testing.T) {
	h, root, _ := stopPlanner(t)
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "quiet")
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(req, root); err != nil {
		t.Fatal(err)
	}
	req.Initialized = true
	if err := s.advance(&cobra.Command{}, store, req, &req.Switch.Agents[0]); err != nil {
		t.Fatal(err)
	}
	s.messages.now = func() time.Time { return req.Switch.RequestedAt.Add(35 * time.Minute) }
	if _, err := runProfile(t, s, "use", "--continue"); err != nil {
		t.Fatal(err)
	}
	result, err := store.status()
	if err != nil {
		t.Fatal(err)
	}
	if result.Switch.State != "failed" || result.Switch.Agents[0].State != "failed" || result.Switch.Agents[0].Reason == nil || result.Switch.Reason == nil || *result.Switch.Reason != "deadline_passed" || len(stopMessages(t)) != 1 || len(h.closedTabs) != 0 {
		t.Fatalf("%+v", result.Switch)
	}
}

// A session can start independently after the switch took its inventory.
func TestProfileKeepsAMemberThatStartedDuringTheSwitchInAnotherSpace(t *testing.T) {
	h, root, _ := stopPlanner(t)
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "day", "delegate")
	live := h.agents
	h.agents = nil
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(req, root); err != nil {
		t.Fatal(err)
	}
	h.agents = live
	h.workspaces = []agentwork.Workspace{{ID: live[0].Workspace, Label: "unrelated"}}
	row := &req.Switch.Agents[0]
	if err := s.advance(&cobra.Command{}, store, req, row); err != nil {
		t.Fatal(err)
	}
	if row.Name != "delegate" || row.Action != "keep" || row.State != "done" || row.Reason == nil || *row.Reason != "other_space" {
		t.Fatalf("row %+v", row)
	}
}

func TestProfileReportsPendingStopForKeptSession(t *testing.T) {
	for _, initiallyLive := range []bool{true, false} {
		t.Run(map[bool]string{true: "inventory", false: "later"}[initiallyLive], func(t *testing.T) {
			h, root, _, _ := stopRequested(t)
			s := fixtureProfileRuntime(t, root, h)
			store := selectFixtureProfile(t, s, "day", "delegate")
			req, err := store.read()
			if err != nil {
				t.Fatal(err)
			}
			live := h.agents
			if !initiallyLive {
				h.agents = nil
			}
			if err := s.prepare(req, root); err != nil {
				t.Fatal(err)
			}
			h.agents = live
			req.Initialized = true
			if err := store.save(req); err != nil {
				t.Fatal(err)
			}
			if _, err := runProfile(t, s, "use", "--continue"); err != nil {
				t.Fatal(err)
			}
			out, err := runProfile(t, s, "status")
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Switch struct {
					State  string
					Agents []struct{ Name, Action, State, Reason string }
				}
			}
			decodeAssignmentJSON(t, out, &result)
			r := result.Switch.Agents[0]
			if result.Switch.State != "failed" || r.Action != "keep" || r.State != "failed" || r.Reason != "pending_stop" || len(stopMessages(t)) != 1 {
				t.Fatal(out)
			}
		})
	}
}

func TestProfileRetriesUnavailableHerdrForStopAndStart(t *testing.T) {
	for _, action := range []string{"stop", "start"} {
		t.Run(action, func(t *testing.T) {
			h, root, _, id := stopRequested(t)
			s := fixtureProfileRuntime(t, root, h)
			var members []string
			live := h.agents
			if action == "start" {
				members = []string{"delegate"}
				h.agents = nil
			}
			store := selectFixtureProfile(t, s, "day", members...)
			req, err := store.read()
			if err != nil {
				t.Fatal(err)
			}
			if err := s.prepare(req, root); err != nil {
				t.Fatal(err)
			}
			row := &req.Switch.Agents[0]
			if action == "stop" {
				if err := s.advance(&cobra.Command{}, store, req, row); err != nil {
					t.Fatal(err)
				}
			}
			h.listErr = errors.New("Herdr offline")
			if err := s.advance(&cobra.Command{}, store, req, row); err != nil {
				t.Fatal(err)
			}
			if row.Action != action || row.State != "waiting" {
				t.Fatalf("after outage: %+v", row)
			}
			h.listErr = nil
			h.agents = live
			if action == "stop" {
				if _, err := runMessage(t, h, root, "Still working.", "agent", "message", "reply", id, "--title", "Cannot stop", "--project", "a"); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.advance(&cobra.Command{}, store, req, row); err != nil {
				t.Fatal(err)
			}
			if row.State != "failed" || len(stopMessages(t)) != 1 {
				t.Fatalf("after recovery: %+v", row)
			}
		})
	}
}

func TestProfileLeavesBlockedWorkerWithoutWaiting(t *testing.T) {
	h, root, actor := doneAgent(t, "claude", "delegate")
	setAgentState(t, h, root, actor, "done")
	h.agents[0].Status = "blocked"
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "day")
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(req, root); err != nil {
		t.Fatal(err)
	}
	c := &cobra.Command{}
	c.SetContext(t.Context())
	if err := s.cleanWorkers(c, req, store); err != nil {
		t.Fatal(err)
	}
	if len(req.Workers) != 0 || len(req.Switch.Workers) != 1 || req.Switch.Workers[0].Reason == nil || !strings.Contains(*req.Switch.Workers[0].Reason, "blocked") || req.Switch.Workers[0].State != "left" || len(h.closedTabs) != 0 {
		t.Fatalf("workers %+v remaining %+v", req.Switch.Workers, req.Workers)
	}
}

func TestProfileDefinedReviewerOnlyAppearsAsMember(t *testing.T) {
	h, root, _ := doneAgent(t, "claude", "reviewer")
	defineAgents(t, root, "a", "a-app", "delegate")
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "day", "delegate")
	if _, err := runProfile(t, s, "use", "--continue"); err != nil {
		t.Fatal(err)
	}
	state, err := store.status()
	if err != nil || len(state.Switch.Workers) != 0 || state.Switch.Agents[0].Action != "keep" {
		t.Fatalf("%+v, %v", state.Switch, err)
	}
}

func TestProfileUseReturnsStatusAndWholeSeconds(t *testing.T) {
	h, root, _ := doneAgent(t, "claude", "developer")
	s := fixtureProfileRuntime(t, root, h)
	s.messages.now = func() time.Time { return registerNow.Add(123 * time.Millisecond) }
	selectFixtureProfile(t, s, "day")
	out, err := runProfile(t, s, "use", "day", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var got profileStatus
	decodeAssignmentJSON(t, out, &got)
	if got.Kind != "PlyAgentProfileStatus@1" || got.Active != nil || got.Switch == nil || got.Switch.Profile != "day" || got.Switch.RequestedAt.Nanosecond() != 0 {
		t.Fatal(out)
	}
	if _, err := runProfile(t, s, "use", "--continue"); err != nil {
		t.Fatal(err)
	}
	out, err = runProfile(t, s, "status")
	if err != nil {
		t.Fatal(err)
	}
	decodeAssignmentJSON(t, out, &got)
	if got.Switch.EndedAt == nil || got.Switch.EndedAt.Nanosecond() != 0 {
		t.Fatal(out)
	}
}

func TestProfileActiveStaysTheLastCompletedSwitch(t *testing.T) {
	h, root, _ := doneAgent(t, "claude", "developer")
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "day")
	if _, err := runProfile(t, s, "use", "--continue"); err != nil {
		t.Fatal(err)
	}
	if err := updateProfiles(s.messages.register.workspace, func(d *workspacedef.Definitions) (bool, error) {
		return d.SaveProfile(workspacedef.Profile{ID: "night", Name: "night", Agents: []string{}})
	}); err != nil {
		t.Fatal(err)
	}
	out, err := runProfile(t, s, "use", "night")
	if err != nil {
		t.Fatal(err)
	}
	var selected profileStatus
	decodeAssignmentJSON(t, out, &selected)
	if selected.Active == nil || *selected.Active != "day" || selected.Switch.Profile != "night" || selected.Switch.State != profileSwitching {
		t.Fatal(out)
	}
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	req.Running = true
	if err := store.save(req); err != nil {
		t.Fatal(err)
	}
	stalled, err := store.status()
	if err != nil || stalled.Active == nil || *stalled.Active != "day" || stalled.Switch.State != "stalled" {
		t.Fatalf("%+v %v", stalled, err)
	}
	req.fail("agents_failed", registerNow)
	if err := store.save(req); err != nil {
		t.Fatal(err)
	}
	failed, err := store.status()
	if err != nil || failed.Active == nil || *failed.Active != "day" || failed.Switch.Profile != "night" || failed.Switch.State != profileFailed {
		t.Fatalf("%+v %v", failed, err)
	}
}

func TestProfileReportsDamagedSwitchFileAndRecovery(t *testing.T) {
	h, root, _ := doneAgent(t, "claude", "developer")
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "day")
	path := filepath.Join(store.dir, "switch.json")
	for _, raw := range []string{"", `{"Switch":{"profile":"day","requested_at":"2026-12-27T12:00:00Z","state":"paused"}}`} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := store.status()
		if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "move") {
			t.Fatalf("read %q: %v", raw, err)
		}
	}
}

func TestProfileDetachedErrorIsRecorded(t *testing.T) {
	h, root, _ := stopPlanner(t)
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "day")
	req, err := store.read()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.prepare(req, root); err != nil {
		t.Fatal(err)
	}
	req.Initialized = true
	req.Switch.Agents[0].Action = "invalid"
	if err := store.save(req); err != nil {
		t.Fatal(err)
	}
	_, _ = runProfile(t, s, "use", "--continue")
	out, err := runProfile(t, s, "status")
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Switch struct{ State, Reason string }
	}
	decodeAssignmentJSON(t, out, &result)
	if result.Switch.State != "failed" || !strings.Contains(result.Switch.Reason, "invalid pending profile action") {
		t.Fatal(out)
	}
}

// The first process holds runner.lock inside inventory until the second
// has exited. Pipes synchronize the two sessions without timing assumptions.
func TestProfileConcurrentDetachedRunners(t *testing.T) {
	if root := os.Getenv("PLY_TEST_PROFILE_ROOT"); root != "" {
		s := fixtureProfileRuntime(t, root, &fakeMessageHerdr{})
		s.messages.register.herdr = &profileInventoryGate{}
		if _, err := runProfile(t, s, "use", "--continue"); err != nil {
			t.Fatal(err)
		}
		return
	}
	h, root, _ := doneAgent(t, "claude", "developer")
	s := fixtureProfileRuntime(t, root, h)
	store := selectFixtureProfile(t, s, "day")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	child := func() *exec.Cmd {
		c := exec.CommandContext(ctx, exe, "-test.run=^TestProfileConcurrentDetachedRunners$")
		c.Env = append(os.Environ(), "PLY_TEST_PROFILE_ROOT="+root)
		c.Dir = root
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return c
	}
	first := child()
	in, err := first.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := first.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = in.Close()
		cancel()
		if first.ProcessState == nil {
			_ = first.Wait()
		}
	}()
	var entered [1]byte
	if _, err := io.ReadFull(out, entered[:]); err != nil || entered[0] != 'I' {
		t.Fatalf("first runner inventory: %q %v", entered, err)
	}
	second := child()
	output, err := second.CombinedOutput()
	if err != nil || bytes.HasPrefix(output, []byte("I")) {
		t.Fatalf("second runner entered inventory or failed: %s, %v", output, err)
	}
	req, err := store.read()
	if err != nil || !req.Running || req.PID != first.Process.Pid {
		t.Fatalf("runner changed: %+v, %v", req, err)
	}
	if _, err := in.Write([]byte("G")); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	state, err := store.status()
	if err != nil || state.Switch.State != "done" {
		t.Fatalf("%+v, %v", state.Switch, err)
	}
}

type profileInventoryGate struct{ fakeAgentHerdr }

func (g *profileInventoryGate) List() ([]agentwork.Observation, error) {
	if _, err := os.Stdout.Write([]byte("I")); err != nil {
		return nil, err
	}
	var release [1]byte
	_, err := io.ReadFull(os.Stdin, release[:])
	return nil, err
}
