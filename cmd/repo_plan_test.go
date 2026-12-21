package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// planWorkspace has the repository struct-diagram in wrapper a/struct_diagram,
// whose directory name differs from the repository ID, two repositories
// sharing wrapper a/shared, and a planning template in a temporary home.
func planWorkspace(t *testing.T) (string, func() (string, error)) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Init(workspace.SystemDependenciesAt(root)); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	template := filepath.Join(home, ".agents", "ply", "templates", "plan-repo")
	if err := os.MkdirAll(template, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(template, "AGENTS.md"), []byte("# {{repo}}-plan in {{project}}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"a/struct_diagram/main", "a/shared"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	definitions := `{"format_version": 1, "projects": [
  {"id": "a", "name": "A", "wrapper": "a", "repos": [
    {"id": "struct-diagram", "path": "a/struct_diagram/main", "wrapper": "a/struct_diagram"},
    {"id": "one", "path": "a/shared/one", "wrapper": "a/shared"},
    {"id": "two", "path": "a/shared/two", "wrapper": "a/shared"}]}
]}
`
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), []byte(definitions), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, func() (string, error) { return home, nil }
}

func TestRepoPlanCreatesPlanningRepositoryNamedByRepositoryID(t *testing.T) {
	t.Parallel()
	root, home := planWorkspace(t)
	wrapper := filepath.Join(root, "a", "struct_diagram")
	stdout, _, err := runRepoPlanAt(wrapper, home)
	plan := filepath.Join(wrapper, "struct-diagram-plan")
	if err != nil || stdout != "Planning repository "+plan+": created\n" {
		t.Fatalf("stdout %q, error %v", stdout, err)
	}
	if data, err := os.ReadFile(filepath.Join(plan, "AGENTS.md")); err != nil || string(data) != "# struct-diagram-plan in a\n" {
		t.Fatalf("AGENTS.md %q, error %v", data, err)
	}
	if out, err := exec.Command("git", "-C", plan, "rev-list", "--count", "HEAD").Output(); err != nil || string(out) != "1\n" {
		t.Fatalf("commits %q, error %v", out, err)
	}
	stdout, _, err = runRepoPlanAt(wrapper, home)
	if err != nil || stdout != "Planning repository "+plan+": unchanged\n" {
		t.Fatalf("rerun %q, error %v", stdout, err)
	}
}

// ply repo create registers the planning repository in the repository's
// wrapper; it does not count as a second repository of that wrapper.
func TestRepoPlanIgnoresTheRegisteredPlanningRepositoryOfTheWrapper(t *testing.T) {
	t.Parallel()
	root, home := planWorkspace(t)
	wrapper := filepath.Join(root, "a", "struct_diagram")
	if _, _, err := runRepoPlanAt(wrapper, home); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, workspacedef.File)
	definitions, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const member = `{"id": "struct-diagram", "path": "a/struct_diagram/main", "wrapper": "a/struct_diagram"},`
	registered := strings.Replace(string(definitions), member, member+`
    {"id": "struct-diagram-plan", "path": "a/struct_diagram/struct-diagram-plan", "wrapper": "a/struct_diagram"},`, 1)
	if registered == string(definitions) {
		t.Fatal("repository missing from test fixture")
	}
	if err := os.WriteFile(path, []byte(registered), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runRepoPlanAt(wrapper, home)
	if want := "Planning repository " + filepath.Join(wrapper, "struct-diagram-plan") + ": unchanged\n"; err != nil || stdout != want {
		t.Fatalf("stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
}

func TestRepoPlanRefusesWrapperWithoutExactlyOneRepository(t *testing.T) {
	t.Parallel()
	root, home := planWorkspace(t)
	for dir, want := range map[string]string{
		filepath.Join(root, "a", "shared"): "2 repositories (one, two) have wrapper",
		filepath.Join(root, "a"):           "0 repositories () have wrapper",
	} {
		_, stderr, err := runRepoPlanAt(dir, home)
		if err == nil || !strings.Contains(stderr, want) {
			t.Fatalf("%s: stderr %q, error %v", dir, stderr, err)
		}
		entries, _ := os.ReadDir(dir)
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), "-plan") {
				t.Fatalf("%s: created %s before refusing", dir, entry.Name())
			}
		}
	}
}

func runRepoPlanAt(cwd string, home func() (string, error)) (string, string, error) {
	cmd := newRepoPlanCommand(process.SystemRunner().Runner, workspace.SystemDependenciesAt(cwd), home)
	cmd.SilenceUsage = true
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{})
	err := cmd.Execute()
	return stdout.String(), stderr.String(), err
}
