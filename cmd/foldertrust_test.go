package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/procenv"

	"github.com/pelletier/go-toml/v2"
)

// The launch must already have registered the requested directory when the
// provider receives control. Each fixture has a fresh provider configuration.
func checkLaunchTrust(t *testing.T, provider string, herdrDir ...string) (folderTrustConfig, func(string)) {
	t.Helper()
	dir := t.TempDir()
	name, initial := "config.toml", ""
	if provider == "claude" {
		name, initial = ".claude.json", "{}"
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	// The fake Herdr copies the file as it receives the agent start call.
	if len(herdrDir) > 0 {
		if err := os.Symlink(path, filepath.Join(herdrDir[0], "provider-config")); err != nil {
			t.Fatal(err)
		}
		path = filepath.Join(herdrDir[0], "config-at-start")
	}
	resolve := func(provider, cwd string, env []string) (string, error) {
		return procenv.FolderTrustConfig(func(string) string { return dir }, nil, provider, cwd, env)
	}
	return resolve, func(expected string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			Projects map[string]struct {
				Accepted bool   `json:"hasTrustDialogAccepted"`
				Level    string `toml:"trust_level"`
			}
		}
		if provider == "claude" {
			err = json.Unmarshal(data, &config)
			if err != nil || !config.Projects[expected].Accepted {
				t.Fatalf("Claude trust for %q: %s (%v)", expected, data, err)
			}
		} else {
			err = toml.Unmarshal(data, &config)
			if err != nil || config.Projects[expected].Level != "trusted" {
				t.Fatalf("Codex trust for %q: %s (%v)", expected, data, err)
			}
		}
	}
}

func TestFolderTrustReportsOneLinePerStart(t *testing.T) {
	t.Parallel()
	cwd := filepath.Join(t.TempDir(), "two\nlines")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	shown := strings.ReplaceAll(cwd, "\n", `\n`)
	resolve, _ := checkLaunchTrust(t, "claude")
	state := fixedStateDirectory(t.TempDir())
	config, err := resolve("claude", cwd, nil)
	if err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	for _, want := range []string{"folder trust: written " + shown + " (" + config + ")\n", "folder trust: present " + shown + "\n"} {
		ensureFolderTrust(t.Context(), &stderr, state, resolve, "claude", cwd, nil)
		if stderr.String() != want {
			t.Fatalf("stderr %q, want %q", stderr.String(), want)
		}
		stderr.Reset()
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	ensureFolderTrust(t.Context(), &stderr, state, resolve, "claude", cwd, nil)
	if got := stderr.String(); !strings.HasPrefix(got, "Warning: folder trust: ") || !strings.Contains(got, config) || strings.Count(got, "\n") != 1 {
		t.Fatalf("warning: %q", got)
	}
}

func TestFolderTrustWarningWithoutConfigPath(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"state", "provider"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			state := fixedStateDirectory(t.TempDir())
			want := errors.New("unknown provider \"other\"")
			if source == "state" {
				want = errors.New("home unavailable")
				state = func() (string, error) { return "", want }
			}
			var stderr strings.Builder
			ensureFolderTrust(t.Context(), &stderr, state, systemFolderTrustConfig, "other", t.TempDir(), nil)
			if got := stderr.String(); got != "Warning: folder trust: "+want.Error()+"\n" {
				t.Fatalf("warning %q", got)
			}
		})
	}
}

func TestFolderTrustHelpExplainsHowToResume(t *testing.T) {
	for _, args := range [][]string{{"agent", "start"}, {"workflow", "goal-start"}} {
		c, _, err := RootCmd.Find(args)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"trust_prompt", "answer", "in the tab", "--resume"} {
			if !strings.Contains(c.Long, want) {
				t.Errorf("%s help lacks %q", c.CommandPath(), want)
			}
		}
	}
}
