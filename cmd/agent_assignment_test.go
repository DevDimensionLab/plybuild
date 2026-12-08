package cmd

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
)

func TestAgentAssignmentBuildsPullPrompt(t *testing.T) {
	root := newAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	called := false
	command := newAgentAssignmentCommand(func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
		called = true
		if in.InitialPrompt != "/ply-assignment ASSIGNMENT-7 --project ply --workspace "+root || in.Agent != "claude" || in.Executable != exe || in.Workspace != "w7" || in.Label != "ASSIGNMENT-7" || in.Args != nil {
			t.Fatalf("%+v", in)
		}
		return agentlaunch.Result{State: "agent_observed", AgentStatus: "working"}, nil
	})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err = command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !called || !bytes.Contains(out.Bytes(), []byte("agent_observed")) {
		t.Fatal(out.String())
	}
}
func TestAgentAssignmentRefusesACallerOutsideAWorkspace(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	command := newAgentAssignmentCommand(func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		t.Fatal("start")
		return agentlaunch.Result{}, nil
	})
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "workspace") {
		t.Fatalf("caller outside a workspace: %v", err)
	}
}

func TestAgentAssignmentRejectsExtraInstruction(t *testing.T) {
	command := newAgentAssignmentCommand(func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
		t.Fatal("start")
		return agentlaunch.Result{}, nil
	})
	command.SetArgs([]string{"ASSIGNMENT-7", "extra", "--project", "ply", "--herdr-workspace", "w7"})
	if command.Execute() == nil {
		t.Fatal("extra argument accepted")
	}
}

func TestAgentAssignmentStartsCodexWithSkillMention(t *testing.T) {
	root := newAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(t.TempDir(), "codex")
	if err = os.WriteFile(codex, nil, 0700); err != nil {
		t.Fatal(err)
	}
	called := false
	command := newAgentAssignmentCommand(func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
		called = true
		if in.InitialPrompt != "$ply-assignment ASSIGNMENT-7 --project ply --workspace "+root || in.Agent != "codex" || in.Executable != codex || !slices.Equal(in.Args, []string{"--no-daemon"}) {
			t.Fatalf("%+v", in)
		}
		return agentlaunch.Result{State: "agent_observed", Agent: "codex"}, nil
	})
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--herdr-workspace", "w7", "--provider", "codex", "--claude-bin", exe, "--codex-bin", codex, "--herdr-bin", exe})
	if err = command.Execute(); err != nil {
		t.Fatal(err)
	}
	if !called || !bytes.Contains(out.Bytes(), []byte(`"agent":"codex"`)) {
		t.Fatal(out.String())
	}
}

func TestAgentAssignmentRejectsUnknownProviderBeforeLookup(t *testing.T) {
	for _, provider := range []string{"", "gemini", "Codex", "claude "} {
		command := newAgentAssignmentCommand(func(context.Context, agentlaunch.Request) (agentlaunch.Result, error) {
			t.Fatal("start")
			return agentlaunch.Result{}, nil
		})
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
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a/app")
	t.Setenv("HERDR_SOCKET_PATH", "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	run := func() string {
		t.Helper()
		command := newAgentAssignmentCommand(func(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
			got = append(got, in.Env)
			return agentlaunch.Result{State: "agent_observed", Terminal: "term-7"}, nil
		})
		var stderr bytes.Buffer
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&stderr)
		command.SetArgs([]string{"ASSIGNMENT-7", "--project", "ply", "--herdr-workspace", "w7", "--cwd", cwd, "--claude-bin", exe, "--herdr-bin", exe})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		return stderr.String()
	}
	if stderr := run(); len(got) != 1 || got[0] != nil || strings.Count(stderr, "Warning: ") != 2 || !strings.Contains(stderr, cwd) {
		t.Fatalf("no build dir ignored: env %q, stderr %q", got, stderr)
	}
	ignoreBuildDir(t, root)
	paneHerdr(t)
	tmp := filepath.Join(root, ".build", "tmp")
	// An Assignment start has no key: each start gets a temp dir of its own.
	seen := map[string]bool{}
	for start := 1; start <= 2; start++ {
		stderr := run()
		if len(got) != start+1 || len(got[start]) != 5 || stderr != "" {
			t.Fatalf("build dir ignored: env %q, stderr %q", got, stderr)
		}
		own := strings.TrimPrefix(got[start][0], "TMPDIR=")
		id := filepath.Base(own)
		want := []string{"TMPDIR=" + own, "GOTMPDIR=" + own, "GOCACHE=" + filepath.Join(cwd, ".build", "go-build"), "CLAUDE_CODE_TMPDIR=" + filepath.Join(cwd, ".build", "tmp"),
			"GIT_CEILING_DIRECTORIES=" + tmp + string(os.PathListSeparator) + filepath.Join(cwd, ".build", "tmp")}
		if filepath.Dir(own) != tmp || len(id) != 8 || seen[id] || !slices.Equal(got[start], want) {
			t.Fatalf("env %q; want %q", got[start], want)
		}
		seen[id] = true
		if info, err := os.Stat(own); err != nil || !info.IsDir() {
			t.Fatalf("temp dir: %v", err)
		}
		if raw, err := os.ReadFile(own + ".json"); err != nil || string(raw) != agentTempMarkerJSON("term-7", testHerdrSocket) {
			t.Fatalf("marker %s %v", raw, err)
		}
	}
}
