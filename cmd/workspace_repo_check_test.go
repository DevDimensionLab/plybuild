package cmd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// gitInitDir makes dir a Git repository with an empty work tree, and with a
// .gitignore holding ignore when it is not empty.
func gitInitDir(t *testing.T, dir, ignore string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command("git", "-c", "core.hooksPath=/dev/null", "-C", dir, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("fixture Git: %v: %s", err, b)
	}
	if ignore != "" {
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(ignore), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// repoCheckFixture is a workspace with Project project and the repos given
// by ID and .gitignore content.
func repoCheckFixture(t *testing.T, repos [][2]string) (taskwork.Dependencies, string) {
	t.Helper()
	d, root := viewFixture(t)
	inputs := []workspace.RepoInput{}
	for _, r := range repos {
		gitInitDir(t, filepath.Join(root, r[0]), r[1])
		inputs = append(inputs, workspace.RepoInput{RepoID: workspace.RepoID(r[0]), Path: filepath.Join(root, r[0])})
	}
	if _, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "project", Name: "Repo check", Wrapper: root, Repos: inputs}); err != nil {
		t.Fatal(err)
	}
	return d, root
}

type repoCheckOutput struct {
	Kind    string `json:"kind"`
	Project string `json:"project"`
	Status  string `json:"status"`
	Repos   []struct {
		Repo    *string `json:"repo"`
		Locator string  `json:"locator"`
		Status  string  `json:"status"`
	} `json:"repos"`
}

func TestWorkspaceRepoCheckReportsBuildNotIgnored(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"ignored", ".build/\n"}, {"plain", "*.log\n"}, {"gone", ""}})
	// A planning repository that is no registered repository is checked too;
	// one that is, is checked once.
	gitInitDir(t, filepath.Join(root, "plan"), "")
	for _, locator := range []string{filepath.Join(root, "plan"), filepath.Join(root, "ignored")} {
		if _, err := workspace.UpdateProjectMetadata(d.Dependencies, workspace.ProjectMetadataInput{Operation: workspace.ProjectCompanionAdd, ProjectID: "project", Role: workspace.CompanionPlanning, Locator: locator}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("repo check with findings: err %v", err)
	}
	var v repoCheckOutput
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Kind != "PlyRepoCheck@1" || v.Project != "project" || v.Status != "findings" {
		t.Fatalf("repo check output %q: %v", out, err)
	}
	got := []string{}
	for _, r := range v.Repos {
		id := "-"
		if r.Repo != nil {
			id = *r.Repo
		}
		got = append(got, id+" "+strings.TrimPrefix(r.Locator, root)+" "+r.Status)
	}
	want := []string{"gone /gone missing", "ignored /ignored ok", "plain /plain build_not_ignored", "- /plan build_not_ignored"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("repo check rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestWorkspaceRepoCheckReportsAPlannerRepoThatIsNoPlanningCompanion(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"app", ".build/\n"}, {"plan", ".build/\n"}, {"marked", ".build/\n"}})
	if _, err := workspace.UpdateProjectMetadata(d.Dependencies, workspace.ProjectMetadataInput{Operation: workspace.ProjectCompanionAdd, ProjectID: "project", Role: workspace.CompanionPlanning, Locator: filepath.Join(root, "marked")}); err != nil {
		t.Fatal(err)
	}
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Agents = []workspacedef.Agent{
			{Name: "dev", Role: "developer", Repo: "app", Work: "standard"},
			{Name: "plan", Role: "planner", Repo: "plan", Work: "standard"},
			{Name: "marked", Role: "planner", Repo: "marked", Work: "standard"},
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	fix := "ply workspace project companion add project --role planning --path " + filepath.Join(root, "plan")

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("repo check with a planner repo outside the planning companions: err %v", err)
	}
	var v struct {
		Status string `json:"status"`
		Repos  []struct {
			Repo       string            `json:"repo"`
			Status     string            `json:"status"`
			Deviations []string          `json:"deviations"`
			Fixes      map[string]string `json:"fixes"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Status != "findings" || len(v.Repos) != 3 {
		t.Fatalf("repo check output %q: %v", out, err)
	}
	for _, r := range v.Repos {
		var wantDeviations []string
		var wantFixes map[string]string
		if r.Repo == "plan" {
			wantDeviations, wantFixes = []string{"planning_companion_missing"}, map[string]string{"planning_companion_missing": fix}
		}
		if r.Status != "ok" || !reflect.DeepEqual(r.Deviations, wantDeviations) || !reflect.DeepEqual(r.Fixes, wantFixes) {
			t.Fatalf("repo %s: %+v", r.Repo, r)
		}
	}

	text, _ := runWorkspaceView(t, d, "repo", "check", "--project", "project")
	if !strings.Contains(text, "plan: ok; planning_companion_missing: "+fix+"\n") || !strings.Contains(text, "app: ok\n") {
		t.Fatalf("repo check text %q", text)
	}
}

func TestWorkspaceRepoCheckPassesWhenEveryRepoIgnoresBuild(t *testing.T) {
	t.Parallel()
	d, _ := repoCheckFixture(t, [][2]string{{"one", ".build/\n"}, {"two", "/.build\n"}})

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project")
	if err != nil {
		t.Fatalf("repo check without findings: %v\n%s", err, out)
	}
	if !strings.Contains(out, "one: ok") || !strings.Contains(out, "two: ok") {
		t.Fatalf("repo check text %q", out)
	}
}
