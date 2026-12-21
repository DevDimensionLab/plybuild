//go:build !windows

package cmd

import (
	"os"
	"syscall"
)

func (d agentRegisterDependencies) execAgentHere(cwd, provider, model, effort, prompt, name string, env []string) error {
	path, err := absoluteExecutable(d.workspace.Files.Getwd, provider)
	if err != nil {
		return err
	}
	previous, err := d.workspace.Files.Getwd()
	if err != nil {
		return err
	}
	if err = os.Chdir(cwd); err != nil {
		return err
	}
	err = syscall.Exec(path, agentHereArgs(provider, model, effort, prompt), agentHereEnv(os.Environ(), name, env))
	if restore := os.Chdir(previous); restore != nil {
		return restore
	}
	return err
}
