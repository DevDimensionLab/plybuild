package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const outputLimit = 4 * 1024 * 1024

// RunIDEnv carries the ID of the run to the job's agent.
const RunIDEnv = "PLY_LOOP_RUN_ID"

func (s Store) callAgent(ctx context.Context, job Job, prompt *os.File, run *Run, lastAt, epic string) (string, *int, *Error) {
	var args []string
	var outputPath string
	switch job.Provider {
	case "claude":
		args = []string{"-p", "--output-format", "json"}
		if job.Model != nil {
			args = append(args, "--model", *job.Model)
		}
		args = append(args, job.ProviderArgs...)
	case "codex":
		args = []string{"exec"}
		if job.Model != nil {
			args = append(args, "-m", *job.Model)
		}
		outputPath = s.codexOutput(run.ID)
		if err := os.MkdirAll(filepath.Dir(outputPath), 0o700); err != nil {
			return "", nil, fail("agent_failed", "cannot prepare Codex output directory")
		}
		// The path is unique to this run and Codex may never create it.
		defer func() { _ = os.Remove(outputPath) }()
		args = append(args, job.ProviderArgs...)
		args = append(args, "-o", outputPath, "-")
	}

	command := exec.Command(job.Provider, args...)
	command.Dir, command.Stdin = job.CWD, prompt
	command.Env = append(jobEnviron(command), RunIDEnv+"="+run.ID, "PLY_LOOP_LAST_OK_AT="+lastAt)
	if epic != "" {
		command.Env = append(command.Env, "PLY_LOOP_EPIC="+epic)
	}
	// Codex's answer comes from its last-message file.
	stream := discardOutput
	if job.Provider == "claude" {
		stream = agentStdout
	}
	stdout, exit, err := s.runProcess(ctx, run, command, stream)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "", exit, fail(string(Timeout), "agent exceeded max_duration")
	case errors.Is(err, context.Canceled):
		return "", exit, fail(string(Interrupted), "run was canceled")
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return "", exit, fail(string(AgentMissing), job.Provider+" was not found")
	}

	message, valid := agentMessage(stdout, outputPath)
	if err != nil {
		return message, exit, fail("agent_failed", "agent did not exit successfully")
	}
	if !valid {
		return "", exit, fail("result_invalid", "cannot read the agent's answer")
	}
	return message, exit, nil
}

// Loop jobs run outside the Herdr pane that started the loop.
func jobEnviron(command *exec.Cmd) []string {
	return slices.DeleteFunc(command.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "PLY_AGENT_START_RECORD", "PLY_AGENT_STARTED_BY":
			return true
		}
		return strings.HasPrefix(name, "HERDR_")
	})
}

func agentMessage(stdout []byte, outputPath string) (string, bool) {
	if outputPath != "" {
		file, err := os.Open(outputPath)
		if err != nil {
			return "", false
		}
		defer func() { _ = file.Close() }() // The file was opened for reading.
		body, err := io.ReadAll(io.LimitReader(file, outputLimit+1))
		return string(body), err == nil && len(body) <= outputLimit
	}
	if len(stdout) > outputLimit {
		return "", false
	}
	var answer struct {
		Result *string `json:"result"`
	}
	if err := json.Unmarshal(stdout, &answer); err != nil || answer.Result == nil {
		return "", false
	}
	return *answer.Result, true
}

type outputStream int

const (
	discardOutput outputStream = iota
	agentStdout
	commandStderr
)

// runProcess waits for the process and any inherited output pipes, under
// the same deadline. Closing the reader also unblocks the waiter on timeout.
func (s Store) runProcess(ctx context.Context, run *Run, command *exec.Cmd, stream outputStream) ([]byte, *int, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, errors.Join(err, context.Cause(ctx))
	}
	var pipe io.ReadCloser
	var err error
	switch stream {
	case agentStdout:
		pipe, err = command.StdoutPipe()
	case commandStderr:
		pipe, err = command.StderrPipe()
	}
	if err != nil {
		return nil, nil, err
	}
	if pipe != nil {
		defer func() { _ = pipe.Close() }() // Wait closes the pipe on exit. Also close it if Start fails.
	}

	group, err := startProcess(command)
	if err != nil {
		return nil, nil, err
	}
	defer group.close()
	run.processGroup = command.Process.Pid
	if err := s.writeRun(*run); err != nil {
		group.kill()
		_ = command.Wait()
		return nil, nil, err
	}

	var output bytes.Buffer
	var tail stderrTail
	var processErr error
	done := make(chan struct{})
	go func() {
		var readErr error
		switch stream {
		case commandStderr:
			_, readErr = io.Copy(&tail, pipe)
		case agentStdout:
			_, readErr = io.CopyN(&output, pipe, outputLimit+1)
			if readErr == nil {
				// Keep draining so a verbose provider can still finish.
				_, readErr = io.Copy(io.Discard, pipe)
			} else if errors.Is(readErr, io.EOF) {
				readErr = nil
			}
		}
		processErr = errors.Join(readErr, command.Wait())
		close(done)
	}()

	select {
	case <-done:
		err = processErr
	case <-ctx.Done():
		group.kill()
		if pipe != nil {
			_ = pipe.Close()
		}
		<-done // Reap the process. Report the cancellation that caused its exit.
		err = errors.Join(ctx.Err(), context.Cause(ctx))
	}
	exit := command.ProcessState.ExitCode()
	if stream == commandStderr {
		return tail, &exit, err
	}
	return output.Bytes(), &exit, err
}
