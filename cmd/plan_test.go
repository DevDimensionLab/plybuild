package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const planV1Snapshot = `{
  "title": "Planverk i Ply", "goal": "Agent og menneske leser samme plan",
  "scope": "Ply CLI og lagring; ikke server/PWA", "owner": "ply-epic",
  "selection": "selected", "status": "active",
  "summary": "Behov samlet; spec skrives", "next_action": "Ferdigstill spec",
  "details": "Detaljtekst", "decisions": ["Kun Ply først"], "learning": "Les spec helt",
  "refs": ["backlog:20261111-c97f7518"],
  "steps": [
    {"id":"spec", "title":"Avklar kontrakt", "outcome":"Implementerbar spec", "owner":"ply-epic", "status":"done", "next_action":"", "result":"Spec peerreviewet"},
    {"id":"implement", "title":"Implementer", "outcome":"Testet kandidat", "owner":"Claude", "status":"waiting", "next_action":"Svar på lagringsvalg",
     "attention": {"reason":"Velg lagringsmodell", "who":"bruker"}, "depends_on":["spec"]},
    {"id":"review", "title":"Kontroller", "outcome":"Review og CLI-pilot grønne", "owner":"ply-epic", "status":"planned", "next_action":"Review kandidat", "depends_on":["implement"]}
  ]
}`

func runPlan(t *testing.T, cwd, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newPlanCommand(workspace.SystemDependenciesAt(cwd))
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

func planKeys(t *testing.T, out string) []string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(out))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		t.Fatalf("json %q: %v", out, err)
	}
	var keys []string
	for decoder.More() {
		key, _ := decoder.Token()
		keys = append(keys, key.(string))
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			t.Fatal(err)
		}
	}
	return keys
}

func requirePlanClass(t *testing.T, err error, class string) {
	t.Helper()
	var e *plan.Error
	if !errors.As(err, &e) || e.Class != class {
		t.Fatalf("error %v, want %s", err, class)
	}
}

func TestPlanAddShowUpdateListHistoryInJSON(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	added, err := runPlan(t, root, planV1Snapshot, "add", "--project", "a", "--actor", "ply-epic", "--reason", "Brukeren valgte oppdraget", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	wantKeys := []string{"kind", "schema_version", "project", "id", "revision", "created_at", "updated_at", "actor", "reason", "needs_human", "waiting_questions", "step_waiting_questions", "plan", "progress"}
	if keys := planKeys(t, added); !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("readback keys %v", keys)
	}
	var readback struct {
		Kind          string        `json:"kind"`
		SchemaVersion int           `json:"schema_version"`
		Project       string        `json:"project"`
		ID            string        `json:"id"`
		Revision      int           `json:"revision"`
		NeedsHuman    bool          `json:"needs_human"`
		Plan          plan.Plan     `json:"plan"`
		Progress      plan.Progress `json:"progress"`
	}
	if err := json.Unmarshal([]byte(added), &readback); err != nil {
		t.Fatal(err)
	}
	if readback.Kind != "PlyPlanReadback@1" || readback.SchemaVersion != 1 || readback.Project != "a" || readback.ID != "PLAN-1" ||
		readback.Revision != 1 || readback.NeedsHuman || readback.Plan.Steps[1].Attention == nil ||
		readback.Progress != (plan.Progress{Total: 3, Planned: 1, Waiting: 1, Done: 1}) {
		t.Fatalf("readback %+v", readback)
	}
	if _, err := os.Stat(filepath.Join(root, "a", "data", "plans", "PLAN-1.json")); err != nil {
		t.Fatalf("plan not stored in the Project's plans data path: %v", err)
	}

	// From inside the Project, --project may be left out.
	app := filepath.Join(root, "a", "app")
	shown, err := runPlan(t, app, "", "show", "PLAN-1", "--format", "json")
	if err != nil || shown != added {
		t.Fatalf("show %q %v", shown, err)
	}
	updated, err := runPlan(t, app, strings.Replace(planV1Snapshot, `"status":"waiting"`, `"status":"active"`, 1), "update", "PLAN-1", "--revision", "1", "--actor", "ply-epic", "--reason", "Svar mottatt", "--format", "json")
	if err != nil || !strings.Contains(updated, `"revision": 2`) {
		t.Fatalf("update %q %v", updated, err)
	}
	_, err = runPlan(t, app, "", "show", "PLAN-1", "--revision", "1", "--format", "json")
	requirePlanClass(t, err, plan.ClassNotFound)
	latest, err := runPlan(t, app, "", "show", "PLAN-1", "--revision", "2", "--format", "json")
	if err != nil || latest != updated {
		t.Fatalf("show latest revision %q %v", latest, err)
	}
	_, err = runPlan(t, app, planV1Snapshot, "update", "PLAN-1", "--revision", "1", "--actor", "a", "--reason", "stale")
	requirePlanClass(t, err, plan.ClassConflict)

	listed, err := runPlan(t, root, "", "list", "--project", "a", "--format", "json")
	if keys := planKeys(t, listed); err != nil || !reflect.DeepEqual(keys, []string{"kind", "schema_version", "project", "items", "invalid"}) {
		t.Fatalf("list %q %v", listed, err)
	}
	var list struct {
		Kind  string          `json:"kind"`
		Items []plan.ListItem `json:"items"`
	}
	if err := json.Unmarshal([]byte(listed), &list); err != nil || list.Kind != "PlyPlanList@1" || len(list.Items) != 1 || list.Items[0].NeedsHuman || list.Items[0].Revision != 2 {
		t.Fatalf("list %+v %v", list, err)
	}
	filtered, err := runPlan(t, root, "", "list", "--project", "a", "--status", "done", "--format", "json")
	if err != nil || !strings.Contains(filtered, `"items": []`) {
		t.Fatalf("filtered %q %v", filtered, err)
	}

	history, err := runPlan(t, root, "", "history", "PLAN-1", "--project", "a", "--format", "json")
	if keys := planKeys(t, history); err != nil || !reflect.DeepEqual(keys, []string{"kind", "schema_version", "project", "id", "revisions"}) {
		t.Fatalf("history %q %v", history, err)
	}
	var h struct {
		Kind      string              `json:"kind"`
		Revisions []plan.HistoryEntry `json:"revisions"`
	}
	if err := json.Unmarshal([]byte(history), &h); err != nil || h.Kind != "PlyPlanHistory@1" || len(h.Revisions) != 2 || h.Revisions[1].Reason != "Svar mottatt" {
		t.Fatalf("history %+v %v", h, err)
	}
}

func TestPlanStepSetChangesOneStepAndPrintsTheReadback(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runPlan(t, root, planV1Snapshot, "add", "--project", "a", "--actor", "ply-epic", "--reason", "r"); err != nil {
		t.Fatal(err)
	}
	set, err := runPlan(t, root, "", "step", "set", "PLAN-1", "review", "--project", "a", "--actor", "plan-step-set", "--reason", "Review venter",
		"--status", "waiting", "--next", "Svar på review", "--result-append", "Første runde", "--attention-reason", "Godkjenn", "--attention-who", "eier", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	shown, err := runPlan(t, root, "", "show", "PLAN-1", "--project", "a", "--format", "json")
	if err != nil || shown != set {
		t.Fatalf("set readback differs from show:\n%s\n%s %v", set, shown, err)
	}
	var readback struct {
		Revision int       `json:"revision"`
		Actor    string    `json:"actor"`
		Plan     plan.Plan `json:"plan"`
	}
	if err := json.Unmarshal([]byte(set), &readback); err != nil {
		t.Fatal(err)
	}
	review := readback.Plan.Steps[2]
	if readback.Revision != 2 || readback.Actor != "plan-step-set" || review.Status != "waiting" || review.NextAction != "Svar på review" ||
		review.Result != "Første runde" || review.Attention == nil || *review.Attention != (plan.Attention{Reason: "Godkjenn", Who: "eier"}) {
		t.Fatalf("readback %+v", readback)
	}

	text, err := runPlan(t, root, "", "step", "set", "PLAN-1", "review", "--project", "a", "--actor", "a", "--reason", "r", "--status", "active", "--clear-attention", "--result-append", "Andre runde")
	if err != nil || !strings.Contains(text, "PLAN-1 Planverk i Ply\n") || !strings.Contains(text, "revision 3") {
		t.Fatalf("text %q %v", text, err)
	}
	latest, _ := runPlan(t, root, "", "show", "PLAN-1", "--project", "a", "--format", "json")
	var after struct {
		Plan plan.Plan `json:"plan"`
	}
	if err := json.Unmarshal([]byte(latest), &after); err != nil || after.Plan.Steps[2].Attention != nil || after.Plan.Steps[2].Result != "Første runde\nAndre runde" {
		t.Fatalf("latest %+v %v", after, err)
	}

	_, err = runPlan(t, root, "", "step", "set", "PLAN-1", "missing", "--project", "a", "--actor", "a", "--reason", "r", "--status", "done")
	requirePlanClass(t, err, plan.ClassNotFound)
	for name, args := range map[string][]string{
		"no change":                 {"--actor", "a", "--reason", "r"},
		"without actor":             {"--reason", "r", "--status", "done"},
		"without reason":            {"--actor", "a", "--status", "done"},
		"reason without who":        {"--actor", "a", "--reason", "r", "--attention-reason", "x"},
		"who without reason":        {"--actor", "a", "--reason", "r", "--attention-who", "x"},
		"needs human alone":         {"--actor", "a", "--reason", "r", "--status", "done", "--needs-human"},
		"set and clear attention":   {"--actor", "a", "--reason", "r", "--attention-reason", "x", "--attention-who", "y", "--clear-attention"},
		"waiting without attention": {"--actor", "a", "--reason", "r", "--status", "waiting"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runPlan(t, root, "", append([]string{"step", "set", "PLAN-1", "spec", "--project", "a"}, args...)...)
			requirePlanClass(t, err, plan.ClassInvalidArguments)
		})
	}
	history, _ := runPlan(t, root, "", "history", "PLAN-1", "--project", "a")
	if lines := strings.Count(history, "\n"); lines != 3 {
		t.Fatalf("refused changes wrote: %q", history)
	}
}

func TestPlanShortTextShowsEveryNeededHumanAction(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	// The plan is active and has no attention of its own; only a step has attention.
	if _, err := runPlan(t, root, planV1Snapshot, "add", "--project", "a", "--actor", "ply-epic", "--reason", "r"); err != nil {
		t.Fatal(err)
	}
	short, err := runPlan(t, root, "", "show", "PLAN-1", "--project", "a")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"PLAN-1 Planverk i Ply", "status: active (selected)", "goal: Agent og menneske leser samme plan",
		"summary: Behov samlet; spec skrives", "owner: ply-epic", "revision 1", "next: Ferdigstill spec",
		"1. [done] spec: Avklar kontrakt (owner ply-epic)",
		"2. [waiting] implement: Implementer (owner Claude)", "next: Svar på lagringsvalg",
		"attention: Velg lagringsmodell (who: bruker)",
		"3. [planned] review: Kontroller (owner ply-epic)", "next: Review kandidat",
	} {
		if !strings.Contains(short, want) {
			t.Fatalf("short text lacks %q:\n%s", want, short)
		}
	}
	for _, hidden := range []string{"Detaljtekst", "scope:", "Spec peerreviewet", "Kun Ply først", "backlog:"} {
		if strings.Contains(short, hidden) {
			t.Fatalf("short text shows detail %q:\n%s", hidden, short)
		}
	}
	detailed, err := runPlan(t, root, "", "show", "PLAN-1", "--project", "a", "--details")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"scope: Ply CLI og lagring", "details: Detaljtekst", "result: Spec peerreviewet", "decisions:", "Kun Ply først", "learning: Les spec helt", "refs: backlog:20261111-c97f7518", "depends on: spec"} {
		if !strings.Contains(detailed, want) {
			t.Fatalf("details lack %q:\n%s", want, detailed)
		}
	}
	jsonShort, _ := runPlan(t, root, "", "show", "PLAN-1", "--project", "a", "--format", "json")
	jsonDetails, _ := runPlan(t, root, "", "show", "PLAN-1", "--project", "a", "--format", "json", "--details")
	if jsonShort != jsonDetails || !strings.Contains(jsonShort, "Detaljtekst") {
		t.Fatal("JSON depends on --details")
	}

	listed, err := runPlan(t, root, "", "list", "--project", "a")
	if err != nil || !strings.Contains(listed, "PLAN-1") || strings.Contains(listed, "needs human") {
		t.Fatalf("list text %q %v", listed, err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "data", "plans", "PLAN-2.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	listed, err = runPlan(t, root, "", "list", "--project", "a")
	if err != nil || !strings.Contains(listed, "PLAN-1") || !strings.Contains(listed, "warning: invalid plan file PLAN-2.json: invalid JSON") {
		t.Fatalf("list with invalid %q %v", listed, err)
	}
	history, err := runPlan(t, root, "", "history", "PLAN-1", "--project", "a")
	if err != nil || !strings.Contains(history, "1 ") || !strings.Contains(history, "ply-epic: r") {
		t.Fatalf("history text %q %v", history, err)
	}
}

func TestPlanListAndShowFromOutsideWorkspace(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	if _, err := runPlan(t, root, planV1Snapshot, "add", "--project", "a", "--actor", "tester", "--reason", "fixture"); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	for _, args := range [][]string{{"--workspace", root, "list"}, {"show", "PLAN-1", "--workspace", root}} {
		out, err := runPlan(t, outside, "", append(args, "--project", "a")...)
		if err != nil || !strings.Contains(out, "PLAN-1") || !strings.Contains(out, "Planverk i Ply") {
			t.Errorf("plan %v: %q, %v", args, out, err)
		}
	}
}

func TestPlanListFiltersByRef(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	addPlan := func(refs, stepRefs []string, status string) {
		t.Helper()
		var snapshot map[string]any
		if err := json.Unmarshal([]byte(planV1Snapshot), &snapshot); err != nil {
			t.Fatal(err)
		}
		if refs == nil {
			delete(snapshot, "refs")
		} else {
			snapshot["refs"] = refs
		}
		snapshot["status"] = status
		steps := snapshot["steps"].([]any)
		if stepRefs != nil {
			steps[0].(map[string]any)["refs"] = stepRefs
		}
		data, err := json.Marshal(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := runPlan(t, root, string(data), "add", "--project", "a", "--actor", "tester", "--reason", "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	addPlan([]string{"alpha"}, nil, "active")
	addPlan(nil, []string{"beta"}, "active")
	addPlan([]string{"alpha-extra"}, nil, "planned")
	addPlan([]string{"CaseSensitive"}, nil, "active")
	if err := os.WriteFile(filepath.Join(root, "a", "data", "plans", "PLAN-9.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}

	listIDs := func(t *testing.T, args ...string) []string {
		t.Helper()
		out, err := runPlan(t, root, "", append([]string{"list", "--project", "a", "--format", "json"}, args...)...)
		if err != nil {
			t.Fatalf("list %v: %v", args, err)
		}
		var listed plan.ListResult
		if err := json.Unmarshal([]byte(out), &listed); err != nil {
			t.Fatal(err)
		}
		if len(listed.Invalid) != 1 || listed.Invalid[0].File != "PLAN-9.json" {
			t.Fatalf("list %v invalid files: %+v", args, listed.Invalid)
		}
		ids := make([]string, len(listed.Items))
		for i, item := range listed.Items {
			ids[i] = item.ID
		}
		sort.Strings(ids)
		return ids
	}

	for _, test := range []struct {
		name string
		args []string
		want []string
	}{
		{name: "plan ref", args: []string{"--ref", "alpha"}, want: []string{"PLAN-1"}},
		{name: "step ref", args: []string{"--ref", "beta"}, want: []string{"PLAN-2"}},
		{name: "no match", args: []string{"--ref", "missing"}, want: []string{}},
		{name: "repeated refs match either", args: []string{"--ref", "alpha", "--ref", "beta"}, want: []string{"PLAN-1", "PLAN-2"}},
		{name: "combined status", args: []string{"--ref", "alpha", "--status", "active"}, want: []string{"PLAN-1"}},
		{name: "substring does not match", args: []string{"--ref", "alpha-ex"}, want: []string{}},
		{name: "case sensitive", args: []string{"--ref", "casesensitive"}, want: []string{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := listIDs(t, test.args...); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("list %v IDs %v, want %v", test.args, got, test.want)
			}
		})
	}
}

func TestPlanReadsCreateNothing(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for _, args := range [][]string{
		{"list", "--project", "a"}, {"list", "--project", "a", "--format", "json"},
		{"show", "PLAN-1", "--project", "a"}, {"history", "PLAN-1", "--project", "a"},
	} {
		_, _ = runPlan(t, root, "", args...)
	}
	if _, err := os.Lstat(filepath.Join(root, "a", "data", "plans")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("read created the plans directory")
	}
	out, err := runPlan(t, root, "", "list", "--project", "a", "--format", "json")
	if err != nil || !strings.Contains(out, `"items": []`) || !strings.Contains(out, `"invalid": []`) {
		t.Fatalf("empty list %q %v", out, err)
	}
}

func TestPlanRejectsInvalidArguments(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for name, args := range map[string][]string{
		"add without actor":       {"add", "--project", "a", "--reason", "r"},
		"add without reason":      {"add", "--project", "a", "--actor", "a"},
		"update without revision": {"update", "PLAN-1", "--project", "a", "--actor", "a", "--reason", "r"},
		"update zero revision":    {"update", "PLAN-1", "--project", "a", "--revision", "0", "--actor", "a", "--reason", "r"},
		"show bad revision":       {"show", "PLAN-1", "--project", "a", "--revision", "0"},
		"bad format":              {"list", "--project", "a", "--format", "xml"},
		"bad status":              {"list", "--project", "a", "--status", "paused"},
		"unknown flag":            {"list", "--project", "a", "--unknown=secret-input"},
		"extra argument":          {"show", "PLAN-1", "PLAN-2", "--project", "a"},
		"bad id":                  {"show", "PLAN-01", "--project", "a"},
		"unknown subcommand":      {"remove"},
	} {
		_, err := runPlan(t, root, planV1Snapshot, args...)
		requirePlanClass(t, err, plan.ClassInvalidArguments)
		if strings.Contains(err.Error(), "secret-input") || strings.Contains(err.Error(), root) {
			t.Fatalf("%s: error echoes input: %v", name, err)
		}
	}
	_, err := runPlan(t, root, planV1Snapshot+strings.Repeat(" ", 128*1024), "add", "--project", "a", "--actor", "a", "--reason", "r")
	requirePlanClass(t, err, plan.ClassInvalidArguments)
	_, err = runPlan(t, root, planV1Snapshot, "add", "--project", "missing", "--actor", "a", "--reason", "r")
	var projectError *workspace.ProjectError
	if !errors.As(err, &projectError) || projectError.Class != workspace.ErrorProjectNotFound {
		t.Fatalf("missing project %v", err)
	}
}

func TestPlanIsRegisteredBesideExistingCommands(t *testing.T) {
	find := func(path ...string) bool {
		found, rest, err := RootCmd.Find(path)
		return err == nil && len(rest) == 0 && found.Name() == path[len(path)-1]
	}
	for _, path := range [][]string{
		{"plan", "add"}, {"plan", "update"}, {"plan", "show"}, {"plan", "list"}, {"plan", "history"}, {"plan", "step", "set"},
		{"assignment", "show"}, {"repo", "plan"},
	} {
		if !find(path...) {
			t.Fatalf("command %v not registered", path)
		}
	}
}

type failingPlanWriter struct{}

func (failingPlanWriter) Write([]byte) (int, error) {
	return 0, errors.New("raw stdout failure /secret/path")
}

// TestPlanWriteReadbackFailureReportsTheStoredRevision checks that a lost
// readback after a successful store says what was stored and what to do,
// without the writer's own error.
func TestPlanWriteReadbackFailureReportsTheStoredRevision(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	run := func(args ...string) error {
		t.Helper()
		command := newPlanCommand(workspace.SystemDependenciesAt(root))
		command.SilenceUsage, command.SilenceErrors = true, true
		command.SetOut(failingPlanWriter{})
		command.SetErr(&bytes.Buffer{})
		command.SetIn(strings.NewReader(planV1Snapshot))
		command.SetArgs(args)
		return command.Execute()
	}
	steps := []struct {
		args []string
		want string
	}{
		{[]string{"add", "--project", "a", "--actor", "a", "--reason", "r"}, "PLAN-1 revision 1"},
		{[]string{"add", "--project", "a", "--actor", "a", "--reason", "r", "--format", "json"}, "PLAN-2 revision 1"},
		{[]string{"update", "PLAN-1", "--project", "a", "--revision", "1", "--actor", "a", "--reason", "r"}, "PLAN-1 revision 2"},
		{[]string{"update", "PLAN-1", "--project", "a", "--revision", "2", "--actor", "a", "--reason", "r", "--format", "json"}, "PLAN-1 revision 3"},
	}
	for _, step := range steps {
		err := run(step.args...)
		var e *plan.Error
		if !errors.As(err, &e) || e.Class != plan.ClassIOError {
			t.Fatalf("%v: error %v", step.args, err)
		}
		if !strings.Contains(e.Detail, step.want+" was stored") || !strings.Contains(e.Detail, "run show before writing again") ||
			strings.Contains(e.Detail, "raw stdout failure") || strings.Contains(e.Detail, "secret") {
			t.Fatalf("%v: detail %q", step.args, e.Detail)
		}
	}
	for id, revision := range map[string]string{"PLAN-1": `"revision": 3`, "PLAN-2": `"revision": 1`} {
		out, err := runPlan(t, root, "", "show", id, "--project", "a", "--format", "json")
		if err != nil || !strings.Contains(out, revision) {
			t.Fatalf("%s readback %q %v", id, out, err)
		}
	}
	history, err := runPlan(t, root, "", "history", "PLAN-1", "--project", "a", "--format", "json")
	if err != nil || strings.Count(history, `"revision":`) != 3 {
		t.Fatalf("history %q %v", history, err)
	}
}

func TestPlanReadbacksReportBrokenQuestionsAndKeepValidLinks(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	t.Chdir(repo)
	t.Setenv("CODEX_THREAD_ID", "3087ad01-0000-4000-8000-000000000001")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if _, err := runPlan(t, repo, planV1Snapshot, "add", "--actor", "a", "--reason", "r"); err != nil {
		t.Fatal(err)
	}
	card, err := hiRun(t, d, "ask", "--publication", hiPublishReview(t, root, "ply"), "--activity-id", "review", "--activity-title", "Review", "--text", "Which format?", "--reason", "Choose format", "--plan", "PLAN-1")
	if err != nil {
		t.Fatal(err)
	}
	id := hiField(t, card, "question_id")
	dir := filepath.Join(hiStoreDirs(t, root)["ply"], "questions")
	broken := "hiq_" + strings.Repeat("0", 32) + ".json"
	for _, name := range []string{broken, "unexpected"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"show", "PLAN-1"}, {"list"},
		{"add", "--actor", "a", "--reason", "r"},
		{"update", "PLAN-1", "--actor", "a", "--reason", "r", "--revision", "1"},
		{"step", "set", "PLAN-1", "review", "--status", "active", "--actor", "a", "--reason", "r"},
	} {
		out, err := runPlan(t, repo, planV1Snapshot, append(args, "--format", "json")...)
		if err != nil {
			t.Fatalf("%s: %v", args[0], err)
		}
		var result struct {
			Invalid []plan.InvalidFile
			ID      string
			Items   []plan.ListItem
			Waiting []string `json:"waiting_questions"`
		}
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Invalid) != 2 || result.Invalid[0].File != "questions/"+broken || result.Invalid[1].File != "questions/unexpected" ||
			result.Invalid[0].Error == "" || result.Invalid[1].Error == "" {
			t.Fatalf("%s invalid: %+v", args[0], result.Invalid)
		}
		if args[0] == "list" {
			if len(result.Items) != 1 || result.Items[0].ID != "PLAN-1" {
				t.Fatalf("list: %s", out)
			}
			result.Waiting = result.Items[0].WaitingQuestions
		}
		if args[0] != "add" && !reflect.DeepEqual(result.Waiting, []string{id}) {
			t.Fatalf("%s links: %v", args[0], result.Waiting)
		}
	}
	for _, args := range [][]string{{"list"}, {"show", "PLAN-1"}} {
		out, err := runPlan(t, repo, "", args...)
		if err != nil || !strings.Contains(out, "questions/"+broken) || !strings.Contains(out, "questions/unexpected") {
			t.Fatalf("%v: %v %s", args, err, out)
		}
	}
}

func TestPlanListOfSeveralProjectsMatchesSingleLists(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	for _, id := range []string{"a", "b"} {
		if _, err := runPlan(t, root, planV1Snapshot, "add", "--project", id, "--actor", "test", "--reason", "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	checkCombinedProjectRows(t, func(args ...string) (string, error) {
		return runPlan(t, root, "", append([]string{"list", "--format", "json"}, args...)...)
	}, "items")
}

func TestPlanCombinedListIsolatesAnUnreadableProject(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	addTestPlan(t, root)
	blockProjectRegister(t, root, "plans")
	out, err := runPlan(t, root, "", "list", "--format", "json", "--project", "a", "--project", "b")
	assertProjectOutcomes(t, out, "items", err)
}
