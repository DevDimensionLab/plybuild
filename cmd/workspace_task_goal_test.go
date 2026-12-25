package cmd

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

func TestGoalRegisterRequiresEveryExecutorFlag(t *testing.T) {
	d, _, worktree, _, _ := goalStartFixture(t)
	root := filepath.Dir(worktree)
	base := []string{"task", "goal", "register", "required", "--spec", "required-v1", "--title", "T", "--objective", "O",
		"--criterion", "C", "--project", "example", "--repo", "code", "--epic", "work"}
	executor := []string{"--provider", "codex", "--model", "gpt-6-astra", "--effort", "high"}
	for i := 0; i < len(executor); i += 2 {
		for _, missing := range []string{"omitted", "empty", "blank"} {
			for _, apply := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/apply=%t", executor[i], missing, apply), func(t *testing.T) {
					args := append(append([]string{}, base...), executor[:i]...)
					if missing != "omitted" {
						value := ""
						if missing == "blank" {
							value = " "
						}
						args = append(args, executor[i], value)
					}
					args = append(args, executor[i+2:]...)
					if apply {
						args = append(args, "--apply")
					}
					before := mr05Snapshot(t, root)
					out, err := runWorkspaceView(t, d, args...)
					if err == nil || !strings.Contains(err.Error(), "goal_executor_required:") || !strings.Contains(err.Error(), executor[i]) {
						t.Fatalf("register result = %q, %v; want goal_executor_required for %s", out, err, executor[i])
					}
					if !reflect.DeepEqual(before, mr05Snapshot(t, root)) {
						t.Fatal("refused registration changed the workspace")
					}
				})
			}
		}
	}
}

func TestGoalRegisterPublishesInitialProblemForUnusedTask(t *testing.T) {
	d, _, worktree, _, _ := goalStartFixture(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	const title = "Task title"
	const description = "Task description"
	target := []string{"--project", "example", "--repo", "code", "--epic", "work"}
	run(append([]string{"task", "create", "unused", "--title", title, "--description", description}, target...)...)
	args := append([]string{"task", "goal", "register", "unused", "--spec", "unused-v1", "--title", "Goal title",
		"--objective", "Goal objective", "--criterion", "Goal criterion", "--provider", "claude", "--model", "opus",
		"--effort", "medium", "--format", "json"}, target...)
	before := mr05Snapshot(t, filepath.Dir(worktree))
	var preview taskwork.FirstGoalResult
	if err := json.Unmarshal([]byte(run(args...)), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Applied || preview.Problem != nil || !reflect.DeepEqual(preview.Effects, []string{"publish initial Problem", "publish first Goal", "append exact Goal to queue"}) {
		t.Fatalf("unexpected preview: %#v", preview)
	}
	if text := run(append(append([]string{}, args...), "--format", "text")...); !strings.Contains(text, "Effect: publish initial Problem\n") {
		t.Fatalf("text preview did not show the initial Problem effect: %s", text)
	}
	if !reflect.DeepEqual(before, mr05Snapshot(t, filepath.Dir(worktree))) {
		t.Fatal("preview changed the workspace")
	}
	t.Logf("preview effects: %q", preview.Effects)
	var applied taskwork.FirstGoalResult
	apply := append(append([]string{}, args...), "--apply", "--confirmation", preview.Confirmation)
	if err := json.Unmarshal([]byte(run(apply...)), &applied); err != nil {
		t.Fatal(err)
	}
	if !applied.Applied || applied.Problem == nil || applied.Problem.Revision != 1 || applied.Contract == nil || applied.Contract.Problem != *applied.Problem {
		t.Fatalf("Goal did not bind the new Problem: %#v", applied)
	}
	var problem struct {
		Revision struct {
			Title   string
			Summary string
		}
	}
	if err := json.Unmarshal([]byte(run("task", "problem", "show", "unused", "--format", "json")), &problem); err != nil {
		t.Fatal(err)
	}
	if problem.Revision.Title != title || problem.Revision.Summary != description {
		t.Fatalf("Problem should use Task title and description: %#v", problem.Revision)
	}
	var retried taskwork.FirstGoalResult
	if err := json.Unmarshal([]byte(run(apply...)), &retried); err != nil {
		t.Fatal(err)
	}
	if !retried.Applied || !reflect.DeepEqual(retried.Problem, applied.Problem) || retried.Goal != applied.Goal || retried.Queue.Revision != applied.Queue.Revision {
		t.Fatalf("retry changed the registered Problem, Goal or queue: %#v", retried)
	}
}

func TestGoalRegisterJSONErrorLeavesStdoutEmpty(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	out, err := runWorkspaceView(t, d, "task", "goal", "register", "invalid", "--spec", "invalid-v1",
		"--title", "Goal title", "--objective", "Goal objective", "--criterion", "Goal criterion",
		"--project", "example", "--repo", "code", "--epic", "work", "--format", "json")
	if err == nil || !strings.Contains(err.Error(), "goal_executor_required:") {
		t.Fatalf("want goal_executor_required, got %v", err)
	}
	if out != "" {
		t.Fatalf("stdout on error = %q, want empty", out)
	}
}

// Uses only the supplied make-built CLI and ordinary public registration
// commands. No provider, process inventory, Herdr or sandbox is exercised.
func TestFirstGoalCandidateCLIRegistrationAndReadOnlyReadiness(t *testing.T) {
	firstGoalCLIJourney(t, false)
}

func TestExistingFirstGoalCandidateCLIRegistrationAndReadOnlyReadiness(t *testing.T) {
	firstGoalCLIJourney(t, true)
}

func firstGoalCLIJourney(t *testing.T, existing bool) {
	t.Helper()
	binary := os.Getenv("PLY_CANDIDATE_BINARY")
	if binary == "" {
		t.Skip("opt-in CLI fixture: set PLY_CANDIDATE_BINARY to the actual make-built candidate; native acceptance requires it")
	}
	f := newPlanCLI(t, binary)
	repo := filepath.Join(f.root, "repo")
	if e := os.Mkdir(repo, 0700); e != nil {
		t.Fatal(e)
	}
	f.git(t, repo, "init", "-b", "epic")
	mustPlanWrite(t, filepath.Join(repo, "README.md"), "fixture\n", 0600)
	f.git(t, repo, "add", "README.md")
	f.git(t, repo, "commit", "-m", "fixture")
	oid := f.git(t, repo, "rev-parse", "HEAD")
	f.success(t, f.root, "workspace", "init")
	f.success(t, f.root, "workspace", "project", "add", "example", "--name", "Example", "--wrapper", f.root, "--repo", "code="+repo, "--category", "code=library")
	f.success(t, f.root, "workspace", "epic", "adopt", "work", "--title", "Work", "--project", "example", "--repo", "code", "--worktree", repo, "--ref", "refs/heads/epic", "--expected-oid", oid)
	doc := filepath.Join(f.root, "spec.md")
	body := "# Supplied Spec\nExact UTF-8: blåbær.\n"
	mustPlanWrite(t, doc, body, 0600)
	extra := filepath.Join(f.root, "design.txt")
	mustPlanWrite(t, extra, "Extra supplied design\n", 0600)
	args := []string{"workspace", "task", "goal", "register", "supplied", "--spec", "supplied-v1", "--document", doc, "--extra-document", "extra=" + extra, "--title", "Supplied product Goal", "--objective", "Observe supplied behavior", "--criterion", "The requested behavior is observable", "--project", "example", "--repo", "code", "--epic", "work", "--provider", "codex", "--model", "gpt-6-astra", "--effort", "high", "--format", "json"}
	decode := func(raw string) taskwork.FirstGoalResult {
		t.Helper()
		var out taskwork.FirstGoalResult
		if e := json.Unmarshal([]byte(raw), &out); e != nil {
			t.Fatalf("invalid result: %v\n%s", e, raw)
		}
		return out
	}
	var preservedProblem *taskwork.TaskRevisionRef
	var preservedTask string
	if existing {
		f.success(t, f.root, "workspace", "task", "create", "supplied", "--title", "Imported backlog label", "--description", "Historical imported product context", "--project", "example", "--repo", "code", "--epic", "work")
		preservedTask = f.success(t, f.root, "workspace", "task", "show", "supplied", "--format", "json")
		// Task create records no native Problem; the readback shows the imported
		// title and description as a legacy summary until P1 is recorded.
		var taskReadback struct {
			Problem struct {
				Head *taskwork.TaskRevisionRef `json:"head"`
			} `json:"problem"`
		}
		if e := json.Unmarshal([]byte(preservedTask), &taskReadback); e != nil {
			t.Fatal(e)
		}
		if taskReadback.Problem.Head != nil {
			t.Fatalf("task create recorded a native Problem: %s", preservedTask)
		}
		problemDoc := filepath.Join(f.root, "imported-problem.md")
		mustPlanWrite(t, problemDoc, "# Imported backlog problem\nPreserve the imported context.\n", 0600)
		// Native publisher reads and hashes a source descriptor supplied by this isolated fixture.
		b, e := os.ReadFile(problemDoc)
		if e != nil {
			t.Fatal(e)
		}
		draft := map[string]any{"kind": "WorkspaceTaskProblemDraft@1", "schema_version": 1, "format": "json", "format_version": 1, "canonicalization": "RFC8785", "publication_key": "fixture/imported-problem-1", "task_id": "supplied", "registry_upgrade": nil, "expected_previous": nil, "origin": map[string]any{"kind": "authored"}, "title": "Imported backlog problem", "summary": "Preserve historical imported context", "problem_document_id": "problem", "documents": []any{map[string]any{"id": "problem", "source": map[string]any{"kind": "file", "locator": problemDoc, "sha256": fmt.Sprintf("sha256:%x", sha256.Sum256(b)), "size_bytes": len(b), "media_type": "text/markdown", "git_provenance": nil}}}, "sources": []any{}, "claims": []any{}, "deadline": nil, "change_reason": "Import the preserved product context", "recorder": map[string]any{"actor_claim": "isolated fixture", "control_surface": "CLI test", "recorded_at_utc": "2026-10-22T00:00:00Z"}}
		draftBytes, e := json.Marshal(draft)
		if e != nil {
			t.Fatal(e)
		}
		draftPath := filepath.Join(f.root, "problem-draft.json")
		mustPlanWrite(t, draftPath, string(draftBytes), 0600)
		f.success(t, f.root, "workspace", "task", "problem", "record", "supplied", "--file", draftPath, "--format", "json")
	}
	before := mr05Snapshot(t, f.root)
	preview := decode(f.success(t, f.root, args...))
	if existing {
		preservedProblem = preview.Problem
		if preservedProblem == nil || preservedProblem.Revision != 1 || len(preview.Effects) != 2 {
			t.Fatalf("existing Task preview lost basis/effects: %#v", preview)
		}
	}
	if !reflect.DeepEqual(before, mr05Snapshot(t, f.root)) || preview.Applied || preview.Run != nil || preview.CheckCwd != repo || len(preview.Sources) != 2 {
		t.Fatal("preview wrote files or lost bindings")
	}
	invalid := append(append([]string{}, args...), "--apply", "--confirmation", "wrong")
	_, invalidError, invalidExit := f.run(t, f.root, nil, invalid...)
	if invalidExit == 0 || !strings.Contains(invalidError, "confirmation") {
		t.Fatal("wrong confirmation was accepted", invalidError)
	}
	if !reflect.DeepEqual(before, mr05Snapshot(t, f.root)) {
		t.Fatal("invalid confirmation wrote state")
	}
	apply := append(append([]string{}, args...), "--apply", "--confirmation", preview.Confirmation)
	out := decode(f.success(t, f.root, apply...))
	if !out.Applied || out.Goal.Spec.Revision != 1 || out.Goal.Spec.ManifestSHA256 == "" || out.Contract == nil || len(out.Contract.RequiredInputs) != 5 || out.Run != nil || out.Readiness != "not_checked" {
		t.Fatalf("missing exact registered refs: %#v", out)
	}
	if existing {
		if !reflect.DeepEqual(out.Problem, preservedProblem) || out.Contract.Problem != *preservedProblem {
			t.Fatal("Goal replaced current Problem")
		}
		// Task identity remains visible with the original imported title and description.
		afterTask := f.success(t, f.root, "workspace", "task", "show", "supplied", "--format", "json")
		for _, label := range []string{"Imported backlog label", "Historical imported product context"} {
			if !strings.Contains(preservedTask, label) || !strings.Contains(afterTask, label) {
				t.Fatal("imported identity was replaced")
			}
		}
	}
	if len(out.Queue.Pending) != 1 || out.Queue.Pending[0].Goal == nil || *out.Queue.Pending[0].Goal != out.Goal {
		t.Fatal("published Goal was not queued exactly")
	}
	if executor := out.Contract.Executor; len(executor.MissingFields()) != 0 ||
		*executor.Provider != "codex" || *executor.Model != "gpt-6-astra" || *executor.Effort != "high" {
		t.Fatalf("registered executor = %+v", executor)
	}
	if got, e := os.ReadFile(doc); e != nil || string(got) != body {
		t.Fatal("source document changed")
	}
	registered := mr05Snapshot(t, f.root)
	again := decode(f.success(t, f.root, apply...))
	if again.Goal != out.Goal || !reflect.DeepEqual(registered, mr05Snapshot(t, f.root)) {
		t.Fatal("CLI retry duplicated native state")
	}
	f.success(t, f.root, "workspace", "task", "spec", "show", "supplied", "--spec", out.Goal.SpecID, "--revision", "1", "--format", "json")
	// Registration names no next command: worktree create and workflow goal-start
	// are separate steps, and goal-start checks that the Task worktree is clean.
	if len(out.NextArgv) != 0 {
		t.Fatalf("registration named a next command: %q", out.NextArgv)
	}
	// A dirty return to the Epic worktree does not erase registration success.
	mustPlanWrite(t, filepath.Join(repo, "dirty.txt"), "dirty return\n", 0600)
	historical := decode(f.success(t, f.root, apply...))
	if !historical.Applied || historical.Goal != out.Goal || historical.Run != nil {
		t.Fatal("dirty return erased registration success")
	}
}

func TestDocumentFreeGoalRegistersAndStartsWithWholeAssignment(t *testing.T) {
	binary := os.Getenv("PLY_CANDIDATE_BINARY")
	if binary == "" {
		t.Skip("opt-in CLI fixture: set PLY_CANDIDATE_BINARY to the actual make-built candidate")
	}
	f := newPlanCLI(t, binary)
	repo := filepath.Join(f.root, "repo")
	if e := os.Mkdir(repo, 0700); e != nil {
		t.Fatal(e)
	}
	f.git(t, repo, "init", "-b", "epic")
	mustPlanWrite(t, filepath.Join(repo, "README.md"), "fixture\n", 0600)
	f.git(t, repo, "add", "README.md")
	f.git(t, repo, "commit", "-m", "fixture")
	oid := f.git(t, repo, "rev-parse", "HEAD")
	f.success(t, f.root, "workspace", "init")
	f.success(t, f.root, "workspace", "project", "add", "example", "--name", "Example", "--wrapper", f.root, "--repo", "code="+repo, "--category", "code=library")
	f.success(t, f.root, "workspace", "epic", "adopt", "work", "--title", "Work", "--project", "example", "--repo", "code", "--worktree", repo, "--ref", "refs/heads/epic", "--expected-oid", oid)
	args := []string{"workspace", "task", "goal", "register", "plain", "--spec", "plain-v1", "--title", "Plain title", "--objective", "Plain objective", "--criterion", "Plain criterion", "--constraint", "Plain human limit", "--project", "example", "--repo", "code", "--epic", "work", "--provider", "claude", "--model", "opus", "--effort", "high", "--format", "json"}

	before := mr05Snapshot(t, f.root)
	blank := append(append([]string{}, args...), "--document", "")
	if _, stderr, exit := f.run(t, f.root, nil, blank...); exit == 0 || !strings.Contains(stderr, "absolute physical file paths") {
		t.Fatalf("explicit empty --document silently dropped: %d %s", exit, stderr)
	}
	var preview, applied taskwork.FirstGoalResult
	if e := json.Unmarshal([]byte(f.success(t, f.root, args...)), &preview); e != nil {
		t.Fatal(e)
	}
	if !reflect.DeepEqual(before, mr05Snapshot(t, f.root)) || preview.Applied || len(preview.Sources) != 0 {
		t.Fatalf("preview wrote state or invented sources: %#v", preview)
	}
	apply := append(append([]string{}, args...), "--apply", "--confirmation", preview.Confirmation)
	if e := json.Unmarshal([]byte(f.success(t, f.root, apply...)), &applied); e != nil {
		t.Fatal(e)
	}
	if !applied.Applied || applied.Contract == nil || len(applied.Queue.Pending) != 1 {
		t.Fatalf("not registered: %#v", applied)
	}
	worktree := filepath.Join(f.root, "plain")
	f.success(t, f.root, "workspace", "task", "worktree", "create", "plain", "--branch", "plain", "--path", worktree, "--expected-parent-oid", oid)

	herdr, log := fakeHerdrBinary(t)
	env := map[string]string{"HERDR_ENV": "1", "PATH": filepath.Dir(herdr.Path) + string(os.PathListSeparator) + os.Getenv("PATH")}
	start := []string{"workflow", "goal-start", "plain", "--spec", "plain-v1", "--revision", "1", "--herdr-workspace", "w1"}
	if _, stderr, exit := f.run(t, f.root, env, append(start, "--apply")...); exit != 0 {
		t.Fatalf("goal-start failed: %d %s", exit, stderr)
	}
	calls, e := os.ReadFile(log)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Count(string(calls), "agent prompt") != 1 {
		t.Fatalf("expected one prompt: %s", calls)
	}
	for _, want := range []string{"Plain title", "Plain objective", "Plain criterion", "Plain human limit", `"provider":"claude"`, applied.Goal.Spec.ManifestSHA256} {
		if !strings.Contains(string(calls), want) {
			t.Fatalf("native start lost %q: %s", want, calls)
		}
	}
	if strings.Contains(string(calls), `"delivery"`) {
		t.Fatalf("native start carried a delivery policy: %s", calls)
	}
	if strings.Contains(string(calls), "task-goal-doc/goal/") {
		t.Fatalf("native start invented a Goal document: %s", calls)
	}
}

func TestFirstGoalAfterNativeWorktreeCandidateCLI(t *testing.T) {
	binary := os.Getenv("PLY_CANDIDATE_BINARY")
	if binary == "" {
		t.Skip("opt-in CLI fixture: set PLY_CANDIDATE_BINARY to the actual make-built candidate")
	}
	f := newPlanCLI(t, binary)
	repo := filepath.Join(f.root, "repo")
	if e := os.Mkdir(repo, 0700); e != nil {
		t.Fatal(e)
	}
	f.git(t, repo, "init", "-b", "epic")
	mustPlanWrite(t, filepath.Join(repo, "README.md"), "fixture\n", 0600)
	f.git(t, repo, "add", "README.md")
	f.git(t, repo, "commit", "-m", "fixture")
	oid := f.git(t, repo, "rev-parse", "HEAD")
	f.success(t, f.root, "workspace", "init")
	f.success(t, f.root, "workspace", "project", "add", "example", "--name", "Example", "--wrapper", f.root, "--repo", "code="+repo, "--category", "code=library")
	f.success(t, f.root, "workspace", "epic", "adopt", "work", "--title", "Work", "--project", "example", "--repo", "code", "--worktree", repo, "--ref", "refs/heads/epic", "--expected-oid", oid)
	f.success(t, f.root, "workspace", "task", "create", "bound", "--title", "Bound first", "--description", "Worktree before Goal", "--project", "example", "--repo", "code", "--epic", "work")
	problemDoc := filepath.Join(f.root, "bound-problem.md")
	mustPlanWrite(t, problemDoc, "# Bound problem\nRegister a Goal after the worktree.\n", 0600)
	problemBytes, e := os.ReadFile(problemDoc)
	if e != nil {
		t.Fatal(e)
	}
	draft, e := json.Marshal(map[string]any{"kind": "WorkspaceTaskProblemDraft@1", "schema_version": 1, "format": "json", "format_version": 1, "canonicalization": "RFC8785", "publication_key": "fixture/bound-problem-1", "task_id": "bound", "registry_upgrade": nil, "expected_previous": nil, "origin": map[string]any{"kind": "authored"}, "title": "Bound problem", "summary": "Register a Goal after the worktree", "problem_document_id": "problem", "documents": []any{map[string]any{"id": "problem", "source": map[string]any{"kind": "file", "locator": problemDoc, "sha256": fmt.Sprintf("sha256:%x", sha256.Sum256(problemBytes)), "size_bytes": len(problemBytes), "media_type": "text/markdown", "git_provenance": nil}}}, "sources": []any{}, "claims": []any{}, "deadline": nil, "change_reason": "Record the bound Task problem", "recorder": map[string]any{"actor_claim": "isolated fixture", "control_surface": "CLI test", "recorded_at_utc": "2026-11-06T00:00:00Z"}})
	if e != nil {
		t.Fatal(e)
	}
	draftPath := filepath.Join(f.root, "bound-problem.json")
	mustPlanWrite(t, draftPath, string(draft), 0600)
	f.success(t, f.root, "workspace", "task", "problem", "record", "bound", "--file", draftPath, "--format", "json")
	worktree := filepath.Join(f.root, "bound")
	f.success(t, f.root, "workspace", "task", "worktree", "create", "bound", "--branch", "bound", "--path", worktree, "--expected-parent-oid", oid)
	binding := func() string {
		t.Helper()
		var shown struct {
			Resource struct {
				Persisted struct {
					Worktree      json.RawMessage `json:"worktree"`
					WorktreeState string          `json:"worktree_state"`
				} `json:"persisted"`
			} `json:"resource"`
		}
		if e := json.Unmarshal([]byte(f.success(t, f.root, "workspace", "task", "show", "bound", "--format", "json")), &shown); e != nil {
			t.Fatal(e)
		}
		p := shown.Resource.Persisted
		if p.WorktreeState != "worktree_ready" || len(p.Worktree) == 0 || string(p.Worktree) == "null" {
			t.Fatalf("Task has no ready native binding: %s %s", p.WorktreeState, p.Worktree)
		}
		return p.WorktreeState + string(p.Worktree)
	}
	bound := binding()

	args := []string{"workspace", "task", "goal", "register", "bound", "--spec", "bound-v1", "--title", "Bound title", "--objective", "Bound objective", "--criterion", "Bound criterion", "--project", "example", "--repo", "code", "--epic", "work", "--provider", "claude", "--model", "opus", "--effort", "high", "--format", "json"}
	before := mr05Snapshot(t, f.root)
	var preview, applied taskwork.FirstGoalResult
	if e := json.Unmarshal([]byte(f.success(t, f.root, args...)), &preview); e != nil {
		t.Fatal(e)
	}
	if preview.Applied || !reflect.DeepEqual(before, mr05Snapshot(t, f.root)) {
		t.Fatal("register preview wrote state")
	}
	apply := append(append([]string{}, args...), "--apply", "--confirmation", preview.Confirmation)
	if e := json.Unmarshal([]byte(f.success(t, f.root, apply...)), &applied); e != nil {
		t.Fatal(e)
	}
	if !applied.Applied || applied.Contract == nil || len(applied.Queue.Pending) != 1 || binding() != bound {
		t.Fatalf("registration lost Goal or binding: %#v", applied)
	}
	registered := mr05Snapshot(t, f.root)
	if f.success(t, f.root, apply...); !reflect.DeepEqual(registered, mr05Snapshot(t, f.root)) {
		t.Fatal("register retry duplicated native state")
	}

	herdr, log := fakeHerdrBinary(t)
	env := map[string]string{"HERDR_ENV": "1", "PATH": filepath.Dir(herdr.Path) + string(os.PathListSeparator) + os.Getenv("PATH")}
	start := []string{"workflow", "goal-start", "bound", "--spec", "bound-v1", "--revision", "1", "--herdr-workspace", "w1"}
	out, stderr, exit := f.run(t, f.root, env, start...)
	if exit != 0 {
		t.Fatalf("goal-start preview failed: %d %s", exit, stderr)
	}
	var plan goalAgentPlan
	if e := json.Unmarshal([]byte(out), &plan); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(log); !os.IsNotExist(e) {
		t.Fatal("goal-start preview called Herdr")
	}
	startOID := plan.OID
	if startOID != oid || plan.Worktree != worktree || plan.Ref != "refs/heads/bound" {
		t.Fatalf("preview lost the bound start: %#v", plan)
	}
	for i := 0; i < 2; i++ {
		if _, stderr, exit := f.run(t, f.root, env, append(start, "--apply")...); exit != 0 {
			t.Fatalf("goal-start apply %d failed: %d %s", i, exit, stderr)
		}
	}
	calls, e := os.ReadFile(log)
	if e != nil {
		t.Fatal(e)
	}
	if strings.Count(string(calls), "agent prompt") != 1 || !strings.Contains(string(calls), applied.Goal.Spec.ManifestSHA256) {
		t.Fatalf("expected one prompt for the registered Goal: %s", calls)
	}

	mustPlanWrite(t, filepath.Join(worktree, "result.txt"), "result\n", 0600)
	f.git(t, worktree, "add", "result.txt")
	f.git(t, worktree, "commit", "-m", "goal result")
	candidate := f.git(t, worktree, "rev-parse", "HEAD")
	if candidate == startOID {
		t.Fatal("fixture commit did not advance the Task")
	}
	integrate := []string{"workspace", "task", "integrate", "bound", "--expected-result-oid", candidate, "--expected-parent-oid", startOID, "--format", "json"}
	var check struct {
		Classification string `json:"classification"`
		Plan           struct {
			SHA256 string `json:"sha256"`
		} `json:"plan"`
	}
	if e := json.Unmarshal([]byte(f.success(t, f.root, append(integrate, "--check")...)), &check); e != nil {
		t.Fatal(e)
	}
	if check.Classification != "ready" || check.Plan.SHA256 == "" || f.git(t, repo, "rev-parse", "refs/heads/epic") != startOID {
		t.Fatalf("integration check: %#v", check)
	}
	f.success(t, f.root, append(integrate, "--apply", "--confirm", check.Plan.SHA256)...)
	if got := f.git(t, repo, "rev-parse", "refs/heads/epic"); got != candidate {
		t.Fatalf("Epic ref = %s, want candidate %s", got, candidate)
	}
}
