package loop

import (
	"context"
	"errors"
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
	command := exec.Command(path, job.Args...)
	command.Dir = s.workspaceRoot
	command.Env = append(jobEnviron(command), RunIDEnv+"="+run.ID)
	stderr, exit, err := runProcess(deadline, command, commandStderr)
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
	}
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
