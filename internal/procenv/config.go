package procenv

import (
	"fmt"
	"path/filepath"
	"strings"
)

// ConfigRoot returns XDG_CONFIG_HOME, or the default below HOME. It
// preserves a relative override and returns the fallback even on a home error.
func ConfigRoot(getenv func(string) string, home func() (string, error)) (string, error) {
	if root := getenv("XDG_CONFIG_HOME"); root != "" {
		return root, nil
	}
	if dir := getenv("HOME"); dir != "" {
		return filepath.Join(dir, ".config"), nil
	}
	dir, err := home()
	return filepath.Join(dir, ".config"), err
}

// FolderTrustConfig resolves the provider's configuration, using the last
// launch override of its config directory and resolving relative paths from cwd.
func FolderTrustConfig(getenv func(string) string, home func() (string, error), provider, cwd string, env []string) (string, error) {
	key, file, fallback := "CLAUDE_CONFIG_DIR", ".claude.json", ""
	switch provider {
	case "codex":
		key, file, fallback = "CODEX_HOME", "config.toml", ".codex"
	case "claude":
	default:
		return "", fmt.Errorf("unknown provider %q", provider)
	}
	dir := getenv(key)
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, key+"="); ok {
			dir = value
		}
	}
	if dir == "" {
		root, err := home()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(root, fallback)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return filepath.Join(dir, file), nil
}

// WorkspaceCeilingVariable bounds workspace discovery.
const WorkspaceCeilingVariable = "PLY_WORKSPACE_CEILING"

func WorkspaceCeiling(getenv func(string) string) string {
	return getenv(WorkspaceCeilingVariable)
}
