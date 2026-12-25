package workspace

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func cwdDependencies(cwd string) Dependencies {
	d := SystemDependencies()
	d.Files = projectCwdFileSystem{d.Files, cwd}
	return d
}

func requireProjectDetail(t *testing.T, err error, class ErrorClass, detail string) {
	t.Helper()
	assertProjectErrorClass(t, err, class)
	if got := err.(*ProjectError).Detail; got != detail {
		t.Fatalf("detail %q, want %q", got, detail)
	}
}

func TestResolveDefinedProjectFromDefinitionsWithoutLegacyRegistry(t *testing.T) {
	t.Parallel()
	f := newDefinitionFixture(t)
	project, err := ResolveDefinedProject(cwdDependencies(f.root), "app")
	want := ProjectRecord{ID: "app", Name: "App", Wrapper: filepath.Join(f.root, "app"), RepoIDs: []RepoID{"app"}}
	if err != nil || !reflect.DeepEqual(project, want) {
		t.Fatalf("project %+v %v", project, err)
	}
	_, err = ResolveDefinedProject(cwdDependencies(f.root), "nope")
	requireProjectDetail(t, err, ErrorProjectNotFound, "project nope is not registered")
	_, err = ResolveDefinedProject(cwdDependencies(f.root), "Not Valid")
	assertProjectErrorClass(t, err, ErrorProjectInvalidArguments)
}

func TestResolveDefinedProjectAfterProjectAdd(t *testing.T) {
	t.Parallel()
	root := physicalPath(t, t.TempDir())
	d := cwdDependencies(root)
	if _, err := Init(d); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "legacy", "main")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitForTest(t, repo, "init", "-q")
	input := ProjectAddInput{ProjectID: "legacy", Name: "Legacy", Wrapper: "legacy", Repos: []RepoInput{{RepoID: "core", Path: "legacy/main"}}}
	if _, err := AddProject(d, input); err != nil {
		t.Fatal(err)
	}
	project, err := ResolveDefinedProject(d, "legacy")
	if err != nil || project.Wrapper != filepath.Join(root, "legacy") || !reflect.DeepEqual(project.RepoIDs, []RepoID{"core"}) {
		t.Fatalf("project %+v %v", project, err)
	}
	selected, err := ResolveDefinedProject(cwdDependencies(repo), "")
	if err != nil || selected.ID != "legacy" {
		t.Fatalf("selected %+v %v", selected, err)
	}
}

func TestResolveDefinedProjectSelectsTheProjectContainingTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	f := newDefinitionFixture(t)
	for cwd, want := range map[string]ProjectID{"app": "app", "app/main": "app", "ply/main": "ply"} {
		project, err := ResolveDefinedProject(cwdDependencies(filepath.Join(f.root, cwd)), "")
		if err != nil || project.ID != want {
			t.Fatalf("cwd %s: %+v %v", cwd, project, err)
		}
	}
	link := filepath.Join(f.root, "link-to-app")
	if err := os.Symlink(filepath.Join(f.root, "app", "main"), link); err != nil {
		t.Fatal(err)
	}
	if project, err := ResolveDefinedProject(cwdDependencies(link), ""); err != nil || project.ID != "app" {
		t.Fatalf("via symlink: %+v %v", project, err)
	}
	_, err := ResolveDefinedProject(cwdDependencies(f.root), "")
	requireProjectDetail(t, err, ErrorProjectInvalidArguments, "project is required: 0 projects contain the current directory")
}

func TestResolveDefinedProjectRefusesNestedWrappersAndSkipsMissingOnes(t *testing.T) {
	t.Parallel()
	f := newDefinitionFixture(t)
	definitions := `{"format_version": 1, "projects": [
  {"id": "outer", "name": "Outer", "wrapper": ".", "repos": [{"id": "ply", "path": "ply/main"}]},
  {"id": "app", "name": "App", "wrapper": "app", "repos": [{"id": "app", "path": "app/main"}]},
  {"id": "gone", "name": "Gone", "wrapper": "gone", "repos": [{"id": "gone", "path": "gone/main"}]}
]}
`
	mustWriteFile(t, filepath.Join(f.root, workspacedef.File), definitions)
	_, err := ResolveDefinedProject(cwdDependencies(filepath.Join(f.root, "app", "main")), "")
	requireProjectDetail(t, err, ErrorProjectInvalidArguments, "project is required: 2 projects contain the current directory")
	if strings.Contains(err.Error(), f.root) {
		t.Fatalf("error carries a path: %v", err)
	}
	project, err := ResolveDefinedProject(cwdDependencies(filepath.Join(f.root, "ply")), "")
	if err != nil || project.ID != "outer" {
		t.Fatalf("outer only: %+v %v", project, err)
	}
}

func TestResolveDefinedProjectCarriesTheKnowledgePointerWithoutCheckingIt(t *testing.T) {
	t.Parallel()
	f := newDefinitionFixture(t)
	definitions := `{"format_version": 1, "projects": [
  {"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [{"id": "ply", "path": "ply/main"}], "knowledge": {"repo": "ply", "path": "knowledge"}},
  {"id": "app", "name": "App", "wrapper": "app", "repos": [{"id": "app", "path": "app/main"}], "knowledge": {"repo": "elsewhere", "path": "../x"}}
]}
`
	mustWriteFile(t, filepath.Join(f.root, workspacedef.File), definitions)
	project, err := ResolveDefinedProject(cwdDependencies(f.root), "ply")
	want := &KnowledgeSource{Repo: "ply", Path: "knowledge", Locator: filepath.Join(f.root, "ply", "main")}
	if err != nil || !reflect.DeepEqual(project.Knowledge, want) {
		t.Fatalf("ply knowledge %+v %v", project.Knowledge, err)
	}
	// A pointer to a repository outside the Project is the knowledge command's
	// concern; reading the workspace goes on.
	project, err = ResolveDefinedProject(cwdDependencies(f.root), "app")
	want = &KnowledgeSource{Repo: "elsewhere", Path: "../x"}
	if err != nil || !reflect.DeepEqual(project.Knowledge, want) {
		t.Fatalf("app knowledge %+v %v", project.Knowledge, err)
	}
	if _, _, err := newSystemProjectStore().Snapshot(f.root); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	mustWriteFile(t, filepath.Join(f.root, workspacedef.File), fixtureDefinitions)
	if project, err := ResolveDefinedProject(cwdDependencies(f.root), "ply"); err != nil || project.Knowledge != nil {
		t.Fatalf("without pointer %+v %v", project.Knowledge, err)
	}
}

func TestDefinedProjectPathsListsEveryPathTheDefinitionsResolve(t *testing.T) {
	t.Parallel()
	root := physicalPath(t, t.TempDir())
	if _, err := Init(cwdDependencies(root)); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(root, workspacedef.File), `{"format_version": 1, "projects": [
  {"id": "a", "name": "A", "wrapper": "a", "repos": [{"id": "a-app", "path": "a/app/main", "wrapper": "a/app"}, {"id": "far", "path": "elsewhere/far"}],
   "companions": [{"role": "planning", "path": "plans/a-plan"}]},
  {"id": "b", "name": "B", "wrapper": "b", "repos": [{"id": "b-app", "path": "b/app"}]}
]}
`)
	inside := filepath.Join(root, "a", "app", "task-1")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	projects, repos, paths, err := DefinedProjectPaths(cwdDependencies(inside))
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 2 || projects[0].ID != "a" || projects[0].Wrapper != filepath.Join(root, "a") || projects[1].ID != "b" {
		t.Fatalf("projects %+v", projects)
	}
	if len(repos) != 3 || repos[0].ID != "a-app" || repos[0].Locator != filepath.Join(root, "a", "app", "main") {
		t.Fatalf("repos %+v", repos)
	}
	want := []string{"a", "a/app", "a/app/main", "b", "b/app", "elsewhere/far", "plans/a-plan"}
	for i := range want {
		want[i] = filepath.Join(root, filepath.FromSlash(want[i]))
	}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths %v, want %v", paths, want)
	}
}

func TestDefinedProjectPathsOutsideAWorkspaceIsWorkspaceNotFound(t *testing.T) {
	t.Parallel()
	_, _, _, err := DefinedProjectPaths(cwdDependencies(physicalPath(t, t.TempDir())))
	assertProjectErrorClass(t, err, ErrorWorkspaceNotFound)
}
