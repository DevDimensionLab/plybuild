package cmd

import "fmt"

func execAgentHere(cwd, provider, model, effort, prompt, name string) error {
	return fmt.Errorf("--here requires a Unix terminal")
}
