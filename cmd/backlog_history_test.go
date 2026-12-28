package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"gopkg.in/yaml.v3"
)

var historyStart = time.Date(2026, 12, 20, 13, 26, 34, 0, time.UTC)

func historyTime(seconds int) time.Time {
	return historyStart.Add(time.Duration(seconds) * time.Second)
}

func TestEpicRecordsBacklogChangesOnCreateReplaceAndClear(t *testing.T) {
	w := newInWorkWorld(t)
	w.d.WorkClock = workspaceListClock{historyTime(1)}
	if _, err := w.createEpic("work", w.first); err != nil {
		t.Fatal(err)
	}
	w.d.WorkClock = workspaceListClock{historyTime(2)}
	w.workspace(t, "epic", "backlog-items", "work", "--set", w.second)
	w.d.WorkClock = workspaceListClock{historyTime(3)}
	w.workspace(t, "epic", "backlog-items", "work", "--clear")
	work, err := workspace.DefinedProjectWork(w.root, "example")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(work.Registry())
	if err != nil {
		t.Fatal(err)
	}
	type change struct {
		At    string
		Items []string
	}
	var stored struct {
		Registry struct {
			Epics []struct {
				Changes []change `yaml:"backlog_item_changes"`
			}
		}
	}
	if err := yaml.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	want := []change{{historyTime(1).Format(time.RFC3339), []string{w.first}}, {historyTime(2).Format(time.RFC3339), []string{w.second}}, {historyTime(3).Format(time.RFC3339), []string{}}}
	if got := stored.Registry.Epics[0].Changes; !reflect.DeepEqual(got, want) {
		t.Fatalf("stored changes = %+v, want %+v", got, want)
	}
}

func TestBacklogHistoryReplaysPhaseChangesAndEndsAtListPhase(t *testing.T) {
	w := newInWorkWorld(t)
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	at := func(i int) string { return historyTime(i).Format(time.RFC3339) }
	const old = "20261101-00000001"
	seed := func(id string, created int, fields string) {
		writeBacklogItem(t, dir, id, fmt.Sprintf(`{"id":%q,"title":"Issue","text":"work","created_at":%q,"repos":["code"],"agent":"plan",%s}`, id, at(created), fields))
	}
	seed(w.first, -2, fmt.Sprintf(`"status":"open","assessments":[{"at":%q,"outcome":"ready","agent":"plan","why":"ok"}],"notes":[{"at":%q,"author":"plan"},{"at":%q,"author":"other"}]`, at(-1), at(1), at(2)))
	seed(w.second, 1, fmt.Sprintf(`"status":"done","status_changes":[{"at":%q,"value":"done"}]`, at(12)))
	seed(old, -10, `"status":"done"`)
	w.d.WorkClock = workspaceListClock{historyTime(3)}
	if _, err := w.createEpic("work", w.first); err != nil {
		t.Fatal(err)
	}
	d := humaninput.SystemDependencies()
	ask := func(second int, key string) humaninput.Question {
		d.Now = func() time.Time { return historyTime(second) }
		q, err := humaninput.AskDraft(d, w.root, humaninput.QuestionDraft{Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, PublicationKey: key, ActivityID: "work", ActivityTitle: "Work", ProjectID: "example", Provider: "codex", OriginCWD: w.repo, Text: "Which format?", Reason: "Choose a format.", AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{}, BacklogItems: []string{w.first, w.second}})
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := ask(4, "first")
	d.Now = func() time.Time { return historyTime(5) }
	answer := "Text"
	p, err := humaninput.PreviewAnswer(d, w.root, q.QuestionID, "answer-format", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: &answer})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := humaninput.Apply(d, w.root, p.Request); err != nil {
		t.Fatal(err)
	}
	q = ask(6, "second")
	d.Now = func() time.Time { return historyTime(7) }
	if _, err := humaninput.Withdraw(d, w.root, q.QuestionID, "Resolved."); err != nil {
		t.Fatal(err)
	}
	w.d.WorkClock = workspaceListClock{historyTime(8)}
	w.workspace(t, "epic", "backlog-items", "work", "--set", w.second)
	w.d.WorkClock = workspaceListClock{historyTime(9)}
	w.workspace(t, "epic", "discard", "work", "--repo", "code", "--expected-oid", w.oid, "--actor", "test", "--apply")
	w.backlog(t, "archive", w.second, "--project", "example", "--new-group", "--group", "done")
	w.d.WorkClock = workspaceListClock{historyTime(10).Add(48 * time.Hour)}
	out, err := executeWorkspaceClean(t, w.d, workspaceCleanTestEnv(t))
	if err != nil || !strings.Contains(out, "Removed 2 cards") {
		t.Fatalf("clean: %s %v", out, err)
	}
	type entry struct{ At, Phase string }
	type historyItem struct {
		ID, Agent string
		CreatedAt string `json:"created_at"`
		Repos     []string
		Archived  bool
		Phases    []entry
	}
	var history struct {
		Project, From string
		Items         []historyItem
		Invalid       []json.RawMessage
	}
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(historyTime(20)))
		raw, _ := w.backlog(t, "history", "--project", "example", "--format", "json")
		if err := json.Unmarshal([]byte(raw), &history); err != nil {
			t.Fatal(err)
		}
	})
	if history.From != at(0) || history.Project != "example" || history.Invalid == nil || len(history.Invalid) != 0 || len(history.Items) != 3 {
		t.Fatalf("unexpected history: %+v", history)
	}
	list, _ := w.backlog(t, "list", "--project", "example", "--format", "json")
	final := map[string]string{w.second: "done"}
	for _, row := range decodeBacklogList(t, list).Items {
		final[row.ID] = string(row.Phase)
	}
	want := map[string][]entry{
		w.first:  {{at(0), "ready"}, {at(2), "new"}, {at(3), "in_work"}, {at(4), "waiting_on_owner"}, {at(5), "in_work"}, {at(6), "waiting_on_owner"}, {at(7), "in_work"}, {at(8), "new"}},
		w.second: {{at(1), "new"}, {at(4), "waiting_on_owner"}, {at(5), "new"}, {at(6), "waiting_on_owner"}, {at(7), "new"}, {at(8), "in_work"}, {at(9), "new"}, {at(12), "done"}},
		old:      {{"", "done"}},
	}
	for _, row := range history.Items {
		if !reflect.DeepEqual(row.Phases, want[row.ID]) || row.Archived != (row.ID == w.second) || row.Phases[len(row.Phases)-1].Phase != final[row.ID] {
			t.Errorf("%s: %+v, want %v and final phase %s", row.ID, row, want[row.ID], final[row.ID])
		}
		if row.CreatedAt == "" || row.Agent != "plan" || !slices.Equal(row.Repos, []string{"code"}) {
			t.Errorf("missing item metadata: %+v", row)
		}
	}
}

func TestBacklogHistoryKeepsCurrentEpicBindingWithUnknownStart(t *testing.T) {
	w := newInWorkWorld(t)
	if _, err := w.createEpic("work", w.first); err != nil {
		t.Fatal(err)
	}
	work, err := workspace.DefinedProjectWork(w.root, "example")
	if err != nil {
		t.Fatal(err)
	}
	// Reproduce the format-11 record written before bindings had a log.
	err = w.d.WorkItems.WithLock(work, func(session taskwork.WorkItemStoreSession) error {
		r, err := session.Snapshot()
		if err != nil {
			return err
		}
		r.Epics[0].BacklogItemChanges = nil
		return session.Publish(r)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Set the read clock after both creation and the fixed history cutoff.
	var raw string
	readAt := time.Now().Add(time.Hour)
	if readAt.Before(historyStart) {
		readAt = historyTime(1)
	}
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(readAt))
		raw, _ = w.backlog(t, "history", "--project", "example", "--format", "json")
	})
	var result struct {
		Items []struct {
			ID     string
			Phases []map[string]string
		}
	}
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		t.Fatal(err)
	}
	for _, item := range result.Items {
		if item.ID == w.first && len(item.Phases) > 0 && reflect.DeepEqual(item.Phases[len(item.Phases)-1], map[string]string{"phase": "in_work"}) {
			return
		}
	}
	t.Fatalf("no undated in_work for %s: %s", w.first, raw)
}
