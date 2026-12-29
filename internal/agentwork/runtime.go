package agentwork

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// HerdrRuntime uses supported agent list/get/prompt and public tab-list metadata.
// The adapter bounds time and bytes and never exports raw output or errors.
type HerdrRuntime struct {
	Executable string
	Timeout    time.Duration
	// Socket is the Herdr server to ask; empty asks the one of this process.
	Socket string
	// run replaces the Herdr process in tests; nil runs Executable.
	run func(ctx context.Context, stdout, stderr io.Writer, args ...string) error
}
type limitedOutput struct {
	data     []byte
	overflow bool
}

func (b *limitedOutput) Write(p []byte) (int, error) {
	n := len(p)
	left := (8 << 20) - len(b.data)
	if n > left {
		b.overflow = true
		p = p[:left]
	}
	b.data = append(b.data, p...)
	return n, nil
}
func (h HerdrRuntime) callBytes(args ...string) ([]byte, error) {
	limit := h.Timeout
	if limit <= 0 {
		limit = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	return h.runBytes(ctx, time.Second, false, args...)
}

func (h HerdrRuntime) callBytesContext(ctx context.Context, cleanup time.Duration, args ...string) ([]byte, error) {
	return h.runBytes(ctx, cleanup, true, args...)
}

func (h HerdrRuntime) runBytes(ctx context.Context, cleanup time.Duration, owned bool, args ...string) ([]byte, error) {
	var out, errout limitedOutput
	if e := h.start(ctx, cleanup, owned, &out, &errout, args...); e != nil || ctx.Err() != nil || out.overflow || errout.overflow {
		return nil, fmt.Errorf("herdr_source_unavailable")
	}
	return out.data, nil
}

func (h HerdrRuntime) start(ctx context.Context, cleanup time.Duration, owned bool, stdout, stderr io.Writer, args ...string) error {
	if h.run != nil {
		return h.run(ctx, stdout, stderr, args...)
	}
	c := exec.CommandContext(ctx, h.Executable, args...)
	if h.Socket != "" {
		c.Env = append(os.Environ(), "HERDR_SOCKET_PATH="+h.Socket)
	}
	c.WaitDelay = cleanup
	if owned {
		finish := configureMetadataProcess(c)
		defer finish()
	}
	c.Stdout, c.Stderr = stdout, stderr
	return c.Run()
}
func (h HerdrRuntime) call(args ...string) (json.RawMessage, error) {
	return result(h.callBytes(args...))
}

func (h HerdrRuntime) ServerSocket() (string, error) {
	data, err := h.callBytes("status", "server", "--json")
	if err != nil {
		return "", err
	}
	var status struct {
		Running bool   `json:"running"`
		Socket  string `json:"socket"`
	}
	if json.Unmarshal(data, &status) != nil || !status.Running || !filepath.IsAbs(status.Socket) {
		return "", errors.New("Herdr did not report a running server with a socket")
	}
	return status.Socket, nil
}

// result is the result of a Herdr answer, or why there is none.
func result(data []byte, e error) (json.RawMessage, error) {
	if e != nil {
		return nil, e
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if !json.Valid(data) || json.Unmarshal(data, &env) != nil || len(env.Result) == 0 || string(env.Result) == "null" || len(env.Error) > 0 && string(env.Error) != "null" {
		return nil, fmt.Errorf("herdr_response_invalid")
	}
	return env.Result, nil
}

type wireAgent struct {
	Provider      string `json:"agent"`
	Status        string `json:"agent_status"`
	Workspace     string `json:"workspace_id"`
	Tab           string `json:"tab_id"`
	Pane          string `json:"pane_id"`
	Terminal      string `json:"terminal_id"`
	Ready         *bool  `json:"interactive_ready"`
	LaunchPending bool   `json:"launch_pending"`
	ForegroundCwd string `json:"foreground_cwd"`
	Name          string `json:"name"`
	Session       *struct {
		Agent string `json:"agent"`
		Kind  string `json:"kind"`
		Value string `json:"value"`
	} `json:"agent_session"`
}

func (w wireAgent) observation() Observation {
	i := Identity{Provider: w.Provider, Workspace: w.Workspace, Tab: w.Tab, Pane: w.Pane, Terminal: w.Terminal}
	if w.Session != nil && w.Session.Agent == w.Provider && w.Session.Kind == "id" {
		i.Session = w.Session.Value
	}
	return Observation{Identity: i, Status: w.Status, Ready: w.Ready, LaunchPending: w.LaunchPending, ForegroundCwd: w.ForegroundCwd, Name: w.Name}
}
func (h HerdrRuntime) List() ([]Observation, error) {
	raw, e := h.call("agent", "list")
	if e != nil {
		return nil, e
	}
	var v struct {
		Agents *[]wireAgent `json:"agents"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Agents == nil {
		return nil, fmt.Errorf("herdr_list_invalid")
	}
	o := []Observation{}
	for _, a := range *v.Agents {
		o = append(o, a.observation())
	}
	return o, nil
}
func (h HerdrRuntime) Get(i Identity) (Observation, error) {
	return decodeAgent(h.call("agent", "get", i.Pane))
}

func decodeAgent(raw json.RawMessage, e error) (Observation, error) {
	if e != nil {
		return Observation{}, e
	}
	var v struct {
		Agent *wireAgent `json:"agent"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Agent == nil {
		return Observation{}, fmt.Errorf("herdr_agent_invalid")
	}
	return v.Agent.observation(), nil
}

// Wait delegates state matching and the optional millisecond timeout to Herdr.
func (h HerdrRuntime) Wait(ctx context.Context, i Identity, until []string, timeout *uint64) (Observation, error) {
	args := []string{"agent", "wait", i.Pane}
	for _, state := range until {
		args = append(args, "--until", state)
	}
	if timeout != nil {
		args = append(args, "--timeout", strconv.FormatUint(*timeout, 10))
	}
	var out, errout limitedOutput
	err := h.start(ctx, time.Second, false, &out, &errout, args...)
	if ctx.Err() != nil {
		return Observation{}, ctx.Err()
	}
	if err != nil || out.overflow || errout.overflow {
		var reply struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if !errout.overflow && json.Unmarshal(errout.data, &reply) == nil {
			switch reply.Error.Code {
			case "timeout":
				return Observation{}, errors.New("timed out waiting for agent state")
			case "agent_not_found":
				return Observation{}, errors.New("agent is gone")
			}
		}
		return Observation{}, errors.New("herdr_source_unavailable")
	}
	return decodeAgent(result(out.data, nil))
}

func (h HerdrRuntime) Prompt(i Identity, message string) error {
	raw, e := h.call("agent", "prompt", i.Pane, message)
	if e != nil {
		return e
	}
	var v struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Type != "agent_prompted" {
		return fmt.Errorf("herdr_ack_unknown")
	}
	return nil
}

// ErrAgentBlocked is Herdr's refusal to submit to a blocked agent; no input
// was sent.
var ErrAgentBlocked = errors.New("agent_blocked")

// promptWorkingTimeout bounds the wait for working after a submission. Herdr
// itself gives up after 5 s without an observed working or blocked state.
const promptWorkingTimeout = 10 * time.Second

// PaneText reads the last lines of a pane, with styles as SGR sequences when
// ansi is set. The text is the screen as it stands, not a Herdr envelope.
func (h HerdrRuntime) PaneText(pane string, lines int, ansi bool) (string, error) {
	args := []string{"pane", "read", pane, "--lines", strconv.Itoa(lines)}
	if ansi {
		args = append(args, "--ansi")
	}
	data, e := h.callBytes(args...)
	return string(data), e
}

// SendText writes literal text without submitting it.
func (h HerdrRuntime) SendText(pane, text string) error {
	_, err := h.callBytes("pane", "send-text", pane, text)
	return err
}

// SendKey sends one key to the pane.
func (h HerdrRuntime) SendKey(pane, key string) error {
	_, err := h.callBytes("pane", "send-keys", pane, key)
	return err
}

// PromptUntilWorking submits message to an agent that is not working and
// returns nil when Herdr then observed it working. ErrAgentBlocked means
// nothing was sent; after any other error the input may have been sent.
func (h HerdrRuntime) PromptUntilWorking(i Identity, message string) error {
	ctx, cancel := context.WithTimeout(context.Background(), promptWorkingTimeout+5*time.Second)
	defer cancel()
	var out, errout limitedOutput
	args := []string{"agent", "prompt", i.Pane, message, "--wait", "--until", "working", "--timeout", strconv.FormatInt(promptWorkingTimeout.Milliseconds(), 10)}
	if e := h.start(ctx, time.Second, false, &out, &errout, args...); e != nil || ctx.Err() != nil || out.overflow || errout.overflow {
		var refused struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if e != nil && json.Unmarshal(errout.data, &refused) == nil && refused.Error.Code == ErrAgentBlocked.Error() {
			return ErrAgentBlocked
		}
		return fmt.Errorf("herdr_source_unavailable")
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(out.data, &env) != nil || len(env.Result) == 0 || string(env.Result) == "null" || len(env.Error) > 0 && string(env.Error) != "null" {
		return fmt.Errorf("herdr_response_invalid")
	}
	return nil
}
