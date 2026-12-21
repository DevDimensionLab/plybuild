package procenv

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestConfigRootPreservesRelativePathAndHomeError(t *testing.T) {
	t.Parallel()
	homeErr := errors.New("home unavailable")
	home := func() (string, error) { return "", homeErr }
	getenv := func(string) string { return "relative" }
	if root, err := ConfigRoot(getenv, home); root != "relative" || err != nil {
		t.Fatalf("relative config root = %q, %v", root, err)
	}
	getenv = func(key string) string {
		if key == "HOME" {
			return "relative-home"
		}
		return ""
	}
	if root, err := ConfigRoot(getenv, home); root != filepath.Join("relative-home", ".config") || err != nil {
		t.Fatalf("config under HOME = %q, %v", root, err)
	}

	if root, err := ConfigRoot(func(string) string { return "" }, home); root != ".config" || !errors.Is(err, homeErr) {
		t.Fatalf("fallback config root = %q, %v", root, err)
	}
}

func TestFolderTrustConfigUsesLastLaunchOverrideAndFallsBackToHome(t *testing.T) {
	t.Parallel()
	cwd, home := t.TempDir(), t.TempDir()
	getenv := func(string) string { return "process" }
	lookupHome := func() (string, error) { return home, nil }
	for _, tc := range []struct {
		provider string
		env      []string
		want     string
	}{
		{"claude", nil, filepath.Join(cwd, "process", ".claude.json")},
		{"codex", []string{"CODEX_HOME=first", "CODEX_HOME=second"}, filepath.Join(cwd, "second", "config.toml")},
		{"codex", []string{"CODEX_HOME="}, filepath.Join(home, ".codex", "config.toml")},
	} {
		got, err := FolderTrustConfig(getenv, lookupHome, tc.provider, cwd, tc.env)
		if got != tc.want || err != nil {
			t.Errorf("%s config = %q, %v, want %q", tc.provider, got, err, tc.want)
		}
	}
	homeErr := errors.New("home unavailable")
	if got, err := FolderTrustConfig(getenv, func() (string, error) { return "", homeErr }, "claude", cwd, []string{"CLAUDE_CONFIG_DIR="}); got != "" || !errors.Is(err, homeErr) {
		t.Fatalf("missing home config = %q, %v", got, err)
	}
}
