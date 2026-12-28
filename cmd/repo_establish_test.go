package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/repoestablish"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

type cwdFiles struct {
	workspace.FileSystem
	cwd string
}

func (f cwdFiles) Getwd() (string, error) { return f.cwd, nil }

type fakeEstablish struct {
	requests []repoestablish.Request
	result   repoestablish.Result
	err      error
}

func (f *fakeEstablish) run(ctx context.Context, req repoestablish.Request) (repoestablish.Result, error) {
	f.requests = append(f.requests, req)
	return f.result, f.err
}

// createWorkspace builds a workspace with two Projects whose roots differ
// from the workspace root and from each other.
func createWorkspace(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Init(workspace.Dependencies{Files: cwdFiles{workspace.SystemDependencies().Files, root}}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"ply", "app"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	definitions := `{"format_version": 1, "projects": [
  {"id": "ply", "name": "Ply", "wrapper": "ply", "repos": []},
  {"id": "app", "name": "App", "wrapper": "app", "repos": []}]}`
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), []byte(definitions), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func executeCreate(t *testing.T, cwd string, fake *fakeEstablish, args ...string) (string, string, error) {
	t.Helper()
	original, _, _ := RootCmd.Find([]string{"repo"})
	replacement := &cobra.Command{Use: "repo"}
	replacement.AddCommand(newRepoCreateCommand(repoCreateEnv{
		workspace: workspace.SystemDependenciesAt(cwd),
		run:       fake.run,
	}))
	RootCmd.RemoveCommand(original)
	RootCmd.AddCommand(replacement)
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	RootCmd.SetOut(stdout)
	RootCmd.SetErr(stderr)
	RootCmd.SetArgs(append([]string{"repo", "create"}, args...))
	defer func() {
		RootCmd.RemoveCommand(replacement)
		RootCmd.AddCommand(original)
		RootCmd.SetOut(nil)
		RootCmd.SetErr(nil)
		RootCmd.SetArgs(nil)
		_ = RootCmd.PersistentFlags().Set("json", "false")
	}()
	err := ExecuteE()
	return stdout.String(), stderr.String(), err
}

func TestRepoCreateHasNoActor(t *testing.T) {
	root := createWorkspace(t)
	fake := &fakeEstablish{}
	if _, _, err := executeCreate(t, filepath.Join(root, "ply"), fake, "--actor", "flag", "code-map"); err == nil || len(fake.requests) != 0 {
		t.Fatalf("--actor accepted: %v %+v", err, fake.requests)
	}
}

func TestRepoCreateWorkspaceFlagWinsOverCwd(t *testing.T) {
	root, other := createWorkspace(t), createWorkspace(t)
	fake := &fakeEstablish{}
	if _, _, err := executeCreate(t, filepath.Join(other, "ply"), fake, "--workspace", root, "--project", "app", "code-map"); err != nil {
		t.Fatal(err)
	}
	want := repoestablish.Request{Workspace: root, Project: "app", RepoName: "code-map"}
	if len(fake.requests) != 1 || fake.requests[0] != want {
		t.Fatalf("requests %+v", fake.requests)
	}

	outside := filepath.Dir(root)
	stdout, stderr, err := executeCreate(t, outside, fake, "--project", "ply", "code-map")
	if ExitCode(err) != 1 || len(fake.requests) != 1 || stdout != "" || !strings.Contains(stderr, string(workspace.ErrorWorkspaceNotFound)) {
		t.Fatalf("outside: stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	_, stderr, err = executeCreate(t, root, fake, "--workspace", "relative", "--project", "ply", "code-map")
	if ExitCode(err) != 1 || len(fake.requests) != 1 || stderr != "Error: invalid: --workspace must be an absolute path\n" {
		t.Fatalf("relative: stderr %q, error %v", stderr, err)
	}
}

func TestRepoCreateDiscoversProjectOnlyAtExactRoot(t *testing.T) {
	root := createWorkspace(t)
	fake := &fakeEstablish{}
	if _, _, err := executeCreate(t, filepath.Join(root, "app"), fake, "code-map"); err != nil {
		t.Fatal(err)
	}
	if want := (repoestablish.Request{Workspace: root, Project: "app", RepoName: "code-map"}); len(fake.requests) != 1 || fake.requests[0] != want {
		t.Fatalf("requests %+v", fake.requests)
	}
	sub := filepath.Join(root, "app", "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{root, sub} {
		_, stderr, err := executeCreate(t, cwd, fake, "code-map")
		if ExitCode(err) != 1 || len(fake.requests) != 1 || !strings.Contains(stderr, "--project") {
			t.Fatalf("%s: stderr %q, error %v", cwd, stderr, err)
		}
	}
	if _, _, err := executeCreate(t, sub, fake, "--project", "ply", "code-map"); err != nil || fake.requests[1].Project != "ply" {
		t.Fatalf("override: %+v %v", fake.requests, err)
	}
}

// workspaceBytes reads the definitions file and every file under .ply.
func workspaceBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if rel, _ := filepath.Rel(root, path); rel != workspacedef.File && !strings.HasPrefix(rel, workspace.MarkerDirectory+string(filepath.Separator)) {
			return nil
		}
		raw, err := os.ReadFile(path)
		state[path] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestRepoCreateFromProjectRootLeavesEpicRuntimeUntouched(t *testing.T) {
	root := createWorkspace(t)
	repo := filepath.Join(root, "ply", "main")
	if out, err := exec.Command("git", "init", "-q", "-b", "main", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	definitions := `{"format_version": 1, "projects": [
  {"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [{"id": "ply", "path": "ply/main"}]}]}`
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), []byte(definitions), 0o644); err != nil {
		t.Fatal(err)
	}
	before := workspaceBytes(t, root)
	fake := &fakeEstablish{}
	if _, stderr, err := executeCreate(t, filepath.Join(root, "ply"), fake, "code-map"); err != nil {
		t.Fatalf("stderr %q, error %v", stderr, err)
	}
	if want := (repoestablish.Request{Workspace: root, Project: "ply", RepoName: "code-map"}); len(fake.requests) != 1 || fake.requests[0] != want {
		t.Fatalf("requests %+v", fake.requests)
	}
	if after := workspaceBytes(t, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("workspace changed:\nbefore %q\nafter  %q", before, after)
	}
}

func TestRepoCreatePassesOverridesAndRejectsJSON(t *testing.T) {
	root := createWorkspace(t)
	fake := &fakeEstablish{}
	_, _, err := executeCreate(t, filepath.Join(root, "ply"), fake, "code-map", "--github-owner", "Org", "--leaf", "l", "--branch", "b", "--remote", "r", "--category", "library")
	if want := (repoestablish.Overrides{GitHubOwner: "Org", Leaf: "l", Branch: "b", Remote: "r"}); err != nil || fake.requests[0].Overrides != want || fake.requests[0].Category != "library" {
		t.Fatalf("requests %+v, error %v", fake.requests, err)
	}
	_, stderr, err := executeCreate(t, filepath.Join(root, "ply"), fake, "--json", "code-map")
	if ExitCode(err) != 1 || len(fake.requests) != 1 || stderr != "Error: invalid: JSON output is not supported\n" {
		t.Fatalf("json: stderr %q, error %v", stderr, err)
	}
}

func TestRepoCreateAcceptsPlanningCompanionID(t *testing.T) {
	root := createWorkspace(t)
	fake := &fakeEstablish{}
	_, _, err := executeCreate(t, filepath.Join(root, "ply"), fake, "code-map", "--category", "library", "--planned-by", "team-plan")
	if err != nil || len(fake.requests) != 1 || fake.requests[0].PlannedByRepo != "team-plan" {
		t.Fatalf("requests %+v, error %v", fake.requests, err)
	}
	_, stderr, err := executeCreate(t, filepath.Join(root, "ply"), fake, "code-map", "--category", "library", "--planned-by=")
	if ExitCode(err) != 1 || len(fake.requests) != 1 || !strings.Contains(stderr, "--planned-by requires a planning companion repository ID") {
		t.Fatalf("empty planning companion: requests %+v, stderr %q, error %v", fake.requests, stderr, err)
	}
}

func TestRepoCreateReportsResolvedStepsWithoutRegistryNote(t *testing.T) {
	root := createWorkspace(t)
	resolved := repoestablish.Resolved{Workspace: root, Project: "ply", ProjectRoot: "/p", RepoName: "code-map", Wrapper: "/p/code-map", RepoDir: "/p/code-map/main",
		Leaf: "main", Branch: "main", Remote: "origin", GitHubOwner: "Org"}
	header := "Resolved Project ply: root /p, wrapper /p/code-map, repository /p/code-map/main, owner Org, branch main, remote origin\n"
	fake := &fakeEstablish{result: repoestablish.Result{Resolved: resolved, Steps: []repoestablish.StepResult{{Step: repoestablish.StepWrapper, Changed: true}, {Step: repoestablish.StepInit}}},
		err: &repoestablish.Error{Step: repoestablish.StepGitHub, Err: fmt.Errorf("%w: GitHub repository Org/code-map is PUBLIC", repoestablish.ErrConflict)}}
	stdout, stderr, err := executeCreate(t, filepath.Join(root, "ply"), fake, "code-map")
	if want := header + "wrapper: created\ninit: unchanged\n"; ExitCode(err) != 1 || stdout != want {
		t.Fatalf("stdout %q, want %q, error %v", stdout, want, err)
	}
	if stderr != "Error: github: conflict: GitHub repository Org/code-map is PUBLIC\n" {
		t.Fatalf("stderr %q", stderr)
	}
	// A repository that a planning companion plans for gets none of its own; the output names the companion.
	resolved.PlannedBy = "/plans/all"
	fake.result, fake.err = repoestablish.Result{Resolved: resolved, Steps: []repoestablish.StepResult{{Step: repoestablish.StepMetadata}}}, nil
	stdout, _, err = executeCreate(t, filepath.Join(root, "ply"), fake, "code-map")
	if want := header + "metadata: unchanged\nPlanning repository /plans/all already plans for code-map; none is created\n"; err != nil || stdout != want {
		t.Fatalf("stdout %q, want %q, error %v", stdout, want, err)
	}
	fake.err = &repoestablish.Error{Step: repoestablish.StepPrepare, Err: repoestablish.ErrInvalid}
	fake.result = repoestablish.Result{}
	if stdout, _, _ = executeCreate(t, filepath.Join(root, "ply"), fake, "code-map"); stdout != "" {
		t.Fatalf("prepare failure stdout %q", stdout)
	}
}

func TestRepoCreateHelpSaysItCreatesAPrivateGitHubRepository(t *testing.T) {
	command := newRepoCreateCommand(repoCreateEnv{})
	if !strings.Contains(command.Long, "creates the private GitHub repository through gh") ||
		!strings.Contains(command.Long, "--planned-by <repo-id>") || command.Use != "create <repo-name>" {
		t.Fatalf("help %q", command.Long)
	}
	if found, _, err := newRepoCommand(nil, workspace.SystemDependenciesAt(t.TempDir()), os.UserHomeDir).Find([]string{"create"}); err != nil || found.Name() != "create" {
		t.Fatalf("create is not registered under repo: %v", err)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRepoCreateReturnsOutputErrorAndKeepsOperationError(t *testing.T) {
	root := createWorkspace(t)
	writeErr := errors.New("stdout closed")
	stopped := &repoestablish.Error{Step: repoestablish.StepGitHub, Err: repoestablish.ErrConflict}
	for _, operationErr := range []error{nil, stopped} {
		fake := &fakeEstablish{result: repoestablish.Result{Steps: []repoestablish.StepResult{{Step: repoestablish.StepWrapper, Changed: true}}}, err: operationErr}
		command := newRepoCreateCommand(repoCreateEnv{workspace: workspace.SystemDependenciesAt(filepath.Join(root, "ply")), run: fake.run})
		command.SetOut(failingWriter{writeErr})
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"code-map"})
		command.SilenceUsage, command.SilenceErrors = true, true
		err := command.Execute()
		if !errors.Is(err, writeErr) || operationErr != nil && !errors.Is(err, operationErr) {
			t.Fatalf("operation error %v: got %v", operationErr, err)
		}
	}
}
