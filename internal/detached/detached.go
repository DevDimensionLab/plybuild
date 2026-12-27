// Package detached starts a process that outlives its starter. The process
// runs in a session of its own, so a signal to the starter's process group
// and the closing of its terminal do not reach it, and it has no input or
// output: nobody waits for it and nobody reads it. What it does must be read
// from what it writes itself.
package detached

import "os/exec"

// Start runs name with args from dir and returns when the process has
// started. The process inherits the environment.
func Start(dir, name string, args ...string) error {
	_, err := StartPID(dir, name, args...)
	return err
}

// StartPID also returns the process ID for a caller that monitors startup.
func StartPID(dir, name string, args ...string) (int, error) {
	command := exec.Command(name, args...)
	command.Dir = dir
	ownSession(command)
	if err := command.Start(); err != nil {
		return 0, err
	}
	return command.Process.Pid, command.Process.Release()
}
