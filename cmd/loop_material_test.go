package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func projectLoopStore(t *testing.T) loop.Store {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	store, err := loop.Open("a", project.Data())
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func loopRunMaterial(t *testing.T, job, id string) []loop.Material {
	t.Helper()
	runs, err := projectLoopStore(t).Runs(job, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.ID == id {
			return run.Material
		}
	}
	t.Fatalf("no run %s of %s", id, job)
	return nil
}

// storeLoopRun stores an ended run of job in Project a, as a wake run leaves it.
func storeLoopRun(t *testing.T, job, id string) {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Loop()
	if err != nil {
		t.Fatal(err)
	}
	ended := registerNow
	run := loop.Run{Kind: loop.RunKind, SchemaVersion: 1, ID: id, Project: "a", Job: job, Status: loop.OK, StartedAt: registerNow, EndedAt: &ended, Trigger: "schedule"}
	contents, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "runs", job), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "runs", job, id+".json"), contents, 0o644); err != nil {
		t.Fatal(err)
	}
}

func runBacklogWrite(t *testing.T, root, stdin string, args ...string) {
	t.Helper()
	command := newBacklogCommand(workspace.SystemDependenciesAt(root))
	command.SilenceUsage, command.SilenceErrors = true, true
	command.SetOut(&bytes.Buffer{})
	var stderr bytes.Buffer
	command.SetErr(&stderr)
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(append(args, "--project", "a"))
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr: %s", stderr.String())
	}
}

func writeAllMaterial(t *testing.T, root string) []loop.Material {
	t.Helper()
	item := runBacklogAdd(t, root)
	runBacklogWrite(t, root, "Notat\n", "note", item.ID)
	runBacklogWrite(t, root, "", "status", item.ID, "--value", "done")
	runBacklogWrite(t, root, "", "archive", item.ID, "--group", "g", "--new-group")
	learning := runLearningAdd(t)
	if _, err := runAgentLearning(t, "remove", "planner", learning.ID); err != nil {
		t.Fatal(err)
	}
	return []loop.Material{
		{Effect: loop.Created, Kind: loop.BacklogItemMaterial, Project: "a", ID: item.ID},
		{Effect: loop.Changed, Kind: loop.BacklogItemMaterial, Project: "a", ID: item.ID},
		{Effect: loop.Removed, Kind: loop.BacklogItemMaterial, Project: "a", ID: item.ID},
		{Effect: loop.Created, Kind: loop.LearningMaterial, Project: "a", Agent: "planner", ID: learning.ID},
		{Effect: loop.Removed, Kind: loop.LearningMaterial, Project: "a", Agent: "planner", ID: learning.ID},
	}
}

func TestWritesInARunningLoopRunRecordTheirMaterialOnIt(t *testing.T) {
	root := originWorld(t)
	writeLoopRun(t, "sweep", loop.Running, true)
	t.Setenv(loop.RunIDEnv, loopRunID)
	want := writeAllMaterial(t, root)
	if got := loopRunMaterial(t, "sweep", loopRunID); !slices.Equal(got, want) {
		t.Fatalf("material %+v, want %+v", got, want)
	}
}

func TestAWriteWithARunIDThatIsNotRunningRecordsNoMaterial(t *testing.T) {
	root := originWorld(t)
	addWakeJob(t, "backlog-round")
	writeLoopRun(t, "backlog-round", loop.OK, false)
	takeWokenAssignment(t, root, registerNow, "loop:a/backlog-round", "loop-run:"+loopRunID)
	t.Setenv(loop.RunIDEnv, loopRunID)
	runBacklogAdd(t, root)
	if got := loopRunMaterial(t, "backlog-round", loopRunID); len(got) != 0 {
		t.Fatalf("material %+v", got)
	}
}

func addWakeJob(t *testing.T, id string) {
	t.Helper()
	if _, err := projectLoopStore(t).Add(loop.Job{ID: id, Type: loop.WakeJob, Owner: "planner", Enabled: true, Schedule: "0 * * * *"}); err != nil {
		t.Fatal(err)
	}
}

func addWakeMessage(t *testing.T, refs ...string) string {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	added, err := assignment.Open(dir).Add("Vekking", "Tekst\n", []string{"a-app"}, nil, refs...)
	if err != nil {
		t.Fatal(err)
	}
	return added.ID
}

// takeAt takes id at at through ply assignment take, as this session, and
// gives its stderr.
func takeAt(t *testing.T, root string, at time.Time, id string) string {
	t.Helper()
	command := newAssignmentCommand(workspace.SystemDependenciesAt(root), func() time.Time { return at })
	command.SilenceUsage, command.SilenceErrors = true, true
	command.SetOut(&bytes.Buffer{})
	var stderr bytes.Buffer
	command.SetErr(&stderr)
	command.SetArgs([]string{"take", id, "--revision", "0", "--project", "a"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	return stderr.String()
}

func takeWokenAssignment(t *testing.T, root string, at time.Time, refs ...string) (id, stderr string) {
	t.Helper()
	id = addWakeMessage(t, refs...)
	return id, takeAt(t, root, at, id)
}

func TestWritesInASessionWokenByALoopRunRecordTheirMaterialOnThatRun(t *testing.T) {
	root := originWorld(t)
	addWakeJob(t, "backlog-round")
	writeLoopRun(t, "backlog-round", loop.OK, false)
	if _, stderr := takeWokenAssignment(t, root, registerNow, "loop:a/backlog-round", "loop-run:"+loopRunID); stderr != "" {
		t.Fatalf("take stderr: %s", stderr)
	}
	want := writeAllMaterial(t, root)
	if got := loopRunMaterial(t, "backlog-round", loopRunID); !slices.Equal(got, want) {
		t.Fatalf("material %+v, want %+v", got, want)
	}
}

// Two wake messages taken in the same second: the one taken last decides,
// also when it has the lower number.
func TestTheRunOfTheWakeTakenLastGetsTheMaterial(t *testing.T) {
	root := originWorld(t)
	addWakeJob(t, "backlog-round")
	lower, higher := loopRunID, "bcdefghijklmnopqrstuvwxyza"
	storeLoopRun(t, "backlog-round", lower)
	storeLoopRun(t, "backlog-round", higher)
	first := addWakeMessage(t, "loop:a/backlog-round", "loop-run:"+lower)
	second := addWakeMessage(t, "loop:a/backlog-round", "loop-run:"+higher)
	at := time.Date(2026, 12, 28, 5, 0, 0, 100_000_000, time.UTC)
	takeAt(t, root, at, second)
	takeAt(t, root, at.Add(100*time.Millisecond), first)
	item := runBacklogAdd(t, root)
	want := []loop.Material{{Effect: loop.Created, Kind: loop.BacklogItemMaterial, Project: "a", ID: item.ID}}
	if got := loopRunMaterial(t, "backlog-round", lower); !slices.Equal(got, want) {
		t.Fatalf("run of %s taken last has %+v", first, got)
	}
	if got := loopRunMaterial(t, "backlog-round", higher); len(got) != 0 {
		t.Fatalf("run of %s taken first has %+v", second, got)
	}
}

func TestAFailureMessageOfAJobThatIsNotAWakeJobBindsNoRun(t *testing.T) {
	root := originWorld(t)
	writeLoopRun(t, "sweep", loop.Failed, false)
	if _, err := projectLoopStore(t).Add(loop.Job{ID: "sweep", Title: "Sweep", Enabled: true, Schedule: "0 3 * * *", Provider: "claude", CWD: root, PromptFile: "AGENTS.md", MaxDuration: "1m"}); err != nil {
		t.Fatal(err)
	}
	if _, stderr := takeWokenAssignment(t, root, registerNow, "loop:a/sweep", "loop-run:"+loopRunID); stderr != "" {
		t.Fatalf("take stderr: %s", stderr)
	}
	runBacklogAdd(t, root)
	if got := loopRunMaterial(t, "sweep", loopRunID); len(got) != 0 {
		t.Fatalf("material %+v", got)
	}
}

func TestTakingAWakeMessageWhoseRunIsGoneWarnsAndTakesIt(t *testing.T) {
	root := originWorld(t)
	addWakeJob(t, "backlog-round")
	id, stderr := takeWokenAssignment(t, root, registerNow, "loop:a/backlog-round", "loop-run:"+loopRunID)
	if !strings.Contains(stderr, "warning: the ply loop run of "+id+" could not be noted") {
		t.Fatalf("take stderr: %s", stderr)
	}
	runBacklogWrite(t, root, "Tekst\n", "add", "--agent", "planner", "--no-repo", "--title", "Sak")
}

func TestLoopRunRefsNeedTheJobAndTheRun(t *testing.T) {
	if run, ok := loopRunRefs([]string{"x", "loop:a/backlog-round", "loop-run:r"}); !ok || run.project != "a" || run.job != "backlog-round" || run.run != "r" {
		t.Fatalf("refs gave %+v, %v", run, ok)
	}
	for _, refs := range [][]string{{"loop-run:r"}, {"loop:a/j"}, {"loop:j", "loop-run:r"}} {
		if _, ok := loopRunRefs(refs); ok {
			t.Fatalf("%v named a run", refs)
		}
	}
}

func TestPublishAndObserveInALoopRunRecordTheirMaterialOnIt(t *testing.T) {
	root := originWorld(t)
	writeLoopRun(t, "sweep", loop.Running, true)
	t.Setenv(loop.RunIDEnv, loopRunID)
	dir := producerDir(t, root, "review", map[string]string{"index.md": "# Kart"})
	published := publishJSON(t, root, "--repo", "a-app", "--category", "code-map", "--agent", "planner", "--dir", dir, "--entry", "index.md", "--title", "Kart")
	draft, err := runIntelligence(t, root, "", "draft", "--project", "a", "--kind", "observation",
		"--repo", "a-app", "--activity", "PLAN-1/s1", "--role", "author", "--provider", "claude")
	if err != nil {
		t.Fatal(err)
	}
	var post map[string]any
	if err := json.Unmarshal([]byte(draft), &post); err != nil {
		t.Fatal(err)
	}
	post["situation"], post["observation"], post["limitations"] = "Testing.", "It works.", "One run."
	post["evidence"] = []any{map[string]any{"basis": "direct", "ref": "cmd test", "detail": "Ran it."}}
	filled, _ := json.Marshal(post)
	for range 2 {
		if _, err := runIntelligence(t, root, string(filled), "observe", "--project", "a", "--file", "-"); err != nil {
			t.Fatal(err)
		}
	}
	want := []loop.Material{
		{Effect: loop.Created, Kind: loop.PublicationMaterial, Project: "a", Repo: "a-app", Agent: "planner", Category: "code-map", Run: published.Run},
		{Effect: loop.Created, Kind: loop.ObservationMaterial, Project: "a", ID: post["id"].(string)},
	}
	if got := loopRunMaterial(t, "sweep", loopRunID); !slices.Equal(got, want) {
		t.Fatalf("material %+v, want %+v", got, want)
	}
}

func TestAWriteThatChangesNothingRecordsNoChange(t *testing.T) {
	root := originWorld(t)
	writeLoopRun(t, "sweep", loop.Running, true)
	t.Setenv(loop.RunIDEnv, loopRunID)
	item := runBacklogAdd(t, root)
	runBacklogWrite(t, root, "", "status", item.ID, "--value", "open")
	runBacklogWrite(t, root, "", "agent", item.ID, "planner")
	runBacklogWrite(t, root, "", "type", item.ID, "--clear")
	runBacklogWrite(t, root, "", "priority", item.ID, "--clear")
	runBacklogWrite(t, root, "", "tags", item.ID, "--clear")
	runBacklogWrite(t, root, "", "wait", item.ID, "--clear")
	created := loop.Material{Effect: loop.Created, Kind: loop.BacklogItemMaterial, Project: "a", ID: item.ID}
	if got := loopRunMaterial(t, "sweep", loopRunID); !slices.Equal(got, []loop.Material{created}) {
		t.Fatalf("material after writes without change %+v", got)
	}
	runBacklogWrite(t, root, "", "priority", item.ID, "4")
	runBacklogWrite(t, root, "", "priority", item.ID, "4")
	changed := loop.Material{Effect: loop.Changed, Kind: loop.BacklogItemMaterial, Project: "a", ID: item.ID}
	if got := loopRunMaterial(t, "sweep", loopRunID); !slices.Equal(got, []loop.Material{created, changed}) {
		t.Fatalf("material after a change %+v", got)
	}
}
