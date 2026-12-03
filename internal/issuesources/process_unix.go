//go:build !windows

package issuesources

import (
	"os/exec"
	"syscall"
)

func prepareSourceProcess(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func killSourceProcess(command *exec.Cmd) {
	_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
}
