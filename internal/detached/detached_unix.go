//go:build !windows

package detached

import (
	"os/exec"
	"syscall"
)

func ownSession(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
