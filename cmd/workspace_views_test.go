package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
	"github.com/spf13/cobra"
)

type viewCWD struct {
	workspace.FileSystem
	root string
}

func (f viewCWD) Getwd() (string, error) { return f.root, nil }

func viewFixture(t *testing.T) (taskwork.Dependencies, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	if _, err := workspace.Init(d.Dependencies); err != nil {
		t.Fatal(err)
	}
	return d, root
}

func runWorkspaceView(t *testing.T, d taskwork.Dependencies, args ...string) (string, error) {
	t.Helper()
	c := newWorkspaceCommand(d)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SilenceErrors = true
	c.SilenceUsage = true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

type workspaceListClock struct{ instant time.Time }

func (c workspaceListClock) Now() time.Time { return c.instant }

type workspaceListIDs struct{ taskwork.WorkItemIDSource }

func (workspaceListIDs) NewWorktreeID() (taskwork.WorktreeID, error) {
	return "wt_11111111111111111111111111111111", nil
}

func TestWorkspaceListJSONWithRegisteredWork(t *testing.T) {
	d, root := viewFixture(t)
	const timestamp = "2026-12-01T12:00:00Z"
	instant, err := time.Parse(time.RFC3339, timestamp)
	if err != nil {
		t.Fatal(err)
	}
	d.WorkClock = workspaceListClock{instant}
	d.WorkIDs = workspaceListIDs{d.WorkIDs}
	repo := filepath.Join(root, "repo")
	epic := filepath.Join(root, "epic")
	if err := os.Mkdir(repo, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		const name, email = "Fixture", "fixture@example.invalid"
		options := []string{"-C", repo, "-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + os.DevNull}
		cmd := exec.Command("git", append(options, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME="+name, "GIT_AUTHOR_EMAIL="+email, "GIT_AUTHOR_DATE="+timestamp,
			"GIT_COMMITTER_NAME="+name, "GIT_COMMITTER_EMAIL="+email, "GIT_COMMITTER_DATE="+timestamp,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main", "--object-format=sha1")
	git("commit", "-q", "--allow-empty", "-m", "Fixture")
	oid := git("rev-parse", "HEAD")
	git("worktree", "add", "-q", "-b", "epic", epic)
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, args...)
		if err != nil {
			t.Fatalf("workspace %v: %v", args, err)
		}
		return out
	}
	run("project", "add", "example", "--name", "Example", "--wrapper", root, "--repo", "code="+repo, "--category", "code=library")
	run("epic", "adopt", "epic", "--title", "Epic", "--project", "example", "--repo", "code", "--worktree", epic, "--ref", "refs/heads/epic", "--expected-oid", oid)
	if _, err := taskwork.CreateTask(d, taskwork.TaskCreateInput{
		TaskID: "task", Title: "Task", Description: "Fixture", ParentEpicID: "epic", ProjectID: "example", RepoID: "code",
	}); err != nil {
		t.Fatal(err)
	}

	for _, kind := range []string{"epic", "worktree"} {
		t.Run(kind, func(t *testing.T) {
			out := run(kind, "list", "--project", "example", "--format", "json")
			out = strings.ReplaceAll(out, root, "<workspace>")
			var got bytes.Buffer
			if err := json.Indent(&got, []byte(out), "", "  "); err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join("testdata", "workspace-"+kind+"-list.json"))
			if err != nil || !bytes.Equal(got.Bytes(), want) {
				t.Fatalf("workspace %s list JSON changed (%v)\nwant:\n%s\ngot:\n%s", kind, err, want, got.Bytes())
			}
		})
	}
}

func TestWorkspaceViewsRejectInvalidArgumentsBeforeDependencies(t *testing.T) {
	for _, args := range [][]string{
		{"status", "--format", "yaml"}, {"status", "extra"},
		{"attention", "--format", "yaml"}, {"attention", "--project", ""},
		{"journal", "recent", "--since", "tomorrow"}, {"journal", "recent", "--limit", "-1"},
		{"worktree", "list", "--repo", ""},
		{"task", "list", "--progress", "--ready"}, {"task", "list", "--progress", "--format", "yaml"},
		{"task", "show", "--progress", "Bad"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, err := runWorkspaceView(t, taskwork.Dependencies{}, args...)
			if err == nil || out != "" {
				t.Fatalf("err=%v stdout=%q", err, out)
			}
			if strings.Contains(err.Error(), "dependencies") {
				t.Fatalf("accessed dependencies before validating input: %v", err)
			}
		})
	}
}

func TestWorkspaceViewsEmptyCollectionsAreJSONAndReadOnly(t *testing.T) {
	d, root := viewFixture(t)
	for _, tt := range []struct {
		args             []string
		kind, collection string
		version          float64
	}{
		{[]string{"task", "list", "--progress"}, "WorkspaceTaskProgressListReadback@1", "tasks", 1},
		{[]string{"epic", "list"}, "WorkspaceEpicListReadback@2", "epics", 2},
		{[]string{"attention"}, "WorkspaceAttentionReadback@1", "items", 1},
		{[]string{"overview"}, "WorkspaceOverviewReadback@1", "tasks", 1},
		{[]string{"journal", "recent"}, "WorkspaceActivityReadback@1", "events", 1},
		{[]string{"worktree", "list"}, "WorkspaceWorktreeListReadback@1", "worktrees", 1},
	} {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			out, err := runWorkspaceView(t, d, append(tt.args, "--format", "json")...)
			if err != nil {
				t.Fatal(err)
			}
			var v map[string]any
			if err := json.Unmarshal([]byte(out), &v); err != nil {
				t.Fatal(err)
			}
			if v["kind"] != tt.kind || v["schema_version"] != tt.version {
				t.Fatalf("wrong envelope: %s", out)
			}
			rows, ok := v[tt.collection].([]any)
			if !ok || len(rows) != 0 {
				t.Fatalf("empty collection: %s", out)
			}
		})
	}
	entries, err := os.ReadDir(filepath.Join(root, ".ply"))
	if err != nil {
		t.Fatal(err)
	}
	// init leaves projects.lock beside the marker; reads add nothing.
	if len(entries) != 2 || entries[0].Name() != "projects.lock" || entries[1].Name() != "workspace.yaml" {
		t.Fatalf("reads created state: %v", entries)
	}
}

func TestWorkspaceStatusExposesChangeScope(t *testing.T) {
	d, _ := viewFixture(t)
	out, err := runWorkspaceView(t, d, "status", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatal(err)
	}
	if v["kind"] != "WorkspaceStatusReadback@1" || v["scope"] != "registered_ply_facts" || v["registry_sha256"] == nil {
		t.Fatalf("status: %s", out)
	}
}

func TestCapabilitiesRetainCoreAndAdvertiseReadExtensions(t *testing.T) {
	catalog := coreCapabilities(capabilityBuild{Version: "test"})
	encoded, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Operations []capabilityOperation `json:"operations"`
		Extensions []capabilityOperation `json:"read_extensions"`
	}
	if err := json.Unmarshal(encoded, &v); err != nil {
		t.Fatal(err)
	}
	if len(v.Operations) != 5 {
		t.Fatal("legacy core catalog changed")
	}
	want := map[string]bool{"task.list:progress": false, "task.show:progress": false, "attention:default": false, "epic.list:default": false, "journal.recent:default": false, "worktree.list:default": false, "module.list:default": false, "status:default": false, "workflow.status:default": false, "machine.status:default": false, "machine.status:processes": false, "machine.history:default": false, "backlog.export:default": false}
	tree := &cobra.Command{Use: "ply"}
	tree.AddCommand(newWorkspaceCommand(taskwork.Dependencies{}), newWorkflowCommand(), newMachineCommand(nil, nil, nil, nil), newBacklogCommand(workspace.Dependencies{}))
	for _, op := range v.Extensions {
		command, remaining, err := tree.Find(op.Command)
		if err != nil || len(remaining) != 0 || command.Flags().Lookup("format") == nil {
			t.Fatalf("extension does not resolve: %+v, %v", op, err)
		}
		key := op.ID + ":" + op.Mode
		if _, ok := want[key]; ok {
			want[key] = true
		}
		if op.Effect != "read" {
			t.Fatalf("advertised a mutation: %+v", op)
		}
		if len(op.ResultSchemas) == 0 {
			t.Fatalf("extension without result schema: %+v", op)
		}
		if op.ID == "workflow.status" && (command.CommandPath() != "ply workflow status" || len(op.ResultSchemas) != 1 || op.ResultSchemas[0].Kind != "WorkflowStatusReadback@1") {
			t.Fatalf("workflow status advertised the wrong command or contract: %+v", op)
		}
		if op.ID == "machine.history" && (command.CommandPath() != "ply machine history" || len(op.ResultSchemas) != 1 ||
			op.ResultSchemas[0].Kind != machine.HistoryKind || op.ResultSchemas[0].SchemaVersion == nil || *op.ResultSchemas[0].SchemaVersion != 1) {
			t.Fatalf("machine history advertised the wrong command or contract: %+v", op)
		}
		for _, flag := range append(append([]string{}, op.Filters...), op.Selectors...) {
			if command.Flags().Lookup(strings.TrimPrefix(flag, "--")) == nil {
				t.Fatalf("extension advertises unsupported flag %s: %+v", flag, op)
			}
		}
	}
	for id, present := range want {
		if !present {
			t.Fatalf("missing %s", id)
		}
	}
}

func TestCapabilitiesAdvertiseTaskAndEpicReadbacks(t *testing.T) {
	type result struct {
		Kind    string `json:"kind"`
		Version *int   `json:"schema_version"`
	}
	one := 1
	for _, tc := range []struct {
		id        string
		command   []string
		selectors []string
		schemas   []result
	}{
		{"task.spec.list", []string{"workspace", "task", "spec", "list"}, []string{},
			[]result{{"WorkspaceTaskSpecListReadback@1", &one}}},
		{"task.spec.show", []string{"workspace", "task", "spec", "show"}, []string{"--spec", "--revision"},
			[]result{{"WorkspaceTaskSpecReadback@1", &one}, {"WorkspaceTaskSpecReadback@2", &one}}},
		{"task.journal.show", []string{"workspace", "task", "journal", "show"}, []string{},
			[]result{{"ply.workspace.task-journal-snapshot", &one}}},
		{"epic.show", []string{"workspace", "epic", "show"}, []string{},
			[]result{{"WorkspaceEpicReadback@1", nil}, {"WorkspaceEpicReadback@2", nil}, {"WorkspaceEpicReadback@3", nil}}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			catalog := coreCapabilities(capabilityBuild{})
			for _, operation := range catalog.ReadExtensions {
				if operation.ID != tc.id {
					continue
				}
				if !slices.Equal(operation.Command, tc.command) || !slices.Equal(operation.Selectors, tc.selectors) ||
					!slices.Contains(operation.Formats, "json") || operation.Mode != "default" {
					t.Errorf("unexpected operation: %+v", operation)
				}
				var got []result
				for _, schema := range operation.ResultSchemas {
					got = append(got, result{schema.Kind, schema.SchemaVersion})
				}
				if !reflect.DeepEqual(got, tc.schemas) {
					raw, _ := json.Marshal(got)
					want, _ := json.Marshal(tc.schemas)
					t.Errorf("schemas = %s, want %s", raw, want)
				}
				return
			}
			t.Errorf("%s missing from read_extensions", tc.id)
		})
	}
}

func TestWorkspaceOverviewTextShowsStaleWorkOnlyWhenThereIsSome(t *testing.T) {
	d, _ := viewFixture(t)
	out, err := runWorkspaceView(t, d, "overview")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "Stale Epics") || strings.Contains(out, "Stale plans") {
		t.Fatalf("empty stale part shown: %q", out)
	}
	if rows := overviewStaleRows(workspaceview.Stale{Epics: []workspaceview.StaleEpic{}, Plans: []workspaceview.StalePlan{}}); len(rows) != 0 {
		t.Fatalf("empty stale part gave rows: %q", rows)
	}
	stale := workspaceview.Stale{
		Epics: []workspaceview.StaleEpic{{EpicID: "old", ProjectID: "ply", Worktrees: []workspaceview.StaleWorktree{{RepoID: "ply", Locator: "/w/old"}}, AgeDays: 12}},
		Plans: []workspaceview.StalePlan{{ProjectID: "ply", PlanID: "PLAN-4", Title: "Old plan", Owner: "planner", AgeDays: 9}},
	}
	want := []string{
		"Stale Epics (no registered change for more than 7 days):",
		"  old (ply: /w/old), 12 days",
		"Stale plans (active, not updated for more than 7 days):",
		"  ply:PLAN-4 Old plan, owner planner, 9 days",
	}
	if got := overviewStaleRows(stale); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}
	stale.Plans = []workspaceview.StalePlan{}
	if got := overviewStaleRows(stale); !reflect.DeepEqual(got, want[:2]) {
		t.Fatalf("rows without plans = %q", got)
	}
}

func TestWorkspaceEpicAndWorktreeListsIsolateAnUnreadableProject(t *testing.T) {
	root := createAssignmentWorkspace(t)
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	repo := filepath.Join(root, "a", "app")
	epic := filepath.Join(root, "a", "epic")
	otherRepo := filepath.Join(root, "a", "lib")
	loopGit(t, otherRepo, "init", "-b", "main")
	loopGit(t, otherRepo, "commit", "--allow-empty", "-m", "fixture")
	loopGit(t, repo, "init", "-b", "main")
	loopGit(t, repo, "commit", "--allow-empty", "-m", "fixture")
	oid := strings.TrimSpace(loopGit(t, repo, "rev-parse", "HEAD"))
	loopGit(t, repo, "worktree", "add", "-b", "epic", epic)
	if out, err := runWorkspaceView(t, d, "epic", "adopt", "epic", "--title", "Epic", "--project", "a", "--repo", "a-app",
		"--worktree", epic, "--ref", "refs/heads/epic", "--expected-oid", oid); err != nil {
		t.Fatalf("adopt: %s %v", out, err)
	}
	blockProjectRegister(t, root, filepath.Join("work", workspace.WorkItemsFile))
	for _, tc := range []struct{ command, rows string }{{"epic", "epics"}, {"worktree", "worktrees"}} {
		t.Run(tc.command, func(t *testing.T) {
			out, err := runWorkspaceView(t, d, tc.command, "list", "--format", "json")
			assertProjectOutcomes(t, out, tc.rows, err)
		})
	}
}
