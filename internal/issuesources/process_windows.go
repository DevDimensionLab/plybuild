package issuesources

import "os/exec"

func prepareSourceProcess(*exec.Cmd) {}

func killSourceProcess(command *exec.Cmd) {
	_ = command.Process.Kill()
}
