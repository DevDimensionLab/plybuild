package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/repoestablish"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
)

// fakeGH answers gh in process: each repository is NOT_FOUND until it is
// created, then private and empty. Git runs for real.
type fakeGH struct {
	calls      [][]string
	created    map[string]bool // by owner/name
	visibility string
}

func (f *fakeGH) Run(c process.Command) error {
	if c.Name != "gh" {
		return process.SystemRunner().Runner.Run(c)
	}
	f.calls = append(f.calls, c.Args)
	if c.Args[0] == "repo" {
		f.created[c.Args[2]] = true
		return nil
	}
	owner, name := strings.TrimPrefix(c.Args[7], "owner="), strings.TrimPrefix(c.Args[9], "name=")
	if !f.created[owner+"/"+name] {
		fmt.Fprint(c.Stdout, `{"data":{"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"],"message":"x"}]}`)
		return exec.Command("/bin/sh", "-c", "exit 1").Run()
	}
	visibility := f.visibility
	if visibility == "" {
		visibility = "PRIVATE"
	}
	fmt.Fprintf(c.Stdout, `{"data":{"repository":{"nameWithOwner":"%s/%s","visibility":"%s","isEmpty":true,"sshUrl":"git@github.com:%[1]s/%[2]s.git"}}}`, owner, name, visibility)
	return nil
}

type fixture struct {
	t              *testing.T
	root, projects string
	gh             *fakeGH
	ghMarker       string
	template       string
}

func physical(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func write(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
}

// newFixture builds a synthetic workspace whose Project root is not the
// workspace root, with one live repository, and puts a gh on PATH that
// records any execution; the runner never executes it.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := physical(t, t.TempDir())
	if _, err := workspace.Init(workspace.Dependencies{Files: fixedCwdFiles{workspace.SystemDependencies().Files, root}}); err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: root, projects: filepath.Join(root, "projects"), gh: &fakeGH{created: map[string]bool{}}}
	home := physical(t, t.TempDir())
	write(t, filepath.Join(home, "gitconfig"), "[user]\n\tname = Ply Test\n\temail = ply@example.invalid\n")
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "gitconfig"))
	f.template = filepath.Join(home, ".agents", "ply", "templates", "plan-repo")
	write(t, filepath.Join(f.template, "AGENTS.md"), "# {{repo}}-plan {{date}} {{project}}\n")
	write(t, filepath.Join(f.template, "gitignore"), ".build/\n")
	for _, dir := range []string{"projects/ply/main", "apps/app/main"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		git(t, filepath.Join(root, dir), "init", "-q")
	}
	write(t, filepath.Join(root, workspacedef.File), fmt.Sprintf(`{
  "format_version": 1,
  "projects": [
    {"id": "ply", "name": "Ply", "wrapper": "projects", "repos": [{"id": "ply", "path": "projects/ply/main"}]},
    {"id": "app", "name": "App", "wrapper": %q, "repos": [{"id": "app", "path": "apps/app/main"}]}
  ]
}
`, filepath.Join(root, "apps")))
	bin := t.TempDir()
	f.ghMarker = filepath.Join(bin, "gh-executed")
	write(t, filepath.Join(bin, "gh"), "#!/bin/sh\ntouch "+f.ghMarker+"\nexit 97\n")
	if err := os.Chmod(filepath.Join(bin, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if _, err := os.Lstat(f.ghMarker); err == nil {
			t.Error("the gh executable on PATH was executed")
		}
	})
	return f
}

func (f *fixture) request() repoestablish.Request {
	return repoestablish.Request{Workspace: f.root, Project: "ply", RepoName: "code-map", Category: "library",
		Overrides: repoestablish.Overrides{GitHubOwner: "Org"}}
}

func (f *fixture) deps(h hooks) repoestablish.Dependencies {
	if h.today == nil {
		h.today = func() string { return "2026-11-15" }
	}
	return newDependencies(f.gh, f.template, h)
}

func (f *fixture) read(path string) string {
	f.t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return string(raw)
}

func (f *fixture) definitions() string { return f.read(filepath.Join(f.root, workspacedef.File)) }

func requireKind(t *testing.T, err, kind error) {
	t.Helper()
	if !errors.Is(err, kind) {
		t.Fatalf("error %v, want %v", err, kind)
	}
}

func requireStop(t *testing.T, err error, step repoestablish.Step, kind error) {
	t.Helper()
	var stopped *repoestablish.Error
	if !errors.As(err, &stopped) || stopped.Step != step || !errors.Is(err, kind) {
		t.Fatalf("error %v, want %v at %s", err, kind, step)
	}
}

func TestPrepareResolvesProjectRootAgainstWorkspace(t *testing.T) {
	f := newFixture(t)
	d := f.deps(hooks{})
	setup, err := d.Prepare(context.Background(), f.request())
	if err != nil || setup != (repoestablish.ProjectSetup{Root: f.projects}) {
		t.Fatalf("relative wrapper: %+v %v", setup, err)
	}
	req := f.request()
	req.Project = "app"
	if setup, err = d.Prepare(context.Background(), req); err != nil || setup.Root != filepath.Join(f.root, "apps") {
		t.Fatalf("absolute wrapper: %+v %v", setup, err)
	}
	req.Project = "other"
	_, err = d.Prepare(context.Background(), req)
	requireKind(t, err, repoestablish.ErrInvalid)

	if err := os.Symlink(f.projects, filepath.Join(f.root, "alias")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.root, workspacedef.File), strings.Replace(f.definitions(), `"wrapper": "projects"`, `"wrapper": "alias"`, 1))
	_, err = d.Prepare(context.Background(), f.request())
	requireKind(t, err, repoestablish.ErrInvalid)
	write(t, filepath.Join(f.root, workspacedef.File), "{")
	_, err = d.Prepare(context.Background(), f.request())
	requireKind(t, err, repoestablish.ErrInvalid)
}

func TestPrepareReadsProjectDefaults(t *testing.T) {
	f := newFixture(t)
	d := f.deps(hooks{})
	path := filepath.Join(f.projects, repoestablish.DefaultsFile)
	write(t, path, `{"format_version": 1, "github_owner": "Org", "leaf": "trunk", "branch": "dev", "remote": "up"}`)
	setup, err := d.Prepare(context.Background(), f.request())
	if want := (repoestablish.ProjectSetup{Root: f.projects, GitHubOwner: "Org", Leaf: "trunk", Branch: "dev", Remote: "up"}); err != nil || setup != want {
		t.Fatalf("setup %+v, error %v", setup, err)
	}
	for name, contents := range map[string]string{
		"invalid JSON":      `{"format_version": 1,`,
		"unknown key":       `{"format_version": 1, "github_owner": "Org", "repo": "x"}`,
		"wrong version":     `{"format_version": 2, "github_owner": "Org"}`,
		"missing version":   `{"github_owner": "Org"}`,
		"empty owner":       `{"format_version": 1, "github_owner": ""}`,
		"empty leaf":        `{"format_version": 1, "leaf": ""}`,
		"null leaf":         `{"format_version": 1, "leaf": null}`,
		"two values":        `{"format_version": 1} {}`,
		"null":              `null`,
		"over 64 KiB":       `{"format_version": 1, "github_owner": "` + strings.Repeat("a", 64<<10) + `"}`,
		"not a JSON object": `[]`,
	} {
		t.Run(name, func(t *testing.T) {
			write(t, path, contents)
			_, err := d.Prepare(context.Background(), f.request()) // the request carries an owner override
			requireKind(t, err, repoestablish.ErrInvalid)
		})
	}
	t.Run("symlink", func(t *testing.T) {
		target := filepath.Join(f.root, "defaults.json")
		write(t, target, `{"format_version": 1, "github_owner": "Org"}`)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
		_, err := d.Prepare(context.Background(), f.request())
		requireKind(t, err, repoestablish.ErrInvalid)
	})
}

func TestRunEstablishesUnderExplicitWorkspaceOnly(t *testing.T) {
	f := newFixture(t)
	t.Chdir(t.TempDir())
	result, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(f.projects, "code-map")
	if result.Resolved.Wrapper != wrapper || result.SSHURL != "git@github.com:Org/code-map.git" || len(result.Steps) != 13 {
		t.Fatalf("result %+v", result)
	}
	for _, step := range result.Steps {
		if !step.Changed {
			t.Fatalf("steps %+v", result.Steps)
		}
	}
	defs, _, err := workspacedef.Read(f.root)
	if err != nil || !reflect.DeepEqual(defs.Projects[0].Repos[1], workspacedef.Repo{ID: "code-map", Path: "projects/code-map/main", Remote: "git@github.com:Org/code-map.git", Wrapper: "projects/code-map", Category: "library"}) {
		t.Fatalf("definitions %+v, error %v", defs, err)
	}
	if _, err := os.Lstat(filepath.Join(f.root, workspace.MarkerDirectory, "project-metadata.json")); !os.IsNotExist(err) {
		t.Fatalf("project metadata store written: %v", err)
	}
	remote, err := exec.Command("git", "-C", result.Resolved.RepoDir, "remote", "get-url", "origin").Output()
	if err != nil || string(remote) != result.SSHURL+"\n" {
		t.Fatalf("remote %q, error %v", remote, err)
	}
	if readme := f.read(filepath.Join(result.Resolved.RepoDir, "README.md")); readme != "# code-map\n" {
		t.Fatalf("README %q", readme)
	}
	d := taskwork.SystemDependencies()
	d.Dependencies = workspace.SystemDependenciesAt(f.root)
	check, err := workspaceview.CheckRepos(d, "ply")
	if err != nil {
		t.Fatal(err)
	}
	var status string
	for _, row := range check.Repos {
		if row.Repo != nil && *row.Repo == "code-map" {
			status = row.Status
			break
		}
	}
	if status != workspaceview.RepoBuildIgnored {
		t.Fatalf("repo check for code-map = %q, want ok", status)
	}
	if tree, err := exec.Command("git", "-C", result.Resolved.RepoDir, "ls-tree", "--name-only", "main").Output(); err != nil || string(tree) != ".gitignore\nREADME.md\n" {
		t.Fatalf("first commit %q, error %v", tree, err)
	}
	plan := filepath.Join(wrapper, "code-map-plan")
	if agents := f.read(filepath.Join(plan, "AGENTS.md")); agents != "# code-map-plan 2026-11-15 ply\n" {
		t.Fatalf("planning AGENTS.md %q", agents)
	}
	if log, err := exec.Command("git", "-C", plan, "log", "--format=%s", "main").Output(); err != nil || strings.Count(string(log), "\n") != 1 {
		t.Fatalf("planning log %q, error %v", log, err)
	}
	// The planning repository has its own private GitHub repository as remote
	// and is a member of the Project in the repository's wrapper, without category.
	if remote, err := exec.Command("git", "-C", plan, "remote", "get-url", "origin").Output(); err != nil || string(remote) != "git@github.com:Org/code-map-plan.git\n" {
		t.Fatalf("planning remote %q, error %v", remote, err)
	}
	if len(defs.Projects[0].Repos) != 3 || !reflect.DeepEqual(defs.Projects[0].Repos[2], workspacedef.Repo{ID: "code-map-plan", Path: "projects/code-map/code-map-plan", Remote: "git@github.com:Org/code-map-plan.git", Wrapper: "projects/code-map"}) {
		t.Fatalf("planning repository definition %+v", defs.Projects[0].Repos)
	}
	// The planning repository is also a planning companion of the Project, for the repository.
	if !reflect.DeepEqual(defs.Projects[0].Companions, []workspacedef.Companion{{Role: "planning", Path: "projects/code-map/code-map-plan", Repos: []string{"code-map"}}}) {
		t.Fatalf("companions %+v", defs.Projects[0].Companions)
	}
	if !f.gh.created["Org/code-map"] || !f.gh.created["Org/code-map-plan"] || len(f.gh.created) != 2 {
		t.Fatalf("GitHub repositories created %v", f.gh.created)
	}

	definitions, calls := f.definitions(), len(f.gh.calls)
	result, err = repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
	if err != nil || f.definitions() != definitions {
		t.Fatalf("rerun changed files: %+v, error %v", result, err)
	}
	for _, step := range result.Steps {
		if step.Changed {
			t.Fatalf("rerun steps %+v", result.Steps)
		}
	}
	if got := f.gh.calls[calls:]; len(got) != 2 || got[0][0] != "api" || got[1][0] != "api" {
		t.Fatalf("rerun gh calls %q", got)
	}
	// A rerun with another category is a conflict before any effect.
	other := f.request()
	other.Category = "service"
	result, err = repoestablish.Run(context.Background(), other, f.deps(hooks{}))
	if !errors.Is(err, repoestablish.ErrConflict) || !strings.Contains(err.Error(), "already defined with category library") || len(result.Steps) != 0 || f.definitions() != definitions {
		t.Fatalf("rerun with another category: %+v, error %v", result, err)
	}
}

func TestRepoCreateRerunKeepsExplicitPartTargets(t *testing.T) {
	f := newFixture(t)
	req := f.request()
	result, err := repoestablish.Run(t.Context(), req, f.deps(hooks{}))
	if err != nil {
		t.Fatal(err)
	}
	d := fixedDependencies(f.root)
	targets := []string{"ply"}
	category := "ui"
	for _, part := range []string{"forms", "views"} {
		if err := os.Mkdir(filepath.Join(result.Resolved.RepoDir, part), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := workspace.SetProjectPart(d, "ply", "code-map", part, workspacedef.NodeProperties{Category: &category}); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, "code-map:"+part)
		if _, err := workspace.UpdateProjectMetadata(d, workspace.ProjectMetadataInput{
			Operation: workspace.ProjectCompanionSet, ProjectID: "ply", Role: workspace.CompanionPlanning,
			Locator: repoestablish.PlanRepo(result.Resolved).RepoDir, Targets: targets,
		}); err != nil {
			t.Fatal(err)
		}
		before := f.definitions()
		run, err := repoestablish.Run(t.Context(), req, f.deps(hooks{}))
		if err != nil || f.definitions() != before {
			t.Fatalf("rerun for %v: steps %+v, error %v, definitions %s", targets, run.Steps, err, f.definitions())
		}
		for _, step := range run.Steps {
			if step.Changed {
				t.Fatalf("rerun for %v changed %s", targets, step.Step)
			}
		}
	}
}

func TestRepoCreateKeepsStandalonePartPlanWhenCreatingWholeRepoPlan(t *testing.T) {
	f := newFixture(t)
	d := fixedDependencies(f.root)
	in := workspace.ProjectMetadataInput{
		Operation: workspace.ProjectCompanionAdd, ProjectID: "ply", Role: workspace.CompanionPlanning,
		Locator: filepath.Join(f.projects, "ply", "main"),
	}
	if _, err := workspace.UpdateProjectMetadata(d, in); err != nil {
		t.Fatal(err)
	}
	run, err := repoestablish.Run(t.Context(), f.request(), f.deps(hooks{}))
	if err != nil {
		t.Fatal(err)
	}
	category := "ui"
	if err := os.Mkdir(filepath.Join(run.Resolved.RepoDir, "forms"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.SetProjectPart(d, "ply", "code-map", "forms", workspacedef.NodeProperties{Category: &category}); err != nil {
		t.Fatal(err)
	}
	in.Operation, in.Targets = workspace.ProjectCompanionSet, []string{"code-map:forms"}
	if _, err := workspace.UpdateProjectMetadata(d, in); err != nil {
		t.Fatal(err)
	}
	if _, err := repoestablish.Run(t.Context(), f.request(), f.deps(hooks{})); err != nil {
		t.Fatal(err)
	}
	defs, _, err := workspacedef.Read(f.root)
	if err != nil {
		t.Fatal(err)
	}
	want := []workspacedef.Companion{
		{Role: "planning", Path: "projects/ply/main", Repos: []string{"code-map:forms"}},
		{Role: "planning", Path: "projects/code-map/code-map-plan", Repos: []string{"code-map"}},
	}
	if got := defs.Projects[0].Companions; !reflect.DeepEqual(got, want) {
		t.Fatalf("companions after repo create: %+v", got)
	}
}

// A planning companion that plans for the whole Project, wherever it lies,
// plans for the new repository too: repo create makes no planning repository,
// needs no planning template and names the companion. One that plans for
// other repositories only does not count.
func TestRunMakesNoPlanningRepositoryWhenACompanionPlansForTheWholeProject(t *testing.T) {
	f := newFixture(t)
	standalone := filepath.Join(f.root, "plans", "ply")
	if err := os.MkdirAll(standalone, 0o755); err != nil {
		t.Fatal(err)
	}
	d := fixedDependencies(f.root)
	if _, err := workspace.UpdateProjectMetadata(d, workspace.ProjectMetadataInput{Operation: workspace.ProjectCompanionAdd, ProjectID: "ply", Role: workspace.CompanionPlanning, Locator: standalone}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.template); err != nil {
		t.Fatal(err)
	}
	result, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
	if err != nil {
		t.Fatal(err)
	}
	if result.Resolved.PlannedBy != standalone || len(result.Steps) != 7 || result.Steps[6].Step != repoestablish.StepMetadata {
		t.Fatalf("result %+v", result)
	}
	defs, _, err := workspacedef.Read(f.root)
	if err != nil || len(defs.Projects[0].Repos) != 2 || defs.Projects[0].Repos[1].ID != "code-map" ||
		!reflect.DeepEqual(defs.Projects[0].Companions, []workspacedef.Companion{{Role: "planning", Path: "plans/ply"}}) {
		t.Fatalf("definitions %+v, error %v", defs, err)
	}
	if _, err := os.Lstat(filepath.Join(f.projects, "code-map", "code-map-plan")); !os.IsNotExist(err) {
		t.Fatalf("a planning repository was created: %v", err)
	}
	if !f.gh.created["Org/code-map"] || len(f.gh.created) != 1 {
		t.Fatalf("GitHub repositories created %v", f.gh.created)
	}
	// A rerun finds the same companion and changes nothing.
	definitions := f.definitions()
	result, err = repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
	if err != nil || result.Resolved.PlannedBy != standalone || len(result.Steps) != 7 || f.definitions() != definitions {
		t.Fatalf("rerun %+v, error %v", result, err)
	}

	other := newFixture(t)
	elsewhere := filepath.Join(other.root, "plans", "ply")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.UpdateProjectMetadata(fixedDependencies(other.root), workspace.ProjectMetadataInput{Operation: workspace.ProjectCompanionAdd, ProjectID: "ply", Role: workspace.CompanionPlanning, Locator: elsewhere, Targets: []string{"ply"}}); err != nil {
		t.Fatal(err)
	}
	result, err = repoestablish.Run(context.Background(), other.request(), other.deps(hooks{}))
	if err != nil || result.Resolved.PlannedBy != "" || len(result.Steps) != 13 {
		t.Fatalf("with a companion for another repository: %+v, error %v", result, err)
	}
}

func TestRunRegistersRepositoryWithSelectedPlanningCompanion(t *testing.T) {
	for _, repos := range [][]string{{"ply"}, nil} {
		name := "selected repositories"
		if repos == nil {
			name = "whole Project"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			planner := filepath.Join(f.projects, "ply", "main")
			if _, err := workspace.UpdateProjectMetadata(fixedDependencies(f.root), workspace.ProjectMetadataInput{
				Operation: workspace.ProjectCompanionAdd, ProjectID: "ply", Role: workspace.CompanionPlanning,
				Locator: planner, Targets: repos,
			}); err != nil {
				t.Fatal(err)
			}
			req := f.request()
			req.PlannedByRepo = "ply"
			f.template = filepath.Join(f.root, "missing-template")
			deps := f.deps(hooks{})
			setWrapper := deps.SetWrapper
			deps.SetWrapper = func(context.Context, repoestablish.Resolved) (bool, error) {
				return false, repoestablish.ErrUnknown
			}
			result, err := repoestablish.Run(t.Context(), req, deps)
			requireStop(t, err, repoestablish.StepMetadata, repoestablish.ErrUnknown)
			if result.Resolved.PlannedBy != planner || len(result.Steps) != 6 || result.Steps[5].Step != repoestablish.StepDefine {
				t.Fatalf("result %+v", result)
			}
			defs, _, err := workspacedef.Read(f.root)
			want := workspacedef.Companion{Role: "planning", Path: "projects/ply/main"}
			if repos != nil {
				want.Repos = []string{"code-map", "ply"}
			}
			if err != nil || len(defs.Projects[0].Repos) != 2 || defs.Projects[0].Repos[1].ID != req.RepoName ||
				!reflect.DeepEqual(defs.Projects[0].Companions, []workspacedef.Companion{want}) {
				t.Fatalf("definitions %+v, error %v", defs, err)
			}
			deps.SetWrapper = setWrapper
			result, err = repoestablish.Run(t.Context(), req, deps)
			if err != nil || len(result.Steps) != 7 || !result.Steps[6].Changed {
				t.Fatalf("rerun %+v, error %v", result, err)
			}
			for _, step := range result.Steps[:6] {
				if step.Changed {
					t.Fatalf("rerun changed completed step %+v", step)
				}
			}
			if _, err := os.Lstat(filepath.Join(result.Resolved.Wrapper, "code-map-plan")); !os.IsNotExist(err) {
				t.Fatalf("planning repository path: %v", err)
			}
			if !reflect.DeepEqual(f.gh.created, map[string]bool{"Org/code-map": true}) {
				t.Fatalf("GitHub repositories created %v", f.gh.created)
			}
		})
	}
}

func TestRunRejectsUnknownOrNonPlanningCompanionBeforeCreation(t *testing.T) {
	for _, id := range []string{"missing", "ply"} {
		t.Run(id, func(t *testing.T) {
			f := newFixture(t)
			if _, err := workspace.UpdateProjectMetadata(fixedDependencies(f.root), workspace.ProjectMetadataInput{
				Operation: workspace.ProjectCompanionAdd, ProjectID: "ply", Role: workspace.CompanionDocs,
				Locator: filepath.Join(f.projects, "ply", "main"),
			}); err != nil {
				t.Fatal(err)
			}
			before := f.definitions()
			req := f.request()
			req.PlannedByRepo = id
			result, err := repoestablish.Run(t.Context(), req, f.deps(hooks{}))
			requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrInvalid)
			if !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), "planning companion") {
				t.Fatalf("error %v", err)
			}
			if len(result.Steps) != 0 || len(f.gh.calls) != 0 || f.definitions() != before {
				t.Fatalf("unexpected effects: steps %+v, gh calls %v", result.Steps, f.gh.calls)
			}
			if _, err := os.Lstat(filepath.Join(f.projects, req.RepoName)); !os.IsNotExist(err) {
				t.Fatalf("repository wrapper path: %v", err)
			}
		})
	}
}

// A new Project without repositories gets its first repository and that
// repository's planning repository.
func TestRunEstablishesTheFirstRepositoryOfAProjectWithoutRepositories(t *testing.T) {
	f := newFixture(t)
	if err := os.Mkdir(filepath.Join(f.root, "fresh"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.root, workspacedef.File), strings.Replace(f.definitions(), `"projects": [`,
		`"projects": [
    {"id": "fresh", "name": "Fresh", "wrapper": "fresh", "repos": []},`, 1))
	req := f.request()
	req.Project = "fresh"
	if _, err := repoestablish.Run(context.Background(), req, f.deps(hooks{})); err != nil {
		t.Fatal(err)
	}
	defs, _, err := workspacedef.Read(f.root)
	if err != nil || defs.Projects[0].ID != "fresh" || !reflect.DeepEqual(defs.Projects[0].Repos, []workspacedef.Repo{
		{ID: "code-map", Path: "fresh/code-map/main", Remote: "git@github.com:Org/code-map.git", Wrapper: "fresh/code-map", Category: "library"},
		{ID: "code-map-plan", Path: "fresh/code-map/code-map-plan", Remote: "git@github.com:Org/code-map-plan.git", Wrapper: "fresh/code-map"},
	}) {
		t.Fatalf("definitions %+v, error %v", defs, err)
	}
}

// A workspace root kept in Git with a .gitignore that admits only its own
// files does not make the new repository nested.
func TestRunEstablishesBelowAWorkspaceRepositoryThatIgnoresIt(t *testing.T) {
	f := newFixture(t)
	write(t, filepath.Join(f.root, ".gitignore"), "/*\n!/.gitignore\n!/"+workspacedef.File+"\n")
	git(t, f.root, "init", "-q")
	result, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{result.Resolved.RepoDir, filepath.Join(result.Resolved.Wrapper, "code-map-plan")} {
		top, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
		if err != nil || strings.TrimSpace(string(top)) != dir {
			t.Fatalf("%s toplevel %q, error %v", dir, top, err)
		}
	}
}

// established runs Run until the define step so that SetWrapper can be tested alone.
func established(t *testing.T, f *fixture) repoestablish.Resolved {
	t.Helper()
	d := f.deps(hooks{})
	d.SetWrapper = func(context.Context, repoestablish.Resolved) (bool, error) { return false, nil }
	result, err := repoestablish.Run(context.Background(), f.request(), d)
	if err != nil {
		t.Fatal(err)
	}
	return result.Resolved
}

func TestSetWrapperSetsOnlyAnAbsentWrapper(t *testing.T) {
	f := newFixture(t)
	r := established(t, f)
	d := f.deps(hooks{})
	if changed, err := d.SetWrapper(context.Background(), r); err != nil || !changed {
		t.Fatalf("absent: %v %v", changed, err)
	}
	once := f.definitions()
	if changed, err := d.SetWrapper(context.Background(), r); err != nil || changed || f.definitions() != once {
		t.Fatalf("equal: %v %v", changed, err)
	}
	other := r
	other.Wrapper = f.projects
	_, err := d.SetWrapper(context.Background(), other)
	if requireKind(t, err, repoestablish.ErrConflict); f.definitions() != once {
		t.Fatal("conflict changed definitions")
	}
}

func TestCheckStopsBeforeWrapperOnMetadataAndTools(t *testing.T) {
	t.Run("different wrapper", func(t *testing.T) {
		f := newFixture(t)
		r := established(t, f)
		in := workspace.ProjectMetadataInput{Operation: workspace.ProjectRepoWrapperSet, ProjectID: "ply", RepoID: "code-map", Locator: f.projects}
		if _, err := workspace.UpdateProjectMetadata(fixedDependencies(f.root), in); err != nil {
			t.Fatal(err)
		}
		before, calls := f.definitions(), len(f.gh.calls)
		err := f.deps(hooks{}).Check(context.Background(), r)
		if requireKind(t, err, repoestablish.ErrConflict); f.definitions() != before || len(f.gh.calls) != calls {
			t.Fatal("check had an effect")
		}
	})
	// A rerun whose registered repository or planning repository has moved
	// away stops before a new repository is made on the registered path.
	for name, moved := range map[string]string{"registered repository moved": "main", "registered planning repository moved": "code-map-plan"} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if _, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{})); err != nil {
				t.Fatal(err)
			}
			registered := filepath.Join(f.projects, "code-map", moved)
			if err := os.Rename(registered, filepath.Join(f.root, "moved-away")); err != nil {
				t.Fatal(err)
			}
			before, calls := f.definitions(), len(f.gh.calls)
			_, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
			requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrInvalid)
			if _, err := os.Lstat(registered); !os.IsNotExist(err) || f.definitions() != before || len(f.gh.calls) != calls {
				t.Fatalf("effect before the check: %v, gh calls %q", err, f.gh.calls[calls:])
			}
		})
	}
	// Another member that is missing keeps its registered path: no repository
	// of this command is made on it, around it or inside it.
	for name, path := range map[string]string{"repository path": "projects/code-map/main", "planning repository path": "projects/code-map/code-map-plan",
		"wrapper path": "projects/code-map", "below the repository path": "projects/code-map/main/sub"} {
		t.Run("missing member registered at the "+name, func(t *testing.T) {
			f := newFixture(t)
			write(t, filepath.Join(f.root, workspacedef.File), strings.Replace(f.definitions(), `"repos": [{"id": "ply", "path": "projects/ply/main"}]`,
				`"repos": [{"id": "ply", "path": "projects/ply/main"}, {"id": "legacy", "path": "`+path+`"}]`, 1))
			_, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
			requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrConflict)
			if !strings.Contains(err.Error(), "repository legacy") {
				t.Fatalf("error does not name the member: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(f.projects, "code-map")); !os.IsNotExist(err) || len(f.gh.calls) != 0 {
				t.Fatalf("effect before the check: %v, gh calls %q", err, f.gh.calls)
			}
		})
	}
	t.Run("another member missing", func(t *testing.T) {
		f := newFixture(t)
		if err := os.RemoveAll(filepath.Join(f.root, "apps", "app", "main")); err != nil {
			t.Fatal(err)
		}
		if _, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{})); err != nil {
			t.Fatalf("create with another member missing: %v", err)
		}
		if result, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{})); err != nil {
			t.Fatalf("rerun with another member missing: %+v %v", result.Steps, err)
		}
	})
	t.Run("missing gh", func(t *testing.T) {
		f := newFixture(t)
		// git and gh often share a directory, so PATH holds only a link to git.
		bin := t.TempDir()
		if err := os.Symlink(mustLookPath(t, "git"), filepath.Join(bin, "git")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		_, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
		requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrInvalid)
	})
	t.Run("definition conflict", func(t *testing.T) {
		f := newFixture(t)
		write(t, filepath.Join(f.root, workspacedef.File), strings.Replace(f.definitions(), `"repos": [{"id": "ply", "path": "projects/ply/main"}]`,
			`"repos": [{"id": "ply", "path": "projects/ply/main"}, {"id": "code-map", "path": "projects/ply/main"}]`, 1))
		_, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
		requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrConflict)
	})
	t.Run("planning repository defined elsewhere", func(t *testing.T) {
		f := newFixture(t)
		write(t, filepath.Join(f.root, workspacedef.File), strings.Replace(f.definitions(), `"repos": [{"id": "ply", "path": "projects/ply/main"}]`,
			`"repos": [{"id": "ply", "path": "projects/ply/main"}, {"id": "code-map-plan", "path": "projects/ply/main"}]`, 1))
		_, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
		requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrConflict)
		if _, err := os.Lstat(filepath.Join(f.projects, "code-map")); !os.IsNotExist(err) || len(f.gh.calls) != 0 {
			t.Fatalf("effect before the check: %v, gh calls %q", err, f.gh.calls)
		}
	})
	t.Run("planning repository name too long for an ID", func(t *testing.T) {
		f := newFixture(t)
		req := f.request()
		req.RepoName = "a" + strings.Repeat("1", 58) // valid alone; -plan makes 64 characters
		_, err := repoestablish.Run(context.Background(), req, f.deps(hooks{}))
		requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrInvalid)
	})
	t.Run("invalid repository ID", func(t *testing.T) {
		f := newFixture(t)
		req := f.request()
		req.RepoName = "Code_Map"
		_, err := repoestablish.Run(context.Background(), req, f.deps(hooks{}))
		requireStop(t, err, repoestablish.StepCheck, repoestablish.ErrInvalid)
	})
}

func mustLookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClassificationOfWorkspaceErrors(t *testing.T) {
	project := func(class workspace.ErrorClass) error { return &workspace.ProjectError{Class: class} }
	work := func(class workspace.WorkItemErrorClass) error { return &workspace.WorkItemError{Class: class} }
	release := &filelock.ReleaseError{Path: "/w/.ply/projects.lock", Unlock: errors.New("unlock")}
	for name, tc := range map[string]struct {
		err    error
		define error
	}{
		"project invalid":   {project(workspace.ErrorProjectInvalidArguments), repoestablish.ErrInvalid},
		"project not found": {project(workspace.ErrorProjectNotFound), repoestablish.ErrInvalid},
		"work invalid":      {work(workspace.ErrorWorkInvalidArguments), repoestablish.ErrInvalid},
		"project conflict":  {project(workspace.ErrorProjectConflict), repoestablish.ErrConflict},
		"work project":      {work(workspace.ErrorWorkProjectConflict), repoestablish.ErrConflict},
		"store conflict":    {project(workspace.ErrorProjectStoreConflict), repoestablish.ErrConflict},
		"identity conflict": {work(workspace.ErrorWorkIdentityConflict), repoestablish.ErrConflict},
		"work store":        {work(workspace.ErrorWorkStoreConflict), repoestablish.ErrUnknown},
		"work IO":           {work(workspace.ErrorWorkIO), repoestablish.ErrUnknown},
		"reconciliation":    {work(workspace.ErrorWorkReconciliation), repoestablish.ErrUnknown},
		"project IO":        {project(workspace.ErrorProjectIO), repoestablish.ErrUnknown},
		"release":           {fmt.Errorf("wrapped: %w", release), repoestablish.ErrUnknown},
		"untyped":           {errors.New("boom"), repoestablish.ErrUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			for _, got := range []struct{ err, want error }{
				{classify(tc.err, defineConflicts, repoestablish.ErrUnknown), tc.define},
			} {
				if !errors.Is(got.err, got.want) || !errors.Is(got.err, tc.err) {
					t.Fatalf("classified %v, want %v wrapping the original", got.err, got.want)
				}
				for _, other := range []error{repoestablish.ErrInvalid, repoestablish.ErrConflict, repoestablish.ErrUnknown} {
					if other != got.want && errors.Is(got.err, other) {
						t.Fatalf("classified %v also as %v", got.err, other)
					}
				}
			}
		})
	}
}

func TestProjectAtRootSelectsExactlyOnePhysicalRoot(t *testing.T) {
	f := newFixture(t)
	if project, err := ProjectAtRoot(f.root, f.projects); err != nil || project != "ply" {
		t.Fatalf("project %q, error %v", project, err)
	}
	for name, cwd := range map[string]string{
		"workspace root": f.root,
		"subdirectory":   filepath.Join(f.projects, "ply"),
		"outside":        filepath.Dir(f.root),
	} {
		if _, err := ProjectAtRoot(f.root, cwd); !errors.Is(err, repoestablish.ErrInvalid) || !strings.Contains(err.Error(), "--project") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	write(t, filepath.Join(f.root, workspacedef.File), strings.Replace(f.definitions(), fmt.Sprintf("%q", filepath.Join(f.root, "apps")), `"projects"`, 1))
	if _, err := ProjectAtRoot(f.root, f.projects); !errors.Is(err, repoestablish.ErrInvalid) || !strings.Contains(err.Error(), "--project") {
		t.Fatalf("two matches: %v", err)
	}
	if _, err := ProjectAtRoot(filepath.Join(f.root, "apps"), f.projects); !errors.Is(err, repoestablish.ErrInvalid) {
		t.Fatalf("no definitions: %v", err)
	}
}

func TestFirstCommitKeepsExistingGitignore(t *testing.T) {
	f := newFixture(t)
	repoDir := filepath.Join(f.projects, "code-map", "main")
	const contents = "*.log\n"
	write(t, filepath.Join(repoDir, ".gitignore"), contents)
	git(t, repoDir, "init", "-q", "-b", "main")

	if _, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{})); err != nil {
		t.Fatal(err)
	}
	if got := f.read(filepath.Join(repoDir, ".gitignore")); got != contents {
		t.Fatalf("working .gitignore = %q, want %q", got, contents)
	}
	got, err := exec.Command("git", "-C", repoDir, "show", "HEAD:.gitignore").CombinedOutput()
	if err != nil || string(got) != contents {
		t.Fatalf("committed .gitignore = %q, error %v", got, err)
	}
}

func TestCommitKeepsAnExistingHistoryWithoutReadme(t *testing.T) {
	f := newFixture(t)
	repoDir := filepath.Join(f.projects, "code-map", "main")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repoDir, "init", "-q", "-b", "main")
	git(t, repoDir, "commit", "-q", "--allow-empty", "-m", "existing")
	result, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
	if err != nil || result.Steps[2] != (repoestablish.StepResult{Step: repoestablish.StepCommit, Changed: false}) {
		t.Fatalf("steps %+v, error %v", result.Steps, err)
	}
	if _, err := os.Lstat(filepath.Join(repoDir, "README.md")); !os.IsNotExist(err) {
		t.Fatalf("README written into an existing history: %v", err)
	}
}

func TestCheckStopsBeforeWrapperOnAnUnusablePlanTemplate(t *testing.T) {
	for name, change := range map[string]func(f *fixture){
		"missing template": func(f *fixture) { _ = os.RemoveAll(f.template) },
		"taken plan path":  func(f *fixture) { write(t, filepath.Join(f.projects, "code-map", "code-map-plan"), "") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			change(f)
			_, err := repoestablish.Run(context.Background(), f.request(), f.deps(hooks{}))
			var stopped *repoestablish.Error
			if !errors.As(err, &stopped) || stopped.Step != repoestablish.StepCheck {
				t.Fatalf("error %v, want a stop at check", err)
			}
			if _, err := os.Lstat(filepath.Join(f.projects, "code-map", "main")); !os.IsNotExist(err) || len(f.gh.calls) != 0 {
				t.Fatalf("effect before the plan check: %v, gh calls %q", err, f.gh.calls)
			}
		})
	}
}
