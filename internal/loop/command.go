package loop

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// WithPlyCommand binds command jobs to the workspace that registered the Project.
func (s Store) WithPlyCommand(workspaceRoot string, executable func() (string, error)) Store {
	s.workspaceRoot = workspaceRoot
	s.executable = executable
	return s
}

func (s Store) runPly(ctx context.Context, run *Run, job Job) {
	if !filepath.IsAbs(s.workspaceRoot) || s.executable == nil {
		run.Error = fail("command_failed", "ply job requires its workspace root and executable")
		return
	}
	path, err := s.executable()
	if err != nil {
		run.Error = fail("command_failed", err.Error())
		return
	}
	duration, _ := time.ParseDuration(job.MaxDuration)
	deadline, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	result := s.commandResult(run.ID)
	if err := os.MkdirAll(filepath.Dir(result), 0o700); err != nil {
		run.Error = fail("command_failed", "cannot prepare the directory of the result file")
		return
	}
	// The receipt is optional and its path is unique to this run.
	defer func() { _ = os.Remove(result) }()
	command := exec.Command(path, job.Args...)
	command.Dir = s.workspaceRoot
	command.Env = append(jobEnviron(command), RunIDEnv+"="+run.ID, ResultEnv+"="+result)
	stderr, exit, err := s.runProcess(deadline, run, command, commandStderr)
	run.ExitCode = exit
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		run.Error = fail(string(Timeout), "command exceeded max_duration")
	case errors.Is(err, context.Canceled):
		run.Error = fail(string(Interrupted), "run was canceled")
	case err != nil:
		_, last := splitReceipt(strings.ToValidUTF8(string(stderr), "�"))
		if last == "" {
			last = err.Error()
		}
		run.Error = fail("command_failed", truncateRunes(last, 500))
	default:
		run.Result, run.Error = s.commandReceipt(result)
	}
}

// ResultEnv names the file a ply job's command writes its PlyLoopResult@1
// receipt to. Ply reads it after a successful run and then removes it.
const ResultEnv = "PLY_LOOP_RESULT"

// receiptFileLimit bounds the receipt file of a ply job's command.
const receiptFileLimit = 64 * 1024

func (s Store) commandResult(runID string) string {
	return filepath.Join(s.root, "tmp", runID+".result.json")
}

// commandReceipt reads the receipt a ply job's command wrote, as receipt
// reads a model job's. No file is no receipt: the run has result null.
func (s Store) commandReceipt(path string) (*Result, *Error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fail("result_invalid", "cannot read the receipt file")
	}
	defer func() { _ = file.Close() }() // The file was opened for reading.
	raw, err := io.ReadAll(io.LimitReader(file, receiptFileLimit+1))
	if err != nil {
		return nil, fail("result_invalid", "cannot read the receipt file")
	}
	if len(raw) > receiptFileLimit {
		return nil, fail("result_invalid", "the receipt file exceeds 64 KiB")
	}
	return s.receipt(string(raw))
}

// Keep enough stderr for a 500-character diagnostic even for a verbose command.
type stderrTail []byte

func (tail *stderrTail) Write(p []byte) (int, error) {
	const limit = 500 * utf8.UTFMax
	n := len(p)
	if n >= limit {
		*tail = append((*tail)[:0], p[n-limit:]...)
	} else {
		start := max(0, len(*tail)+n-limit)
		*tail = append((*tail)[start:], p...)
	}
	return n, nil
}
