//go:build !windows

package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// claudeUsageRequest is the only line sent: a get_usage control request. No
// user message is ever sent, so no turn or inference starts.
const claudeUsageRequest = `{"type":"control_request","request_id":"` + claudeUsageRequestID + `","request":{"subtype":"get_usage","skip_behaviors":true}}`

// claudeUsageExecutable finds Claude Code. Without it the error is
// ErrCLINotFound.
func claudeUsageExecutable(opts ClaudeUsageOptions) (string, error) {
	home := opts.Home
	if home == "" {
		home = homeDir()
	}
	return locateCLI("claude", opts.Executable, os.Getenv("PATH"), cliSearchDirs(home))
}

// readClaudeUsage runs one short-lived Claude Code, executable, in dir, asks
// get_usage and gives the model-scoped limits of its answer.
func readClaudeUsage(ctx context.Context, executable string, timeout time.Duration, dir string, now time.Time) ([]claudeModelLimit, error) {
	if timeout <= 0 {
		timeout = DefaultClaudeUsageTimeout
	}
	exchange, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.Command(executable, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--no-session-persistence", "--settings", `{"disableAllHooks":true}`)
	cmd.Dir = dir
	// Own process group, so cleanup reaches only this Claude Code and its children.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		// Without Start nothing closes the stdin pipe: close both its ends.
		_ = stdin.Close()
		_ = cmd.Stdin.(io.Closer).Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("claude start failed: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	lines := make(chan []byte)
	go readCodexLines(stdout, lines, exchange.Done())

	if _, err := io.WriteString(stdin, claudeUsageRequest+"\n"); err != nil {
		return nil, fmt.Errorf("%w: claude stdin closed", ErrInvalidResponse)
	}
	if err := stdin.Close(); err != nil {
		return nil, err
	}
	for {
		select {
		case <-exchange.Done():
			if ctx.Err() != nil {
				return nil, fmt.Errorf("claude get_usage: %w", ctx.Err())
			}
			return nil, ErrTimeout
		case line, ok := <-lines:
			if !ok {
				return nil, fmt.Errorf("%w: claude gave no get_usage answer", ErrInvalidResponse)
			}
			var message struct {
				Type     string `json:"type"`
				Response struct {
					Subtype   string          `json:"subtype"`
					RequestID string          `json:"request_id"`
					Response  json.RawMessage `json:"response"`
				} `json:"response"`
			}
			if json.Unmarshal(line, &message) != nil || message.Type != "control_response" || message.Response.RequestID != claudeUsageRequestID {
				continue
			}
			if message.Response.Subtype != "success" {
				return nil, fmt.Errorf("%w: claude get_usage subtype %q", ErrInvalidResponse, message.Response.Subtype)
			}
			return decodeClaudeUsage(message.Response.Response, now)
		}
	}
}
