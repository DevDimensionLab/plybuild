//go:build !windows

package loop

import (
	"os/exec"
	"syscall"
)

type processGroup struct{ pid int }

func startProcess(command *exec.Cmd) (processGroup, error) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return processGroup{}, err
	}
	return processGroup{pid: command.Process.Pid}, nil
}

func (group processGroup) kill() { _ = syscall.Kill(-group.pid, syscall.SIGKILL) }
func (processGroup) close()      {}

func processGroupGone(run Run) bool {
	return run.processGroup > 1 && syscall.Kill(-run.processGroup, 0) == syscall.ESRCH
}
