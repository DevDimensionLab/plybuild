package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mitchellh/go-homedir"
)

func TestIssuesListActiveProfile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	homedir.Reset()
	t.Cleanup(homedir.Reset)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	profiles := filepath.Join(dir, ".co-pilot", "profiles")
	profile := filepath.Join(profiles, "demo")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	writeIssuesFixture(t, filepath.Join(profiles, ".active_profile"), "demo\n", 0o600)

	source := filepath.Join(dir, "issue source")
	writeIssuesFixture(t, source, `#!/bin/sh
test "$#" -eq 1 && test "$1" = 'one argument; *' || exit 3
test "$ISSUE_FIXTURE_ENV" = demo && test "$PWD" = "$ISSUE_FIXTURE_DIR" || exit 3
if read -r line; then exit 3; fi
echo 'fixture stderr' >&2
echo '{"kind":"PlyIssueSource@1","schema_version":1,"status":"ok","truncated":false,"issues":[{"key":"DEMO-1","title":"Check CLI","url":"https://example.test/1","status":"Open","status_category":"todo","updated_at":"2026-12-03T08:00:00Z"}]}'
`, 0o700)
	t.Setenv("ISSUE_FIXTURE_ENV", "demo")
	t.Chdir(dir)
	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ISSUE_FIXTURE_DIR", workingDir)

	valid := "issue_sources:\n  - name: demo\n    command: [" + quoteIssueFixture(source) + ", 'one argument; *']\n"
	for _, tc := range []struct {
		name, config, status, code string
		sources, issues, exit      int
	}{
		{name: "missing file", status: "ok"},
		{name: "missing key", config: "projects: {}\n", status: "ok"},
		{name: "empty list", config: "issue_sources: []\n", status: "ok"},
		{name: "invalid YAML", config: "issue_sources: [", status: "error", code: "config_invalid", exit: 1},
		{name: "invalid shape", config: "issue_sources: {name: demo}\n", status: "error", code: "config_invalid", exit: 1},
		{name: "null list", config: "issue_sources: null\n", status: "error", code: "config_invalid", exit: 1},
		{name: "null entry", config: "issue_sources: [null]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "invalid name", config: "issue_sources: [{name: DEMO, command: [anything]}]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "missing command", config: "issue_sources: [{name: demo}]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "empty argv", config: "issue_sources: [{name: demo, command: []}]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "empty executable", config: "issue_sources: [{name: demo, command: ['']}]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "non-string argv", config: "issue_sources: [{name: demo, command: [anything, 42]}]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "relative executable", config: "issue_sources: [{name: demo, command: [./fixture]}]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "duplicate", config: valid + "  - name: demo\n    command: [anything]\n", status: "error", code: "config_invalid", exit: 1},
		{name: "partial success", config: valid + "  - name: gone\n    command: [" + quoteIssueFixture(filepath.Join(dir, "missing")) + "]\n", status: "ok", sources: 2, issues: 1},
		{name: "all failed", config: "issue_sources: [{name: demo, command: [ply-issue-source-fixture-missing]}]\n", status: "error", sources: 1, exit: 1},
		{name: "ok", config: valid, status: "ok", sources: 1, issues: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.config != "" {
				writeIssuesFixture(t, filepath.Join(profile, "local-config.yaml"), tc.config, 0o600)
			}
			out, stderr, err := executeIssuesFixture(t, "--format", "json")
			if ExitCode(err) != tc.exit || strings.Contains(stderr, "fixture stderr") {
				t.Fatalf("exit=%d err=%v stderr=%q stdout=%q", ExitCode(err), err, stderr, out)
			}
			var doc struct {
				Kind            string
				Status          string
				Error           *struct{ Code string }
				Sources, Issues []json.RawMessage
			}
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("decode %q: %v", out, err)
			}
			if doc.Kind != "PlyIssueList@1" || doc.Status != tc.status || len(doc.Sources) != tc.sources || len(doc.Issues) != tc.issues || doc.Sources == nil || doc.Issues == nil {
				t.Fatalf("unexpected envelope: %s", out)
			}
			if tc.code != "" && (doc.Error == nil || doc.Error.Code != tc.code) {
				t.Fatalf("want %s: %s", tc.code, out)
			}
			if tc.issues == 1 && !strings.Contains(string(doc.Issues[0]), `"source":"demo"`) {
				t.Fatalf("missing source: %s", out)
			}
		})
	}
	out, _, err := executeIssuesFixture(t, "--format", "text")
	if err != nil || out != "demo ok\ndemo DEMO-1 Open Check CLI\n" {
		t.Fatalf("text=%q err=%v", out, err)
	}
}

func TestIssuesListHelpContract(t *testing.T) {
	out, _, err := executeIssuesFixture(t, "--help")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"issue_sources", "local-config.yaml", "one call", "PlyIssueSource@1", "schema_version",
		"truncated", "200", "30 seconds", "4 MiB", "key", "title", "url", "status_category",
		"todo", "in_progress", "done", "updated_at", "project", "priority", "created_at",
		"due_date", "pull_requests", "RFC 3339", "500", "description", "retry_after",
		"config_invalid", "source_missing", "source_invalid", "timeout", "rate_limited",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("help missing %q: %s", want, out)
		}
	}
}

func quoteIssueFixture(arg string) string {
	value, _ := json.Marshal(arg)
	return string(value)
}

func writeIssuesFixture(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

func executeIssuesFixture(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, stderr bytes.Buffer
	RootCmd.SetOut(&out)
	RootCmd.SetErr(&stderr)
	full := append([]string{"issues", "list"}, args...)
	RootCmd.SetArgs(full)
	defer func() {
		// Cobra keeps --help set on the shared command; clear it so the next run executes.
		if c, _, err := RootCmd.Find(full); err == nil {
			if f := c.Flags().Lookup("help"); f != nil {
				_ = f.Value.Set("false")
				f.Changed = false
			}
		}
		RootCmd.SetOut(nil)
		RootCmd.SetErr(nil)
		RootCmd.SetArgs(nil)
	}()
	err := ExecuteE()
	return out.String(), stderr.String(), err
}
