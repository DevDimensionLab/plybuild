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
	"time"
)

type Request struct {
	// Agent is the Herdr agent identity the started executable must report.
	Agent, Herdr, Executable, Cwd, Workspace, Label, InitialPrompt string
	// NewWorkspace, instead of Workspace, starts the agent in the root tab of
	// a new Herdr workspace with this label; the tab gets Label.
	NewWorkspace string
	// Args go to the executable before InitialPrompt.
	Args    []string
	Env     []string
	Timeout time.Duration
	// WaitForSession spends the remaining launch budget waiting for a session ID.
	WaitForSession bool
	// WaitForStatus, when set, spends the remaining launch budget waiting for
	// Herdr to show the agent with this status; Result.AgentStatus is that
	// status once Herdr showed it, before or after the session ID, and
	// otherwise the status Herdr showed last.
	WaitForStatus string
}
type Result struct {
	State         string `json:"state"`
	Pane          string `json:"pane,omitempty"`
	Tab           string `json:"tab,omitempty"`
	Terminal      string `json:"terminal,omitempty"`
	Agent         string `json:"agent,omitempty"`
	Session       string `json:"session,omitempty"`
	AgentStatus   string `json:"agent_status,omitempty"`
	EffectUnknown bool   `json:"effect_unknown"`
}
type runner func(context.Context, []string) (json.RawMessage, error)

const fishShell = "fish"

// closeTimeout bounds the close of an unused new workspace, which runs also
// when the launch budget is spent.
const closeTimeout = 5 * time.Second

// States of a launch, in the order it passes them.
const (
	stateNotStarted        = "not_started"
	stateTabCreateUnknown  = "tab_create_unknown"
	stateTabCreated        = "tab_created"
	stateSubmissionUnknown = "submission_unknown"
	stateCommandSubmitted  = "command_submitted"
	StateAgentObserved     = "agent_observed"
)

// CommandSubmitted reports whether the command with the prompt may have
// reached the tab: a launch that stopped before it was submitted has given
// the tab nothing.
func (r Result) CommandSubmitted() bool {
	return r.State == stateSubmissionUnknown || r.State == stateCommandSubmitted || r.State == StateAgentObserved
}

type pane struct {
	Pane      string `json:"pane_id"`
	Tab       string `json:"tab_id"`
	Terminal  string `json:"terminal_id"`
	Workspace string `json:"workspace_id"`
	Agent     string `json:"agent"`
	Status    string `json:"agent_status"`
	Cwd       string `json:"foreground_cwd"`
	Session   *struct {
		Agent string `json:"agent"`
		Kind  string `json:"kind"`
		Value string `json:"value"`
	} `json:"agent_session"`
}

func Start(ctx context.Context, in Request) (Result, error) {
	if os.Getenv("HERDR_ENV") != "1" {
		return Result{}, errors.New("launch requires a Herdr-managed caller")
	}
	return start(ctx, in)
}

func StartInWorkspace(ctx context.Context, in Request) (Result, error) {
	if in.Workspace == "" {
		return Result{}, errors.New("an existing Herdr workspace is required")
	}
	return start(ctx, in)
}

func start(ctx context.Context, in Request) (Result, error) {
	if !filepath.IsAbs(in.Herdr) {
		return Result{}, errors.New("Herdr executable must be absolute")
	}
	return launch(ctx, in, func(ctx context.Context, args []string) (json.RawMessage, error) { return call(ctx, in.Herdr, args) }, 200*time.Millisecond)
}
func validate(in Request) error {
	if in.Agent == "" || !filepath.IsAbs(in.Executable) || !filepath.IsAbs(in.Cwd) || (in.Workspace == "") == (in.NewWorkspace == "") || in.InitialPrompt == "" || in.Timeout <= 0 {
		return errors.New("agent, absolute executable/cwd, workspace or new workspace, prompt and positive timeout required")
	}
	for _, s := range append(append([]string{in.Agent, in.Executable, in.Cwd, in.Workspace, in.NewWorkspace, in.Label, in.InitialPrompt}, in.Args...), in.Env...) {
		if strings.ContainsAny(s, "\x00\r\n") {
			return errors.New("launch arguments must be single-line without NUL")
		}
	}
	for _, e := range in.Env {
		if !strings.Contains(e, "=") {
			return errors.New("environment must use KEY=VALUE")
		}
	}
	return nil
}
func launch(ctx context.Context, in Request, run runner, interval time.Duration) (r Result, err error) {
	r.State = stateNotStarted
	if err = validate(in); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, in.Timeout)
	defer cancel()
	args := []string{"tab", "create", "--workspace", in.Workspace, "--cwd", in.Cwd, "--label", in.Label, "--no-focus"}
	if in.NewWorkspace != "" {
		args = []string{"workspace", "create", "--cwd", in.Cwd, "--label", in.NewWorkspace, "--no-focus"}
	}
	for _, e := range in.Env {
		args = append(args, "--env", e)
	}
	r.State = stateTabCreateUnknown
	r.EffectUnknown = true
	raw, e := run(ctx, args)
	if e != nil {
		return r, e
	}
	var created struct {
		Root pane `json:"root_pane"`
	}
	if e = json.Unmarshal(raw, &created); e != nil {
		return r, e
	}
	p := created.Root
	r.Pane, r.Tab, r.Terminal = p.Pane, p.Tab, p.Terminal
	if p.Pane == "" || p.Tab == "" || p.Terminal == "" || p.Workspace == "" || in.NewWorkspace == "" && p.Workspace != in.Workspace {
		return r, errors.New("invalid created pane identity")
	}
	r.State = stateTabCreated
	r.EffectUnknown = false
	// The root tab of a new workspace gets the label tab create gives a tab.
	if in.NewWorkspace != "" {
		defer func() { closeUnused(ctx, run, p.Workspace, &r, &err) }()
		if _, e = run(ctx, []string{"tab", "rename", p.Tab, in.Label}); e != nil {
			return r, e
		}
	}
	shell, e := waitShell(ctx, p, run, interval)
	if e != nil {
		return r, e
	}
	command := launchCommand(in, shell)
	r.State = stateSubmissionUnknown
	r.EffectUnknown = true
	if _, e = run(ctx, []string{"pane", "run", p.Pane, command}); e != nil {
		return r, e
	}
	r.State = stateCommandSubmitted
	for {
		observed, e := readPane(ctx, p, run)
		if e == nil && observed.Agent != "" {
			if observed.Agent != in.Agent || observed.Cwd != in.Cwd {
				e = errors.New("unexpected agent or foreground directory")
			} else {
				r.Agent = observed.Agent
				// The status waited for stays once Herdr has shown it, also
				// when the session ID comes later.
				if in.WaitForStatus == "" || r.AgentStatus != in.WaitForStatus {
					r.AgentStatus = observed.Status
				}
				if s := observed.Session; s != nil && (!in.WaitForSession || (s.Agent == in.Agent && s.Kind == "id")) {
					r.Session = s.Value
				}
				r.State = StateAgentObserved
				r.EffectUnknown = false
				if (!in.WaitForSession || r.Session != "") && (in.WaitForStatus == "" || r.AgentStatus == in.WaitForStatus) {
					return r, nil
				}
			}
		}
		if e == nil {
			e = pause(ctx, interval)
		}
		if e != nil {
			if r.State == StateAgentObserved {
				return r, nil
			}
			return r, e
		}
	}
}

// closeUnused closes the workspace a launch created when it fails before the
// agent's command is sent, so nothing of it stays; a workspace that may hold
// the command, or that cannot be closed, stays with the result as it is.
func closeUnused(ctx context.Context, run runner, workspace string, r *Result, err *error) {
	if *err == nil || r.State != stateTabCreated {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	if _, e := run(ctx, []string{"workspace", "close", workspace}); e != nil {
		*err = errors.Join(*err, fmt.Errorf("close the new workspace %s: %w", workspace, e))
		return
	}
	*r = Result{State: stateNotStarted}
}

func readPane(ctx context.Context, expected pane, run runner) (pane, error) {
	raw, err := run(ctx, []string{"pane", "current", "--pane", expected.Pane})
	if err != nil {
		return pane{}, err
	}
	var result struct {
		Pane pane `json:"pane"`
	}
	if err = json.Unmarshal(raw, &result); err != nil {
		return pane{}, err
	}
	p := result.Pane
	if p.Pane != expected.Pane || p.Terminal != expected.Terminal || p.Tab != expected.Tab || p.Workspace != expected.Workspace {
		return p, errors.New("pane identity changed")
	}
	return p, nil
}
func waitShell(ctx context.Context, p pane, run runner, interval time.Duration) (string, error) {
	var previous string
	for {
		current, err := readPane(ctx, p, run)
		if err != nil {
			return "", err
		}
		if current.Agent != "" {
			return "", errors.New("created pane already contains an agent")
		}
		raw, err := run(ctx, []string{"pane", "process-info", "--pane", p.Pane})
		if err != nil {
			return "", err
		}
		shell, err := shellAvailable(raw, p.Pane)
		if err != nil {
			return "", err
		}
		if shell != "" && shell == previous {
			return shell, nil
		}
		previous = shell
		if err = pause(ctx, interval); err != nil {
			return "", err
		}
	}
}
func shellAvailable(raw json.RawMessage, id string) (string, error) {
	var result struct {
		Info struct {
			Pane      string `json:"pane_id"`
			PID       int    `json:"shell_pid"`
			Group     int    `json:"foreground_process_group_id"`
			Processes []struct {
				PID  int    `json:"pid"`
				Name string `json:"name"`
			} `json:"foreground_processes"`
		} `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", err
	}
	p := result.Info
	if p.Pane != id {
		return "", errors.New("process pane identity changed")
	}
	if p.PID == 0 || p.Group != p.PID || len(p.Processes) != 1 || p.Processes[0].PID != p.PID {
		return "", nil
	}
	shell := strings.TrimPrefix(filepath.Base(p.Processes[0].Name), "-")
	switch shell {
	case "sh", "bash", "zsh", fishShell:
		return shell, nil
	}
	return "", errors.New("pilot supports sh, bash, zsh and fish shell quoting only")
}
func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var fishEscapes = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func quote(s, shell string) string {
	if shell == fishShell {
		return "'" + fishEscapes.Replace(s) + "'"
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

type bounded struct {
	data     []byte
	overflow bool
}

func (b *bounded) Write(p []byte) (int, error) {
	n := len(p)
	remaining := (1 << 20) - len(b.data)
	if len(p) > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	b.data = append(b.data, p...)
	return n, nil
}
func call(ctx context.Context, binary string, args []string) (json.RawMessage, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.WaitDelay = time.Second
	var out, stderr bounded
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("herdr %s %s: %w; code: %s", args[0], args[1], err, diagnostic(stderr.data))
	}
	if out.overflow || stderr.overflow {
		return nil, errors.New("Herdr output exceeded limit")
	}
	if len(args) >= 2 && args[0] == "pane" && args[1] == "run" && strings.TrimSpace(string(out.data)) == "" {
		return json.RawMessage(`{}`), nil
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(out.data, &envelope); err != nil {
		return nil, errors.New("invalid Herdr JSON")
	}
	if len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		return nil, errors.New("Herdr returned an error")
	}
	if len(envelope.Result) == 0 || string(envelope.Result) == "null" {
		return nil, errors.New("missing Herdr result")
	}
	return envelope.Result, nil
}

func diagnostic(raw []byte) string {
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return "unavailable"
	}
	code := envelope.Error.Code
	if len(code) == 0 || len(code) > 64 || code[0] < 'a' || code[0] > 'z' {
		return "unavailable"
	}
	for _, c := range code {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return "unavailable"
		}
	}
	return code
}

func launchCommand(in Request, shell string) string {
	command := "cd -- " + quote(in.Cwd, shell) + " && exec " + quote(in.Executable, shell)
	for _, a := range in.Args {
		command += " " + quote(a, shell)
	}
	return command + " " + quote(in.InitialPrompt, shell)
}
