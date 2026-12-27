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
	command := newAssignmentCommand(workspace.SystemDependenciesAt(cwd))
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
	Project string `json:"project"`
	assignment.ListResult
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
	if err := os.WriteFile(filepath.Join(a, "data", "assignments", "ASSIGNMENT-2.json"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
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
	if err := os.WriteFile(filepath.Join(dir, "ASSIGNMENT-1.json"), []byte(assignmentBeforeRefs), 0o644); err != nil {
		t.Fatal(err)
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

// An order is stored only when its question is answered with the option it
// names, and show reads the question back with the owner's comment.
func TestAssignmentAddWithApprovalStoresAnAcceptedOrderAndShowsTheCard(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	card := ownerCard(t, root, "accepted", "godta", "Men vent til mandag.")
	out, err := runAssignment(t, root, "Bygg det.\n", "add", "--title", "Bygg", "--repo", "a-app", "--project", "a", "--approval", card+"=godta", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var added assignmentEnvelope
	decodeAssignmentJSON(t, out, &added)
	if want := (&assignment.Approval{QuestionID: card, OptionID: "godta"}); !reflect.DeepEqual(added.Assignment.Approval, want) {
		t.Fatalf("added %+v", added.Assignment)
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

// show reads the card when it is asked: an order stored on a yes shows what
// the card says now.
func TestAssignmentShowReadsTheCardOfAnOrderBackEachTime(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := filepath.Join(root, "a", "data", "assignments")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	waiting := ownerCard(t, root, "later", "", "")
	order := func(id, question string) {
		contents := fmt.Sprintf(`{"id":%q,"title":"Bygg","text":"x","created_at":"2026-12-20T10:00:00Z","repos":["a-app"],"approval":{"question_id":%q,"option_id":"godta"}}`, id, question)
		if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	status := func(id string) string {
		out, err := runAssignment(t, root, "", "show", id, "--project", "a", "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		var shown shownOrder
		decodeAssignmentJSON(t, out, &shown)
		if shown.Approval.Status != "accepted" && shown.Approval.Status != "other_option" && (shown.Approval.AnsweredOptionID != nil || shown.Approval.AnsweredAt != nil) {
			t.Fatalf("an answer without an answered card: %s", out)
		}
		return shown.Approval.Status
	}
	order("ASSIGNMENT-1", waiting)
	order("ASSIGNMENT-2", "hiq_"+strings.Repeat("0", 32))
	order("ASSIGNMENT-3", ownerCard(t, root, "no", "avvis", ""))
	for id, want := range map[string]string{"ASSIGNMENT-1": "waiting", "ASSIGNMENT-2": "not_found", "ASSIGNMENT-3": "other_option"} {
		if got := status(id); got != want {
			t.Fatalf("%s: status %s, want %s", id, got, want)
		}
	}
	out, err := runAssignment(t, root, "", "show", "ASSIGNMENT-1", "--project", "a")
	if err != nil || !strings.Contains(out, "\napproval: "+waiting+" godta waiting\n") {
		t.Fatalf("text show %q, %v", out, err)
	}
}
