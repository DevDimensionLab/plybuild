package cmd

import "fmt"

func (d agentRegisterDependencies) execAgentHere(cwd, provider, model, effort, prompt, name string, env []string) error {
	return fmt.Errorf("--here requires a Unix terminal")
}
