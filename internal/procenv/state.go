// Package procenv resolves paths from a caller's process environment.
package procenv

import "path/filepath"

// StateRoot returns XDG_STATE_HOME or the default below home. The absolute
// option makes a relative XDG_STATE_HOME use the default. On a home lookup
// error the fallback path is still returned for callers that accept it.
func StateRoot(getenv func(string) string, home func() (string, error), absolute bool) (string, error) {
	if root := getenv("XDG_STATE_HOME"); root != "" && (!absolute || filepath.IsAbs(root)) {
		return root, nil
	}
	dir, err := home()
	return filepath.Join(dir, ".local", "state"), err
}
