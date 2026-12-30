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
	// The planning repository is registered as planning companion of the Project, for the repository.
	defs, _, err := workspacedef.Read(root)
	companions := []workspacedef.Companion{{Role: "planning", Path: "a/struct_diagram/struct-diagram-plan", Repos: []string{"struct-diagram"}}}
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

// The planning repository is the one registered as planning companion,
// whatever its name, and is used as it is: a companion without repositories
// plans for the whole Project. A repository named <id>-plan without that
// registration is a repository of the wrapper like any other.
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

// The planning repository of a repository is the planning companion registered
// for it, wherever it lies: a standalone one outside the wrapper is found, and
// one inside the wrapper that plans for another repository is not.
func TestRepoPlanFindsThePlanningRepositoryFromTheRepositoriesItPlansFor(t *testing.T) {
	t.Parallel()
	root, home := planWorkspace(t)
	wrapper := filepath.Join(root, "a", "struct_diagram")
	path := filepath.Join(root, workspacedef.File)
	definitions, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	withCompanions := func(companions string) {
		t.Helper()
		edited := strings.Replace(string(definitions), `"wrapper": "a", "repos"`, `"wrapper": "a", "companions": [`+companions+`], "repos"`, 1)
		if edited == string(definitions) {
			t.Fatal("Project missing from test fixture")
		}
		if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	standalone, inside := filepath.Join(root, "plans", "diagrams"), filepath.Join(wrapper, "notes")
	gitInitPlanFixture(t, standalone)
	gitInitPlanFixture(t, inside)

	withCompanions(`{"role": "planning", "path": "plans/diagrams", "repos": ["one", "struct-diagram"]}`)
	before, _ := os.ReadFile(path)
	stdout, stderr, err := runRepoPlanAt(wrapper, home)
	if want := "Planning repository " + standalone + ": unchanged\n"; err != nil || stdout != want {
		t.Fatalf("standalone planning repository: stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("definitions changed:\n%s", after)
	}
	if _, err := os.Lstat(filepath.Join(wrapper, "struct-diagram-plan")); !os.IsNotExist(err) {
		t.Fatalf("another planning repository was created: %v", err)
	}

	withCompanions(`{"role": "planning", "path": "plans/diagrams", "repos": ["struct-diagram"]}, {"role": "planning", "path": "a/struct_diagram/notes"}`)
	if _, stderr, err := runRepoPlanAt(wrapper, home); err == nil || !strings.Contains(stderr, "2 planning repositories ("+inside+", "+standalone+") are registered for repository struct-diagram") {
		t.Fatalf("two planning repositories: stderr %q, error %v", stderr, err)
	}

	withCompanions(`{"role": "planning", "path": "a/struct_diagram/notes", "repos": ["one"]}`)
	stdout, stderr, err = runRepoPlanAt(wrapper, home)
	if want := "Planning repository " + filepath.Join(wrapper, "struct-diagram-plan") + ": created\n"; err != nil || stdout != want {
		t.Fatalf("planning repository of another repository in the wrapper: stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	defs, _, err := workspacedef.Read(root)
	want := []workspacedef.Companion{
		{Role: "planning", Path: "a/struct_diagram/notes", Repos: []string{"one"}},
		{Role: "planning", Path: "a/struct_diagram/struct-diagram-plan", Repos: []string{"struct-diagram"}},
	}
	if err != nil || !reflect.DeepEqual(defs.Projects[0].Companions, want) {
		t.Fatalf("companions %+v, error %v", defs.Projects[0].Companions, err)
	}
}

// Where a planning repository lies never makes it the planning repository of
// a repository: <repo-id>-plan in the wrapper that is registered for other
// repositories is refused, with the command that gives it this repository.
// The same directory without a registration is taken as the new one.
func TestRepoPlanRefusesTheDefaultPathRegisteredForOtherRepositories(t *testing.T) {
	t.Parallel()
	root, home := planWorkspace(t)
	wrapper := filepath.Join(root, "a", "struct_diagram")
	plan := filepath.Join(wrapper, "struct-diagram-plan")
	gitInitPlanFixture(t, plan)
	if out, err := exec.Command("git", "-C", plan, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-q", "--allow-empty", "-m", "fixture").CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v %s", err, out)
	}
	path := filepath.Join(root, workspacedef.File)
	definitions, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	registered := strings.Replace(string(definitions), `"wrapper": "a", "repos"`, `"wrapper": "a", "companions": [{"role": "planning", "path": "a/struct_diagram/struct-diagram-plan", "repos": ["one"]}], "repos"`, 1)
	if registered == string(definitions) {
		t.Fatal("Project missing from test fixture")
	}
	if err := os.WriteFile(path, []byte(registered), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err := runRepoPlanAt(wrapper, home)
	want := plan + " is registered as planning companion of Project a for other repositories, not for struct-diagram; to make it plan for struct-diagram too, run: " +
		"ply workspace project companion add a --role planning --path " + plan + " --repo struct-diagram"
	if err == nil || stdout != "" || !strings.Contains(stderr, want) {
		t.Fatalf("stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	if after, _ := os.ReadFile(path); string(after) != registered {
		t.Fatalf("definitions changed:\n%s", after)
	}

	if err := os.WriteFile(path, definitions, 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, err = runRepoPlanAt(wrapper, home)
	if err != nil || stdout != "Planning repository "+plan+": unchanged\n" {
		t.Fatalf("unregistered directory: stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	defs, _, err := workspacedef.Read(root)
	if companions := []workspacedef.Companion{{Role: "planning", Path: "a/struct_diagram/struct-diagram-plan", Repos: []string{"struct-diagram"}}}; err != nil || !reflect.DeepEqual(defs.Projects[0].Companions, companions) {
		t.Fatalf("companions %+v, error %v", defs.Projects[0].Companions, err)
	}
}

func TestRepoPlanNamesExistingPartTargetsAtDefaultPath(t *testing.T) {
	t.Parallel()
	root, home := planWorkspace(t)
	wrapper := filepath.Join(root, "a", "struct_diagram")
	if _, _, err := runRepoPlanAt(wrapper, home); err != nil {
		t.Fatal(err)
	}
	d := workspace.SystemDependenciesAt(root)
	category := "ui"
	for _, part := range []string{"forms", "views"} {
		if err := os.Mkdir(filepath.Join(wrapper, "main", part), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := workspace.SetProjectPart(d, "a", "struct-diagram", part, workspacedef.NodeProperties{Category: &category}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := workspace.UpdateProjectMetadata(d, workspace.ProjectMetadataInput{
		Operation: workspace.ProjectCompanionSet, ProjectID: "a", Role: workspace.CompanionPlanning,
		Locator: filepath.Join(wrapper, "struct-diagram-plan"), Targets: []string{"struct-diagram:forms", "struct-diagram:views", "one"},
	}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, workspacedef.File)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runRepoPlanAt(wrapper, home)
	if err == nil || !strings.Contains(stderr, "struct-diagram:forms") || !strings.Contains(stderr, "struct-diagram:views") || strings.Contains(stderr, "companion add") {
		t.Fatalf("stderr %q, error %v", stderr, err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("repo plan changed definitions: %v", err)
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
