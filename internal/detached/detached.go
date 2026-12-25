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
	command := exec.Command(name, args...)
	command.Dir = dir
	ownSession(command)
	if err := command.Start(); err != nil {
		return err
	}
	return command.Process.Release()
}
