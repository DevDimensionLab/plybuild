//go:build !windows

package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

func execAgentHere(cwd, provider, model, effort, prompt, name string) error {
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
	// The new session must not inherit the caller's session identity.
	env := []string{}
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if key != "PLY_ACTOR" && key != "PLY_AGENT_STARTED_BY" && key != "CLAUDE_CODE_SESSION_ID" && key != "CODEX_THREAD_ID" {
			env = append(env, value)
		}
	}
	env = append(env, "PLY_ACTOR="+name, "PLY_AGENT_STARTED_BY=ply")
	err = syscall.Exec(path, agentHereArgs(provider, model, effort, prompt), env)
	if restore := os.Chdir(previous); restore != nil {
		return restore
	}
	return err
}
