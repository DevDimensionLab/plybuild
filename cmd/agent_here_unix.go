//go:build !windows

package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func execAgentHere(cwd, provider, model, effort, prompt, name string, env []string) error {
	path, err := exec.LookPath(provider)
	if err != nil {
		return err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	previous, err := os.Getwd()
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
