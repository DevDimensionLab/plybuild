package cmd

import (
	"os"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/procenv"
)

func systemPolicyStore() quota.PolicyStore {
	// The policy has historically used .config even when home is unavailable.
	root, _ := procenv.ConfigRoot(os.Getenv, os.UserHomeDir)
	return quota.PolicyStore(root)
}

type folderTrustConfig func(provider, cwd string, env []string) (string, error)

func systemFolderTrustConfig(provider, cwd string, env []string) (string, error) {
	return procenv.FolderTrustConfig(os.Getenv, os.UserHomeDir, provider, cwd, env)
}
