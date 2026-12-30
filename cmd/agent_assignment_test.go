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
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// claudeHook are the flags every Claude start carries without model or effort.
var claudeHook = agentstart.AgentFlags(agentstart.ProviderClaude, nil, nil)

func TestAgentAssignmentBuildsPullPrompt(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	called := false
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
		called = true
		if in.InitialPrompt != "/ply-assignment ASSIGNMENT-7 --project ply --workspace "+root+" --name assignment-7" || in.Agent != "claude" || in.Executable != exe || in.Workspace != "w7" || in.Label != "ASSIGNMENT-7" || !slices.Equal(in.Args, claudeHook) {
			t.Fatalf("%+v", in)
		}
		return agentlaunch.Result{State: "agent_observed", AgentStatus: "working"}, nil
	}, time.Now, herdrWith())
	var out, stderr bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&stderr)
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err = command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !called || !bytes.Contains(out.Bytes(), []byte("agent_observed")) {
		t.Fatal(out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte(`"registered":false`)) || !strings.Contains(stderr.String(), "ply agent hello") {
		t.Fatalf("expected successful launch pending hello, got %s %s", out.String(), stderr.String())
	}
}

// startAssignmentWithSession starts a delegate whose session Herdr reports,
// with the entries in Project a's agent choice log and --choice choice when
// it is not empty.
func startAssignmentWithSession(t *testing.T, log []agentchoice.Entry, choice string) (agentregister.Record, string, *fakeAgentHerdr) {
	t.Helper()
	stored, cwd, herdr, _ := startAssignment(t, log, choice, "child")
	return stored, cwd, herdr
}

// startAssignment starts a delegate as startAssignmentWithSession does, with
// session as the session Herdr reports; without one no post is registered.
// It also gives the environment the agent got.
func startAssignment(t *testing.T, log []agentchoice.Entry, choice, session string) (agentregister.Record, string, *fakeAgentHerdr, []string) {
	t.Helper()
	return startAssignmentBy(t, log, choice, session, "")
}

// startAssignmentBy is startAssignment from the registered agent starter, or
// from an unregistered caller when starter is empty.
func startAssignmentBy(t *testing.T, log []agentchoice.Entry, choice, session, starter string) (agentregister.Record, string, *fakeAgentHerdr, []string) {
	t.Helper()
	root := createAssignmentWorkspace(t)
	if len(log) != 0 {
		_, dir, err := agentChoiceDir(workspace.SystemDependenciesAt(filepath.Join(root, "a", "app")), "a")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range log {
			if err := agentchoice.Append(dir, e); err != nil {
				t.Fatal(err)
			}
		}
	}
	state := registerSession(t, "", "starter")
	if starter != "" {
		agentHelloJSON(t, &fakeAgentHerdr{}, root, "--name", starter, "--role", "planner")
	}
	addAgentPlan(t, root, "a")
	if _, err := runAssignment(t, root, "x", "add", "--project", "a", "--title", "T", "--repo", "a-app", "--ref", "PLAN-1"); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(root, "a/app")
	child := herdrAgent("codex", session, "w1:p2", "w1:t2", cwd)
	herdr := &fakeAgentHerdr{}
	var env []string
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
		if !in.WaitForSession {
			t.Fatal("assignment launched without waiting for the session ID")
		}
		env = in.Env
		herdr.agents = []agentwork.Observation{child}
		return agentlaunch.Result{State: "agent_observed", Agent: "codex", Pane: child.Pane, Session: session}, nil
	}, func() time.Time { return registerNow }, func(string) agentHerdr { return herdr })
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	args := []string{"ASSIGNMENT-1", "--project", "a", "--cwd", cwd, "--herdr-workspace", "w1",
		"--label", "My-Delegate", "--provider", "codex", "--model", "gpt-6.2-sol", "--effort", "medium", "--codex-bin", exe, "--herdr-bin", exe}
	if choice != "" {
		args = append(args, "--choice", choice)
	}
	command.SetArgs(args)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if session == "" {
		if !bytes.Contains(out.Bytes(), []byte(`"registered":false`)) {
			t.Fatalf("expected a launch without registration, got %s", out.String())
		}
		return agentregister.Record{}, cwd, herdr, env
	}
	stored, err := agentPost(agentregister.Open(state, time.Now), "codex:"+session)
	if err != nil {
		t.Fatalf("read delegate immediately after assignment start: %v", err)
	}
	if !bytes.Contains(out.Bytes(), []byte(`"registered":true`)) {
		t.Fatalf("expected registered launch, got %s", out.String())
	}
	return stored, cwd, herdr, env
}

func TestAgentAssignmentRegistersTheObservedDelegate(t *testing.T) {
	stored, cwd, _ := startAssignmentWithSession(t, nil, "")
	if stored.Name != "my-delegate" || stored.Role != "delegate" || stored.Project != "a" || stored.Repo != "a-app" ||
		stored.Cwd != cwd || stored.Provider != "codex" || stored.Model != "gpt-6.2-sol" || stored.Effort != "medium" ||
		stored.StartedBy != agentregister.StartedByPly || stored.RegisteredPane != "w1:p2" ||
		stored.Plan == nil || stored.Plan.String() != "a:PLAN-1" {
		t.Fatalf("delegate post: %+v", stored)
	}
}

func TestAgentAssignmentRegistersAReviewerForAReviewChoice(t *testing.T) {
	log := []agentchoice.Entry{
		{ID: "ch_00000000000a", At: "2026-12-20T10:00:00Z", Event: agentchoice.EventChoose, By: "a-plan", Level: "standard", Provider: "codex", Model: "gpt-6.2-sol", Review: true},
		{ID: "ch_00000000000b", At: "2026-12-20T10:00:00Z", Event: agentchoice.EventChoose, By: "a-plan", Level: "standard", Provider: "codex", Model: "gpt-6.2-sol"},
		{ID: "ch_00000000000c", At: "2026-12-20T10:00:00Z", Event: agentchoice.EventGoalStart, By: "a-plan", Review: true},
	}
	for _, c := range []struct {
		name, choice, role string
	}{
		{"a review choice", "ch_00000000000a", "reviewer"},
		{"an ordinary choice", "ch_00000000000b", "delegate"},
		{"without a choice", "", "delegate"},
		{"an unknown choice", "ch_00000000000f", "delegate"},
		{"an entry that is no choice", "ch_00000000000c", "delegate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			stored, _, _ := startAssignmentWithSession(t, log, c.choice)
			if stored.Role != c.role {
				t.Fatalf("role %q, want %q", stored.Role, c.role)
			}
		})
	}
}

func TestAgentAssignmentBindsStartBeforeTheAgentsFirstHello(t *testing.T) {
	stored, cwd, herdr, env := startAssignment(t, nil, "", "child")
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "PLY_") {
			t.Setenv(key, value)
		}
	}
	t.Setenv("CODEX_THREAD_ID", "new-session")
	t.Setenv("HERDR_PANE_ID", stored.RegisteredPane)
	herdr.agents[0].Session = "new-session"
	got := agentHelloJSON(t, herdr, cwd, "--name", "hand", "--role", "developer").Agent
	if got.Name != "hand" || got.StartedBy != agentregister.StartedByAgent {
		t.Fatalf("new session inherited the launch: %+v", got)
	}
}

func TestAgentAssignmentReviewerKeepsRoleWhenSkillSaysDelegate(t *testing.T) {
	review := agentchoice.Entry{ID: "ch_00000000000a", At: "2026-12-20T10:00:00Z", Event: agentchoice.EventChoose, By: "a-plan", Level: "standard", Provider: "codex", Model: "gpt-6.2-sol", Review: true}
	stored, cwd, herdr := startAssignmentWithSession(t, []agentchoice.Entry{review}, review.ID)
	t.Setenv("CODEX_THREAD_ID", "child")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	answer := agentHelloJSON(t, herdr, cwd, "--name", "my-delegate", "--role", "delegate", "--project", "a", "--repo", "a-app").Agent
	if !reflect.DeepEqual(answer.Record, stored) || !slices.Contains(answer.Deviations, agentregister.DeviationRoleKept) {
		t.Fatalf("started %+v, hello %+v", stored, answer)
	}
}

func TestAgentAssignmentWithoutASessionGivesAReviewChoiceTheReviewerRoleAtHello(t *testing.T) {
	review := agentchoice.Entry{ID: "ch_00000000000a", At: "2026-12-20T10:00:00Z", Event: agentchoice.EventChoose, By: "a-plan", Level: "standard", Provider: "codex", Model: "gpt-6.2-sol", Review: true}
	ordinary := agentchoice.Entry{ID: "ch_00000000000b", At: "2026-12-20T10:00:00Z", Event: agentchoice.EventChoose, By: "a-plan", Level: "standard", Provider: "codex", Model: "gpt-6.2-sol"}
	for _, c := range []struct {
		name, choice, role string
	}{
		{"a review choice", review.ID, "reviewer"},
		{"an ordinary choice", ordinary.ID, "delegate"},
		{"without a choice", "", "delegate"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, cwd, herdr, env := startAssignment(t, []agentchoice.Entry{review, ordinary}, c.choice, "")
			for _, v := range env {
				if name, value, _ := strings.Cut(v, "="); strings.HasPrefix(name, "PLY_") {
					t.Setenv(name, value)
				}
			}
			t.Setenv("CODEX_THREAD_ID", "child")
			answer := agentHelloJSON(t, herdr, cwd, "--name", "my-delegate", "--role", "delegate", "--project", "a", "--repo", "a-app").Agent
			if answer.Role != c.role || answer.Project != "a" || answer.Repo != "a-app" || answer.Cwd != cwd {
				t.Fatalf("hello %+v", answer)
			}
		})
	}
}

func TestAgentAssignmentHelloKeepsTheSameDelegatePost(t *testing.T) {
	stored, cwd, herdr := startAssignmentWithSession(t, nil, "")
	t.Setenv("CODEX_THREAD_ID", "child")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	answer := agentHelloJSON(t, herdr, cwd, "--name", "my-delegate", "--role", "delegate", "--project", "a", "--repo", "a-app").Agent
	if !reflect.DeepEqual(answer.Record, stored) || len(answer.Deviations) != 0 {
		t.Fatalf("hello post: %+v", answer)
	}
	records, invalid, err := agentregister.Open(filepath.Join(os.Getenv("XDG_STATE_HOME"), "ply", "agents"), time.Now).List()
	if err != nil || len(invalid) != 0 || len(records) != 1 {
		t.Fatalf("expected one delegate post, got %+v, invalid %v, error %v", records, invalid, err)
	}
}
func TestAgentAssignmentRefusesACallerOutsideAWorkspace(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		t.Fatal("start")
		return agentlaunch.Result{}, nil
	}, time.Now, herdrWith())
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("caller outside a workspace: %v", err)
	}
}

func TestAgentAssignmentSucceedsWhenItCannotWriteTheRegister(t *testing.T) {
	root := createAssignmentWorkspace(t)
	state := registerSession(t, "", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		// Make the register unwritable after the command has checked the name.
		if err := os.MkdirAll(filepath.Dir(state), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return agentlaunch.Result{State: "agent_observed", Agent: "codex", Pane: "w7:p2", Session: "child"}, nil
	}, func() time.Time { return registerNow }, herdrWith())
	var out, stderr bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&stderr)
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--provider", "codex", "--codex-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err != nil {
		t.Fatalf("observed launch failed: %v", err)
	}
	if !bytes.Contains(out.Bytes(), []byte(`"state":"agent_observed"`)) ||
		!bytes.Contains(out.Bytes(), []byte(`"registered":false`)) ||
		!strings.Contains(stderr.String(), "Warning: could not register delegate assignment-7") {
		t.Fatalf("expected successful launch with register warning, got %s %s", out.String(), stderr.String())
	}
}

func TestAgentAssignmentRejectsExtraInstruction(t *testing.T) {
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(t.TempDir()), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		t.Fatal("start")
		return agentlaunch.Result{}, nil
	}, time.Now, herdrWith())
	command.SetArgs([]string{"ASSIGNMENT-7", "extra", "--project", "ply", "--herdr-workspace", "w7"})
	if command.Execute() == nil {
		t.Fatal("extra argument accepted")
	}
}

func TestAgentAssignmentStartsCodexWithSkillMention(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(t.TempDir(), "codex")
	if err = os.WriteFile(codex, nil, 0700); err != nil {
		t.Fatal(err)
	}
	_, main := goalGitRepo(t)
	worktree := filepath.Join(t.TempDir(), "linked")
	if output, err := exec.Command("git", "-C", main, "worktree", "add", "--detach", worktree).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %s %v", output, err)
	}
	resolve, checkTrust := checkLaunchTrust(t, "codex")
	called := false
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), fixedStateDirectory(t.TempDir()), resolve, func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
		called = true
		if in.Cwd != worktree {
			t.Fatalf("launch cwd %q, want %q", in.Cwd, worktree)
		}
		checkTrust(main)
		if in.InitialPrompt != "$ply-assignment ASSIGNMENT-7 --project ply --workspace "+root+" --name assignment-7" || in.Agent != "codex" || in.Executable != codex || !slices.Equal(in.Args, []string{"--no-daemon"}) {
			t.Fatalf("%+v", in)
		}
		return agentlaunch.Result{State: "agent_observed", Agent: "codex"}, nil
	}, time.Now, herdrWith())
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--cwd", worktree, "--herdr-workspace", "w7", "--provider", "codex", "--claude-bin", exe, "--codex-bin", codex, "--herdr-bin", exe})
	if err = command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !called || !bytes.Contains(out.Bytes(), []byte(`"agent":"codex"`)) {
		t.Fatal(out.String())
	}
}

func TestAgentAssignmentRejectsUnknownProviderBeforeLookup(t *testing.T) {
	for _, provider := range []string{"", "gemini", "Codex", "claude "} {
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(t.TempDir()), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
			t.Fatal("start")
			return agentlaunch.Result{}, nil
		}, time.Now, herdrWith())
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&out)
		command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--herdr-workspace", "w7", "--provider", provider, "--claude-bin", "/absent/claude", "--codex-bin", "/absent/codex", "--herdr-bin", "/absent/herdr"})
		err := command.Execute()
		if err == nil || !strings.Contains(err.Error(), "--provider") {
			t.Fatalf("provider %q: %v", provider, err)
		}
	}
}

func TestAgentAssignmentGetsTempAndGoCacheInTheBuildDirs(t *testing.T) {
	root := createAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a/app")
	resolve, _ := checkLaunchTrust(t, "claude")
	config, err := resolve("claude", cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_SOCKET_PATH", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	run := func() string {
		t.Helper()
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, resolve, func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
			got = append(got, in.Env)
			return agentlaunch.Result{State: "agent_observed", Terminal: "term-7"}, nil
		}, time.Now, herdrWith())
		var stderr bytes.Buffer
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&stderr)
		// The start is logged in the registered Project a.
		command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--cwd", cwd, "--claude-bin", exe, "--herdr-bin", exe})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		return stderr.String()
	}
	if stderr := run(); len(got) != 1 || len(got[0]) != 3 || !slices.Equal(got[0][:2], []string{"PLY_ACTOR=assignment-7", "PLY_AGENT_STARTED_BY=ply"}) || strings.Count(stderr, "Warning: ") != 4 || !strings.Contains(stderr, cwd) {
		t.Fatalf("no build dir ignored: env %q, stderr %q", got, stderr)
	}
	first := readStartRecord(t, got[0])
	if want := assignmentTestStartRecord(cwd).BindStart("", ""); first.Name != want.Name || first.Cwd != want.Cwd || first.Project != want.Project || first.Role != want.Role {
		t.Fatalf("start record %+v", first)
	}
	ignoreBuildDir(t, root)
	paneHerdr(t)
	tmp := filepath.Join(root, ".build", "tmp")
	// An Assignment start has no key: each start gets a temp dir of its own.
	seen := map[string]bool{}
	for start := 1; start <= 2; start++ {
		stderr := run()
		// ASSIGNMENT-7 does not exist, so the agent starts without a plan.
		wantStatus := "Warning: ASSIGNMENT-7 gives the agent no plan: assignment_not_found: ASSIGNMENT-7\nfolder trust: present " + root + "\n"
		if start == 1 {
			wantStatus = "Warning: ASSIGNMENT-7 gives the agent no plan: assignment_not_found: ASSIGNMENT-7\nfolder trust: written " + root + " (" + config + ")\n"
		}
		wantStatus += "Warning: assignment-7 has no session ID from Herdr; the delegate is not registered until it runs ply agent hello.\n"
		if start == 2 {
			// The first start's tab is gone, so the second removes its temp
			// dir, after it has read the Assignment.
			plan, rest, _ := strings.Cut(wantStatus, "\n")
			wantStatus = plan + "\nRemoving the temp dir of a done agent: " + filepath.Join(tmp, filepath.Base(strings.TrimPrefix(got[1][0], "TMPDIR="))) + "\nRemoved 1 temp dir of done agents in Xs\n" + rest
		}
		stderr = removalSeconds.ReplaceAllString(stderr, "in Xs\n")
		if len(got) != start+1 || len(got[start]) != 8 || stderr != wantStatus {
			t.Fatalf("build dir ignored: env %q, stderr %q", got, stderr)
		}
		own := strings.TrimPrefix(got[start][0], "TMPDIR=")
		id := filepath.Base(own)
		want := []string{"TMPDIR=" + own, "GOTMPDIR=" + own, "CLAUDE_CODE_TMPDIR=" + own, "GOCACHE=" + filepath.Join(cwd, ".build", "go-build"),
			"GIT_CEILING_DIRECTORIES=" + tmp, "PLY_ACTOR=assignment-7", "PLY_AGENT_STARTED_BY=ply"}
		if filepath.Dir(own) != tmp || len(id) != 8 || seen[id] || !slices.Equal(got[start][:7], want) || !reflect.DeepEqual(readStartRecord(t, got[start]), first) {
			t.Fatalf("env %q; want %q", got[start], want)
		}
		seen[id] = true
		if info, err := os.Stat(own); err != nil || !info.IsDir() {
			t.Fatalf("temp dir: %v", err)
		}
		if raw, err := os.ReadFile(own + ".json"); err != nil || string(raw) != agentTempMarkerJSON("term-7", testHerdrSocket, "assignment-7") {
			t.Fatalf("marker %s %v", raw, err)
		}
	}
}

func TestAgentAssignmentPassesModelAndEffortToTheAgentCLI(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		provider string
		flags    []string
		want     []string
	}{
		{"claude", []string{"--model", "claude-opus-5-5", "--effort", "medium"}, append([]string{"--model", "claude-opus-5-5", "--effort", "medium"}, claudeHook...)},
		{"codex", []string{"--model", "gpt-6.2-sol", "--effort", "medium"}, []string{"--model", "gpt-6.2-sol", "--no-daemon", "-c", `model_reasoning_effort="medium"`}},
		{"claude", []string{"--model", "claude-sonnet-5-5"}, append([]string{"--model", "claude-sonnet-5-5"}, claudeHook...)},
		{"codex", []string{"--effort", "low"}, []string{"--no-daemon", "-c", `model_reasoning_effort="low"`}},
	} {
		var got []string
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
			got = in.Args
			return agentlaunch.Result{State: "agent_observed"}, nil
		}, time.Now, herdrWith())
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs(append([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--provider", c.provider, "--claude-bin", exe, "--codex-bin", exe, "--herdr-bin", exe}, c.flags...))
		if err := command.Execute(); err != nil || !slices.Equal(got, c.want) {
			t.Fatalf("%s %v: args %q %v", c.provider, c.flags, got, err)
		}
	}
	entries := readChoiceLog(t, root, "--project", "a").Entries
	if len(entries) != 4 || entries[1].Model != "gpt-6.2-sol" || entries[1].Effort != "medium" || entries[1].Provider != "codex" {
		t.Fatalf("log %+v", entries)
	}
}

func TestAgentAssignmentRejectsAModelOrEffortThatIsNotOneValue(t *testing.T) {
	for _, flags := range [][]string{{"--model", ""}, {"--model", "two\nlines"}, {"--effort", " "}, {"--effort", "-c x"}, {"--model", "--dangerously"}} {
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(t.TempDir()), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
			t.Fatal("start")
			return agentlaunch.Result{}, nil
		}, time.Now, herdrWith())
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs(append([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7"}, flags...))
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "must be one value") {
			t.Fatalf("accepted %q: %v", flags, err)
		}
	}
}

// herdrWith shows the given agents for every Herdr executable.
func herdrWith(agents ...agentwork.Observation) func(string) agentHerdr {
	return func(string) agentHerdr { return &fakeAgentHerdr{agents: agents} }
}

func TestAgentAssignmentNamesTheAgentByItsLabel(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		provider, mention string
		flags             []string
		name              string
		model, effort     string
	}{
		{"claude", "/ply-assignment", []string{"--label", "Tab-X"}, "tab-x", "", ""},
		{"codex", "$ply-assignment", []string{"--label", "tab-x", "--model", "gpt-6.2-sol", "--effort", "medium"}, "tab-x", "gpt-6.2-sol", "medium"},
		{"claude", "/ply-assignment", []string{"--model", "claude-opus-5-5", "--effort", "high"}, "assignment-7", "claude-opus-5-5", "high"},
		{"codex", "$ply-assignment", nil, "assignment-7", "", ""},
	} {
		var in agentlaunch.Request
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(_ context.Context, r agentlaunch.Request) (agentlaunch.Result, error) {
			in = r
			return agentlaunch.Result{State: "agent_observed"}, nil
		}, time.Now, herdrWith())
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&bytes.Buffer{})
		command.SetArgs(append([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--provider", c.provider, "--claude-bin", exe, "--codex-bin", exe, "--herdr-bin", exe}, c.flags...))
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		if want := c.mention + " ASSIGNMENT-7 --project a --workspace " + root + " --name " + c.name; in.InitialPrompt != want {
			t.Fatalf("prompt %q; want %q", in.InitialPrompt, want)
		}
		// Without --cwd the agent starts in the workspace root.
		if r := readStartRecord(t, in.Env); r.Cwd != root || r.Name != c.name || r.Provider != c.provider || r.Model != c.model || r.Effort != c.effort {
			t.Fatalf("start record %+v", r)
		}
		var answer struct {
			Name  string `json:"name"`
			State string `json:"state"`
		}
		if err := json.Unmarshal(out.Bytes(), &answer); err != nil || answer.Name != c.name || answer.State != "agent_observed" {
			t.Fatalf("answer %s %v", out.String(), err)
		}
	}
}

func TestAssignmentStarterInAgentList(t *testing.T) {
	for _, registered := range []bool{true, false} {
		name, wantJSON, wantText := "terminal", "null", "-"
		if registered {
			name, wantJSON, wantText = "registered", `"caller"`, "caller"
		}
		t.Run(name, func(t *testing.T) {
			root := createAssignmentWorkspace(t)
			registerSession(t, "", "")
			if registered {
				t.Setenv("CLAUDE_CODE_SESSION_ID", "parent")
				agentHelloJSON(t, &fakeAgentHerdr{}, root, "--name", "caller", "--role", "planner")
			}
			t.Setenv("PLY_ACTOR", "someone-else")
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			var env []string
			command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
				env = in.Env
				return agentlaunch.Result{State: "agent_observed"}, nil
			}, time.Now, herdrWith())
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--provider", "codex", "--codex-bin", exe, "--herdr-bin", exe})
			if err := command.Execute(); err != nil {
				t.Fatal(err)
			}

			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			t.Setenv("CODEX_THREAD_ID", "child")
			for _, entry := range env {
				key, value, _ := strings.Cut(entry, "=")
				t.Setenv(key, value)
			}
			agentHelloJSON(t, &fakeAgentHerdr{}, root)
			t.Setenv(agentregister.StartRecordEnv, "invalid")
			agentHelloJSON(t, &fakeAgentHerdr{}, root)

			raw, err := runAgentRegister(t, &fakeAgentHerdr{}, root, "list", "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			var list struct {
				Agents []struct {
					Actor   string
					Starter json.RawMessage `json:"started_by_agent"`
				}
			}
			if err := json.Unmarshal([]byte(raw), &list); err != nil {
				t.Fatal(err)
			}
			if len(list.Agents) == 0 || list.Agents[0].Actor != "codex:child" || string(list.Agents[0].Starter) != wantJSON {
				t.Fatalf("agent list = %s, want child starter %s", raw, wantJSON)
			}
			text, err := runAgentRegister(t, &fakeAgentHerdr{}, root, "list")
			if err != nil || !strings.HasPrefix(text, "assignment-7 codex:child delegate a - - - "+wantText+" cwd_outside_repo,gone\n") {
				t.Fatalf("agent list text = %q, want child starter %q: %v", text, wantText, err)
			}
		})
	}
}

func TestAgentAssignmentRefusesALabelThatIsNoAgentName(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, label := range []string{"Review A", "-x", "tab_x", strings.Repeat("a", 65)} {
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
			t.Fatal("start")
			return agentlaunch.Result{}, nil
		}, time.Now, herdrWith())
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--label", label, "--claude-bin", exe, "--herdr-bin", exe})
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "--label") || !strings.Contains(err.Error(), agentregister.NamePattern.String()) {
			t.Fatalf("label %q: %v", label, err)
		}
	}
}

func TestAgentAssignmentRefusesANameALiveAgentHolds(t *testing.T) {
	root := createAssignmentWorkspace(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	store, err := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now}.store()
	if err != nil {
		t.Fatal(err)
	}
	live := agentRecordForTest(root)
	live.Name = "tab-x"
	gone := agentRecordForTest(root)
	gone.Actor, gone.Name = "claude:s-gone", "assignment-7"
	for _, r := range []agentregister.Record{live, gone} {
		if _, err = store.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	// An unreadable post does not stop the start.
	state, _ := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if err = os.WriteFile(filepath.Join(state, "agents", "claude_broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	herdr := herdrWith(herdrAgent("claude", "s-live", "w1:p1", "w1:t1", root))
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		t.Fatal("start")
		return agentlaunch.Result{}, nil
	}, time.Now, herdr)
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--label", "TAB-X", "--claude-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "tab-x") || !strings.Contains(err.Error(), "w1:p1") || !strings.Contains(err.Error(), "choose another --label or close that tab") {
		t.Fatalf("live name: %v", err)
	}
	// The gone post's name is free.
	called := false
	command = newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		called = true
		return agentlaunch.Result{State: "agent_observed"}, nil
	}, time.Now, herdr)
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err != nil || !called {
		t.Fatalf("gone name: %v %v", called, err)
	}
}

func TestAgentAssignmentRefusesWhenHerdrCannotListAgents(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	offline := func(string) agentHerdr { return &fakeAgentHerdr{listErr: errors.New("Herdr offline")} }
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		t.Fatal("start")
		return agentlaunch.Result{}, nil
	}, time.Now, offline)
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "Herdr offline") || !strings.Contains(err.Error(), "assignment-7") {
		t.Fatalf("Herdr offline: %v", err)
	}
}

func TestAgentAssignmentRefusesTheDefaultNameALiveAgentHolds(t *testing.T) {
	root := createAssignmentWorkspace(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	store, err := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now}.store()
	if err != nil {
		t.Fatal(err)
	}
	live := agentRecordForTest(root)
	live.Name = "assignment-7"
	if _, err = store.Put(live); err != nil {
		t.Fatal(err)
	}
	command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		t.Fatal("start")
		return agentlaunch.Result{}, nil
	}, time.Now, herdrWith(herdrAgent("claude", "s-live", "w1:p1", "w1:t1", root)))
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "a", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "agent_running: assignment-7 in w1:p1") {
		t.Fatalf("live default name: %v", err)
	}
}

func TestAgentAssignmentGivesTheAgentTheFirstPlanOfTheAssignment(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	addAgentPlan(t, root, "a")
	addAgentPlan(t, root, "b")
	for _, refs := range [][]string{
		{"backlog:20261208-ddb72c6e", "PLAN-1/impl", "PLAN-1"},
		{"b:PLAN-1", "PLAN-1"},
		{"PLAN-1/impl", "PLAN-352 c3"},
		nil,
		{"PLAN-9", "b:PLAN-1"},
	} {
		args := []string{"add", "--project", "a", "--title", "T", "--repo", "a-app"}
		for _, ref := range refs {
			args = append(args, "--ref", ref)
		}
		if _, err := runAssignment(t, root, "x", args...); err != nil {
			t.Fatal(err)
		}
	}
	project, err := resolveAssignmentProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	assignments, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(assignments, "ASSIGNMENT-6.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id, plan string
		warned   bool
	}{
		{"ASSIGNMENT-1", "a:PLAN-1", false},
		{"ASSIGNMENT-2", "b:PLAN-1", false},
		{"ASSIGNMENT-3", "", false},
		{"ASSIGNMENT-4", "", false},
		{"ASSIGNMENT-5", "", true},
		{"ASSIGNMENT-6", "", true},
		{"ASSIGNMENT-99", "", true},
	} {
		var env []string
		starts := 0
		command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
			starts++
			env = in.Env
			return agentlaunch.Result{State: "agent_observed"}, nil
		}, time.Now, herdrWith())
		var stderr bytes.Buffer
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&stderr)
		command.SetArgs([]string{c.id, "--project", "a", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
		if err := command.Execute(); err != nil || starts != 1 {
			t.Fatalf("%s: %d starts, %v", c.id, starts, err)
		}
		r := readStartRecord(t, env)
		var plan string
		if r.Plan != nil {
			plan = r.Plan.String()
		}
		if plan != c.plan {
			t.Fatalf("%s: start plan %q, want %q", c.id, plan, c.plan)
		}
		if warnings := strings.Count(stderr.String(), "Warning: "+c.id+" gives the agent no plan"); (warnings == 1) != c.warned || warnings > 1 {
			t.Fatalf("%s: stderr %q", c.id, stderr.String())
		}
	}
}

func TestRelativeExecutableUsesCallerDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	executable := filepath.Join(dir, "agent.exe")
	if err := os.WriteFile(executable, nil, 0700); err != nil {
		t.Fatal(err)
	}
	getwd := workspace.SystemDependenciesAt(dir).Files.Getwd
	if path, err := absoluteExecutable(getwd, "./agent.exe"); err != nil || path != executable {
		t.Fatalf("executable = %q, %v; want %q", path, err, executable)
	}
	// LookPath checks every path component before returning a clean name.
	for _, name := range []string{"./agent.exe/", "missing/../agent.exe"} {
		if _, err := absoluteExecutable(getwd, name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
}

// removalSeconds is the measured time in the line after removed temp dirs.
var removalSeconds = regexp.MustCompile(`in [0-9.]+s\n`)

func assignmentTestStartRecord(cwd string) agentregister.Record {
	return agentregister.Record{Name: "assignment-7", Role: "delegate", Project: "a", Cwd: cwd, Provider: "claude"}
}

func readStartRecord(t *testing.T, env []string) agentregister.Record {
	t.Helper()
	var record agentregister.Record
	for _, entry := range env {
		if raw, ok := strings.CutPrefix(entry, agentregister.StartRecordEnv+"="); ok {
			if err := json.Unmarshal([]byte(raw), &record); err != nil {
				t.Fatal(err)
			}
			return record
		}
	}
	t.Fatalf("no start record in %q", env)
	return record
}

// shownStartedAgent is started_agent of ASSIGNMENT-1 in Project a as show
// gives it in JSON, compacted, or "" when show leaves it out.
func shownStartedAgent(t *testing.T, cwd string) string {
	t.Helper()
	out, err := runAssignment(t, cwd, "", "show", "ASSIGNMENT-1", "--project", "a", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var shown struct {
		Lifecycle map[string]json.RawMessage `json:"lifecycle"`
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatal(err)
	}
	return compactJSON(t, shown.Lifecycle["started_agent"])
}

func compactJSON(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	if raw == nil {
		return ""
	}
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestAgentAssignmentWritesTheStartedAgentOnTheAssignment(t *testing.T) {
	_, cwd, _, _ := startAssignmentBy(t, nil, "", "child", "a-plan")
	want := `{"name":"my-delegate","project":"a","actor":"codex:child","by":"a-plan"}`
	if got := shownStartedAgent(t, cwd); got != want {
		t.Fatalf("started_agent %s, want %s", got, want)
	}
	text, err := runAssignment(t, cwd, "", "show", "ASSIGNMENT-1", "--project", "a")
	if err != nil || !strings.Contains(text, "\nstarted_agent: my-delegate actor codex:child project a by a-plan\n") {
		t.Fatalf("show text %q: %v", text, err)
	}
}

func TestAgentAssignmentWritesTheStartedAgentWhenTheDelegateSaysHello(t *testing.T) {
	_, cwd, herdr, env := startAssignment(t, nil, "", "")
	if got := shownStartedAgent(t, cwd); got != "" {
		t.Fatalf("started_agent before hello: %s", got)
	}
	for _, v := range env {
		if name, value, _ := strings.Cut(v, "="); strings.HasPrefix(name, "PLY_") {
			t.Setenv(name, value)
		}
	}
	t.Setenv("CODEX_THREAD_ID", "child")
	agentHelloJSON(t, herdr, cwd, "--name", "my-delegate", "--role", "delegate", "--project", "a", "--repo", "a-app")
	want := `{"name":"my-delegate","project":"a","actor":"codex:child"}`
	if got := shownStartedAgent(t, cwd); got != want {
		t.Fatalf("started_agent after hello %s, want %s", got, want)
	}
	text, err := runAssignment(t, cwd, "", "show", "ASSIGNMENT-1", "--project", "a")
	if err != nil || !strings.Contains(text, "\nstarted_agent: my-delegate actor codex:child project a\n") {
		t.Fatalf("show text %q: %v", text, err)
	}
}

func TestTheStartedAgentStaysOnADoneArchivedAssignment(t *testing.T) {
	_, cwd, _, _ := startAssignmentBy(t, nil, "", "child", "a-plan")
	out, err := runAssignment(t, cwd, "", "take", "ASSIGNMENT-1", "--project", "a", "--revision", "0", "--as", "codex:child", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var taken struct {
		Lifecycle struct {
			Holder struct{ Claim string } `json:"holder"`
		} `json:"lifecycle"`
	}
	if err := json.Unmarshal([]byte(out), &taken); err != nil {
		t.Fatal(err)
	}
	if _, err := runAssignment(t, cwd, "", "done", "ASSIGNMENT-1", "--project", "a", "--claim", taken.Lifecycle.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	want := `{"name":"my-delegate","project":"a","actor":"codex:child","by":"a-plan"}`
	if got := shownStartedAgent(t, cwd); got != want {
		t.Fatalf("started_agent of the done Assignment %s, want %s", got, want)
	}
	out, err = runAssignment(t, cwd, "", "list", "--project", "a", "--view", "archive", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed.Items) != 1 {
		t.Fatalf("archive %s: %v", out, err)
	}
	if got := compactJSON(t, listed.Items[0]["started_agent"]); got != want {
		t.Fatalf("archived started_agent %s, want %s", got, want)
	}
	text, err := runAssignment(t, cwd, "", "list", "--project", "a", "--view", "archive")
	if err != nil || !strings.Contains(text, " started_agent:my-delegate T\n") {
		t.Fatalf("archive text %q: %v", text, err)
	}
}

func TestAssignmentListFromIncludesTheAssignmentsTheAgentStartedAnAgentFor(t *testing.T) {
	_, cwd, _, _ := startAssignmentBy(t, nil, "", "child", "a-plan")
	if _, err := runAssignment(t, cwd, "x", "add", "--project", "b", "--title", "T", "--repo", "b-app"); err != nil {
		t.Fatal(err)
	}
	for _, view := range []string{"available", "all"} {
		out, err := runAssignment(t, cwd, "", "list", "--project", "a", "--project", "b", "--view", view, "--from", "a-plan", "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		var listed struct {
			Items []struct {
				ProjectID string `json:"project_id"`
				ID        string `json:"id"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(out), &listed); err != nil || len(listed.Items) != 1 || listed.Items[0].ProjectID != "a" || listed.Items[0].ID != "ASSIGNMENT-1" {
			t.Fatalf("view %s from a-plan: %s %v", view, out, err)
		}
	}
	if out, err := runAssignment(t, cwd, "", "list", "--project", "a", "--from", "someone-else", "--format", "json"); err != nil || strings.Contains(out, "ASSIGNMENT-1") {
		t.Fatalf("from someone-else: %s %v", out, err)
	}
}

func TestAgentAssignmentLogsAStartThatWasSentAlsoWhenTheAgentWasNotObserved(t *testing.T) {
	for state, logged := range map[string]int{"tab_created": 0, "command_submitted": 1, "submission_unknown": 1} {
		t.Run(state, func(t *testing.T) {
			root := createAssignmentWorkspace(t)
			registerSession(t, "", "starter")
			addAgentPlan(t, root, "a")
			if _, err := runAssignment(t, root, "x", "add", "--project", "a", "--title", "T", "--repo", "a-app", "--ref", "PLAN-1"); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			command := newAgentAssignmentCommand(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
				return agentlaunch.Result{State: state, Agent: "codex", Pane: "w1:p2"}, errors.New("the agent was not observed")
			}, func() time.Time { return registerNow }, func(string) agentHerdr { return &fakeAgentHerdr{} })
			command.SetOut(&bytes.Buffer{})
			command.SetErr(&bytes.Buffer{})
			command.SilenceUsage, command.SilenceErrors = true, true
			command.SetArgs([]string{"ASSIGNMENT-1", "--project", "a", "--cwd", filepath.Join(root, "a/app"), "--herdr-workspace", "w1", "--provider", "codex", "--codex-bin", exe, "--herdr-bin", exe})
			if err := command.Execute(); err == nil {
				t.Fatal("the failed start gave no error")
			}
			_, dir, err := agentChoiceDir(workspace.SystemDependenciesAt(filepath.Join(root, "a", "app")), "a")
			if err != nil {
				t.Fatal(err)
			}
			entries, _, err := agentchoice.Read(dir, "")
			starts := 0
			for _, entry := range entries {
				if entry.Event == agentchoice.EventAssignmentStart && entry.Target == "ASSIGNMENT-1" {
					starts++
				}
			}
			if err != nil || starts != logged {
				t.Fatalf("%d assignment starts in the log, want %d (%v)", starts, logged, err)
			}
		})
	}
}
