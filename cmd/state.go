package cmd

import (
	"os"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/procenv"
)

// stateDirectory resolves the caller's state root when a command runs.
type stateDirectory func() (string, error)

func systemStateDirectory() (string, error) {
	return procenv.StateRoot(os.Getenv, os.UserHomeDir, false)
}

func systemAbsoluteStateDirectory() (string, error) {
	return procenv.StateRoot(os.Getenv, os.UserHomeDir, true)
}

func (root stateDirectory) plyDir() (string, error) {
	dir, err := root()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ply"), nil
}
