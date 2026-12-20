package cmd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// goFixture is a workspace with Project project and its repo, a real Git
// repository whose HEAD holds go.mod with the toolchain line given.
func goFixture(t *testing.T, toolchain string) (taskwork.Dependencies, string) {
	t.Helper()
	d, root := viewFixture(t)
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module example.test/m\n\ngo 1.27\n\ntoolchain "+toolchain+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"add", "."}, {"commit", "-m", "first"}} {
		prefix := []string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false", "-c", "user.name=Go fixture", "-c", "user.email=go@example.invalid", "-C", repo}
		if b, err := exec.Command("git", append(prefix, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("fixture Git: %v: %s", err, b)
		}
	}
	if _, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "project", Name: "Go", Wrapper: root, Repos: []workspace.RepoInput{{RepoID: "repo", Path: repo}}}); err != nil {
		t.Fatal(err)
	}
	return d, root
}

type goCheckOutput struct {
	Kind    string  `json:"kind"`
	Project string  `json:"project"`
	Target  *string `json:"target"`
	Status  string  `json:"status"`
	Repos   []struct {
		Repo   string  `json:"repo"`
		Reason *string `json:"reason"`
		GoMods []struct {
			Path      string  `json:"path"`
			Toolchain *string `json:"toolchain"`
			Status    *string `json:"status"`
		} `json:"gomods"`
	} `json:"repos"`
}

func decodeGoCheck(t *testing.T, out string) goCheckOutput {
	t.Helper()
	var v goCheckOutput
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Kind != "PlyGoCheck@1" || len(v.Repos) != 1 || len(v.Repos[0].GoMods) != 1 {
		t.Fatalf("go check output %q: %v", out, err)
	}
	return v
}

func definitionsText(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWorkspaceGoCheckExitsByStatus(t *testing.T) {
	t.Parallel()
	d, root := goFixture(t, "go1.26.10")

	// No target: the full JSON is on stdout and the command fails.
	out, err := runWorkspaceView(t, d, "go", "check", "--project", "project", "--format", "json")
	v := decodeGoCheck(t, out)
	if err == nil || ExitCode(err) != 1 || v.Target != nil || v.Status != "target_missing" || v.Repos[0].GoMods[0].Status == nil || *v.Repos[0].GoMods[0].Status != "target_missing" {
		t.Fatalf("no target: %v %+v", err, v)
	}
	text, err := runWorkspaceView(t, d, "go", "check", "--project", "project")
	if err == nil || !strings.Contains(text, "repo: go.mod go 1.27 toolchain go1.26.10 target_missing") {
		t.Fatalf("text without target: %v %q", err, text)
	}
	if strings.Contains(definitionsText(t, root), "go_toolchain") {
		t.Fatal("check stored a target")
	}

	if _, err := runWorkspaceView(t, d, "go", "version", "set", "go1.27.4", "--project", "project"); err != nil {
		t.Fatal(err)
	}
	out, err = runWorkspaceView(t, d, "go", "check", "--project", "project", "--format", "json")
	v = decodeGoCheck(t, out)
	if err == nil || ExitCode(err) != 1 || v.Status != "deviations" || *v.Repos[0].GoMods[0].Status != "differs" {
		t.Fatalf("deviations: %v %+v", err, v)
	}
	text, err = runWorkspaceView(t, d, "go", "check", "--project", "project")
	if err == nil || !strings.Contains(text, "go1.27.4") || !strings.Contains(text, "repo: go.mod go 1.27 toolchain go1.26.10 differs") {
		t.Fatalf("text: %v %q", err, text)
	}

	if _, err := runWorkspaceView(t, d, "go", "version", "set", "go1.26.10", "--project", "project"); err != nil {
		t.Fatal(err)
	}
	// Without --project the Project whose wrapper contains the directory is used.
	out, err = runWorkspaceView(t, d, "go", "check", "--format", "json")
	v = decodeGoCheck(t, out)
	if err != nil || v.Project != "project" || v.Status != "ok" || *v.Target != "go1.26.10" || *v.Repos[0].GoMods[0].Status != "ok" {
		t.Fatalf("ok: %v %+v", err, v)
	}

	// A repo with a reason makes the check deviate and still gives the full JSON.
	out, err = runWorkspaceView(t, d, "go", "check", "--project", "project", "--repo", "repo", "--commit", "no-such-ref", "--format", "json")
	var unread goCheckOutput
	if jsonErr := json.Unmarshal([]byte(out), &unread); jsonErr != nil || err == nil || unread.Status != "deviations" || unread.Repos[0].Reason == nil || *unread.Repos[0].Reason != "commit_unknown" {
		t.Fatalf("unreadable: %v %v %q", err, jsonErr, out)
	}
}

// The text view shows why a row of go.work is unparsable.
func TestWorkspaceGoCheckTextShowsTheDetail(t *testing.T) {
	t.Parallel()
	d, root := goFixture(t, "go1.27.4")
	repo := filepath.Join(root, "repo")
	if err := os.WriteFile(filepath.Join(repo, "go.work"), []byte("go 1.27\n\nuse ./missing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-m", "go.work"}} {
		prefix := []string{"-c", "core.hooksPath=/dev/null", "-c", "commit.gpgSign=false", "-c", "user.name=Go fixture", "-c", "user.email=go@example.invalid", "-C", repo}
		if b, err := exec.Command("git", append(prefix, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("fixture Git: %v: %s", err, b)
		}
	}
	text, err := runWorkspaceView(t, d, "go", "check", "--project", "project")
	if err == nil || !strings.Contains(text, "repo: missing/go.mod unparsable: go.work lists use ./missing, and the commit has no regular file missing/go.mod") {
		t.Fatalf("text: %v %q", err, text)
	}
}

func TestWorkspaceGoCheckCommandErrors(t *testing.T) {
	t.Parallel()
	d, _ := goFixture(t, "go1.27.4")
	for want, args := range map[string][]string{
		"project other":                    {"go", "check", "--project", "other", "--format", "json"},
		"repository other":                 {"go", "check", "--project", "project", "--repo", "other"},
		"--commit requires --repo":         {"go", "check", "--project", "project", "--commit", "HEAD"},
		"yaml":                             {"go", "check", "--project", "project", "--format", "yaml"},
		"expected no positional arguments": {"go", "check", "--project", "project", "extra"},
	} {
		if out, err := runWorkspaceView(t, d, args...); err == nil || out != "" || !strings.Contains(err.Error(), want) {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
}

func TestWorkspaceGoVersionSet(t *testing.T) {
	t.Parallel()
	d, root := goFixture(t, "go1.26.10")
	before := definitionsText(t, root)
	for _, c := range []struct {
		want string
		args []string
	}{
		{`Go version "1.27.4" must look like go1.27.4`, []string{"go", "version", "set", "1.27.4", "--project", "project"}},
		{`Go version "go1.27" must look like go1.27.4`, []string{"go", "version", "set", "go1.27", "--project", "project"}},
		{`Go version "go1.27.4rc1" must look like go1.27.4`, []string{"go", "version", "set", "go1.27.4rc1", "--project", "project"}},
		{"expected exactly one Go version", []string{"go", "version", "set", "--project", "project"}},
		{"expected exactly one Go version", []string{"go", "version", "set", "go1.27.4", "go1.27.5", "--project", "project"}},
		{"--project is required", []string{"go", "version", "set", "go1.27.4"}},
		{"Project other is not defined", []string{"go", "version", "set", "go1.27.4", "--project", "other"}},
		{"yaml", []string{"go", "version", "set", "go1.27.4", "--project", "project", "--format", "yaml"}},
	} {
		out, err := runWorkspaceView(t, d, c.args...)
		if err == nil || out != "" || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%v: %q %v", c.args, out, err)
		}
		if after := definitionsText(t, root); after != before {
			t.Fatalf("%v changed the definitions:\n%s", c.args, after)
		}
	}

	// The write succeeded, so the command succeeds although the repo deviates.
	out, err := runWorkspaceView(t, d, "go", "version", "set", "go1.27.4", "--project", "project", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var set struct {
		Kind        string          `json:"kind"`
		Project     string          `json:"project"`
		GoToolchain string          `json:"go_toolchain"`
		Changed     bool            `json:"changed"`
		Check       json.RawMessage `json:"check"`
	}
	if err := json.Unmarshal([]byte(out), &set); err != nil || set.Kind != "PlyGoVersionSet@1" || set.Project != "project" || set.GoToolchain != "go1.27.4" || !set.Changed {
		t.Fatalf("set output %q: %v", out, err)
	}
	if check := decodeGoCheck(t, string(set.Check)); check.Status != "deviations" || *check.Target != "go1.27.4" || *check.Repos[0].GoMods[0].Status != "differs" {
		t.Fatalf("check in set output: %+v", check)
	}
	if !strings.Contains(definitionsText(t, root), `"go_toolchain": "go1.27.4"`) {
		t.Fatalf("definitions:\n%s", definitionsText(t, root))
	}

	text, err := runWorkspaceView(t, d, "go", "version", "set", "go1.27.4", "--project", "project")
	if err != nil || !strings.Contains(text, "already go1.27.4") || !strings.Contains(text, "repo: go.mod go 1.27 toolchain go1.26.10 differs") {
		t.Fatalf("same value: %v %q", err, text)
	}
}
