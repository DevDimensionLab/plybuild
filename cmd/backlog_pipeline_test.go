package cmd

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/engagement"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// pipelineWorld is a workspace with the items first and second, where an
// active Epic names first since historyTime(5). closed writes a done item
// and record a delivery record of the Project.
type pipelineWorld struct {
	inWorkWorld
	backlogDir string
	closed     func(id string)
	record     func(epic, fields string)
}

func pipelineAt(i int) string { return historyTime(i).Format(time.RFC3339) }

func newPipelineWorld(t *testing.T) pipelineWorld {
	t.Helper()
	w := pipelineWorld{inWorkWorld: newInWorkWorld(t)}
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	if w.backlogDir, err = project.Project.Data().Backlog(); err != nil {
		t.Fatal(err)
	}
	deliveries, err := project.Project.Data().Deliveries()
	if err != nil {
		t.Fatal(err)
	}
	w.d.WorkClock = workspaceListClock{historyTime(5)}
	if out, err := w.createEpic("work", w.first); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	w.closed = func(id string) {
		writeBacklogItem(t, w.backlogDir, id, fmt.Sprintf(`{"id":%q,"title":"Closed %s","text":"t","created_at":%q,"status":"done","notes":[],"repos":["code"],"agent":"plan"}`, id, id, pipelineAt(0)))
	}
	w.record = func(epic, fields string) {
		t.Helper()
		id := epic + ".code"
		raw := fmt.Sprintf(`{"kind":"PlyDelivery@1","schema_version":1,"id":%q,"project_id":"example","repo_id":"code","epic_id":%q,"target_ref":"refs/heads/main","question_id":null,"publication_key":null,"basis":"mandate","approved_oid":"a","checked_oid":"a","integrated_oid":"b","installed_commit":null,"revert_intent":null,"revert_oid":null,"failure":null,"reverted_at":null,"updated_at":%q,%s}`, id, epic, pipelineAt(9), fields)
		writeBacklogItem(t, deliveries, id, raw)
	}
	return w
}

// createdAt is the creation time of an item the store wrote, as since gives it.
func (w pipelineWorld) createdAt(t *testing.T, id string) string {
	t.Helper()
	item, err := backlog.Open(w.backlogDir).Read(id)
	if err != nil {
		t.Fatal(err)
	}
	created, err := time.Parse(time.RFC3339Nano, item.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	return created.UTC().Format(time.RFC3339)
}

func (w *pipelineWorld) withDeveloper(cwd, registeredAt string) {
	w.readers.agents = func(workspace.ProjectRecord) (pipelineAgents, error) {
		return pipelineAgents{all: []agentregister.Agent{{Record: agentregister.Record{
			Role: "developer", Cwd: cwd, RegisteredAt: registeredAt,
		}}}}, nil
	}
}

func TestBacklogPipelineAndQueueAgreeOnItemsInWork(t *testing.T) {
	w := newPipelineWorld(t)
	w.liveAgents(t, pipelineAgentFixture{name: "planner", role: "planner", cwd: w.repo})
	store, _ := w.assignments(t)
	taken(t, store, func() (assignment.Assignment, error) {
		return store.Add("Work", "Work", []string{"code"}, nil, w.second)
	}, "planner")
	for _, id := range []string{w.first, w.second} {
		w.backlog(t, "queue", "add", id, "--project", "example")
	}
	check := func(wantInWork []backlog.QueueInWork, wantQueued []string, wantPhases map[string]string) {
		t.Helper()
		raw, _ := w.backlog(t, "queue", "list", "--project", "example", "--format", "json")
		queue := decodeBacklogQueue(t, raw)
		var queued []string
		for _, entry := range queue.Items {
			queued = append(queued, entry.ID)
		}
		if !slices.Equal(queue.InWork, wantInWork) || !slices.Equal(queued, wantQueued) {
			t.Errorf("queue = %s, want queued %v and in_work %v", raw, wantQueued, wantInWork)
		}
		if phases, _ := w.pipelinePhases(t); !reflect.DeepEqual(phases, wantPhases) {
			t.Errorf("pipeline phases = %v, want %v", phases, wantPhases)
		}
	}
	check([]backlog.QueueInWork{{ID: w.first, Agent: "plan"}}, []string{w.second}, map[string]string{
		w.first: "development " + pipelineAt(5), w.second: "queue " + w.createdAt(t, w.second),
	})

	_, err := humaninput.AskDraft(humaninput.SystemDependencies(), w.root, humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion,
		PublicationKey: "format", ActivityID: "work", ActivityTitle: "Work",
		ProjectID: "example", Provider: "codex", OriginCWD: w.repo,
		Text: "Which format?", Reason: "Choose a format.", AnswerKind: humaninput.AnswerText,
		Options: []humaninput.Option{}, BacklogItems: []string{w.first},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.withDeveloper(filepath.Join(w.root, "work"), pipelineAt(6))
	check(nil, []string{w.first, w.second}, map[string]string{
		w.first: "queue " + w.createdAt(t, w.first), w.second: "queue " + w.createdAt(t, w.second),
	})
}

func TestBacklogPipelineJSONCountsAndListsItemsWithTheirPhaseAndSources(t *testing.T) {
	w := newPipelineWorld(t)
	w.withDeveloper(filepath.Join(w.root, "work"), pipelineAt(6))
	const installed, pushed, unpushed, failed, reverted, undelivered = "20261220-00000001", "20261220-00000002", "20261220-00000003", "20261220-00000004", "20261220-00000005", "20261220-00000006"
	for _, id := range []string{installed, pushed, unpushed, failed, reverted, undelivered} {
		w.closed(id)
	}
	w.backlog(t, "tags", pushed, "--clear", "--project", "example")
	w.workspace(t, "epic", "backlog-items", "work", "--set", w.first, "--set", pushed)
	if _, err := backlog.Open(w.backlogDir).SetTags(installed, []string{"web", "code"}, nil); err != nil {
		t.Fatal(err)
	}
	w.backlog(t, "type", "--project", "example", w.first, "funksjon")
	w.backlog(t, "type", "--project", "example", installed, "feil")
	w.record("installed", fmt.Sprintf(`"status":"installed","pushed_oid":"b","backlog_items":[%q],"integrated_at":%q,"installed_at":%q`, installed, pipelineAt(6), pipelineAt(7)))
	w.record("pushed", fmt.Sprintf(`"status":"integrated","pushed_oid":"b","backlog_items":[%q],"integrated_at":%q,"installed_at":null`, pushed, pipelineAt(8)))
	w.record("unpushed", fmt.Sprintf(`"status":"integrated","pushed_oid":null,"backlog_items":[%q],"integrated_at":%q,"installed_at":null`, unpushed, pipelineAt(8)))
	w.record("failed", fmt.Sprintf(`"status":"install_failed","pushed_oid":null,"backlog_items":[%q],"integrated_at":%q,"installed_at":null`, failed, pipelineAt(8)))
	w.record("reverted", fmt.Sprintf(`"status":"reverted","pushed_oid":"b","backlog_items":[%q],"integrated_at":%q,"installed_at":%q`, reverted, pipelineAt(6), pipelineAt(7)))
	// A delivered item that is only in the archive is found there, once.
	w.backlog(t, "archive", "--project", "example", "--group", "delivered", "--new-group", installed)
	if _, err := backlog.Open(w.backlogDir).Read(installed); err == nil {
		t.Fatalf("%s is still active after archive", installed)
	}

	out, stderr := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	if stderr != "" {
		t.Fatalf("pipeline wrote to stderr: %s", stderr)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	observed, ok := got["observed_at"].(string)
	if _, err := time.Parse(time.RFC3339, observed); !ok || err != nil {
		t.Fatalf("observed_at = %v", got["observed_at"])
	}
	delete(got, "observed_at")
	var want map[string]any
	wantJSON := fmt.Sprintf(`{"kind":"PlyBacklogPipeline@1","schema_version":1,"project":"example","limit":10,
		"counts":{"planning":0,"queue":1,"design":0,"development":1,"review":0,"test":0,"prod":2},
		"planning":[],
		"waiting":[],
		"items":[
			{"id":%q,"title":"second","type":null,"agent":"plan","repos":[],"item_repos":[],"phase":"queue","since":%q,"waits_on":null},
			{"id":%q,"title":"first","type":"funksjon","agent":"plan","repos":["code"],"item_repos":[],"phase":"development","since":%q,"waits_on":null},
			{"id":%q,"title":"Closed %s","type":null,"agent":"plan","repos":["code"],"item_repos":[],"phase":"prod","since":%q,"waits_on":null},
			{"id":%q,"title":"Closed %s","type":"feil","agent":"plan","repos":["web","code"],"item_repos":["web","code"],"phase":"prod","since":%q,"waits_on":null}],
		"waits":[],
		"workers":[],
		"sources":[{"source":"epics","status":"ok"},{"source":"deliveries","status":"ok"},{"source":"agents","status":"ok"},{"source":"assignments","status":"ok"},{"source":"machine-queue","status":"ok"},{"source":"questions","status":"ok"},{"source":"plans","status":"ok"},{"source":"waiting","status":"ok"}],
		"invalid":[]}`, w.second, w.createdAt(t, w.second), w.first, pipelineAt(5), pushed, pushed, pipelineAt(8), installed, installed, pipelineAt(7))
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("pipeline =\n%s\nwant\n%s", gotJSON, wantJSON)
	}
}

func TestBacklogPipelineUsesEpicReposForItemsWithoutRepos(t *testing.T) {
	w := newPipelineWorld(t)
	if out, err := w.createEpic("more-work", w.first, w.second); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	store := backlog.Open(w.backlogDir)
	if _, err := store.SetTags(w.second, []string{"explicit"}, nil); err != nil {
		t.Fatal(err)
	}

	out, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	var got backlog.Pipeline
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	repos := map[string][]string{}
	for _, item := range got.Items {
		repos[item.ID] = item.Repos
	}
	want := map[string][]string{w.first: {"code"}, w.second: {"explicit"}}
	if !reflect.DeepEqual(repos, want) {
		t.Errorf("pipeline repos = %v, want %v", repos, want)
	}
	stored, err := store.Read(w.first)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.Repos) != 0 {
		t.Errorf("stored repos = %v, want none", stored.Repos)
	}
}

func TestBacklogPipelineReportsWaitsOutsideTheItemLimit(t *testing.T) {
	w := newPipelineWorld(t)
	w.withDeveloper(filepath.Join(w.root, "work"), pipelineAt(5))
	visible, hidden, stale := w.second, w.addItem(t, "hidden"), w.addItem(t, "stale")
	store := backlog.Open(w.backlogDir)
	for _, item := range []string{visible, hidden, stale, w.first} {
		if _, err := store.SetWait(item, "", w.addItem(t, "target "+item)); err != nil {
			t.Fatal(err)
		}
	}
	visibleItem, err := store.Read(visible)
	if err != nil {
		t.Fatal(err)
	}
	hiddenItem, err := store.Read(hidden)
	if err != nil {
		t.Fatal(err)
	}
	staleItem, err := store.Read(stale)
	if err != nil {
		t.Fatal(err)
	}
	w.backlog(t, "status", "--project", "example", "--value", "done", staleItem.WaitsOn.Item)
	w.backlog(t, "priority", "--project", "example", visible, "10")
	w.backlog(t, "priority", "--project", "example", stale, "9")
	out, _ := w.backlog(t, "pipeline", "--project", "example", "--limit", "2", "--format", "json")
	var got struct {
		Items []struct {
			ID      string
			WaitsOn json.RawMessage `json:"waits_on"`
		}
		Waits []map[string]string
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{visible: fmt.Sprintf("%q", visibleItem.WaitsOn.Item), stale: "null", w.first: "null"}
	if len(got.Items) != len(want) {
		t.Fatalf("pipeline items = %s", out)
	}
	for _, item := range got.Items {
		if string(item.WaitsOn) != want[item.ID] || want[item.ID] == "" {
			t.Errorf("item %s waits_on = %s, want %s", item.ID, item.WaitsOn, want[item.ID])
		}
	}
	wantWaits := []map[string]string{
		{"item": visible, "agent": "plan", "waits_on": visibleItem.WaitsOn.Item},
		{"item": hidden, "agent": "plan", "waits_on": hiddenItem.WaitsOn.Item},
	}
	if len(got.Waits) != len(wantWaits) || !slices.ContainsFunc(got.Waits, func(w map[string]string) bool { return reflect.DeepEqual(w, wantWaits[0]) }) ||
		!slices.ContainsFunc(got.Waits, func(w map[string]string) bool { return reflect.DeepEqual(w, wantWaits[1]) }) {
		t.Errorf("waits = %v, want %v", got.Waits, wantWaits)
	}
	out, _ = w.backlog(t, "pipeline", "--project", "example", "--limit", "0")
	if !strings.Contains(out, hidden+"  waits on "+hiddenItem.WaitsOn.Item) {
		t.Errorf("pipeline text lacks hidden wait: %s", out)
	}
}

func TestBacklogPipelineQualifiesCrossProjectWaits(t *testing.T) {
	f := newBacklogFixture(t, "ply", "other")
	add := func(project, title string) string {
		return decodeBacklogItem(t, f.success(t, "details", "add", "--project", project, "--no-repo", "--agent", backlogTestAgent, "--title", title, "--format", "json")).ID
	}
	item, target := add("ply", "Dependent"), "other:"+add("other", "Target")
	f.success(t, "", "wait", item, "--project", "ply", "--on", target)
	raw := f.success(t, "", "pipeline", "--project", "ply", "--format", "json")
	var out struct {
		Items []backlog.PipelineItem
		Waits []backlog.PipelineWait
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || out.Items[0].WaitsOn == nil || *out.Items[0].WaitsOn != target ||
		!slices.Equal(out.Waits, []backlog.PipelineWait{{Item: item, Agent: backlogTestAgent, WaitsOn: target}}) {
		t.Errorf("pipeline did not qualify the dependency %s: %s", target, raw)
	}
	if text := f.success(t, "", "pipeline", "--project", "ply"); !strings.Contains(text, item+"  waits on "+target+"\n") {
		t.Errorf("pipeline text did not qualify the dependency: %s", text)
	}
}

func TestBacklogPipelineReadsQuestionsOnlyForOpenDependencies(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	add := func(title string) string {
		return decodeBacklogItem(t, f.success(t, "details", "add", "--project", "ply", "--no-repo", "--agent", backlogTestAgent, "--title", title, "--format", "json")).ID
	}
	item, target := add("Dependent"), add("Target")
	var calls int
	f.questions = func() (map[string]bool, error) {
		calls++
		return nil, errors.New("unreadable questions")
	}
	pipeline := func() (string, error) { return f.run("", "pipeline", "--project", "ply", "--format", "json") }
	if _, err := pipeline(); err != nil || calls != 0 {
		t.Errorf("pipeline without wait links read questions %d times, error %v", calls, err)
	}

	f.success(t, "", "wait", item, "--project", "ply", "--on", target)
	raw, err := pipeline()
	if err != nil {
		t.Errorf("pipeline with unreadable questions failed: %v", err)
	} else {
		var got struct {
			Sources []agentListSource
			Waits   []backlog.PipelineWait
		}
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(got.Sources, func(source agentListSource) bool {
			return source.Source == "questions" && source.Status == "unavailable" && source.Error != ""
		}) || !slices.Equal(got.Waits, []backlog.PipelineWait{{Item: item, Agent: backlogTestAgent, WaitsOn: target}}) {
			t.Errorf("pipeline did not retain the dependency and report the unreadable source: %s", raw)
		}
	}
	f.questions = func() (map[string]bool, error) { return map[string]bool{item: true}, nil }
	raw, err = pipeline()
	if err != nil || strings.Contains(raw, `"waits_on": "`+target+`"`) {
		t.Errorf("pipeline with waiting_on_owner = %s, %v", raw, err)
	}

	f.success(t, "", "status", "--project", "ply", "--value", "done", target)
	calls = 0
	f.questions = func() (map[string]bool, error) {
		calls++
		return nil, errors.New("unreadable questions")
	}
	if _, err := pipeline(); err != nil || calls != 0 {
		t.Errorf("pipeline with a closed dependency read questions %d times, error %v", calls, err)
	}
}

func commitPipelineChange(t *testing.T, dir string, args ...string) {
	t.Helper()
	loopGit(t, dir, append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + os.DevNull, "commit", "-m", "Change"}, args...)...)
}

func TestBacklogPipelineTestRequiresCommitsBeyondTheCurrentParentRef(t *testing.T) {
	w := newPipelineWorld(t)
	epic := filepath.Join(w.root, "work")
	w.withDeveloper(epic, pipelineAt(5))
	started := pipelineAt(9)
	w.readers.jobs = func() (machine.Queue, error) {
		return machine.Queue{Running: []machine.QueueJob{{Cwd: &epic, StartedAt: &started}}}, nil
	}
	commitPipelineChange(t, w.repo, "--allow-empty")
	loopGit(t, epic, "rebase", "refs/heads/main")
	if phases, _ := w.pipelinePhases(t); phases[w.first] != "development "+pipelineAt(5) {
		t.Errorf("rebase without commits beyond the parent: phase = %q", phases[w.first])
	}

	writeWorkspaceFile(t, epic, "work.txt", "Epic change\n")
	loopGit(t, epic, "add", "work.txt")
	commitPipelineChange(t, epic)
	commitPipelineChange(t, w.repo, "--allow-empty")
	if phases, _ := w.pipelinePhases(t); phases[w.first] != "test "+started {
		t.Errorf("Epic and parent with distinct commits: phase = %q", phases[w.first])
	}
}

func TestBacklogPipelineTestConsidersEveryEpicSharingAWorktree(t *testing.T) {
	w := pipelineWorld{inWorkWorld: newInWorkWorld(t)}
	loopGit(t, w.repo, "remote", "add", "origin", w.repo)
	w.workspace(t, "project", "move-member", "example", "--repo", "code", "--to", "code="+w.repo)
	loopGit(t, w.repo, "update-ref", "refs/remotes/origin/main", w.oid)
	loopGit(t, w.repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	shared := filepath.Join(w.root, "shared")
	loopGit(t, w.repo, "worktree", "add", "-b", "shared", shared, "refs/heads/main")
	for _, epic := range []string{"aa", "bb"} {
		w.workspace(t, "epic", "adopt", epic, "--title", "Shared "+epic, "--project", "example",
			"--repo", "code", "--worktree", shared, "--ref", "refs/heads/shared", "--expected-oid", w.oid)
	}
	w.workspace(t, "epic", "backlog-items", "aa", "--set", w.first)
	w.workspace(t, "epic", "backlog-items", "bb", "--set", w.second)
	writeWorkspaceFile(t, shared, "work.txt", "Epic change\n")
	loopGit(t, shared, "add", "work.txt")
	commitPipelineChange(t, shared)
	started := pipelineAt(9)
	w.readers.jobs = func() (machine.Queue, error) {
		return machine.Queue{Running: []machine.QueueJob{{Cwd: &shared, StartedAt: &started}}}, nil
	}
	phases, _ := w.pipelinePhases(t)
	if phases[w.first] != "test "+started || phases[w.second] != "test "+started {
		t.Errorf("one running job in a clean worktree shared by both Epics: phases = %v", phases)
	}
	loopGit(t, w.repo, "symbolic-ref", "--delete", "refs/remotes/origin/HEAD")
	phases, _ = w.pipelinePhases(t)
	if !strings.HasPrefix(phases[w.first], "development ") || !strings.HasPrefix(phases[w.second], "development ") {
		t.Errorf("adopted worktree with no known target branch: phases = %v", phases)
	}
	loopGit(t, w.repo, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
	loopGit(t, w.repo, "merge", "--ff-only", "refs/heads/shared")
	phases, _ = w.pipelinePhases(t)
	if !strings.HasPrefix(phases[w.first], "development ") || !strings.HasPrefix(phases[w.second], "development ") {
		t.Errorf("local target contains the Epic commit while its tracking ref is stale: phases = %v", phases)
	}
}

func TestBacklogPipelineTestUsesTheJobsGitRoot(t *testing.T) {
	w := newPipelineWorld(t)
	epic := filepath.Join(w.root, "work")
	w.withDeveloper(epic, pipelineAt(5))
	writeWorkspaceFile(t, epic, ".gitignore", "nested/\n")
	loopGit(t, epic, "add", ".gitignore")
	commitPipelineChange(t, epic)
	dir := filepath.Join(epic, "nested")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	started := pipelineAt(9)
	w.readers.jobs = func() (machine.Queue, error) {
		return machine.Queue{Running: []machine.QueueJob{{Cwd: &dir, StartedAt: &started}}}, nil
	}
	if phases, _ := w.pipelinePhases(t); phases[w.first] != "test "+started {
		t.Errorf("job in an ordinary subdirectory: phase = %q", phases[w.first])
	}
	loopGit(t, dir, "init")
	if phases, _ := w.pipelinePhases(t); phases[w.first] != "development "+pipelineAt(5) {
		t.Errorf("job in a nested Git repository: phase = %q", phases[w.first])
	}
}

func TestBacklogPipelineAnswersWhenTheDeliveriesCannotBeRead(t *testing.T) {
	w := newPipelineWorld(t)
	w.withDeveloper(filepath.Join(w.root, "work"), pipelineAt(5))
	const delivered = "20261220-00000001"
	w.closed(delivered)
	w.record("installed", fmt.Sprintf(`"status":"installed","pushed_oid":"b","backlog_items":[%q],"integrated_at":%q,"installed_at":%q`, delivered, pipelineAt(6), pipelineAt(7)))
	before, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	w.record("broken", "") // not valid JSON, so no delivery record can be read
	out, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	type source struct{ Source, Status, Error string }
	type pipeline struct {
		Counts  map[string]int `json:"counts"`
		Items   []struct{ ID string }
		Sources []source `json:"sources"`
	}
	decode := func(raw string) pipeline {
		t.Helper()
		var got pipeline
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("decode: %v\n%s", err, raw)
		}
		return got
	}
	if got := decode(before); got.Counts["prod"] != 1 {
		t.Fatalf("pipeline with readable deliveries = %s", before)
	}
	got := decode(out)
	if got.Counts["queue"] != 1 || got.Counts["development"] != 1 || got.Counts["prod"] != 0 || len(got.Sources) != 8 ||
		got.Sources[0] != (source{"epics", "ok", ""}) || got.Sources[1].Source != "deliveries" || got.Sources[1].Status != "unavailable" || got.Sources[1].Error == "" {
		t.Fatalf("pipeline = %s", out)
	}
	for _, item := range got.Items {
		if item.ID == delivered {
			t.Fatalf("%s is listed without readable deliveries: %s", delivered, out)
		}
	}
}

// pipelinePhases runs ply backlog pipeline and gives each listed item's
// phase and since, and each source's status.
func (w pipelineWorld) pipelinePhases(t *testing.T) (map[string]string, map[string]string) {
	t.Helper()
	out, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	var got struct {
		Items []struct {
			ID    string  `json:"id"`
			Phase string  `json:"phase"`
			Since *string `json:"since"`
		} `json:"items"`
		Sources []struct{ Source, Status string } `json:"sources"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	phases, sources := map[string]string{}, map[string]string{}
	for _, item := range got.Items {
		if _, exists := phases[item.ID]; exists {
			t.Fatalf("duplicate pipeline item %s", item.ID)
		}
		phases[item.ID] = item.Phase
		if item.Since != nil {
			phases[item.ID] += " " + *item.Since
		}
	}
	for _, source := range got.Sources {
		sources[source.Source] = source.Status
	}
	return phases, sources
}

func TestBacklogPipelineReviewAndTestComeFromReviewersAndJobsInTheEpicsWorkingCopy(t *testing.T) {
	w := newPipelineWorld(t)
	epic := filepath.Join(w.root, "work")
	w.withDeveloper(epic, pipelineAt(5))
	// A reviewer stands where Herdr sees it, or where it registered when
	// Herdr shows no directory, as ply agent list reads it.
	reviewer := func(registeredCwd, foregroundCwd, registered string) agentregister.Agent {
		return agentregister.Agent{Record: agentregister.Record{Name: "r", Role: "reviewer", Cwd: registeredCwd, RegisteredAt: registered},
			Observed: agentregister.Observed{ForegroundCwd: foregroundCwd}}
	}
	job := func(cwd string) machine.QueueJob {
		started := pipelineAt(9)
		return machine.QueueJob{Kind: "go-test", Cwd: &cwd, QueuedAt: pipelineAt(8), StartedAt: &started}
	}
	waiting := job(epic)
	waiting.StartedAt = nil
	w.readers.jobs = func() (machine.Queue, error) {
		return machine.Queue{Running: []machine.QueueJob{job(epic)}}, nil
	}
	if phases, _ := w.pipelinePhases(t); phases[w.first] != "development "+pipelineAt(5) {
		t.Errorf("running job with HEAD at the Epic base: phase = %q", phases[w.first])
	}
	writeWorkspaceFile(t, epic, ".gitignore", "ignored.txt\n")
	writeWorkspaceFile(t, epic, "work.txt", "change\n")
	loopGit(t, epic, "add", ".gitignore", "work.txt")
	commitPipelineChange(t, epic)
	writeWorkspaceFile(t, epic, "ignored.txt", "generated\n")
	unreadable := errors.New("unreadable")
	development := "development " + pipelineAt(5)
	for _, c := range []struct {
		name               string
		reviewers          []agentregister.Agent
		reviewersErr       error
		jobs               machine.Queue
		jobsErr            error
		first, agents, mqs string
	}{
		{"no agent or job means development", nil, nil, machine.Queue{}, nil, development, "ok", "ok"},
		{"a reviewer in the Epic's working copy is review", []agentregister.Agent{reviewer(filepath.Join(epic, "cmd"), "", pipelineAt(8)), reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{}, nil, "review " + pipelineAt(7), "ok", "ok"},
		{"a reviewer elsewhere leaves the item in development", []agentregister.Agent{reviewer(w.repo, "", pipelineAt(7))}, nil, machine.Queue{}, nil, development, "ok", "ok"},
		{"a reviewer seen in the Epic's working copy is review", []agentregister.Agent{reviewer(w.repo, epic, pipelineAt(7))}, nil, machine.Queue{}, nil, "review " + pipelineAt(7), "ok", "ok"},
		{"a reviewer that moved out of the Epic's working copy leaves the item in development", []agentregister.Agent{reviewer(epic, w.repo, pipelineAt(7))}, nil, machine.Queue{}, nil, development, "ok", "ok"},
		{"a job in the Epic's working copy is test", nil, nil, machine.Queue{Waiting: []machine.QueueJob{waiting}, Running: []machine.QueueJob{job(epic)}}, nil, "test " + pipelineAt(9), "ok", "ok"},
		{"a queued job leaves the item in development", nil, nil, machine.Queue{Waiting: []machine.QueueJob{waiting}}, nil, development, "ok", "ok"},
		{"a job goes before a reviewer", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{Running: []machine.QueueJob{job(epic)}}, nil, "test " + pipelineAt(9), "ok", "ok"},
		{"a job elsewhere leaves the item in development", nil, nil, machine.Queue{Running: []machine.QueueJob{job(w.repo), {Kind: "go-test", QueuedAt: pipelineAt(8)}}}, nil, development, "ok", "ok"},
		{"unreadable agents fall back to development", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, unreadable, machine.Queue{}, nil, development, "unavailable", "ok"},
		{"an unreadable queue falls back to review", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{Running: []machine.QueueJob{job(epic)}}, unreadable, "review " + pipelineAt(7), "ok", "unavailable"},
		{"an unreadable live job falls back to review", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{Running: []machine.QueueJob{job(epic)}, Unreadable: []string{"000002.json"}}, nil, "review " + pipelineAt(7), "ok", "unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.readers = pipelineReaders{
				agents: func(workspace.ProjectRecord) (pipelineAgents, error) {
					return pipelineAgents{all: c.reviewers}, c.reviewersErr
				},
				jobs: func() (machine.Queue, error) { return c.jobs, c.jobsErr },
			}
			phases, sources := w.pipelinePhases(t)
			if phases[w.first] != c.first || phases[w.second] != "queue "+w.createdAt(t, w.second) || sources["agents"] != c.agents || sources["machine-queue"] != c.mqs {
				t.Fatalf("phases %v, sources %v; want first %q, agents %s, machine-queue %s", phases, sources, c.first, c.agents, c.mqs)
			}
		})
	}
	w.readers.jobs = func() (machine.Queue, error) {
		return machine.Queue{Running: []machine.QueueJob{job(epic)}}, nil
	}
	w.readers.agents = func(workspace.ProjectRecord) (pipelineAgents, error) {
		reviewers := []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}
		return pipelineAgents{all: reviewers}, nil
	}
	writeWorkspaceFile(t, epic, "untracked.txt", "work in progress\n")
	if phases, _ := w.pipelinePhases(t); phases[w.first] != "review "+pipelineAt(7) {
		t.Errorf("running job with an untracked file: phase = %q", phases[w.first])
	}
	loopGit(t, epic, "add", "untracked.txt")
	if phases, _ := w.pipelinePhases(t); phases[w.first] != "review "+pipelineAt(7) {
		t.Errorf("running job with a staged file: phase = %q", phases[w.first])
	}

}

func TestBacklogPipelineSinceIsWhenTheItemCameBackFromTestOrReview(t *testing.T) {
	w := newPipelineWorld(t)
	epic := filepath.Join(w.root, "work")
	writeWorkspaceFile(t, epic, "work.txt", "change\n")
	loopGit(t, epic, "add", "work.txt")
	commitPipelineChange(t, epic)
	head := loopGit(t, epic, "rev-parse", "HEAD")
	developer := agentregister.Agent{Record: agentregister.Record{Actor: "d", Role: "developer", Cwd: epic, RegisteredAt: pipelineAt(5)}}
	reviewer := agentregister.Agent{Record: agentregister.Record{Actor: "r", Role: "reviewer", Cwd: epic, RegisteredAt: pipelineAt(6)},
		Status: &agentregister.Status{Item: agentstatus.Item{State: agentstatus.StateDone, ReportedAt: pipelineAt(13)}}}
	ended := func(repo string, clean bool, end int) machine.CompletedJob {
		return machine.CompletedJob{Kind: "go-test", Cwd: &repo, Repo: &repo, Commit: &head, Clean: clean, StartedAt: historyTime(end - 1), EndedAt: historyTime(end)}
	}
	for _, c := range []struct {
		name   string
		agents []agentregister.Agent
		jobs   []machine.CompletedJob
		want   string
	}{
		{"without a later phase it is the start of the work", []agentregister.Agent{developer}, nil, "development " + pipelineAt(5)},
		{"after a test it is when the job ended", []agentregister.Agent{developer}, []machine.CompletedJob{ended(epic, true, 10)}, "development " + pipelineAt(10)},
		{"a job in a changed working copy was no test", []agentregister.Agent{developer}, []machine.CompletedJob{ended(epic, false, 11), ended(epic, true, 10)}, "development " + pipelineAt(10)},
		{"a job elsewhere was no test", []agentregister.Agent{developer}, []machine.CompletedJob{ended(w.repo, true, 12)}, "development " + pipelineAt(5)},
		{"after a review it is when the reviewer was done", []agentregister.Agent{developer, reviewer}, []machine.CompletedJob{ended(epic, true, 10)}, "development " + pipelineAt(13)},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.readers = pipelineReaders{
				agents:        func(workspace.ProjectRecord) (pipelineAgents, error) { return pipelineAgents{all: c.agents}, nil },
				jobs:          func() (machine.Queue, error) { return machine.Queue{}, nil },
				completedJobs: func() (machine.CompletedJobs, error) { return machine.CompletedJobs{Jobs: c.jobs}, nil },
			}
			if phases, _ := w.pipelinePhases(t); phases[w.first] != c.want {
				t.Fatalf("phase = %q, want %q", phases[w.first], c.want)
			}
		})
	}
	w.readers.completedJobs = func() (machine.CompletedJobs, error) { return machine.CompletedJobs{}, errors.New("unreadable") }
	if phases, sources := w.pipelinePhases(t); phases[w.first] != "development "+pipelineAt(13) || sources["machine-queue"] != "unavailable" {
		t.Fatalf("unreadable completed jobs: phases %v, sources %v", phases, sources)
	}
}

func TestBacklogPipelineWorkersListTheEpicAndTheWorkOfEachLiveDelegate(t *testing.T) {
	w := newPipelineWorld(t)
	for _, epic := range []struct {
		id    string
		items []string
	}{
		{id: "empty"},
		{id: "other", items: []string{w.first, w.second}},
	} {
		if out, err := w.createEpic(epic.id, epic.items...); err != nil {
			t.Fatalf("epic create: %v\n%s", err, out)
		}
	}
	store := agentregister.Open(registerSession(t, "", ""), time.Now)
	starter := "plan"
	work, empty, other := filepath.Join(w.root, "work"), filepath.Join(w.root, "empty"), filepath.Join(w.root, "other")
	var live []agentwork.Observation
	for i, fixture := range []struct {
		name, role, project, cwd, foreground string
		starter                              *string
		hasPane, hasTab                      bool
	}{
		{"empty", "delegate", "example", empty, "", &starter, true, true},
		{"foreign", "delegate", "elsewhere", work, "", &starter, true, true},
		{"gone", "delegate", "example", work, "", &starter, false, false},
		{"no-tab", "delegate", "example", work, "", &starter, true, false},
		{"outside", "delegate", "example", work, w.repo, &starter, true, true},
		{"own-start", "delegate", "example", work, "", nil, true, true},
		{"review", "reviewer", "example", other, "", &starter, true, true},
		{"worker", "developer", "example", w.repo, filepath.Join(work, "cmd"), &starter, true, true},
		{"finished", "delegate", "example", work, "", &starter, true, true},
	} {
		if _, err := store.Put(agentregister.Record{
			Actor: "claude:" + fixture.name, Name: fixture.name, Role: fixture.role, Project: fixture.project,
			Provider: "claude", Cwd: fixture.cwd, StartedBy: agentregister.StartedByPly, StartedByAgent: fixture.starter,
		}); err != nil {
			t.Fatal(err)
		}
		if fixture.hasPane {
			tab := ""
			if fixture.hasTab {
				tab = fmt.Sprintf("w1:t%d", i)
			}
			live = append(live, herdrAgent("claude", fixture.name, fmt.Sprintf("w1:p%d", i), tab, fixture.foreground))
		}
	}
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := openAgentStatus(project.Project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := statuses.Set("claude:finished", "w1:p8", agentstatus.StateDone, "ASSIGNMENT-1", time.Hour); err != nil {
		t.Fatal(err)
	}
	const closed = "20261220-00000001"
	w.closed(closed)
	w.workspace(t, "epic", "backlog-items", "work", "--set", w.first, "--set", closed)
	assignments, _ := w.assignments(t)
	third := w.addItem(t, "third")
	taken(t, assignments, func() (assignment.Assignment, error) {
		return assignments.Add("Work", "Work", []string{"code"}, nil, third)
	}, "worker")
	herdr := &fakeAgentHerdr{agents: live}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now, herdr: herdr}
	w.readers.agents = func(project workspace.ProjectRecord) (pipelineAgents, error) {
		return readPipelineAgents(d, project)
	}
	type worker struct {
		Name           string   `json:"name"`
		Actor          string   `json:"actor"`
		Role           string   `json:"role"`
		StartedByAgent string   `json:"started_by_agent"`
		Epic           *string  `json:"epic"`
		Items          []string `json:"items"`
	}
	for _, c := range []struct {
		name, source string
		readErr      error
		want         []worker
	}{
		{"available", "ok", nil, []worker{
			{"empty", "claude:empty", "delegate", starter, new("empty"), []string{}},
			{"finished", "claude:finished", "delegate", starter, new("work"), []string{}},
			{"outside", "claude:outside", "delegate", starter, new(""), []string{}},
			{"review", "claude:review", "reviewer", starter, new("other"), slices.Sorted(slices.Values([]string{w.first, w.second}))},
			{"worker", "claude:worker", "developer", starter, new("work"), slices.Sorted(slices.Values([]string{w.first, third}))},
		}},
		{"unavailable", "unavailable", errors.New("Herdr unavailable"), []worker{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			herdr.listErr = c.readErr
			out, _ := w.backlog(t, "pipeline", "--project", "example", "--limit", "0", "--format", "json")
			var got struct {
				Workers []worker          `json:"workers"`
				Sources []agentListSource `json:"sources"`
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Workers, c.want) {
				want, _ := json.Marshal(c.want)
				t.Errorf("workers in %s; want %s", out, want)
			}
			for _, source := range got.Sources {
				if source.Source == "agents" && source.Status == c.source {
					return
				}
			}
			t.Errorf("sources = %+v; want agents %s", got.Sources, c.source)
		})
	}
}

func TestBacklogPipelineListsWorkingPlannersWithoutWorkOfTheirOwn(t *testing.T) {
	w := newPipelineWorld(t)
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Plans()
	if err != nil {
		t.Fatal(err)
	}
	plans := plan.Open(dir)
	addPlan := func(title, snapshot string) *agentregister.Plan {
		t.Helper()
		snapshot = strings.Replace(snapshot, "Planverk i Ply", title, 1)
		view, err := plans.Add([]byte(snapshot), "plan", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		return &agentregister.Plan{Project: "example", ID: view.ID}
	}
	noActiveStep := addPlan("Plan without active steps", planV1Snapshot)
	oneActive := strings.Replace(planV1Snapshot, `"status":"planned"`, `"status":"active"`, 1)
	oneActiveStep := addPlan("Plan with one active step", oneActive)
	twoActiveSteps := addPlan("Plan with two active steps", strings.Replace(oneActive, `"status":"done"`, `"status":"active"`, 1))

	statuses, err := openAgentStatus(project.Project)
	if err != nil {
		t.Fatal(err)
	}
	register := agentregister.Open(registerSession(t, "", ""), time.Now)
	herdr := &fakeAgentHerdr{}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now, herdr: herdr}
	w.readers.agents = func(project workspace.ProjectRecord) (pipelineAgents, error) {
		return readPipelineAgents(d, project)
	}

	starter := "has-worker"
	since := map[string]string{}
	for i, fixture := range []struct {
		name, role, project, state string
		plan                       *agentregister.Plan
		starter                    *string
		gone, expired              bool
	}{
		{name: "plan", role: "planner", project: "example", state: agentstatus.StateWorking},
		{name: "has-worker", role: "planner", project: "example", state: agentstatus.StateWorking},
		{name: "worker", role: "delegate", project: "example", state: agentstatus.StateDone, starter: &starter},
		{name: "gone", role: "planner", project: "example", state: agentstatus.StateWorking, gone: true},
		{name: "done", role: "planner", project: "example", state: agentstatus.StateDone},
		{name: "needs-answer", role: "planner", project: "example", state: agentstatus.StateNeedsAnswer},
		{name: "no-status", role: "planner", project: "example"},
		{name: "foreign", role: "planner", project: "elsewhere", state: agentstatus.StateWorking},
		{name: "other-role", role: "delegate", project: "example", state: agentstatus.StateWorking},
		{name: "a-no-active-step", role: "planner", project: "example", state: agentstatus.StateWorking, plan: noActiveStep},
		{name: "b-one-active-step", role: "planner", project: "example", state: agentstatus.StateWaitingBackground, plan: oneActiveStep},
		{name: "c-two-active-steps", role: "planner", project: "example", state: agentstatus.StateWorking, plan: twoActiveSteps},
		{name: "d-no-plan", role: "planner", project: "example", state: agentstatus.StateWorking},
		{name: "expired", role: "planner", project: "example", state: agentstatus.StateWorking, expired: true},
	} {
		actor := "claude:" + fixture.name
		pane := fmt.Sprintf("w1:p%d", i)
		cwd := w.repo
		if fixture.name == "plan" {
			cwd = filepath.Join(w.root, "work")
		}
		if _, err := register.Put(agentregister.Record{
			Actor: actor, Name: fixture.name, Role: fixture.role, Project: fixture.project, Provider: "claude",
			Cwd: cwd, StartedBy: agentregister.StartedByPly, StartedByAgent: fixture.starter,
		}); err != nil {
			t.Fatal(err)
		}
		if fixture.plan != nil {
			if _, err := register.SetPlan(actor, fixture.plan, ""); err != nil {
				t.Fatal(err)
			}
		}
		if !fixture.gone {
			herdr.agents = append(herdr.agents, herdrAgent("claude", fixture.name, pane, fmt.Sprintf("w1:t%d", i), cwd))
		}
		report := func(t *testing.T) {
			post, err := statuses.Set(actor, pane, fixture.state, "PLAN-999", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			since[fixture.name] = post.ReportedAt
		}
		if fixture.expired {
			synctest.Test(t, report)
		} else if fixture.state != "" {
			report(t)
		}
	}
	if _, err := backlog.Open(w.backlogDir).SetAgent(w.second, "b-one-active-step"); err != nil {
		t.Fatal(err)
	}

	out, _ := w.backlog(t, "pipeline", "--project", "example", "--limit", "0", "--format", "json")
	type entry struct {
		Agent string              `json:"agent"`
		Plan  *agentregister.Plan `json:"plan"`
		Title *string             `json:"title"`
		Since string              `json:"since"`
	}
	var got struct {
		Planning []entry        `json:"planning"`
		Counts   map[string]int `json:"counts"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := []entry{
		{"a-no-active-step", noActiveStep, new("Plan without active steps"), since["a-no-active-step"]},
		{"b-one-active-step", oneActiveStep, new("Kontroller"), since["b-one-active-step"]},
		{"c-two-active-steps", twoActiveSteps, new("Plan with two active steps"), since["c-two-active-steps"]},
		{"d-no-plan", nil, nil, since["d-no-plan"]},
		{"has-worker", nil, nil, since["has-worker"]},
	}
	if !reflect.DeepEqual(got.Planning, want) || got.Counts["planning"] != len(want) {
		t.Fatalf("pipeline planning = %s; want %d entries for %v", out, len(want), since)
	}
	out, _ = w.backlog(t, "pipeline", "--project", "example")
	if !strings.HasPrefix(out, "example:"+noActiveStep.ID+"  planning  "+since["a-no-active-step"]) ||
		!strings.Contains(out, "planning 5, queue 1, design 0, development 1") {
		t.Errorf("pipeline text = %s", out)
	}

	if out, err := w.createEpic("working-on-second", w.second); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	for i := range herdr.agents {
		if herdr.agents[i].Identity.Session == "b-one-active-step" {
			herdr.agents[i].ForegroundCwd = filepath.Join(w.root, "working-on-second")
		}
	}
	out, _ = w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want = append(want[:1], want[2:]...)
	if !reflect.DeepEqual(got.Planning, want) || got.Counts["planning"] != len(want) || got.Counts["development"] != 2 {
		t.Errorf("pipeline after the planner's item moved to development = %s", out)
	}
}

func TestBacklogPipelineReadsTheNewestSessionsRegisteredPlan(t *testing.T) {
	root := newAssignmentWorkspace(t)
	project, err := workspace.ShowProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Plans()
	if err != nil {
		t.Fatal(err)
	}
	add := func(project, snapshot string) *agentregister.Plan {
		t.Helper()
		out, err := runPlan(t, root, snapshot, "add", "--project", project, "--actor", "planner", "--reason", "fixture", "--format", "json")
		if err != nil {
			t.Fatalf("plan add: %v\n%s", err, out)
		}
		var result struct{ ID string }
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		return &agentregister.Plan{Project: project, ID: result.ID}
	}
	done := strings.NewReplacer(`"status": "active"`, `"status": "done"`, `"status":"waiting"`, `"status":"done"`,
		`"status":"planned"`, `"status":"done"`, `"attention": {"reason":"Velg lagringsmodell","who":"bruker"},`, "").Replace(planV1Snapshot)
	donePlan := add("a", done)
	corruptPlan := add("a", planV1Snapshot)
	if err := os.WriteFile(filepath.Join(dir, corruptPlan.ID+".json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	foreignPlan := add("b", planV1Snapshot)
	for _, tc := range []struct {
		name   string
		ref    *agentregister.Plan
		older  *agentregister.Plan
		title  *string
		failed bool
	}{
		{name: "finished", ref: donePlan},
		{name: "missing", ref: &agentregister.Plan{Project: "a", ID: "PLAN-999"}, failed: true},
		{name: "unreadable", ref: corruptPlan, failed: true},
		{name: "unknown project", ref: &agentregister.Plan{Project: "unknown", ID: "PLAN-1"}, failed: true},
		{name: "another project", ref: foreignPlan, title: new("Planverk i Ply")},
		{name: "newest status wins", ref: foreignPlan, older: corruptPlan, title: new("Planverk i Ply")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newest := agentregister.Agent{
				Record: agentregister.Record{Name: "planner", Actor: "claude:new", Plan: tc.ref},
				Status: &agentregister.Status{Item: agentstatus.Item{ReportedAt: pipelineAt(9)}},
			}
			planners := []agentregister.Agent{newest}
			if tc.older != nil {
				planners = append(planners, agentregister.Agent{
					Record: agentregister.Record{Name: "planner", Actor: "claude:old", Plan: tc.older},
					Status: &agentregister.Status{Item: agentstatus.Item{ReportedAt: pipelineAt(8)}},
				})
			}
			w := inWorkWorld{readers: pipelineReaders{
				agents: func(workspace.ProjectRecord) (pipelineAgents, error) { return pipelineAgents{planners: planners}, nil },
				jobs:   func() (machine.Queue, error) { return machine.Queue{}, nil },
			}}
			out, _ := w.backlog(t, "pipeline", "--project", "a", "--format", "json")
			var got struct {
				Planning []pipelinePlanner
				Sources  []agentListSource
			}
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatal(err)
			}
			want := pipelinePlanner{Agent: "planner", Since: pipelineAt(9), Title: tc.title}
			if tc.title != nil {
				want.Plan = tc.ref
			}
			if !reflect.DeepEqual(got.Planning, []pipelinePlanner{want}) {
				t.Errorf("planning rows in %s; want %+v", out, want)
			}
			i := slices.IndexFunc(got.Sources, func(source agentListSource) bool { return source.Source == "plans" })
			if i < 0 || tc.failed && (got.Sources[i].Status != "unavailable" || got.Sources[i].Error == "") ||
				!tc.failed && (got.Sources[i].Status != "ok" || got.Sources[i].Error != "") {
				t.Errorf("plans source in %s; want failure = %t", out, tc.failed)
			}
		})
	}
}

func TestLiveReviewersAreReviewerPostsHerdrKnowsThatHaveNotReportedDone(t *testing.T) {
	root := newAssignmentWorkspace(t)
	state := registerSession(t, "", "")
	project, err := workspace.ShowProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(root, "a", "app")
	store := agentregister.Open(state, time.Now)
	var live []agentwork.Observation
	for i, post := range []struct {
		session, role string
		herdr         bool
		status        string
	}{
		{"live", "reviewer", true, ""},
		{"working", "reviewer", true, "working"},
		{"done", "reviewer", true, "done"},
		{"gone", "reviewer", false, ""},
		{"delegate", "delegate", true, ""},
		{"elsewhere", "reviewer", true, ""},
	} {
		actor, registered := "claude:"+post.session, "a"
		if post.session == "elsewhere" {
			registered = "b"
		}
		if _, err := store.Put(agentregister.Record{Actor: actor, Name: post.session, Role: post.role, Project: registered, Provider: "claude", Cwd: cwd, StartedBy: agentregister.StartedByPly}); err != nil {
			t.Fatal(err)
		}
		if post.herdr {
			live = append(live, herdrAgent("claude", post.session, fmt.Sprintf("w1:p%d", i), "w1:t1", cwd))
		}
		if post.status != "" {
			statuses, err := openAgentStatus(project.Project)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := statuses.Set(actor, fmt.Sprintf("w1:p%d", i), post.status, "ASSIGNMENT-1", time.Hour); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now, herdr: &fakeAgentHerdr{agents: live}}
	reading, err := readPipelineAgents(d, project.Project)
	if names := engagedNames(reading, "reviewer"); err != nil || !reflect.DeepEqual(names, []string{"live", "working"}) {
		t.Fatalf("live reviewers %v, %v", names, err)
	}
	d.herdr = &fakeAgentHerdr{listErr: errors.New("herdr is not running")}
	if reading, err := readPipelineAgents(d, project.Project); err == nil {
		t.Fatalf("without Herdr: %+v", reading.all)
	}
	// A post or status that cannot be read may be a reviewer that reported
	// done, so no reviewer is known.
	d.herdr = &fakeAgentHerdr{agents: live}
	statusDir, err := project.Project.Data().AgentStatus()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{statusDir, state} {
		broken := filepath.Join(dir, "broken.json")
		if err := os.WriteFile(broken, []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		if reading, err := readPipelineAgents(d, project.Project); err == nil {
			t.Fatalf("with %s: %+v", broken, reading.all)
		}
		if err := os.Remove(broken); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBacklogPipelineWorkingAgentsMustBeLiveAndNotDoneRegardlessOfRole(t *testing.T) {
	w := newPipelineWorld(t)
	if out, err := w.createEpic("idle", w.second); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := openAgentStatus(project.Project)
	if err != nil {
		t.Fatal(err)
	}
	state := registerSession(t, "", "")
	herdr := &fakeAgentHerdr{}
	for i, post := range []struct {
		name, role, cwd string
		live, done      bool
	}{
		{"planner", "planner", "work", true, false},
		{"developer", "developer", "work", true, false},
		{"delegate", "delegate", "work", true, false},
		{"reviewer", "reviewer", "repo", true, false},
		{"done", "developer", "idle", true, true},
		{"gone", "delegate", "idle", false, false},
	} {
		actor, pane := "claude:"+post.name, fmt.Sprintf("w1:p%d", i)
		cwd := filepath.Join(w.root, post.cwd)
		store := agentregister.Open(state, func() time.Time { return historyTime(6 + i) })
		if _, err := store.Put(agentregister.Record{Actor: actor, Name: post.name, Role: post.role,
			Project: "example", Provider: "claude", Cwd: cwd, StartedBy: agentregister.StartedByPly}); err != nil {
			t.Fatal(err)
		}
		if post.live {
			herdr.agents = append(herdr.agents, herdrAgent("claude", post.name, pane, fmt.Sprintf("w1:t%d", i), cwd))
		}
		if post.done {
			if _, err := statuses.Set(actor, pane, agentstatus.StateDone, "ASSIGNMENT-1", time.Hour); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now, herdr: herdr}
	w.readers.agents = func(project workspace.ProjectRecord) (pipelineAgents, error) {
		return readPipelineAgents(d, project)
	}
	reading, err := w.readers.agents(project.Project)
	if err != nil {
		t.Fatal(err)
	}
	if names, want := engagedNames(reading, ""), []string{"delegate", "developer", "planner", "reviewer"}; !slices.Equal(names, want) {
		t.Errorf("working agents = %v, want %v", names, want)
	}
	phases, sources := w.pipelinePhases(t)
	if phases[w.first] != "development "+pipelineAt(5) || phases[w.second] != "development "+pipelineAt(5) || sources["agents"] != "ok" {
		t.Errorf("phases = %v, sources = %v; want both Epics in development with their own since values", phases, sources)
	}
}

func TestLiveReviewersAreBoundToHerdrWithTheWholeRegister(t *testing.T) {
	root := newAssignmentWorkspace(t)
	state := registerSession(t, "", "")
	project, err := workspace.ShowProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	cwd := filepath.Join(root, "a", "app")
	// Herdr still shows the old reviewer's session in the pane, but a newer
	// session of Project b has registered from it and taken the pane.
	for _, post := range []struct {
		session, role, project string
		at                     time.Time
	}{
		{"old", "reviewer", "a", registerNow},
		{"new", "delegate", "b", registerNow.Add(time.Hour)},
	} {
		at := post.at
		if _, err := agentregister.Open(state, func() time.Time { return at }).Put(agentregister.Record{Actor: "claude:" + post.session, Name: post.session, Role: post.role,
			Project: post.project, Provider: "claude", Cwd: cwd, StartedBy: agentregister.StartedByPly, RegisteredPane: "w1:p1"}); err != nil {
			t.Fatal(err)
		}
	}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now,
		herdr: &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "old", "w1:p1", "w1:t1", cwd)}}}
	if reading, err := readPipelineAgents(d, project.Project); err != nil || len(engagedNames(reading, "reviewer")) != 0 {
		t.Fatalf("live reviewers %v, %v; want the old reviewer gone", engagedNames(reading, "reviewer"), err)
	}
}

type everyFolder struct{}

func (everyFolder) Epic(string) (taskwork.ActiveEpic, bool) {
	return taskwork.ActiveEpic{BacklogItems: []string{"item"}}, true
}

// engagedNames are the sorted names of the agents in reading with role, or
// any role when it is empty, that would work on an item wherever they stand.
func engagedNames(reading pipelineAgents, role string) []string {
	names := []string{}
	for _, e := range engagement.List(engagement.Facts{Agents: reading.all, Folders: everyFolder{}, Items: map[string]bool{"item": true}}) {
		if role == "" || e.Role == role {
			names = append(names, e.Agent)
		}
	}
	slices.Sort(names)
	return names
}

type pipelineAgentFixture struct {
	name, role, cwd, state string
	starter                *string
	gone                   bool
	// session is the agent's session, its name when empty.
	session string
}

// liveAgents registers the agents in Project example, shows those that are
// not gone in Herdr, and gives the pipeline the agents as ply reads them.
func (w *pipelineWorld) liveAgents(t *testing.T, fixtures ...pipelineAgentFixture) {
	t.Helper()
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	statuses, err := openAgentStatus(project.Project)
	if err != nil {
		t.Fatal(err)
	}
	store := agentregister.Open(registerSession(t, "", ""), func() time.Time { return historyTime(6) })
	herdr := &fakeAgentHerdr{}
	for i, fixture := range fixtures {
		session := cmp.Or(fixture.session, fixture.name)
		actor, pane := "claude:"+session, fmt.Sprintf("w1:p%d", i)
		if _, err := store.Put(agentregister.Record{Actor: actor, Name: fixture.name, Role: fixture.role, Project: "example",
			Provider: "claude", Cwd: fixture.cwd, StartedBy: agentregister.StartedByPly, StartedByAgent: fixture.starter}); err != nil {
			t.Fatal(err)
		}
		if !fixture.gone {
			herdr.agents = append(herdr.agents, herdrAgent("claude", session, pane, fmt.Sprintf("w1:t%d", i), fixture.cwd))
		}
		if fixture.state != "" {
			if _, err := statuses.Set(actor, pane, fixture.state, "ASSIGNMENT-1", time.Hour); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now, herdr: herdr}
	w.readers.agents = func(project workspace.ProjectRecord) (pipelineAgents, error) {
		return readPipelineAgents(d, project)
	}
}

func (w pipelineWorld) assignments(t *testing.T) (assignment.Store, string) {
	t.Helper()
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	return assignment.Open(dir), dir
}

func taken(t *testing.T, store assignment.Store, a func() (assignment.Assignment, error), holder string) {
	t.Helper()
	added, err := a()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Take(added.ID, 0, "claude:"+holder); err != nil {
		t.Fatal(err)
	}
}

func (w pipelineWorld) checkWorkerItems(t *testing.T, want map[string][]string) {
	t.Helper()
	out, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	var got struct {
		Workers []pipelineWorker `json:"workers"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	items := map[string][]string{}
	for _, worker := range got.Workers {
		if len(worker.Items) > 0 {
			items[worker.Name] = worker.Items
		}
	}
	if !reflect.DeepEqual(items, want) {
		t.Errorf("worker engagements = %v, want %v", items, want)
	}
}

func TestBacklogPipelineTakenAssignmentNamingAnItemIsWorkWhileItsHolderLives(t *testing.T) {
	w := newPipelineWorld(t)
	if out, err := w.createEpic("agent-copy"); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	planRepo, agentCopy := w.repo, filepath.Join(w.root, "agent-copy")
	w.liveAgents(t,
		pipelineAgentFixture{name: "planner", starter: new("plan"), role: "planner", cwd: planRepo},
		pipelineAgentFixture{name: "delegate", starter: new("plan"), role: "delegate", cwd: agentCopy},
		pipelineAgentFixture{name: "gone", starter: new("plan"), role: "delegate", cwd: planRepo, gone: true},
		pipelineAgentFixture{name: "done", starter: new("plan"), role: "delegate", cwd: planRepo, state: agentstatus.StateDone},
		pipelineAgentFixture{name: "messaged", starter: new("plan"), role: "planner", cwd: planRepo},
		pipelineAgentFixture{name: "foreign", starter: new("plan"), role: "planner", cwd: planRepo},
	)
	store, _ := w.assignments(t)
	work := func(refs ...string) func() (assignment.Assignment, error) {
		return func() (assignment.Assignment, error) {
			return store.Add("Work", "Work", []string{"code"}, nil, refs...)
		}
	}
	inPlanRepo, inOtherEpic, ofGone, ofDone, message, foreign := w.second, w.addItem(t, "other Epic"), w.addItem(t, "gone"), w.addItem(t, "done"), w.addItem(t, "message"), w.addItem(t, "foreign")
	if out, err := w.createEpic("items", inPlanRepo, inOtherEpic, ofGone, ofDone, message, foreign); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	taken(t, store, work("20991231-00000000", inPlanRepo), "planner")
	taken(t, store, work("example:"+inOtherEpic), "delegate")
	taken(t, store, work(ofGone), "gone")
	taken(t, store, work(ofDone), "done")
	taken(t, store, func() (assignment.Assignment, error) {
		return store.AddMessage("Work", "Work", []string{"code"}, nil, "messaged", "owner", message)
	}, "messaged")
	taken(t, store, work("elsewhere:"+foreign), "foreign")

	w.checkWorkerItems(t, map[string][]string{"planner": {inPlanRepo}, "delegate": {inOtherEpic}})
	_, sources := w.pipelinePhases(t)
	if sources["assignments"] != "ok" {
		t.Errorf("sources = %v; want assignments ok", sources)
	}
}

func TestBacklogPipelineMessageFromTheHoldersOwnWakeJobIsWorkOnItsItem(t *testing.T) {
	w := newPipelineWorld(t)
	w.liveAgents(t,
		pipelineAgentFixture{name: "planner", starter: new("plan"), role: "planner", cwd: w.repo},
		pipelineAgentFixture{name: "other", starter: new("plan"), role: "planner", cwd: w.repo},
	)
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := loop.Open("example", project.Project.Data())
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range []loop.Job{
		{ID: "wake", Type: loop.WakeJob, Owner: "planner", Enabled: true, Schedule: "0 * * * *"},
		{ID: "foreign", Type: loop.WakeJob, Owner: "planner", Enabled: true, Schedule: "0 * * * *"},
	} {
		if _, err := jobs.Add(job); err != nil {
			t.Fatal(err)
		}
	}
	store, _ := w.assignments(t)
	round := func(to, job, item string) func() (assignment.Assignment, error) {
		return func() (assignment.Assignment, error) {
			return store.AddMessage("Backlogrunde", "Ta saken", []string{"code"}, nil, to, "loop:"+job, "loop:example/"+job, "loop-run:r", item)
		}
	}
	own, foreign := w.second, w.addItem(t, "foreign")
	if out, err := w.createEpic("round-items", own, foreign); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	taken(t, store, round("planner", "wake", own), "planner")
	taken(t, store, round("other", "foreign", foreign), "other")
	w.checkWorkerItems(t, map[string][]string{"planner": {own}})
	_, sources := w.pipelinePhases(t)
	if sources["assignments"] != "ok" {
		t.Errorf("sources = %v; want assignments ok", sources)
	}
}

func TestBacklogPipelineUnreadableAssignmentsFallBackToTheEpicStart(t *testing.T) {
	w := newPipelineWorld(t)
	if out, err := w.createEpic("assignment-item", w.second); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	w.liveAgents(t, pipelineAgentFixture{name: "planner", role: "planner", cwd: w.repo})
	store, dir := w.assignments(t)
	taken(t, store, func() (assignment.Assignment, error) {
		return store.Add("Work", "Work", []string{"code"}, nil, w.second)
	}, "planner")
	if err := os.WriteFile(filepath.Join(dir, "ASSIGNMENT-99.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	phases, sources := w.pipelinePhases(t)
	if phases[w.second] != "development "+pipelineAt(5) || sources["assignments"] != "unavailable" {
		t.Errorf("phases %v, sources %v; want development since the Epic start and assignments unavailable", phases, sources)
	}
}

func TestBacklogPipelinePlannerHoldingAnAssignmentForAnItemStandsAtTheItem(t *testing.T) {
	w := newPipelineWorld(t)
	w.liveAgents(t,
		pipelineAgentFixture{name: "holder", role: "planner", cwd: w.repo, state: agentstatus.StateWorking},
		pipelineAgentFixture{name: "idle", role: "planner", cwd: w.repo, state: agentstatus.StateWorking},
		pipelineAgentFixture{name: "closer", role: "planner", cwd: w.repo, state: agentstatus.StateWorking},
	)
	store, _ := w.assignments(t)
	taken(t, store, func() (assignment.Assignment, error) {
		return store.Add("Work", "Work", []string{"code"}, nil, w.second)
	}, "holder")
	const closed = "20261220-00000001"
	w.closed(closed)
	taken(t, store, func() (assignment.Assignment, error) {
		return store.Add("Work", "Work", []string{"code"}, nil, closed)
	}, "closer")
	out, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	var got struct {
		Planning []struct{ Agent string } `json:"planning"`
		Items    []struct {
			ID, Phase string
			Since     *string
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(got.Items, func(item struct {
		ID, Phase string
		Since     *string
	}) bool {
		return item.ID == w.second
	})
	if len(got.Planning) != 2 || got.Planning[0].Agent != "closer" || got.Planning[1].Agent != "idle" || i < 0 || got.Items[i].Phase != "queue" || got.Items[i].Since == nil || *got.Items[i].Since != w.createdAt(t, w.second) {
		t.Errorf("pipeline = %s; want closer and idle in planning and second in queue since creation", out)
	}
}

func TestBacklogPipelinePlanningFollowsTheSessionNotTheName(t *testing.T) {
	w := newPipelineWorld(t)
	w.liveAgents(t,
		pipelineAgentFixture{name: "twin", session: "twin-working", role: "planner", cwd: w.repo, state: agentstatus.StateWorking},
		pipelineAgentFixture{name: "twin", session: "twin-planning", role: "planner", cwd: w.repo, state: agentstatus.StateWorking},
	)
	store, _ := w.assignments(t)
	taken(t, store, func() (assignment.Assignment, error) {
		return store.Add("Work", "Work", []string{"code"}, nil, w.second)
	}, "twin-working")
	out, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	var got struct {
		Planning []struct{ Agent string } `json:"planning"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Planning) != 1 || got.Planning[0].Agent != "twin" {
		t.Errorf("planning in %s; want twin from the session without work", out)
	}
}

func TestBacklogPipelineKeepsOtherWorkWhenAnotherJobsRunsCannotBeRead(t *testing.T) {
	w := newPipelineWorld(t)
	w.liveAgents(t, pipelineAgentFixture{name: "planner", starter: new("plan"), role: "planner", cwd: w.repo})
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	jobs, err := loop.Open("example", project.Project.Data())
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range []loop.Job{
		{ID: "wake", Type: loop.WakeJob, Owner: "planner", Enabled: true, Schedule: "0 * * * *"},
		{ID: "other", Type: loop.WakeJob, Owner: "someone", Enabled: true, Schedule: "0 * * * *"},
	} {
		if _, err := jobs.Add(job); err != nil {
			t.Fatal(err)
		}
	}
	root, err := project.Project.Data().Loop()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "runs", "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "runs", "other", "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, _ := w.assignments(t)
	work, removed := w.second, w.addItem(t, "removed job")
	if out, err := w.createEpic("round-items", work, removed); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	taken(t, store, func() (assignment.Assignment, error) {
		return store.Add("Work", "Work", []string{"code"}, nil, work)
	}, "planner")
	taken(t, store, func() (assignment.Assignment, error) {
		return store.AddMessage("Backlogrunde", "Ta saken", []string{"code"}, nil, "planner", "loop:gone", "loop:example/gone", "loop-run:r", removed)
	}, "planner")
	w.checkWorkerItems(t, map[string][]string{"planner": {work}})
	if _, sources := w.pipelinePhases(t); sources["assignments"] != "ok" {
		t.Errorf("sources = %v, want assignments ok", sources)
	}
}

// waitingWorld gives planners status posts, wake jobs, Assignments, review
// packages and cards in Project example of a pipelineWorld.
type waitingWorld struct {
	pipelineWorld
	project workspace.ProjectResult
	store   assignment.Store
}

func newWaitingWorld(t *testing.T, fixtures ...pipelineAgentFixture) waitingWorld {
	t.Helper()
	w := waitingWorld{pipelineWorld: newPipelineWorld(t)}
	w.readers.now = func() time.Time { return time.Date(2026, 12, 31, 19, 12, 30, 0, time.UTC) }
	for i := range fixtures {
		fixtures[i].cwd = filepath.Join(w.root, fixtures[i].cwd)
		if fixtures[i].cwd == w.root {
			fixtures[i].cwd = w.repo
		}
	}
	w.liveAgents(t, fixtures...)
	var err error
	if w.project, err = workspace.ShowProject(w.d.Dependencies, "example"); err != nil {
		t.Fatal(err)
	}
	w.store, _ = w.assignments(t)
	return w
}

func (w waitingWorld) status(t *testing.T, name, state, ref string) {
	t.Helper()
	statuses, err := openAgentStatus(w.project.Project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := statuses.Set("claude:"+name, "w1:p9", state, ref, time.Hour); err != nil {
		t.Fatal(err)
	}
}

func (w waitingWorld) wakeJob(t *testing.T, job loop.Job, requested bool) loop.Store {
	t.Helper()
	store, err := loop.Open("example", w.project.Project.Data())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if requested {
		if _, err := store.RequestRun(job.ID); err != nil {
			t.Fatal(err)
		}
	}
	return store
}

func (w waitingWorld) review(t *testing.T, repo string) publication.View {
	t.Helper()
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "review.json"), []byte(`{"format_version":2,"title":"Review"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dir, err := w.project.Project.Data().Publications()
	if err != nil {
		t.Fatal(err)
	}
	view, err := publication.Open(dir).Publish(publication.Request{Project: "example", Repo: repo, Category: publication.ReviewCategory, Dir: source, Entry: "review.json", Title: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	return view
}

func (w waitingWorld) card(t *testing.T, session, key string) humaninput.Question {
	t.Helper()
	q, err := humaninput.AskDraft(humaninput.SystemDependencies(), w.root, humaninput.QuestionDraft{Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, PublicationKey: key, ActivityID: "work", ActivityTitle: "Work", ProjectID: "example", Provider: "claude", SessionID: &session, OriginCWD: w.repo, Text: "Which format?", Reason: "Choose a format.", AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{}})
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func (w waitingWorld) waiting(t *testing.T) ([]map[string]any, []agentListSource) {
	t.Helper()
	out, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	var got struct {
		Waiting []map[string]any  `json:"waiting"`
		Sources []agentListSource `json:"sources"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	return got.Waiting, got.Sources
}

func decodeWaiting(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var want []map[string]any
	if err := json.Unmarshal([]byte(raw), &want); err != nil {
		t.Fatal(err)
	}
	return want
}

func TestBacklogPipelineWaitingShowsWhatEachPlannerWithoutWorkWaitsOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWaitingWorld(t,
			pipelineAgentFixture{name: "carded", role: "planner"},
			pipelineAgentFixture{name: "delegating", role: "planner"},
			pipelineAgentFixture{name: "working", role: "planner"},
			pipelineAgentFixture{name: "rounding", role: "planner"},
			pipelineAgentFixture{name: "busy", role: "planner", state: agentstatus.StateWorking},
			pipelineAgentFixture{name: "plan", role: "planner", state: agentstatus.StateDone},
			pipelineAgentFixture{name: "developer", role: "developer", cwd: "work"},
		)
		delegated, err := w.store.Add("Delegated", "Work", []string{"code"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.store.SetStartedAgent(delegated.ID, assignment.StartedAgent{Name: "helper", Project: "example", Actor: "claude:helper", By: "delegating"}); err != nil {
			t.Fatal(err)
		}
		message, err := w.store.AddMessage("Bygg: waiting", "Work", []string{"code"}, nil, "working", "owner")
		if err != nil {
			t.Fatal(err)
		}
		taken(t, w.store, func() (assignment.Assignment, error) {
			return w.store.Add("Work", "Work", []string{"code"}, nil, w.second)
		}, "busy")
		w.status(t, "delegating", agentstatus.StateWaitingBackground, delegated.ID)
		w.status(t, "working", agentstatus.StateWorking, message.ID)
		w.wakeJob(t, loop.Job{Type: loop.WakeJob, Owner: "rounding", ID: "backlog-round-rounding", Schedule: "0 * * * *", Enabled: true}, true)
		review := w.review(t, "code")
		card := w.card(t, "carded", publication.ReviewKey(review.Run))

		waiting, sources := w.waiting(t)
		now := time.Now().UTC().Format(time.RFC3339)
		want := decodeWaiting(t, fmt.Sprintf(`[
			{"agent":"carded","kind":"card","since":%q,"question_id":%q,"publication":{"project":"example","repo":"code","agent":"","run":%q}},
			{"agent":"delegating","kind":"delegate","since":%q,"ref":%q},
			{"agent":"rounding","kind":"round","since":null,"next_run_at":"2026-12-31T19:13:00Z"},
			{"agent":"working","kind":"working","since":%q,"ref":%q,"title":"Bygg: waiting"}]`,
			now, card.QuestionID, review.Run, now, delegated.ID, now, message.ID))
		if !reflect.DeepEqual(waiting, want) || !slices.Contains(sources, agentSource("waiting", "")) {
			t.Fatalf("waiting = %v, sources = %v\nwant %v and the waiting source ok", waiting, sources, want)
		}
	})
}

func TestBacklogPipelineWaitingShowsTheCardWhenAnEpicHasNoEngagement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWaitingWorld(t, pipelineAgentFixture{name: "plan", role: "planner", state: agentstatus.StateDone})
		card := w.card(t, "plan", "work-approval")

		if phases, _ := w.pipelinePhases(t); phases[w.first] != "development "+pipelineAt(5) {
			t.Fatalf("phases = %v, want the planner's item in development", phases)
		}
		waiting, _ := w.waiting(t)
		want := decodeWaiting(t, fmt.Sprintf(`[{"agent":"plan","kind":"card","since":%q,"question_id":%q,"publication":null}]`,
			time.Now().UTC().Format(time.RFC3339), card.QuestionID))
		if !reflect.DeepEqual(waiting, want) {
			t.Fatalf("waiting = %v, want %v", waiting, want)
		}
	})
}

func TestBacklogPipelineHelpListsQuestionsAmongItsSources(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	out := f.success(t, "", "pipeline", "--help")
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "sources lists ") && strings.Contains(strings.SplitN(line, ". ", 2)[0], "questions") {
			return
		}
	}
	t.Fatal("pipeline help omits questions from its list of sources")
}

func TestBacklogPipelineWaitingKeepsWhatCanBeReadWhenASourceFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newWaitingWorld(t,
			pipelineAgentFixture{name: "carded", role: "planner"},
			pipelineAgentFixture{name: "working", role: "planner", state: agentstatus.StateWorking},
			pipelineAgentFixture{name: "broken-round", role: "planner", state: agentstatus.StateDone},
		)
		review := w.review(t, "code")
		if err := os.WriteFile(filepath.Join(review.Path, "publication.json"), []byte("{"), 0o644); err != nil {
			t.Fatal(err)
		}
		card := w.card(t, "carded", publication.ReviewKey(review.Run))
		store := w.wakeJob(t, loop.Job{Type: loop.WakeJob, Owner: "broken-round", ID: "backlog-round-broken", Schedule: "0 * * * *", Enabled: true}, false)
		dir, err := w.project.Project.Data().Loop()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "runs", "backlog-round-broken"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "runs", "backlog-round-broken", "aaaaaaaaaaaaaaaaaaaaaaaaaa.json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.LastRun("backlog-round-broken"); err == nil {
			t.Fatal("the broken run could be read")
		}

		waiting, sources := w.waiting(t)
		now := time.Now().UTC().Format(time.RFC3339)
		want := decodeWaiting(t, fmt.Sprintf(`[
			{"agent":"carded","kind":"card","since":%q,"question_id":%q,"publication":null},
			{"agent":"working","kind":"working","since":%q,"ref":"ASSIGNMENT-1","title":null}]`, now, card.QuestionID, now))
		i := slices.IndexFunc(sources, func(s agentListSource) bool { return s.Source == "waiting" })
		if !reflect.DeepEqual(waiting, want) || i < 0 || sources[i].Status != "unavailable" {
			t.Fatalf("waiting = %v, sources = %v\nwant %v and the waiting source unavailable", waiting, sources, want)
		}
	})
}

func TestPipelineCardsGiveEachQuestionItsAskerAndPublicationKey(t *testing.T) {
	session := "plan"
	questions := []humaninput.Question{
		{QuestionID: "hiq_review", PublicationKey: "review/20261231t185807738z-58e5022c", CreatedAtUTC: "2026-12-31T18:58:08.123Z", Source: humaninput.Source{AgentName: "plybuild-plan", Provider: "claude", SessionID: &session}},
		{QuestionID: "hiq_plain", PublicationKey: "plain", CreatedAtUTC: "2026-12-31T18:59:00Z", Source: humaninput.Source{Provider: "codex"}},
	}
	want := []engagement.Card{
		{QuestionID: "hiq_review", Agent: "plybuild-plan", Actor: "claude:plan", PublicationKey: "review/20261231t185807738z-58e5022c", Asked: time.Date(2026, 12, 31, 18, 58, 8, 123000000, time.UTC)},
		{QuestionID: "hiq_plain", PublicationKey: "plain", Asked: time.Date(2026, 12, 31, 18, 59, 0, 0, time.UTC)},
	}
	if got := pipelineCards(questions); !reflect.DeepEqual(got, want) {
		t.Fatalf("pipelineCards =\n%+v\nwant\n%+v", got, want)
	}
}
