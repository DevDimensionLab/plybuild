package quota

import (
	"os"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/procenv"
)

// State contains the state root for reports, reserves and preferences.
type State string

// SystemState keeps quota's historical relative fallback when home is unavailable.
func SystemState() State {
	root, _ := procenv.StateRoot(os.Getenv, func() (string, error) {
		return homeDir(), nil
	}, false)
	return State(root)
}

func (state State) path(name string) string {
	return filepath.Join(string(state), "ply", name)
}
