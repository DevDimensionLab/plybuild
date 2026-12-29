package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

const assignmentDefinitions = `{"format_version": 1, "projects": [
  {"id": "a", "name": "A", "wrapper": "a", "repos": [{"id": "a-app", "path": "a/app"}, {"id": "a-lib", "path": "a/lib"}]},
  {"id": "b", "name": "B", "wrapper": "b", "repos": [{"id": "b-app", "path": "b/app"}]}
]}
`

// newAssignmentWorkspace is a workspace in its live form: .ply/ and
// ply-workspace.json, without the legacy project registry.
// newAssignmentWorkspace also enters the directory for commands that still use the process cwd.
func newAssignmentWorkspace(t *testing.T) string {
	t.Helper()
	root := createAssignmentWorkspace(t)
	t.Chdir(root)
	return root
}

func createAssignmentWorkspace(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.Init(workspace.SystemDependenciesAt(root)); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"a/app", "a/lib", "b/app"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), []byte(assignmentDefinitions), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func runAssignment(t *testing.T, cwd, stdin string, args ...string) (string, error) {
	t.Helper()
	return runAssignmentAt(t, registerNow, cwd, stdin, args...)
}

func runAssignmentAt(t *testing.T, at time.Time, cwd, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newAssignmentCommand(assignmentTestRegister(cwd, func() time.Time { return at }))
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

func requireAssignmentError(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("error %v, want %q", err, want)
	}
}

func decodeAssignmentJSON(t *testing.T, out string, into any) map[string]json.RawMessage {
	t.Helper()
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &keys); err != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	if err := json.Unmarshal([]byte(out), into); err != nil {
		t.Fatal(err)
	}
	return keys
}

type assignmentEnvelope struct {
	Project    string                `json:"project"`
	Assignment assignment.Assignment `json:"assignment"`
}

type assignmentListEnvelope struct {
	Project string                   `json:"project"`
	Items   []assignment.Summary     `json:"items"`
	Invalid []assignment.InvalidFile `json:"invalid"`
}

func TestAssignmentAddShowListJourneyInJSON(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	app := filepath.Join(root, "a", "app")
	text := "Vis repo-tags.\n<b>&</b>  \r\nBakgrunn: Task x.\n\n"
	out, err := runAssignment(t, app, text, "add", "--title", "Vis repo-tags", "--repo", "a-app", "--repo", " a-lib ", "--topic", "backlog", "--topic", "Web app", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var added assignmentEnvelope
	if keys := decodeAssignmentJSON(t, out, &added); len(keys) != 2 || keys["assignment"] == nil {
		t.Fatalf("add keys %v", keys)
	}
	want := assignment.Assignment{ID: "ASSIGNMENT-1", Title: "Vis repo-tags", Text: text, CreatedAt: added.Assignment.CreatedAt, Repos: []string{"a-app", "a-lib"}, Topics: []string{"backlog", "Web app"}}
	if added.Project != "a" || !reflect.DeepEqual(added.Assignment, want) {
		t.Fatalf("add %+v", added)
	}

	out, err = runAssignment(t, app, "", "show", "ASSIGNMENT-1", "--format", "json")
	var shown assignmentEnvelope
	if err != nil || decodeAssignmentJSON(t, out, &shown) == nil || shown.Project != "a" || !reflect.DeepEqual(shown.Assignment, want) {
		t.Fatalf("show %q %v", out, err)
	}

	out, err = runAssignment(t, root, "", "list", "--project", "a", "--format", "json")
	var listed assignmentListEnvelope
	keys := decodeAssignmentJSON(t, out, &listed)
	if err != nil || len(keys) != 4 || string(keys["view"]) != `"available"` || string(keys["invalid"]) != "[]" || listed.Project != "a" || len(listed.Items) != 1 {
		t.Fatalf("list %q %v", out, err)
	}
	if item := listed.Items[0]; item.ID != "ASSIGNMENT-1" || !reflect.DeepEqual(item.Topics, want.Topics) || !reflect.DeepEqual(item.Repos, want.Repos) {
		t.Fatalf("summary %+v", item)
	}
	if strings.Contains(string(keys["items"]), `"text"`) {
		t.Fatalf("list carries text: %s", keys["items"])
	}
}

func TestAssignmentTextOutput(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	a := filepath.Join(root, "a")
	text := "Linje én.\n\nLinje to."
	if out, err := runAssignment(t, a, text, "add", "--title", "Tittel", "--repo", "a-app", "--topic", "backlog"); err != nil || out != "ASSIGNMENT-1\n" {
		t.Fatalf("add %q %v", out, err)
	}
	out, err := runAssignment(t, a, "", "show", "ASSIGNMENT-1")
	if err != nil || !strings.HasPrefix(out, "ASSIGNMENT-1 Tittel\n") || !strings.HasSuffix(out, "\n\n"+text) || !strings.Contains(out, "a-app") || !strings.Contains(out, "backlog") {
		t.Fatalf("show %q %v", out, err)
	}
	out, err = runAssignment(t, a, "", "list")
	if err != nil || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "ASSIGNMENT-1 ") || !strings.HasSuffix(out, " a-app Tittel\n") {
		t.Fatalf("list %q %v", out, err)
	}
}

func TestAssignmentAddRequiresProjectRepos(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	a := filepath.Join(root, "a")
	_, err := runAssignment(t, a, "x", "add", "--title", "T", "--repo", "a-app", "--repo", "b-app")
	requireAssignmentError(t, err, "assignment_invalid_arguments: --repo must be a repo ID of project a")
	_, err = runAssignment(t, a, "x", "add", "--title", "T")
	requireAssignmentError(t, err, "assignment_invalid_arguments: --repo is required")
	_, err = runAssignment(t, a, "x", "add", "--repo", "a-app")
	requireAssignmentError(t, err, "assignment_invalid_arguments: --title is required")
	if _, err := os.Lstat(filepath.Join(a, "assignments")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("assignments directory created: %v", err)
	}
}

func TestAssignmentProjectsHaveSeparateNumbering(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for _, project := range []string{"a", "b"} {
		out, err := runAssignment(t, root, "x", "add", "--project", project, "--title", "Title "+project, "--repo", project+"-app")
		if err != nil || out != "ASSIGNMENT-1\n" {
			t.Fatalf("add %s %q %v", project, out, err)
		}
	}
	out, err := runAssignment(t, filepath.Join(root, "a", "app"), "", "show", "--project", "b", "ASSIGNMENT-1", "--format", "json")
	var shown assignmentEnvelope
	if err != nil || decodeAssignmentJSON(t, out, &shown) == nil || shown.Project != "b" || shown.Assignment.Title != "Title b" {
		t.Fatalf("show b %q %v", out, err)
	}
	for _, project := range []string{"a", "b"} {
		if _, err := os.Stat(filepath.Join(root, project, "data", "assignments", "ASSIGNMENT-1.json")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAssignmentErrorForms(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	a := filepath.Join(root, "a")
	for name, tc := range map[string]struct {
		cwd  string
		args []string
		want string
	}{
		"unknown project":   {root, []string{"list", "--project", "nope"}, "workspace_project_not_found: project nope is not registered"},
		"invalid project":   {root, []string{"list", "--project", "Nope/../x"}, "workspace_project_invalid_arguments: could not resolve project Nope/../x"},
		"no project at cwd": {root, []string{"list"}, "workspace_project_invalid_arguments: project is required: 0 projects contain the current directory"},
		"unknown flag":      {a, []string{"list", "--secret=/abs/path"}, "assignment_invalid_arguments: unknown flag: --secret"},
		"bad format":        {a, []string{"list", "--format", "yaml"}, "assignment_invalid_arguments: --format must be text or json"},
		"show without id":   {a, []string{"show"}, "assignment_invalid_arguments: expected 1 positional arguments, got 0"},
		"list with args":    {a, []string{"list", "x"}, "assignment_invalid_arguments: expected 0 positional arguments, got 1"},
		"unknown command":   {a, []string{"edit"}, "assignment_invalid_arguments: unknown assignment command"},
		"missing":           {a, []string{"show", "ASSIGNMENT-4"}, "assignment_not_found: ASSIGNMENT-4"},
		"invalid id":        {a, []string{"show", "ASSIGNMENT-04"}, "assignment_invalid_arguments: invalid assignment id"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runAssignment(t, tc.cwd, "", tc.args...)
			requireAssignmentError(t, err, tc.want)
		})
	}
	outside := t.TempDir()
	_, err := runAssignment(t, outside, "", "list", "--project", "a")
	requireAssignmentError(t, err, "workspace_not_found: could not resolve project a")
}

func TestAssignmentListReportsInvalidFilesWithExitZero(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	a := filepath.Join(root, "a")
	if _, err := runAssignment(t, a, "x", "add", "--title", "T", "--repo", "a-app"); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{"ASSIGNMENT-2.json": "{broken", ".counter": "2\n"} {
		if err := os.WriteFile(filepath.Join(a, "data", "assignments", name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runAssignment(t, a, "", "list", "--format", "json")
	var listed assignmentListEnvelope
	if err != nil || decodeAssignmentJSON(t, out, &listed) == nil || len(listed.Items) != 1 ||
		!reflect.DeepEqual(listed.Invalid, []assignment.InvalidFile{{File: "ASSIGNMENT-2.json", Error: "invalid JSON"}}) {
		t.Fatalf("list %q %v", out, err)
	}
	out, err = runAssignment(t, a, "", "list")
	if err != nil || !strings.HasSuffix(out, "invalid: ASSIGNMENT-2.json: invalid JSON\n") {
		t.Fatalf("list text %q %v", out, err)
	}
	_, err = runAssignment(t, a, "", "show", "ASSIGNMENT-2")
	requireAssignmentError(t, err, "assignment_invalid: invalid JSON")
	if _, err := runAssignment(t, a, "x", "add", "--title", "T", "--repo", "a-app"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a, "data", "assignments", "ASSIGNMENT-3.json")); err != nil {
		t.Fatal(err)
	}
}

func TestAssignmentCommandIsRegistered(t *testing.T) {
	if command, _, err := RootCmd.Find([]string{"assignment", "show"}); err != nil || command.Name() != "show" {
		t.Fatalf("assignment show not registered: %v", err)
	}
}

// An agent started with --cwd outside the workspace reads its Assignment
// through --workspace (backlog 20261112-2529c1e7).
func TestAssignmentWorkspaceFlagReadsFromOutsideTheWorkspace(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runAssignment(t, root, "Tekst\n", "add", "--project", "a", "--title", "Utenfor", "--repo", "a-app"); err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runAssignment(t, outside, "", "show", "ASSIGNMENT-1", "--project", "a"); err == nil {
		t.Fatal("show outside the workspace without --workspace succeeded")
	}
	out, err := runAssignment(t, outside, "", "--workspace", root, "show", "ASSIGNMENT-1", "--project", "a")
	if err != nil || !strings.Contains(out, "Utenfor") {
		t.Fatalf("show with --workspace: %q %v", out, err)
	}
	_, err = runAssignment(t, outside, "", "--workspace", filepath.Join(root, "a"), "show", "ASSIGNMENT-1", "--project", "a")
	requireAssignmentError(t, err, "assignment_invalid_arguments: workspace must be its physical root")
}

// refsWorkspace has in Project a: ASSIGNMENT-1 written by an earlier Ply
// (no refs), ASSIGNMENT-2 and 3 added with refs, and returns the a wrapper.
func refsWorkspace(t *testing.T) (string, string) {
	t.Helper()
	root := createAssignmentWorkspace(t)
	a := filepath.Join(root, "a")
	dir := filepath.Join(a, "data", "assignments")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{"ASSIGNMENT-1.json": assignmentBeforeRefs, ".counter": "1\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"add", "--title", "Oppfølging", "--repo", "a-app", "--ref", " ASSIGNMENT-1 ", "--ref", "PLAN-352 c3"},
		{"add", "--title", "Review", "--repo", "a-app", "--ref", "PLAN-352 c3"},
	} {
		if _, err := runAssignment(t, a, "x", args...); err != nil {
			t.Fatal(err)
		}
	}
	return root, a
}

const assignmentBeforeRefs = `{
  "id": "ASSIGNMENT-1",
  "title": "Original",
  "text": "x\n",
  "created_at": "2026-11-10T18:00:00Z",
  "repos": [
    "a-app"
  ],
  "topics": [
    "web"
  ]
}
`

func TestAssignmentWithoutRefsReadsAndListsWithoutRewriting(t *testing.T) {
	t.Parallel()
	_, a := refsWorkspace(t)
	want := "{\n  \"project\": \"a\",\n  \"assignment\": " + strings.ReplaceAll(strings.TrimSuffix(assignmentBeforeRefs, "\n"), "\n", "\n  ") + `,
  "lifecycle": {
    "state": "available",
    "revision": 0,
    "holder": null,
    "done": null,
    "read_at": null,
    "events": []
  }
}
`
	if out := mustRun(t, a, "show", "ASSIGNMENT-1", "--format", "json"); out != want {
		t.Fatalf("show json\n%s\nwant\n%s", out, want)
	}
	if out, want := mustRun(t, a, "show", "ASSIGNMENT-1"), "ASSIGNMENT-1 Original\nrepos: a-app\ntopics: web\ncreated: 2026-11-10T18:00:00Z\nstate: available (revision 0)\n\nx\n"; out != want {
		t.Fatalf("show %q", out)
	}
	if out := mustRun(t, a, "list"); !strings.HasPrefix(out, "ASSIGNMENT-1 2026-11-10T18:00:00Z a-app Original\n") {
		t.Fatalf("list %q", out)
	}
	var listed struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	decodeAssignmentJSON(t, mustRun(t, a, "list", "--format", "json"), &listed)
	if len(listed.Items) != 3 || string(listed.Items[0]["refs"]) != "null" || string(listed.Items[0]["updated_at"]) != string(listed.Items[0]["created_at"]) {
		t.Fatalf("list json %v", listed.Items)
	}
	// The file is still the one the earlier Ply wrote.
	if raw, err := os.ReadFile(filepath.Join(a, "data", "assignments", "ASSIGNMENT-1.json")); err != nil || string(raw) != assignmentBeforeRefs {
		t.Fatalf("file %s %v", raw, err)
	}
}

func TestAssignmentAddWithRefsShowsThemInShowAndList(t *testing.T) {
	t.Parallel()
	root, a := refsWorkspace(t)
	refs := []string{"ASSIGNMENT-1", "PLAN-352 c3"}
	out, err := runAssignment(t, a, "x", "add", "--title", "T", "--repo", "a-app", "--ref", "publication:review/20261208t202348855z-4549655d", "--ref", "backlog:20261208-ddb72c6e", "--format", "json")
	var added assignmentEnvelope
	if err != nil || decodeAssignmentJSON(t, out, &added) == nil || !reflect.DeepEqual(added.Assignment.Refs, []string{"publication:review/20261208t202348855z-4549655d", "backlog:20261208-ddb72c6e"}) {
		t.Fatalf("add %q %v", out, err)
	}
	var shown assignmentEnvelope
	out = mustRun(t, a, "show", "ASSIGNMENT-2", "--format", "json")
	if decodeAssignmentJSON(t, out, &shown); !reflect.DeepEqual(shown.Assignment.Refs, refs) || !strings.Contains(out, "    \"refs\": [\n      \"ASSIGNMENT-1\",\n      \"PLAN-352 c3\"\n    ]\n") {
		t.Fatalf("show json %s", out)
	}
	if out, want := mustRun(t, a, "show", "ASSIGNMENT-2"), "ASSIGNMENT-2 Oppfølging\nrepos: a-app\ntopics: \nrefs: ASSIGNMENT-1, PLAN-352 c3\ncreated: "; !strings.HasPrefix(out, want) {
		t.Fatalf("show %q", out)
	}
	lines := strings.Split(mustRun(t, a, "list"), "\n")
	if !strings.HasSuffix(lines[1], " a-app refs:ASSIGNMENT-1,PLAN-352 c3 Oppfølging") || !strings.HasSuffix(lines[2], " a-app refs:PLAN-352 c3 Review") {
		t.Fatalf("list %q", lines)
	}
	var listed struct {
		Items []assignment.ViewItem `json:"items"`
	}
	decodeAssignmentJSON(t, mustRun(t, root, "list", "--project", "a", "--format", "json"), &listed)
	if len(listed.Items) != 4 || listed.Items[0].Refs != nil || !reflect.DeepEqual(listed.Items[1].Refs, refs) {
		t.Fatalf("list json %+v", listed.Items)
	}
	// The stored file has refs as its last field, in the order given.
	raw, err := os.ReadFile(filepath.Join(a, "data", "assignments", "ASSIGNMENT-2.json"))
	if err != nil || !strings.HasSuffix(string(raw), "  \"repos\": [\n    \"a-app\"\n  ],\n  \"refs\": [\n    \"ASSIGNMENT-1\",\n    \"PLAN-352 c3\"\n  ]\n}\n") {
		t.Fatalf("file %s %v", raw, err)
	}
}

func TestAssignmentListFiltersByRef(t *testing.T) {
	t.Parallel()
	_, a := refsWorkspace(t)
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"--ref", "ASSIGNMENT-1"}, []string{"ASSIGNMENT-1", "ASSIGNMENT-2"}},
		{[]string{"--ref", "PLAN-352 c3"}, []string{"ASSIGNMENT-2", "ASSIGNMENT-3"}},
		{[]string{"--ref", "PLAN-352 c3", "--ref", "ASSIGNMENT-1"}, []string{"ASSIGNMENT-2"}},
		{[]string{"--ref", "PLAN-352"}, []string{}},
		{[]string{"--ref", "ASSIGNMENT-1", "--view", "archive"}, []string{}},
	} {
		if got := listIDs(t, a, tc.args...); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("list %v = %v, want %v", tc.args, got, tc.want)
		}
	}
	claim := takenLine.FindStringSubmatch(mustRun(t, a, "take", "ASSIGNMENT-2", "--revision", "0", "--as", "claude:9f2c"))[1]
	mustRun(t, a, "done", "ASSIGNMENT-2", "--claim", claim)
	for view, want := range map[string][]string{
		"available": {"ASSIGNMENT-1"},
		"taken":     {},
		"archive":   {"ASSIGNMENT-2"},
		"all":       {"ASSIGNMENT-1", "ASSIGNMENT-2"},
	} {
		if got := listIDs(t, a, "--ref", "ASSIGNMENT-1", "--view", view); !reflect.DeepEqual(got, want) {
			t.Fatalf("view %s = %v, want %v", view, got, want)
		}
	}
	out := mustRun(t, a, "list", "--ref", "ASSIGNMENT-1", "--view", "archive", "--format", "json")
	var listed struct {
		View  string                `json:"view"`
		Items []assignment.ViewItem `json:"items"`
	}
	if keys := decodeAssignmentJSON(t, out, &listed); len(keys) != 4 || listed.View != "archive" || len(listed.Items) != 1 || listed.Items[0].State != assignment.StateDone || !reflect.DeepEqual(listed.Items[0].Refs, []string{"ASSIGNMENT-1", "PLAN-352 c3"}) {
		t.Fatalf("archive json %s", out)
	}
}

func TestAssignmentRefArgumentErrors(t *testing.T) {
	t.Parallel()
	_, a := refsWorkspace(t)
	const detail = "assignment_invalid_arguments: refs must be at most 32 distinct one-line references of at most 200 characters without control characters"
	before := treeState(t, a)
	for _, ref := range []string{"", " ", "a\nb", "a\x1b[2Jb", strings.Repeat("ø", 201)} {
		_, err := runAssignment(t, a, "x", "add", "--title", "T", "--repo", "a-app", "--ref", ref)
		requireAssignmentError(t, err, detail)
		_, err = runAssignment(t, a, "", "list", "--ref", ref)
		requireAssignmentError(t, err, detail)
	}
	_, err := runAssignment(t, a, "x", "add", "--title", "T", "--repo", "a-app", "--ref", "PLAN-1", "--ref", "PLAN-1")
	requireAssignmentError(t, err, detail)
	if changed := changedFiles(before, treeState(t, a)); len(changed) != 0 {
		t.Fatalf("refused commands changed %v", changed)
	}
	for _, command := range []string{"show", "take", "done", "release"} {
		_, err := runAssignment(t, a, "", command, "ASSIGNMENT-1", "--ref", "PLAN-1")
		requireAssignmentError(t, err, "assignment_invalid_arguments: unknown flag: --ref")
	}
}

func TestAssignmentHelpStatesTheRefLimits(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"add", "list"} {
		out := mustRun(t, t.TempDir(), command, "--help")
		if !strings.Contains(out, "--ref") || !strings.Contains(out, "200 characters") {
			t.Fatalf("%s help %q", command, out)
		}
	}
	if out := mustRun(t, t.TempDir(), "add", "--help"); !strings.Contains(out, "at most 32") {
		t.Fatalf("add help %q", out)
	}
}

// ownerCard is a question of Project a with the options godta and avvis,
// answered with answer and comment when answer is not empty.
func ownerCard(t *testing.T, root, key, answer, comment string) string {
	t.Helper()
	for _, repo := range []string{"a/app", "a/lib", "b/app"} {
		gitInit(t, filepath.Join(root, repo))
	}
	d := humaninput.SystemDependencies()
	d.Now = func() time.Time { return registerNow }
	q, err := humaninput.AskDraft(d, root, humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, ProjectID: "a", PublicationKey: key,
		ActivityID: "order", ActivityTitle: "Order", Provider: "claude", OriginCWD: filepath.Join(root, "a"), Text: "Skal vi bygge?", Reason: "Eieren avgjør.",
		AnswerKind: humaninput.AnswerChoice, Options: []humaninput.Option{{ID: "godta", Label: "Godta", Consequence: "Bygges."}, {ID: "avvis", Label: "Avvis", Consequence: "Ingenting."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if answer != "" {
		value := humaninput.AnswerValue{AnswerKind: humaninput.AnswerChoice, OptionID: &answer}
		if comment != "" {
			value.Text = &comment
		}
		p, err := humaninput.PreviewAnswer(d, root, q.QuestionID, "answer-"+key, value)
		if err != nil {
			t.Fatal(err)
		}
		if status, err := humaninput.Apply(d, root, p.Request); err != nil || status.State != humaninput.StatusRecorded {
			t.Fatalf("answer: %+v, %v", status, err)
		}
	}
	return q.QuestionID
}

type shownOrder struct {
	Assignment map[string]json.RawMessage
	Approval   *shownApproval
}

func TestAssignmentShowsTheAcceptedAnswerAfterItsCardIsRemoved(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	card := ownerCard(t, root, "accepted", "godta", "Men vent til mandag.")
	out, err := runAssignment(t, root, "Bygg det.\n", "add", "--title", "Bygg", "--repo", "a-app", "--project", "a", "--approval", card+"=godta", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var added assignmentEnvelope
	decodeAssignmentJSON(t, out, &added)
	if added.Assignment.Approval == nil || added.Assignment.Approval.QuestionID != card || added.Assignment.Approval.OptionID != "godta" {
		t.Fatalf("added %+v", added.Assignment)
	}

	work, err := workspace.DefinedProjectWork(root, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(work.HumanInput(), "questions", card+".json")); err != nil {
		t.Fatal(err)
	}

	out, err = runAssignment(t, root, "", "show", "ASSIGNMENT-1", "--project", "a", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var shown shownOrder
	decodeAssignmentJSON(t, out, &shown)
	approval := shown.Approval
	if approval == nil || approval.QuestionID != card || approval.OptionID != "godta" || approval.Status != "accepted" ||
		approval.AnsweredOptionID == nil || *approval.AnsweredOptionID != "godta" || approval.Comment == nil || *approval.Comment != "Men vent til mandag." {
		t.Fatalf("approval %+v in %s", approval, out)
	}
	if _, err := time.Parse(time.RFC3339Nano, *approval.AnsweredAt); err != nil {
		t.Fatalf("answered_at %q", *approval.AnsweredAt)
	}
	if _, twice := shown.Assignment["approval"]; twice {
		t.Fatalf("show has the approval twice: %s", out)
	}
	out, err = runAssignment(t, root, "", "show", "ASSIGNMENT-1", "--project", "a")
	if err != nil || !strings.Contains(out, "\napproval: "+card+" godta accepted "+*approval.AnsweredAt+"\napproval comment: Men vent til mandag.\ncreated: ") {
		t.Fatalf("text show %q, %v", out, err)
	}

	// An Assignment without --approval has none.
	if _, err := runAssignment(t, root, "x", "add", "--title", "Vanlig", "--repo", "a-app", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	out, err = runAssignment(t, root, "", "show", "ASSIGNMENT-2", "--project", "a", "--format", "json")
	if err != nil || strings.Contains(out, "approval") {
		t.Fatalf("show without approval %q, %v", out, err)
	}
}

func TestAssignmentApprovalExpiresAfterFortyEightHours(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	card := ownerCard(t, root, "timed", "godta", "")
	args := []string{"add", "--title", "Order", "--repo", "a-app", "--project", "a", "--approval", card + "=godta"}
	boundary := registerNow.Add(48 * time.Hour)
	_, err := runAssignmentAt(t, boundary.Add(time.Nanosecond), root, "Work", args...)
	requireAssignmentError(t, err, "approval_not_accepted: question "+card+" was answered more than 48 hours ago; request a new approval")
	out, err := runAssignmentAt(t, boundary, root, "Work", args...)
	if err != nil || out != "ASSIGNMENT-1\n" {
		t.Fatalf("at 48 hours: %q, %v", out, err)
	}
}

func TestAssignmentAddWithApprovalRefusesWithoutTheOwnersYes(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	rejected, waiting := ownerCard(t, root, "rejected", "avvis", ""), ownerCard(t, root, "waiting", "", "")
	missing := "hiq_" + strings.Repeat("0", 32)
	for name, tc := range map[string]struct{ approval, want string }{
		"other option":  {rejected + "=godta", "approval_not_accepted: question " + rejected + " is answered with avvis, not godta"},
		"not answered":  {waiting + "=godta", "approval_not_accepted: question " + waiting + " waits for an answer"},
		"no such card":  {missing + "=godta", "approval_not_accepted: question " + missing + " does not exist in this workspace"},
		"no option":     {rejected, "assignment_invalid_arguments: --approval must be <hiq_id>=<option-id>: a question ID and the option that is the yes"},
		"empty option":  {rejected + "=", "assignment_invalid_arguments: --approval must be <hiq_id>=<option-id>: a question ID and the option that is the yes"},
		"not a card ID": {"PLAN-1=godta", "assignment_invalid_arguments: --approval must be <hiq_id>=<option-id>: a question ID and the option that is the yes"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runAssignment(t, root, "x", "add", "--title", "Bygg", "--repo", "a-app", "--project", "a", "--approval", tc.approval)
			requireAssignmentError(t, err, tc.want)
			if out, err := runAssignment(t, root, "", "list", "--project", "a", "--view", "all"); err != nil || out != "" {
				t.Fatalf("stored after a refusal: %q, %v", out, err)
			}
		})
	}
}

type storedAssignmentFixture struct {
	archived  bool
	number    int
	content   string
	lifecycle string
	delivery  string
}

func writeStoredAssignments(t *testing.T, directory string, fixtures ...storedAssignmentFixture) {
	t.Helper()
	write := func(path, contents string) {
		if contents == "" {
			return
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range fixtures {
		id := fmt.Sprintf("ASSIGNMENT-%d", f.number)
		bodyDir := directory
		if f.archived {
			bodyDir = filepath.Join(directory, "archive")
		}
		write(filepath.Join(bodyDir, id+".json"), fmt.Sprintf(`{"id":%q,%s,"repos":["a-app"]}`, id, f.content))
		if f.lifecycle != "" {
			write(filepath.Join(directory, ".lifecycle", id+".json"), fmt.Sprintf(`{"format":"ply-assignment-lifecycle/v1","id":%q,%s}`, id, f.lifecycle))
		}
		if err := os.MkdirAll(filepath.Join(directory, ".delivery"), 0o755); err != nil {
			t.Fatal(err)
		}
		write(filepath.Join(directory, ".delivery", id+".json"), f.delivery)
	}
}

func TestAssignmentListKeepsTheJSONOfTheCallsPlyappServerMakes(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	event := func(seq int, kind, at, actor string) string {
		return fmt.Sprintf(`{"seq":%d,"at":%q,"kind":%q,"actor":%q,"claim":"c_00000000000000000000000000000001"}`, seq, at, kind, actor)
	}
	writeStoredAssignments(t, filepath.Join(root, "a", "data", "assignments"),
		storedAssignmentFixture{number: 1, archived: true,
			content:   `"title":"Bygg","text":"x","created_at":"2026-12-20T09:00:00Z","to":"worker","from":"plan","refs":["a:PLAN-1"]`,
			lifecycle: `"events":[` + event(1, "taken", "2026-12-20T09:30:00Z", "claude:w1") + "," + event(2, "done", "2026-12-20T10:05:00Z", "claude:w1") + `]`,
			delivery:  `{"attempts":[{"at":"2026-12-20T09:00:05Z","session":"s1","pane":"p1","state":"idle","outcome":"delivered"}]}`},
		storedAssignmentFixture{number: 2,
			content:   `"title":"Fra eier","text":"x","created_at":"2026-12-20T09:59:00Z","to":"plan","from":"owner"`,
			lifecycle: `"events":[` + event(1, "taken", "2026-12-20T10:01:00Z", "claude:p1") + `]`,
			delivery:  `{"attempts":[{"at":"2026-12-20T09:59:01Z","outcome":"not_delivered","reason":"recipient_working"},{"at":"2026-12-20T10:00:30Z","outcome":"delivered"}]}`},
		storedAssignmentFixture{number: 3,
			content:   `"title":"Til eier","text":"x","created_at":"2026-12-20T09:10:00Z","to":"owner","from":"plan"`,
			lifecycle: `"events":[],"read_mark":{"at":"2026-12-20T10:02:03.123456789Z","read":true}`},
		storedAssignmentFixture{number: 4,
			content: `"title":"Oppdrag","text":"x","created_at":"2026-12-20T08:00:00Z","topics":["list"],"refs":["ply:PLAN-497","ASSIGNMENT-1"]`},
		storedAssignmentFixture{number: 5,
			content:  `"title":"Venter","text":"x","created_at":"2026-12-20T09:58:00Z","to":"worker","from":"plan"`,
			delivery: `{"attempts":[{"at":"2026-12-20T09:58:01Z","outcome":"not_delivered","reason":"recipient_working"}],"last_checked_at":"2026-12-20T10:03:00Z"}`},
		storedAssignmentFixture{number: 6, archived: true,
			content:   `"title":"Gammel","text":"x","created_at":"2026-12-20T07:00:00Z","to":"other","from":"plan"`,
			lifecycle: `"events":[` + event(1, "taken", "2026-12-20T07:10:00Z", "codex:o1") + "," + event(2, "done", "2026-12-20T07:20:00Z", "codex:o1") + `]`},
		storedAssignmentFixture{number: 7, archived: true,
			content:   `"title":"Eier til worker","text":"x","created_at":"2026-12-20T09:00:00Z","to":"worker","from":"owner"`,
			lifecycle: `"events":[` + event(1, "taken", "2026-12-20T09:05:00Z", "claude:w1") + "," + event(2, "done", "2026-12-20T10:10:00Z", "claude:w1") + `]`},
	)
	const since = "2026-12-20T10:00:00Z"
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"completed from a parent since": {[]string{"--view", "archive", "--from", "plan", "--since", since}, assignmentListCompletedSince},
		"completed from a parent":       {[]string{"--view", "archive", "--from", "plan"}, assignmentListCompleted},
		"from a parent since":           {[]string{"--view", "all", "--from", "plan", "--since", since}, assignmentListFromParentSince},
		"from owner since":              {[]string{"--view", "all", "--from", "owner", "--since", since}, assignmentListFromOwnerSince},
		"to owner since":                {[]string{"--view", "all", "--to", "owner", "--since", since}, assignmentListToOwnerSince},
		"to one agent":                  {[]string{"--view", "all", "--to", "worker"}, assignmentListToWorker},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runAssignment(t, root, "", append([]string{"list", "--project", "a", "--format", "json"}, tc.args...)...)
			if err != nil || out != tc.want {
				t.Fatalf("list %v\n%s\nwant\n%s", err, out, tc.want)
			}
		})
	}
}

const (
	assignmentListFromParentSince = `{
  "project": "a",
  "view": "all",
  "items": [
    {
      "id": "ASSIGNMENT-1",
      "title": "Bygg",
      "created_at": "2026-12-20T09:00:00Z",
      "repos": [
        "a-app"
      ],
      "to": "worker",
      "from": "plan",
      "refs": [
        "a:PLAN-1"
      ],
      "state": "done",
      "revision": 2,
      "updated_at": "2026-12-20T10:05:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T09:30:00Z",
      "done_at": "2026-12-20T10:05:00Z",
      "actor": "claude:w1",
      "delivery": {
        "outcome": "delivered",
        "at": "2026-12-20T09:00:05Z",
        "last_checked_at": "2026-12-20T09:00:05Z",
        "attempts": 1,
        "retry": false
      }
    },
    {
      "id": "ASSIGNMENT-3",
      "title": "Til eier",
      "created_at": "2026-12-20T09:10:00Z",
      "repos": [
        "a-app"
      ],
      "to": "owner",
      "from": "plan",
      "refs": null,
      "state": "available",
      "revision": 0,
      "updated_at": "2026-12-20T10:02:03.123456789Z",
      "read_at": "2026-12-20T10:02:03.123456789Z",
      "taken_at": "",
      "done_at": "",
      "delivery": {
        "outcome": "stored_for_owner",
        "at": "2026-12-20T09:10:00Z",
        "attempts": 0,
        "retry": false
      }
    }
  ],
  "invalid": []
}
`
	assignmentListCompletedSince = `{
  "project": "a",
  "view": "archive",
  "items": [
    {
      "id": "ASSIGNMENT-1",
      "title": "Bygg",
      "created_at": "2026-12-20T09:00:00Z",
      "repos": [
        "a-app"
      ],
      "to": "worker",
      "from": "plan",
      "refs": [
        "a:PLAN-1"
      ],
      "state": "done",
      "revision": 2,
      "updated_at": "2026-12-20T10:05:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T09:30:00Z",
      "done_at": "2026-12-20T10:05:00Z",
      "actor": "claude:w1",
      "delivery": {
        "outcome": "delivered",
        "at": "2026-12-20T09:00:05Z",
        "last_checked_at": "2026-12-20T09:00:05Z",
        "attempts": 1,
        "retry": false
      }
    }
  ],
  "invalid": []
}
`
	assignmentListCompleted = `{
  "project": "a",
  "view": "archive",
  "items": [
    {
      "id": "ASSIGNMENT-1",
      "title": "Bygg",
      "created_at": "2026-12-20T09:00:00Z",
      "repos": [
        "a-app"
      ],
      "to": "worker",
      "from": "plan",
      "refs": [
        "a:PLAN-1"
      ],
      "state": "done",
      "revision": 2,
      "updated_at": "2026-12-20T10:05:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T09:30:00Z",
      "done_at": "2026-12-20T10:05:00Z",
      "actor": "claude:w1",
      "delivery": {
        "outcome": "delivered",
        "at": "2026-12-20T09:00:05Z",
        "last_checked_at": "2026-12-20T09:00:05Z",
        "attempts": 1,
        "retry": false
      }
    },
    {
      "id": "ASSIGNMENT-6",
      "title": "Gammel",
      "created_at": "2026-12-20T07:00:00Z",
      "repos": [
        "a-app"
      ],
      "to": "other",
      "from": "plan",
      "refs": null,
      "state": "done",
      "revision": 2,
      "updated_at": "2026-12-20T07:20:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T07:10:00Z",
      "done_at": "2026-12-20T07:20:00Z",
      "actor": "codex:o1",
      "delivery": {
        "outcome": "none",
        "attempts": 0,
        "retry": false
      }
    }
  ],
  "invalid": []
}
`
	assignmentListFromOwnerSince = `{
  "project": "a",
  "view": "all",
  "items": [
    {
      "id": "ASSIGNMENT-2",
      "title": "Fra eier",
      "created_at": "2026-12-20T09:59:00Z",
      "repos": [
        "a-app"
      ],
      "to": "plan",
      "from": "owner",
      "refs": null,
      "state": "taken",
      "revision": 1,
      "updated_at": "2026-12-20T10:01:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T10:01:00Z",
      "done_at": "",
      "actor": "claude:p1",
      "delivery": {
        "outcome": "delivered",
        "at": "2026-12-20T10:00:30Z",
        "last_checked_at": "2026-12-20T10:00:30Z",
        "attempts": 2,
        "retry": false
      }
    },
    {
      "id": "ASSIGNMENT-7",
      "title": "Eier til worker",
      "created_at": "2026-12-20T09:00:00Z",
      "repos": [
        "a-app"
      ],
      "to": "worker",
      "from": "owner",
      "refs": null,
      "state": "done",
      "revision": 2,
      "updated_at": "2026-12-20T10:10:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T09:05:00Z",
      "done_at": "2026-12-20T10:10:00Z",
      "actor": "claude:w1",
      "delivery": {
        "outcome": "none",
        "attempts": 0,
        "retry": false
      }
    }
  ],
  "invalid": []
}
`
	assignmentListToOwnerSince = `{
  "project": "a",
  "view": "all",
  "items": [
    {
      "id": "ASSIGNMENT-3",
      "title": "Til eier",
      "created_at": "2026-12-20T09:10:00Z",
      "repos": [
        "a-app"
      ],
      "to": "owner",
      "from": "plan",
      "refs": null,
      "state": "available",
      "revision": 0,
      "updated_at": "2026-12-20T10:02:03.123456789Z",
      "read_at": "2026-12-20T10:02:03.123456789Z",
      "taken_at": "",
      "done_at": "",
      "delivery": {
        "outcome": "stored_for_owner",
        "at": "2026-12-20T09:10:00Z",
        "attempts": 0,
        "retry": false
      }
    }
  ],
  "invalid": []
}
`
	assignmentListToWorker = `{
  "project": "a",
  "view": "all",
  "items": [
    {
      "id": "ASSIGNMENT-1",
      "title": "Bygg",
      "created_at": "2026-12-20T09:00:00Z",
      "repos": [
        "a-app"
      ],
      "to": "worker",
      "from": "plan",
      "refs": [
        "a:PLAN-1"
      ],
      "state": "done",
      "revision": 2,
      "updated_at": "2026-12-20T10:05:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T09:30:00Z",
      "done_at": "2026-12-20T10:05:00Z",
      "actor": "claude:w1",
      "delivery": {
        "outcome": "delivered",
        "at": "2026-12-20T09:00:05Z",
        "last_checked_at": "2026-12-20T09:00:05Z",
        "attempts": 1,
        "retry": false
      }
    },
    {
      "id": "ASSIGNMENT-5",
      "title": "Venter",
      "created_at": "2026-12-20T09:58:00Z",
      "repos": [
        "a-app"
      ],
      "to": "worker",
      "from": "plan",
      "refs": null,
      "state": "available",
      "revision": 0,
      "updated_at": "2026-12-20T09:58:01Z",
      "read_at": null,
      "taken_at": "",
      "done_at": "",
      "delivery": {
        "outcome": "not_delivered",
        "reason": "recipient_working",
        "at": "2026-12-20T09:58:01Z",
        "last_checked_at": "2026-12-20T10:03:00Z",
        "attempts": 1,
        "retry": true
      }
    },
    {
      "id": "ASSIGNMENT-7",
      "title": "Eier til worker",
      "created_at": "2026-12-20T09:00:00Z",
      "repos": [
        "a-app"
      ],
      "to": "worker",
      "from": "owner",
      "refs": null,
      "state": "done",
      "revision": 2,
      "updated_at": "2026-12-20T10:10:00Z",
      "read_at": null,
      "taken_at": "2026-12-20T09:05:00Z",
      "done_at": "2026-12-20T10:10:00Z",
      "actor": "claude:w1",
      "delivery": {
        "outcome": "none",
        "attempts": 0,
        "retry": false
      }
    }
  ],
  "invalid": []
}
`
)

func TestAssignmentListReadsOnlyWhatTheViewNeeds(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	directory := filepath.Join(root, "a", "data", "assignments")
	writeStoredAssignments(t, directory,
		storedAssignmentFixture{number: 1, archived: true,
			content:   `"title":"Ferdig","text":"x","created_at":"2026-12-20T07:00:00Z"`,
			lifecycle: `"events":[{"seq":1,"at":"2026-12-20T07:00:00Z","kind":"taken","actor":"a","claim":"c_00000000000000000000000000000001"},{"seq":2,"at":"2026-12-20T07:00:00Z","kind":"done","actor":"a","claim":"c_00000000000000000000000000000001"}]`,
		},
		storedAssignmentFixture{number: 2, content: `"title":"Ny","text":"x","created_at":"2026-12-20T10:30:00Z"`},
	)
	if err := os.WriteFile(filepath.Join(directory, "archive", "ASSIGNMENT-1.json"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	notRead, read := []assignment.InvalidFile{}, []assignment.InvalidFile{{File: "archive/ASSIGNMENT-1.json", Error: "invalid JSON"}}
	for name, tc := range map[string]struct {
		args    []string
		items   int
		invalid []assignment.InvalidFile
	}{
		"available leaves done unread":       {[]string{"--view", "available"}, 1, notRead},
		"available since leaves done unread": {[]string{"--view", "available", "--since", "2026-12-20T10:00:00Z"}, 1, notRead},
		"taken leaves done unread":           {[]string{"--view", "taken"}, 0, notRead},
		"archive reads done":                 {[]string{"--view", "archive"}, 0, read},
		"all reads everything":               {[]string{"--view", "all"}, 1, read},
		"all since reads everything":         {[]string{"--view", "all", "--since", "2026-12-20T10:00:00Z"}, 1, read},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runAssignment(t, root, "", append([]string{"list", "--project", "a", "--format", "json"}, tc.args...)...)
			var listed assignmentListEnvelope
			if err != nil || decodeAssignmentJSON(t, out, &listed) == nil || len(listed.Items) != tc.items || !reflect.DeepEqual(listed.Invalid, tc.invalid) {
				t.Fatalf("list %q %v", out, err)
			}
		})
	}
}

func TestAssignmentListLeavesOutAMessageRemovedWithItsDeliveryLog(t *testing.T) {
	t.Parallel()
	directory := filepath.Join(t.TempDir(), "assignments")
	const contents = `"title":"Ferdig","text":"x","created_at":"2026-12-20T07:00:00Z","to":"worker","from":"plan"`
	writeStoredAssignments(t, directory, storedAssignmentFixture{number: 1, content: contents})
	list, err := assignment.Open(directory).ListAll(assignment.Filter{})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("list %+v %v", list, err)
	}
	item := list.Items[0]
	listed, updated, stored := listedWithDelivery(directory, item)
	if !stored || listed.Delivery == nil || listed.Delivery.Outcome != agentmessage.OutcomeNone || updated.Format(time.RFC3339) != "2026-12-20T07:00:00Z" {
		t.Fatalf("stored message %+v %s %v", listed, updated, stored)
	}
	if err := os.WriteFile(filepath.Join(directory, ".delivery", "ASSIGNMENT-1.json"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if listed, _, stored := listedWithDelivery(directory, item); !stored || listed.Delivery.Outcome != agentmessage.OutcomeLogUnreadable {
		t.Fatalf("unreadable log %+v %v", listed, stored)
	}
	for _, name := range []string{"ASSIGNMENT-1.json", ".delivery/ASSIGNMENT-1.json"} {
		if err := os.Remove(filepath.Join(directory, name)); err != nil {
			t.Fatal(err)
		}
	}
	if listed, _, stored := listedWithDelivery(directory, item); stored {
		t.Fatalf("removed message is listed: %+v", listed)
	}
}

func TestAssignmentListSinceDoesNotDependOnFileTimes(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	directory := filepath.Join(root, "a", "data", "assignments")
	const written = "2026-12-20T10:00:00Z"
	writeStoredAssignments(t, directory, storedAssignmentFixture{number: 1,
		content:   `"title":"Til eier","text":"x","created_at":"2026-12-20T07:00:00Z","to":"owner","from":"plan"`,
		lifecycle: `"events":[{"seq":1,"at":"2026-12-20T10:00:00Z","kind":"taken","actor":"owner","claim":"c_00000000000000000000000000000001"}],"read_mark":{"at":"2026-12-20T10:05:00.000000001Z","read":false}`,
	})
	at, err := time.Parse(time.RFC3339, written)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ASSIGNMENT-1.json", ".lifecycle/ASSIGNMENT-1.json"} {
		if err := os.Chtimes(filepath.Join(directory, name), at, at); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runAssignment(t, root, "", "list", "--project", "a", "--view", "all", "--to", "owner", "--since", "2026-12-20T10:05:00Z", "--format", "json")
	var listed struct {
		Items []assignment.ViewItem `json:"items"`
	}
	if err != nil || decodeAssignmentJSON(t, out, &listed) == nil || len(listed.Items) != 1 || listed.Items[0].State != assignment.StateTaken || listed.Items[0].UpdatedAt != "2026-12-20T10:05:00.000000001Z" {
		t.Fatalf("list %q %v", out, err)
	}
}

// multiProjectRows decodes a list answer of several Projects into its rows
// by project_id, each without project_id, as the answer of one Project has them.
func multiProjectRows(t *testing.T, out, key string) (order []string, rows map[string][]map[string]any) {
	t.Helper()
	var listed map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &listed); err != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	var all []map[string]any
	if err := json.Unmarshal(listed[key], &all); err != nil {
		t.Fatalf("%s %q: %v", key, out, err)
	}
	rows = map[string][]map[string]any{}
	for _, row := range all {
		project, ok := row["project_id"].(string)
		if !ok {
			t.Fatalf("row without project_id: %v", row)
		}
		delete(row, "project_id")
		if len(order) == 0 || order[len(order)-1] != project {
			order = append(order, project)
		}
		rows[project] = append(rows[project], row)
	}
	return order, rows
}

func singleProjectRows(t *testing.T, out, key string) []map[string]any {
	t.Helper()
	var listed map[string]json.RawMessage
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &listed); err != nil || json.Unmarshal(listed[key], &rows) != nil {
		t.Fatalf("json %q: %v", out, err)
	}
	return rows
}

func TestAssignmentListOfSeveralProjectsIsTheirSingleListsInTheGivenOrder(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for _, args := range [][]string{
		{"add", "--project", "a", "--title", "A1", "--repo", "a-app"},
		{"add", "--project", "a", "--title", "A3", "--repo", "a-app"},
		{"add", "--project", "b", "--title", "B1", "--repo", "b-app"},
	} {
		if _, err := runAssignment(t, root, "x", args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "a", "data", "assignments", "ASSIGNMENT-9.json"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, view := range []string{"available", "all"} {
		out, err := runAssignment(t, root, "", "list", "--project", "b", "--project", "a", "--view", view, "--format", "json")
		if err != nil {
			t.Fatalf("list %v", err)
		}
		if keys := planKeys(t, out); !reflect.DeepEqual(keys, []string{"projects", "project_outcomes", "view", "items", "invalid"}) {
			t.Fatalf("keys %v", keys)
		}
		order, items := multiProjectRows(t, out, "items")
		if !reflect.DeepEqual(order, []string{"b", "a"}) {
			t.Fatalf("project order %v in %s", order, out)
		}
		_, invalid := multiProjectRows(t, out, "invalid")
		for _, project := range []string{"a", "b"} {
			single, err := runAssignment(t, root, "", "list", "--project", project, "--view", view, "--format", "json")
			if err != nil {
				t.Fatal(err)
			}
			if want := singleProjectRows(t, single, "items"); !reflect.DeepEqual(items[project], want) {
				t.Fatalf("%s %s items %v, want %v", view, project, items[project], want)
			}
			if want := singleProjectRows(t, single, "invalid"); len(want) != len(invalid[project]) || len(want) > 0 && !reflect.DeepEqual(invalid[project], want) {
				t.Fatalf("%s %s invalid %v, want %v", view, project, invalid[project], want)
			}
		}
		if len(invalid["a"]) != 1 {
			t.Fatalf("broken file of a not in invalid: %s", out)
		}
	}
	text, err := runAssignment(t, root, "", "list", "--project", "b", "--project", "a")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[0], "b ASSIGNMENT-1 ") || !strings.HasPrefix(lines[1], "a ASSIGNMENT-1 ") ||
		!strings.HasPrefix(lines[2], "a ASSIGNMENT-2 ") || lines[3] != "a invalid: ASSIGNMENT-9.json: invalid JSON" {
		t.Fatalf("text %q", text)
	}
}

func TestAssignmentListOfSeveralProjectsReportsAnUnreadableProjectUnderInvalid(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runAssignment(t, root, "x", "add", "--project", "a", "--title", "A1", "--repo", "a-app"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "b", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "b", "data", "assignments"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := runAssignment(t, root, "", "list", "--project", "b", "--format", "json"); err == nil {
		t.Fatal("single list of the unreadable Project succeeded")
	}
	out, err := runAssignment(t, root, "", "list", "--project", "a", "--project", "b", "--format", "json")
	if err != nil {
		t.Fatalf("list %v", err)
	}
	_, items := multiProjectRows(t, out, "items")
	assertProjectOutcomes(t, out, "items", err)
	_, invalid := multiProjectRows(t, out, "invalid")
	if len(items["a"]) != 1 || len(items["b"]) != 0 || len(invalid["b"]) != 1 || invalid["b"][0]["file"] != "" ||
		!strings.HasPrefix(invalid["b"][0]["error"].(string), "assignment_io_error: ") {
		t.Fatalf("list %s", out)
	}
}

func TestAssignmentListOfSeveralProjectsRefusesAnUnknownProject(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	out, err := runAssignment(t, root, "", "list", "--project", "a", "--project", "nope", "--format", "json")
	requireAssignmentError(t, err, "workspace_project_not_found: project nope is not registered")
	if out != "" {
		t.Fatalf("output %q", out)
	}
}

func TestAssignmentListOfSeveralProjectsRefusesInvalidArgumentsBeforeReading(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runAssignment(t, root, "x", "add", "--project", "a", "--title", "A1", "--repo", "a-app"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--ref", ""},
		{"--ref", strings.Repeat("r", 201)},
		{"--ref", "a\nb"},
		{"--since", "yesterday"},
		{"--view", "everything"},
		{"--format", "yaml"},
	} {
		out, err := runAssignment(t, root, "", append([]string{"list", "--project", "a", "--project", "b", "--format", "json"}, args...)...)
		var e *assignment.Error
		if !errors.As(err, &e) || e.Class != assignment.ClassInvalidArguments || out != "" {
			t.Fatalf("%q: %q %v", args, out, err)
		}
	}
}

func checkCombinedProjectRows(t *testing.T, list func(...string) (string, error), key string) {
	t.Helper()
	out, err := list("--project", "b", "--project", "a")
	if err != nil {
		t.Fatal(err)
	}
	order, rows := multiProjectRows(t, out, key)
	if !reflect.DeepEqual(order, []string{"b", "a"}) {
		t.Fatalf("project order %v in %s", order, out)
	}
	for _, id := range order {
		single, err := list("--project", id)
		if err != nil {
			t.Fatal(err)
		}
		if want := singleProjectRows(t, single, key); !reflect.DeepEqual(rows[id], want) {
			t.Fatalf("%s rows = %v, want %v", id, rows[id], want)
		}
	}
	for _, id := range []string{"b", "unknown"} {
		if out, err := list("--project", id, "--project", "b"); err == nil || out != "" || !strings.Contains(err.Error(), id) {
			t.Fatalf("project %q: output %q, error %v", id, out, err)
		}
	}
}

func TestAssignmentListWithSeveralViewsSendersAndRecipients(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	writeStoredAssignments(t, filepath.Join(root, "a", "data", "assignments"),
		storedAssignmentFixture{number: 1, content: `"title":"Available","text":"x","created_at":"2026-12-20T09:00:00Z","from":"worker","to":"owner"`},
		storedAssignmentFixture{number: 2, content: `"title":"Taken","text":"x","created_at":"2026-12-20T09:00:00Z","from":"owner","to":"planner"`,
			lifecycle: `"events":[{"seq":1,"at":"2026-12-20T10:00:00Z","kind":"taken","actor":"codex:p1","claim":"c_00000000000000000000000000000001"}]`},
		storedAssignmentFixture{number: 3, content: `"title":"Other recipient","text":"x","created_at":"2026-12-20T09:00:00Z","from":"worker","to":"other"`},
		storedAssignmentFixture{number: 4, content: `"title":"Other sender","text":"x","created_at":"2026-12-20T09:00:00Z","from":"other","to":"owner"`},
	)
	out, err := runAssignment(t, root, "", "list", "--project", "a", "--format", "json",
		"--view", "taken", "--view", "available", "--from", "worker", "--from", "owner", "--to", "owner", "--to", "planner")
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Views []string           `json:"views"`
		Items []listedAssignment `json:"items"`
	}
	decodeAssignmentJSON(t, out, &result)
	if !reflect.DeepEqual(result.Views, []string{"taken", "available"}) || len(result.Items) != 2 ||
		result.Items[0].ID != "ASSIGNMENT-1" || result.Items[1].ID != "ASSIGNMENT-2" {
		t.Fatalf("list %s", out)
	}
	for _, flags := range [][]string{
		{"--view", "taken", "--view", "taken"}, {"--view", "unknown", "--view", "taken"},
		{"--from", "owner", "--from", "owner"}, {"--to", "owner", "--to", "owner"},
		{"--project", "a"},
	} {
		if out, err := runAssignment(t, root, "", append([]string{"list", "--project", "a"}, flags...)...); err == nil || out != "" {
			t.Fatalf("%v: %q %v", flags, out, err)
		}
	}
}

func blockProjectRegister(t *testing.T, root, relative string) {
	t.Helper()
	path := filepath.Join(root, "b", "data", relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("broken register"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertProjectOutcomes(t *testing.T, output, rowsKey string, err error) {
	t.Helper()
	var reply struct {
		Outcomes []struct {
			Project, Outcome, Error string
			ErrorCode               string `json:"error_code"`
		} `json:"project_outcomes"`
	}
	if err != nil || json.Unmarshal([]byte(output), &reply) != nil ||
		len(reply.Outcomes) != 2 || reply.Outcomes[0].Project != "a" || reply.Outcomes[0].Outcome != "ok" ||
		reply.Outcomes[1].Project != "b" || reply.Outcomes[1].Outcome != "error" ||
		reply.Outcomes[1].ErrorCode == "" || reply.Outcomes[1].Error == "" {
		t.Fatalf("combined response %s, error %v", output, err)
	}
	if len(singleProjectRows(t, output, rowsKey)) == 0 {
		t.Fatalf("missing rows from the healthy Project: %s", output)
	}
}

func assignmentTestRegister(cwd string, now func() time.Time) agentRegisterDependencies {
	return agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependenciesAt(cwd), now: now, herdr: &fakeAgentHerdr{}}
}
