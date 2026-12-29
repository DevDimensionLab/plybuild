package agentlaunch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/plybuild/ply-testkit/fakecmd"
)

func TestWorkingAndSingleSubmission(t *testing.T) {
	calls := 0
	polls := 0
	run := func(ctx context.Context, args []string) (json.RawMessage, error) {
		switch strings.Join(args[:2], " ") {
		case "tab create":
			return json.RawMessage(`{"root_pane":{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w1","terminal_id":"term2"}}`), nil
		case "pane process-info":
			return json.RawMessage(`{"process_info":{"pane_id":"w1:p2","shell_pid":42,"foreground_process_group_id":42,"foreground_processes":[{"pid":42,"name":"fish"}]}}`), nil
		case "pane run":
			calls++
			if !strings.HasPrefix(args[3], "cd -- '/work' && exec ") {
				t.Fatalf("cwd not established before agent start: %q", args[3])
			}
			if !strings.HasSuffix(args[3], `'hello \'$()\\'`) {
				t.Fatalf("unsafe command: %q", args)
			}
			return json.RawMessage(`{}`), nil
		case "pane current":
			polls++
			agent := ""
			if calls > 0 {
				agent = `,"agent":"claude","agent_status":"working","foreground_cwd":"/work"`
			}
			return json.RawMessage(`{"pane":{"pane_id":"w1:p2","tab_id":"w1:t2","workspace_id":"w1","terminal_id":"term2"` + agent + `}}`), nil
		}
		t.Fatalf("unexpected %v", args)
		return nil, nil
	}
	r, err := launch(context.Background(), Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", Workspace: "w1", InitialPrompt: `hello '$()\`, Timeout: time.Second}, run, time.Millisecond)
	if err != nil || r.State != "agent_observed" || r.Agent != "claude" || r.AgentStatus != "working" || calls != 1 || polls < 2 {
		t.Fatalf("%+v %v calls=%d", r, err, calls)
	}
}

// NewWorkspace starts the agent in the root tab of a new workspace with that
// label and gives the tab the launch's label, as a new tab gets it.
func TestNewWorkspaceStartsInItsRootTab(t *testing.T) {
	var effects []string
	submitted := false
	run := func(ctx context.Context, args []string) (json.RawMessage, error) {
		switch strings.Join(args[:2], " ") {
		case "workspace create", "tab rename":
			effects = append(effects, strings.Join(args, " "))
			if args[0] == "tab" {
				return json.RawMessage(`{"tab":{"tab_id":"w5:t1"}}`), nil
			}
			return json.RawMessage(`{"root_pane":{"pane_id":"w5:p1","tab_id":"w5:t1","workspace_id":"w5","terminal_id":"term5"}}`), nil
		case "pane process-info":
			return json.RawMessage(`{"process_info":{"pane_id":"w5:p1","shell_pid":42,"foreground_process_group_id":42,"foreground_processes":[{"pid":42,"name":"fish"}]}}`), nil
		case "pane run":
			submitted = true
			return json.RawMessage(`{}`), nil
		case "pane current":
			agent := ""
			if submitted {
				agent = `,"agent":"claude","agent_status":"working","foreground_cwd":"/work"`
			}
			return json.RawMessage(`{"pane":{"pane_id":"w5:p1","tab_id":"w5:t1","workspace_id":"w5","terminal_id":"term5"` + agent + `}}`), nil
		}
		t.Fatalf("unexpected %v", args)
		return nil, nil
	}
	r, err := launch(context.Background(), Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", NewWorkspace: "ply-publication-share", Label: "share x",
		Env: []string{"PLY_ACTOR=a"}, InitialPrompt: "hello", Timeout: time.Second}, run, time.Millisecond)
	want := []string{"workspace create --cwd /work --label ply-publication-share --no-focus --env PLY_ACTOR=a", "tab rename w5:t1 share x"}
	if err != nil || r.State != "agent_observed" || r.Pane != "w5:p1" || r.Tab != "w5:t1" || strings.Join(effects, "|") != strings.Join(want, "|") {
		t.Fatalf("%+v %v effects %q", r, err, effects)
	}
	for _, in := range []Request{
		{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", Workspace: "w1", NewWorkspace: "x", InitialPrompt: "hello", Timeout: time.Second},
		{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", InitialPrompt: "hello", Timeout: time.Second},
	} {
		if err := validate(in); err == nil {
			t.Errorf("validate(%+v) accepted", in)
		}
	}
}

// A workspace the launch created is closed again when the launch fails
// before the agent's command is sent; after an unknown submission it stays.
func TestNewWorkspaceIsClosedWhenNothingWasSent(t *testing.T) {
	for _, failure := range []string{"tab rename", "pane process-info", "pane run"} {
		t.Run(failure, func(t *testing.T) {
			var effects []string
			run := func(ctx context.Context, args []string) (json.RawMessage, error) {
				call := strings.Join(args[:2], " ")
				if call == failure {
					return nil, errors.New("herdr failed")
				}
				switch call {
				case "workspace create":
					effects = append(effects, call)
					return json.RawMessage(`{"root_pane":{"pane_id":"w5:p1","tab_id":"w5:t1","workspace_id":"w5","terminal_id":"term5"}}`), nil
				case "tab rename":
					return json.RawMessage(`{}`), nil
				case "workspace close":
					effects = append(effects, strings.Join(args, " "))
					return json.RawMessage(`{}`), nil
				case "pane process-info":
					return json.RawMessage(`{"process_info":{"pane_id":"w5:p1","shell_pid":42,"foreground_process_group_id":42,"foreground_processes":[{"pid":42,"name":"fish"}]}}`), nil
				case "pane current":
					return json.RawMessage(`{"pane":{"pane_id":"w5:p1","tab_id":"w5:t1","workspace_id":"w5","terminal_id":"term5"}}`), nil
				}
				t.Fatalf("unexpected %v", args)
				return nil, nil
			}
			r, err := launch(context.Background(), Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", NewWorkspace: "ply-publication-share", Label: "share x",
				InitialPrompt: "hello", Timeout: 50 * time.Millisecond}, run, time.Millisecond)
			if err == nil {
				t.Fatalf("launch succeeded: %+v", r)
			}
			if failure == "pane run" {
				if !r.EffectUnknown || r.Pane != "w5:p1" || strings.Join(effects, "|") != "workspace create" {
					t.Fatalf("%+v effects %q, want the workspace kept", r, effects)
				}
				return
			}
			if r.State != "not_started" || r.EffectUnknown || r.Pane != "" || strings.Join(effects, "|") != "workspace create|workspace close w5" {
				t.Fatalf("%+v effects %q, want the workspace closed", r, effects)
			}
		})
	}
}

func TestUnknownSendNotRetried(t *testing.T) {
	calls := 0
	run := func(ctx context.Context, args []string) (json.RawMessage, error) {
		switch strings.Join(args[:2], " ") {
		case "tab create":
			return json.RawMessage(`{"root_pane":{"pane_id":"p","tab_id":"t","workspace_id":"w","terminal_id":"term"}}`), nil
		case "pane current":
			return json.RawMessage(`{"pane":{"pane_id":"p","tab_id":"t","workspace_id":"w","terminal_id":"term"}}`), nil
		case "pane process-info":
			return json.RawMessage(`{"process_info":{"pane_id":"p","shell_pid":1,"foreground_process_group_id":1,"foreground_processes":[{"pid":1,"name":"bash"}]}}`), nil
		case "pane run":
			calls++
			return nil, errors.New("lost reply")
		}
		return nil, errors.New("unexpected")
	}
	r, err := launch(context.Background(), Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second}, run, time.Millisecond)
	if err == nil || !r.EffectUnknown || r.Terminal != "term" || calls != 1 {
		t.Fatalf("%+v %v %d", r, err, calls)
	}
}

func TestShellChecks(t *testing.T) {
	for _, tc := range []struct {
		body, shell string
		wantErr     bool
	}{
		{`{"pane_id":"p","shell_pid":1,"foreground_process_group_id":2,"foreground_processes":[{"pid":2,"name":"sleep"}]}`, "", false},
		{`{"pane_id":"p","shell_pid":1,"foreground_process_group_id":1,"foreground_processes":[{"pid":1,"name":"fish"}]}`, "fish", false},
		{`{"pane_id":"p","shell_pid":1,"foreground_process_group_id":1,"foreground_processes":[{"pid":1,"name":"csh"}]}`, "", true},
		{`{"pane_id":"other"}`, "", true},
		{`{"pane_id":"p","shell_pid":1,"foreground_process_group_id":1,"foreground_processes":[{"pid":1,"name":"-zsh"}]}`, "zsh", false},
	} {
		shell, err := shellAvailable(json.RawMessage(`{"process_info":`+tc.body+`}`), "p")
		if shell != tc.shell || (err != nil) != tc.wantErr {
			t.Fatalf("%s: %q %v", tc.body, shell, err)
		}
	}
}
func TestIdentityReplacement(t *testing.T) {
	_, err := readPane(context.Background(), pane{Pane: "p", Tab: "t", Terminal: "original", Workspace: "w"}, func(context.Context, []string) (json.RawMessage, error) {
		return json.RawMessage(`{"pane":{"pane_id":"p","tab_id":"t","terminal_id":"replacement","workspace_id":"w"}}`), nil
	})
	if err == nil {
		t.Fatal("replacement accepted")
	}
}
func TestInputRejectedBeforeEffect(t *testing.T) {
	for _, prompt := range []string{"", "a\nb", "a\x00b"} {
		_, err := launch(context.Background(), Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", Workspace: "w", InitialPrompt: prompt, Timeout: time.Second}, func(context.Context, []string) (json.RawMessage, error) { t.Fatal("side effect"); return nil, nil }, time.Millisecond)
		if err == nil {
			t.Fatal("invalid prompt accepted")
		}
	}
}

func TestShellWaitsForForegroundJob(t *testing.T) {
	reads := 0
	run := func(_ context.Context, args []string) (json.RawMessage, error) {
		if args[1] == "current" {
			return json.RawMessage(`{"pane":{"pane_id":"p","tab_id":"t","terminal_id":"term","workspace_id":"w"}}`), nil
		}
		reads++
		group := 2
		if reads > 2 {
			group = 1
		}
		return json.RawMessage(fmt.Sprintf(`{"process_info":{"pane_id":"p","shell_pid":1,"foreground_process_group_id":%d,"foreground_processes":[{"pid":1,"name":"zsh"}]}}`, group)), nil
	}
	shell, err := waitShell(context.Background(), pane{Pane: "p", Tab: "t", Terminal: "term", Workspace: "w"}, run, time.Millisecond)
	if err != nil || reads != 4 || shell != "zsh" {
		t.Fatalf("shell=%q reads=%d err=%v", shell, reads, err)
	}
}
func TestLaunchCommandRoundTrip(t *testing.T) {
	for _, shell := range []string{"sh", "fish"} {
		t.Run(shell, func(t *testing.T) {
			binary := "/bin/sh"
			var shellArgs []string
			if shell == "fish" {
				var err error
				binary, err = exec.LookPath("fish")
				if err != nil {
					t.Skipf("fish is required for the fish round-trip: %v", err)
				}
				shellArgs = []string{"--no-config"}
			}
			root := t.TempDir()
			target := filepath.Join(root, `target '\`)
			if err := os.Mkdir(target, 0700); err != nil {
				t.Fatal(err)
			}
			executable := filepath.Join(target, `fake '\\provider`)
			if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf '%s\\000' \"$@\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			in := Request{Cwd: target, Executable: executable,
				Args:          []string{"", "two words", "it's literal", `a\b`, `a\\b`, `ends\`},
				InitialPrompt: `literal $() ' " ` + "`printf wrong`" + ` \`,
			}
			cmd := exec.Command(binary, append(shellArgs, "-c", launchCommand(in, shell))...)
			cmd.Dir = root
			out, err := cmd.CombinedOutput()
			want := strings.Join(append(in.Args, in.InitialPrompt, ""), "\x00")
			if err != nil || string(out) != want {
				t.Fatalf("got %q (%v), want %q", out, err, want)
			}
		})
	}
}
func TestShellWaitDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	_, err := waitShell(ctx, pane{Pane: "p", Tab: "t", Terminal: "term", Workspace: "w"}, func(_ context.Context, args []string) (json.RawMessage, error) {
		if args[1] == "current" {
			return json.RawMessage(`{"pane":{"pane_id":"p","tab_id":"t","terminal_id":"term","workspace_id":"w"}}`), nil
		}
		return json.RawMessage(`{"process_info":{"pane_id":"p"}}`), nil
	}, time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestCallNeverLeaksHerdrErrorMessage(t *testing.T) {
	for _, raw := range []string{
		`{"error":{"code":"agent_pane_busy","message":"PRIVATE_PROMPT secret_env=PRIVATE_ENV"}}`,
		`PRIVATE_PROMPT secret_env=PRIVATE_ENV`,
		`{"error":{"code":"PRIVATE_PROMPT secret_env=PRIVATE_ENV"}}`,
	} {
		fake := fakecmd.New(t, fakecmd.Reply{Stderr: []byte(raw), ExitCode: 1})
		_, err := call(context.Background(), fake.Path(), []string{"agent", "prompt"})
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Fatalf("exit 1 not preserved: %v", err)
		}
		if strings.Contains(err.Error(), "PRIVATE_") {
			t.Fatalf("sensitive diagnostic: %v", err)
		}
		if strings.Contains(raw, `"agent_pane_busy"`) && !strings.Contains(err.Error(), "agent_pane_busy") {
			t.Fatalf("missing safe code: %v", err)
		}
	}
}

func TestStartInWorkspaceReachesHerdrFromOutsideAPane(t *testing.T) {
	t.Setenv("HERDR_ENV", "")
	herdr := fakecmd.New(t, fakecmd.Reply{ExitCode: 1})
	in := Request{Herdr: herdr.Path(), Agent: "claude", Executable: herdr.Path(), Cwd: t.TempDir(),
		Workspace: "w1", InitialPrompt: "read the message", Timeout: 30 * time.Second}
	if _, err := StartInWorkspace(context.Background(), in); err == nil {
		t.Fatal("the Herdr error was lost")
	}
	calls := herdr.Calls()
	if len(calls) != 1 || len(calls[0].Args) < 4 || strings.Join(calls[0].Args[:4], " ") != "tab create --workspace w1" {
		t.Fatalf("Herdr calls: %+v", calls)
	}
}

func TestCommandEstablishesCwdBeforeExecutable(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target ' space")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(root, "fake provider")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\npwd -P\n"), 0700); err != nil {
		t.Fatal(err)
	}
	in := Request{Cwd: target, Executable: executable, InitialPrompt: "no task"}
	command := exec.Command("/bin/sh", "-c", launchCommand(in, "sh"))
	command.Dir = root
	output, err := command.Output()
	if err != nil {
		t.Fatal(err)
	}
	physical, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(output)) != physical {
		t.Fatalf("wrong cwd: %q", output)
	}
	in.Cwd = filepath.Join(root, "absent")
	output, err = exec.Command("/bin/sh", "-c", launchCommand(in, "sh")).Output()
	if err == nil || len(output) != 0 {
		t.Fatalf("executable ran after cd failed: %q %v", output, err)
	}
}

func TestPaneRunAcceptsEmptySuccessOnlyForSubmission(t *testing.T) {
	success, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = call(context.Background(), success, []string{"pane", "run", "p", "command"}); err != nil {
		t.Fatalf("silent successful admission rejected: %v", err)
	}
	if _, err = call(context.Background(), success, []string{"pane", "current", "--pane", "p"}); err == nil {
		t.Fatal("empty read response accepted")
	}
	failure, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	_, err = call(context.Background(), failure, []string{"pane", "run", "p", "command"})
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("nonzero submission accepted: %v", err)
	}
}

func observedAgentRunner(agent string) runner {
	return func(_ context.Context, args []string) (json.RawMessage, error) {
		switch strings.Join(args[:2], " ") {
		case "tab create":
			return json.RawMessage(`{"root_pane":{"pane_id":"p","tab_id":"t","workspace_id":"w","terminal_id":"term"}}`), nil
		case "pane process-info":
			return json.RawMessage(`{"process_info":{"pane_id":"p","shell_pid":1,"foreground_process_group_id":1,"foreground_processes":[{"pid":1,"name":"zsh"}]}}`), nil
		case "pane run":
			agent = "," + agent
			return json.RawMessage(`{}`), nil
		case "pane current":
			observed := ""
			if strings.HasPrefix(agent, ",") {
				observed = `,"agent":"` + agent[1:] + `","agent_status":"working","foreground_cwd":"/work"`
			}
			return json.RawMessage(`{"pane":{"pane_id":"p","tab_id":"t","workspace_id":"w","terminal_id":"term"` + observed + `}}`), nil
		}
		return nil, errors.New("unexpected")
	}
}

func TestExpectedProviderAgentObserved(t *testing.T) {
	in := Request{Agent: "codex", Executable: "/bin/codex", Cwd: "/work", Workspace: "w", InitialPrompt: "$ply-assignment ASSIGNMENT-7", Timeout: time.Second}
	r, err := launch(context.Background(), in, observedAgentRunner("codex"), time.Millisecond)
	if err != nil || r.State != "agent_observed" || r.Agent != "codex" || r.AgentStatus != "working" || r.EffectUnknown {
		t.Fatalf("%+v %v", r, err)
	}
	r, err = launch(context.Background(), in, observedAgentRunner("claude"), time.Millisecond)
	if err == nil || r.State == "agent_observed" || r.Agent != "" {
		t.Fatalf("other provider accepted: %+v %v", r, err)
	}
}

func TestObservedAgentWaitsForItsSessionID(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				observed := observedAgentRunner(provider)
				polls := 0
				run := func(ctx context.Context, args []string) (json.RawMessage, error) {
					raw, err := observed(ctx, args)
					if err != nil || !strings.Contains(string(raw), `"agent":`) {
						return raw, err
					}
					polls++
					sessionAgent, kind := provider, "id"
					switch polls {
					case 1:
						return raw, nil
					case 2:
						kind = "path"
					case 3:
						sessionAgent = "other"
					}
					return json.RawMessage(fmt.Sprintf(`%s,"agent_session":{"agent":%q,"kind":%q,"value":"s1"}}}`, raw[:len(raw)-2], sessionAgent, kind)), nil
				}
				in := Request{Agent: provider, Executable: "/bin/" + provider, Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second, WaitForSession: true}
				r, err := launch(context.Background(), in, run, time.Millisecond)
				if err != nil || r.State != "agent_observed" || r.Session != "s1" || r.EffectUnknown || polls != 4 {
					t.Fatalf("%+v %v, %d observations", r, err, polls)
				}
			})
		})
	}
}

func TestObservedAgentWithoutSessionSucceedsWhenLaunchBudgetExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := Request{Agent: "codex", Executable: "/bin/codex", Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second, WaitForSession: true}
		started := time.Now()
		r, err := launch(context.Background(), in, observedAgentRunner("codex"), 200*time.Millisecond)
		if elapsed := time.Since(started); err != nil || r.State != "agent_observed" || r.Session != "" || r.EffectUnknown || elapsed != in.Timeout {
			t.Fatalf("%+v %v after %v", r, err, elapsed)
		}
	})
}

func TestObservedAgentWithoutSessionSucceedsWhenHerdrReadFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observed := observedAgentRunner("codex")
		polls := 0
		run := func(ctx context.Context, args []string) (json.RawMessage, error) {
			raw, err := observed(ctx, args)
			if strings.Contains(string(raw), `"agent":"codex"`) {
				polls++
				if polls == 2 {
					return nil, errors.New("Herdr read failed")
				}
			}
			return raw, err
		}
		in := Request{Agent: "codex", Executable: "/bin/codex", Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second, WaitForSession: true}
		r, err := launch(context.Background(), in, run, time.Millisecond)
		if err != nil || r.State != "agent_observed" || r.Session != "" || r.EffectUnknown || polls != 2 {
			t.Fatalf("%+v %v, %d observations", r, err, polls)
		}
	})
}

func TestMissingAgentRejectedBeforeEffect(t *testing.T) {
	_, err := launch(context.Background(), Request{Executable: "/bin/codex", Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second}, func(context.Context, []string) (json.RawMessage, error) { t.Fatal("side effect"); return nil, nil }, time.Millisecond)
	if err == nil {
		t.Fatal("missing agent identity accepted")
	}
}

func TestCommandPassesSkillMentionAsOneLiteralArgument(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "fake codex")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf '%s|' \"$#\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	prompt := "$ply-assignment ASSIGNMENT-7 --project ply"
	output, err := exec.Command("/bin/sh", "-c", launchCommand(Request{Cwd: root, Executable: executable, InitialPrompt: prompt}, "sh")).Output()
	if err != nil || string(output) != "1|"+prompt+"|" {
		t.Fatalf("%q %v", output, err)
	}
}

func TestCommandPassesArgsBeforeThePrompt(t *testing.T) {
	root := t.TempDir()
	executable := filepath.Join(root, "fake codex")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\nprintf '%s|' \"$#\" \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	output, err := exec.Command("/bin/sh", "-c", launchCommand(Request{Cwd: root, Executable: executable, Args: []string{"--no-daemon"}, InitialPrompt: "hello"}, "sh")).Output()
	if err != nil || string(output) != "2|--no-daemon|hello|" {
		t.Fatalf("%q %v", output, err)
	}
}

// The command with the prompt may have reached the tab from the moment it is
// submitted; a launch that failed before that has given the tab nothing.
func TestResultSaysWhetherTheCommandMayHaveReachedTheTab(t *testing.T) {
	for _, c := range []struct {
		fails     string
		submitted bool
	}{
		{"tab create", false},
		{"pane process-info", false},
		{"pane run", true},
		{"agent never observed", true},
		{"", true},
	} {
		t.Run(c.fails, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				observed := observedAgentRunner("claude")
				run := func(ctx context.Context, args []string) (json.RawMessage, error) {
					step := strings.Join(args[:2], " ")
					if step == c.fails {
						return nil, errors.New("herdr failed")
					}
					if step == "pane current" && c.fails == "agent never observed" {
						return json.RawMessage(`{"pane":{"pane_id":"p","tab_id":"t","workspace_id":"w","terminal_id":"term"}}`), nil
					}
					return observed(ctx, args)
				}
				in := Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second}
				r, err := launch(context.Background(), in, run, 200*time.Millisecond)
				if (err == nil) != (c.fails == "") || r.CommandSubmitted() != c.submitted {
					t.Fatalf("%+v, %v: submitted %v, want %v", r, err, r.CommandSubmitted(), c.submitted)
				}
			})
		})
	}
}

// WaitForStatus spends the launch budget until Herdr shows the agent with
// that status, and the result has the status Herdr last showed.
func TestObservedAgentWaitsForTheStatus(t *testing.T) {
	for _, c := range []struct {
		name        string
		idle, polls int
		status      string
		wholeBudget bool
	}{
		{"shown working after two idle reads", 2, 3, "working", false},
		{"never shown working", -1, 0, "idle", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				observed := observedAgentRunner("claude")
				polls := 0
				run := func(ctx context.Context, args []string) (json.RawMessage, error) {
					raw, err := observed(ctx, args)
					if err != nil || !strings.Contains(string(raw), `"agent":`) {
						return raw, err
					}
					polls++
					if c.idle < 0 || polls <= c.idle {
						raw = json.RawMessage(strings.Replace(string(raw), `"working"`, `"idle"`, 1))
					}
					return json.RawMessage(fmt.Sprintf(`%s,"agent_session":{"agent":"claude","kind":"id","value":"s1"}}}`, raw[:len(raw)-2])), nil
				}
				in := Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second, WaitForSession: true, WaitForStatus: "working"}
				started := time.Now()
				r, err := launch(context.Background(), in, run, time.Millisecond)
				elapsed := time.Since(started)
				if err != nil || r.State != "agent_observed" || r.Session != "s1" || r.AgentStatus != c.status || r.EffectUnknown ||
					(c.polls != 0 && polls != c.polls) || (elapsed == in.Timeout) != c.wholeBudget {
					t.Fatalf("%+v %v, %d observations after %v", r, err, polls, elapsed)
				}
			})
		})
	}
}

// A status Herdr showed before the session ID came counts: the start waits
// on for the ID and returns the status it waited for, also when Herdr shows
// another one by then.
func TestObservedAgentKeepsTheStatusItSawBeforeTheSessionID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observed := observedAgentRunner("claude")
		polls := 0
		run := func(ctx context.Context, args []string) (json.RawMessage, error) {
			raw, err := observed(ctx, args)
			if err != nil || !strings.Contains(string(raw), `"agent":`) {
				return raw, err
			}
			polls++
			if polls == 1 {
				return raw, nil // working, without a session ID
			}
			idle := strings.Replace(string(raw), `"working"`, `"idle"`, 1)
			return json.RawMessage(fmt.Sprintf(`%s,"agent_session":{"agent":"claude","kind":"id","value":"s1"}}}`, idle[:len(idle)-2])), nil
		}
		in := Request{Agent: "claude", Executable: "/bin/claude", Cwd: "/work", Workspace: "w", InitialPrompt: "hello", Timeout: time.Second, WaitForSession: true, WaitForStatus: "working"}
		r, err := launch(context.Background(), in, run, time.Millisecond)
		if err != nil || r.Session != "s1" || r.AgentStatus != "working" || polls != 2 {
			t.Fatalf("%+v %v, %d observations", r, err, polls)
		}
	})
}
