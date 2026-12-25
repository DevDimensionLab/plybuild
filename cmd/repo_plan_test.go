package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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
	for _, dir := range []string{"a/struct_diagram/main", "a/shared/one", "a/shared/two"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Every registered repository is a Git work tree, so that ply-workspace.json can be updated.
	for _, dir := range []string{"a/struct_diagram/main", "a/shared/one", "a/shared/two"} {
		gitInitPlanFixture(t, filepath.Join(root, dir))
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
	// The planning repository is registered as planning companion of the Project.
	defs, _, err := workspacedef.Read(root)
	companions := []workspacedef.Companion{{Role: "planning", Path: "a/struct_diagram/struct-diagram-plan"}}
	if err != nil || !reflect.DeepEqual(defs.Projects[0].Companions, companions) {
		t.Fatalf("companions %+v, error %v", defs.Projects[0].Companions, err)
	}
	stdout, _, err = runRepoPlanAt(wrapper, home)
	if err != nil || stdout != "Planning repository "+plan+": unchanged\n" {
		t.Fatalf("rerun %q, error %v", stdout, err)
	}
	if defs, _, err = workspacedef.Read(root); err != nil || !reflect.DeepEqual(defs.Projects[0].Companions, companions) {
		t.Fatalf("companions after rerun %+v, error %v", defs.Projects[0].Companions, err)
	}
}

// The planning repository of a wrapper is the one registered as planning
// companion, whatever its name, and is used as it is; a repository named
// <id>-plan without that registration is a repository of the wrapper like any
// other.
func TestRepoPlanKnowsThePlanningRepositoryFromItsCompanionRegistration(t *testing.T) {
	t.Parallel()
	root, home := planWorkspace(t)
	wrapper := filepath.Join(root, "a", "struct_diagram")
	path := filepath.Join(root, workspacedef.File)
	definitions, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const member = `{"id": "struct-diagram", "path": "a/struct_diagram/main", "wrapper": "a/struct_diagram"},`
	unmarked := strings.Replace(string(definitions), member, member+`
    {"id": "struct-diagram-plan", "path": "a/struct_diagram/struct-diagram-plan", "wrapper": "a/struct_diagram"},`, 1)
	if err := os.WriteFile(path, []byte(unmarked), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runRepoPlanAt(wrapper, home); err == nil || !strings.Contains(stderr, "2 repositories (struct-diagram, struct-diagram-plan) have wrapper") {
		t.Fatalf("unmarked planning repository: stderr %q, error %v", stderr, err)
	}

	marked := strings.Replace(string(definitions), member, member+`
    {"id": "notes", "path": "a/struct_diagram/notes", "wrapper": "a/struct_diagram"},`, 1)
	gitInitPlanFixture(t, filepath.Join(wrapper, "notes"))
	marked = strings.Replace(marked, `"wrapper": "a", "repos"`, `"wrapper": "a", "companions": [{"role": "planning", "path": "a/struct_diagram/notes"}], "repos"`, 1)
	if err := os.WriteFile(path, []byte(marked), 0o644); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runRepoPlanAt(wrapper, home)
	if want := "Planning repository " + filepath.Join(wrapper, "notes") + ": unchanged\n"; err != nil || stdout != want {
		t.Fatalf("marked planning repository: stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	if _, err := os.Lstat(filepath.Join(wrapper, "struct-diagram-plan")); !os.IsNotExist(err) {
		t.Fatalf("another planning repository was created: %v", err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("definitions changed:\n%s", after)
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
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Repos = append(defs.Projects[0].Repos, workspacedef.Repo{ID: "struct-diagram-plan", Path: "a/struct_diagram/struct-diagram-plan", Wrapper: "a/struct_diagram"})
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runRepoPlanAt(wrapper, home)
	if want := "Planning repository " + filepath.Join(wrapper, "struct-diagram-plan") + ": unchanged\n"; err != nil || stdout != want {
		t.Fatalf("stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
}

// A registered planning repository is used only when it is the root of a Git
// work tree; anything else is refused without a change.
func TestRepoPlanRefusesARegisteredPlanningRepositoryThatIsNoGitRoot(t *testing.T) {
	t.Parallel()
	for name, make := range map[string]func(string) error{
		"plain directory": func(path string) error { return os.Mkdir(path, 0o755) },
		"plain file":      func(path string) error { return os.WriteFile(path, []byte("x"), 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			root, home := planWorkspace(t)
			wrapper := filepath.Join(root, "a", "struct_diagram")
			if err := make(filepath.Join(wrapper, "notes")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, workspacedef.File)
			definitions, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			marked := strings.Replace(string(definitions), `"wrapper": "a", "repos"`, `"wrapper": "a", "companions": [{"role": "planning", "path": "a/struct_diagram/notes"}], "repos"`, 1)
			if err := os.WriteFile(path, []byte(marked), 0o644); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, err := runRepoPlanAt(wrapper, home)
			if err == nil || stdout != "" || !strings.Contains(stderr, filepath.Join(wrapper, "notes")+" is not the root of a Git work tree") {
				t.Fatalf("stdout %q, stderr %q, error %v", stdout, stderr, err)
			}
			if after, _ := os.ReadFile(path); string(after) != marked {
				t.Fatalf("definitions changed:\n%s", after)
			}
			if _, err := os.Lstat(filepath.Join(wrapper, "struct-diagram-plan")); !os.IsNotExist(err) {
				t.Fatalf("a planning repository was created: %v", err)
			}
		})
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

// gitInitPlanFixture makes dir a Git work tree, creating it when needed.
func gitInitPlanFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-c", "core.hooksPath=/dev/null", "-C", dir, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("fixture Git: %v: %s", err, out)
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
