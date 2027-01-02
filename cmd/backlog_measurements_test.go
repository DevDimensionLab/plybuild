package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type measuredItem struct {
	ID            string
	Agent         string
	Archived      bool
	FirstInWorkAt *string          `json:"first_in_work_at"`
	PhaseSeconds  map[string]int64 `json:"phase_seconds"`
	Work          *struct {
		InWork      int64 `json:"in_work_seconds"`
		Design      int64 `json:"design_seconds"`
		Development int64 `json:"development_seconds"`
		Review      int64 `json:"review_seconds"`
		Test        int64 `json:"test_seconds"`
		Undivided   int64 `json:"undivided_seconds"`
	}
	Tokens *struct {
		Status     string
		Total      *int64
		Input      *int64
		CacheWrite *int64 `json:"cache_write"`
		CacheRead  *int64 `json:"cache_read"`
		Output     *int64
		CostUSD    *float64 `json:"cost_usd"`
	}
}

func (item measuredItem) tokens() string {
	switch {
	case item.Tokens == nil:
		return "null"
	case item.Tokens.Total == nil:
		return item.Tokens.Status
	}
	return fmt.Sprintf("%s %d", item.Tokens.Status, *item.Tokens.Total)
}

type measureWorld struct {
	inWorkWorld
	t          *testing.T
	backlogDir string
	clock      int
	live       func(second int) ([]agentregister.Agent, error)
	store      pipelineRecordingStore
}

func newMeasureWorld(t *testing.T) *measureWorld {
	t.Helper()
	w := &measureWorld{inWorkWorld: newInWorkWorld(t), t: t}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	if w.backlogDir, err = project.Project.Data().Backlog(); err != nil {
		t.Fatal(err)
	}
	if w.store, err = recordingStore(w.root); err != nil {
		t.Fatal(err)
	}
	w.readers.agents = func(workspace.ProjectRecord) (pipelineAgents, error) {
		live, err := w.live(w.clock)
		return pipelineAgents{all: live, workers: live}, err
	}
	return w
}

func (w *measureWorld) seed(id, fields string) {
	w.t.Helper()
	writeBacklogItem(w.t, w.backlogDir, id, fmt.Sprintf(`{"id":%q,"title":"Issue","text":"work","created_at":%q,"repos":["code"],"agent":"plan",%s}`, id, historyTime(-100).Format(time.RFC3339), fields))
}

func (w *measureWorld) open(ids ...string) {
	for _, id := range ids {
		w.seed(id, `"status":"open"`)
	}
}

func (w *measureWorld) done(second int, ids ...string) {
	for _, id := range ids {
		w.seed(id, fmt.Sprintf(`"status":"done","status_changes":[{"at":%q,"value":"done"}]`, historyTime(second).Format(time.RFC3339)))
	}
}

func (w *measureWorld) epic(name string, second int, items ...string) string {
	w.t.Helper()
	w.d.WorkClock = workspaceListClock{historyTime(second)}
	if out, err := w.createEpic(name, items...); err != nil {
		w.t.Fatalf("epic create: %v\n%s", err, out)
	}
	return filepath.Join(w.root, name)
}

func (w *measureWorld) round(second int) error {
	w.clock = second
	machine := time.FixedZone("machine", 10*3600+18*60+26)
	return recordPipelineRound(w.t.Context(), w.root, w.store, w.readers, func() time.Time { return historyTime(second).In(machine) })
}

func (w *measureWorld) rounds(from, to int) {
	w.t.Helper()
	for second := from; second <= to; second += 30 {
		if err := w.round(second); err != nil {
			w.t.Fatalf("round at %d: %v", second, err)
		}
	}
}

func startedAgent(name, role, provider, registered string) agentregister.Agent {
	return agentregister.Agent{
		Record: agentregister.Record{Name: name, Actor: provider + ":" + name, Role: role, Provider: provider, Cwd: registered, StartedByAgent: new("plan")},
	}
}

func (w *measureWorld) read() map[string]measuredItem {
	w.t.Helper()
	raw, _ := w.backlog(w.t, "measurements", "--project", "example", "--format", "json")
	for _, private := range []string{"codex:", "claude:", w.root} {
		if strings.Contains(raw, private) {
			w.t.Fatalf("the report holds %q: %s", private, raw)
		}
	}
	var fields struct {
		Items []map[string]json.RawMessage
	}
	var doc struct {
		Kind, Project, From string
		ObservedAt          string `json:"observed_at"`
		SampleSeconds       int    `json:"sample_seconds"`
		MaxGapSeconds       int    `json:"max_gap_seconds"`
		Items               []measuredItem
		Invalid             []json.RawMessage
	}
	if err := errors.Join(json.Unmarshal([]byte(raw), &doc), json.Unmarshal([]byte(raw), &fields)); err != nil {
		w.t.Fatal(err)
	}
	observed, err := time.Parse(time.RFC3339, doc.ObservedAt)
	if err != nil || doc.Kind != "PlyBacklogMeasurements@1" || doc.Project != "example" || doc.From != historyTime(0).Format(time.RFC3339) ||
		doc.SampleSeconds != 30 || doc.MaxGapSeconds != 90 || doc.Invalid == nil || len(doc.Invalid) != 0 {
		w.t.Fatalf("document: %s", raw)
	}
	items := map[string]measuredItem{}
	for i, item := range doc.Items {
		items[item.ID] = item
		if got := slices.Sorted(maps.Keys(fields.Items[i])); !slices.Equal(got, []string{"agent", "archived", "first_in_work_at", "id", "phase_seconds", "tokens", "work"}) {
			w.t.Fatalf("%s has the fields %v", item.ID, got)
		}
		var tokens map[string]json.RawMessage
		if err := json.Unmarshal(fields.Items[i]["tokens"], &tokens); err != nil || tokens != nil && !slices.Equal(slices.Sorted(maps.Keys(tokens)), []string{"cache_read", "cache_write", "cost_usd", "input", "output", "status", "total"}) {
			w.t.Fatalf("%s has the tokens %s", item.ID, fields.Items[i]["tokens"])
		}
		var sum int64
		for _, seconds := range item.PhaseSeconds {
			sum += seconds
		}
		if item.Agent != "plan" || sum != int64(observed.Sub(historyTime(0))/time.Second) {
			w.t.Fatalf("%s: agent %q, phases %v do not sum to the time from %s to %s", item.ID, item.Agent, item.PhaseSeconds, doc.From, doc.ObservedAt)
		}
		if item.Work != nil && (item.Work.InWork != item.PhaseSeconds["in_work"] ||
			item.Work.Design+item.Work.Development+item.Work.Review+item.Work.Test+item.Work.Undivided != item.Work.InWork) {
			w.t.Fatalf("%s: work %+v, phases %v", item.ID, item.Work, item.PhaseSeconds)
		}
	}
	return items
}

func TestBacklogMeasurementsDivideInWorkAcrossMidnightAndKeepItAfterArchiving(t *testing.T) {
	w := newMeasureWorld(t)
	const never, alone = "20261101-00000003", "20261101-00000005"
	w.open(w.first, w.second, never, alone)
	work := w.epic("work", 10, w.first)
	if local := historyTime(900).In(time.FixedZone("machine", 10*3600+18*60+26)); local.Hour() != 0 || local.Minute() != 0 || local.Second() != 0 {
		t.Fatalf("fixture: %v is not the machine's local midnight", local)
	}
	w.live = func(second int) ([]agentregister.Agent, error) {
		var live []agentregister.Agent
		if second <= 1800 {
			live = append(live, startedAgent("build", "delegate", "codex", work))
		}
		if second >= 320 && second <= 590 {
			live = append(live, startedAgent("review", "reviewer", "claude", work))
		}
		if second >= 1500 && second <= 1800 {
			live = append(live, startedAgent("solo", "delegate", "codex", filepath.Join(w.root, "solo", "cmd")))
		}
		return live, nil
	}
	w.rounds(20, 890)
	if err := w.round(20); err != nil {
		t.Fatalf("an older round again: %v", err)
	}
	w.epic("solo", 1500, w.second)
	w.epic("alone", 1500, alone)
	w.rounds(1500, 1770)
	w.done(1800, w.first, w.second, alone)
	w.rounds(1800, 2160)

	at := func(second int) *string { return new(historyTime(second).Format(time.RFC3339)) }
	check := func(name string, archived bool) {
		t.Helper()
		items := w.read()
		first := items[w.first]
		if first.Archived != archived || first.Work == nil || !reflect.DeepEqual(first.FirstInWorkAt, at(10)) || first.tokens() != "unknown" ||
			first.PhaseSeconds["new"] != 10 || first.PhaseSeconds["in_work"] != 1790 || len(first.PhaseSeconds) != 3 {
			t.Fatalf("%s, first: %+v, tokens %s", name, first, first.tokens())
		}
		if w := *first.Work; w.InWork != 1790 || w.Design != 0 || w.Development != 880 || w.Review != 300 || w.Test != 0 || w.Undivided != 610 {
			t.Fatalf("%s, first, work: %+v", name, w)
		}
		other := items[w.second]
		if other.Work == nil || other.Work.Development != 300 || other.Work.Undivided != 0 || !reflect.DeepEqual(other.FirstInWorkAt, at(1500)) || other.tokens() != "unknown" {
			t.Fatalf("%s, second: work %+v, first in work %v, tokens %s", name, other.Work, other.FirstInWorkAt, other.tokens())
		}
		if item := items[alone]; item.Work == nil || item.Work.InWork != 300 || item.Work.Development != 300 || item.Work.Undivided != 0 || item.tokens() != "unknown" {
			t.Fatalf("%s, an Epic without sessions: work %+v, tokens %s", name, item.Work, item.tokens())
		}
		if item := items[never]; item.Work != nil || item.FirstInWorkAt != nil || item.tokens() != "null" || len(item.PhaseSeconds) != 1 {
			t.Fatalf("%s, never in work: %+v", name, item)
		}
	}
	check("done", false)
	w.backlog(t, "archive", w.first, "--project", "example", "--new-group", "--group", "done")
	check("archived", true)
}

func TestBacklogMeasurementsKeepAFailedRoundAsUnobservedTime(t *testing.T) {
	w := newMeasureWorld(t)
	w.open(w.first, w.second)
	work := w.epic("work", 10, w.first)
	w.live = func(second int) ([]agentregister.Agent, error) {
		switch {
		case second == 90:
			return nil, errors.New("source failed")
		case second <= 120:
			return []agentregister.Agent{startedAgent("build", "delegate", "codex", work)}, nil
		}
		return nil, nil
	}
	w.rounds(30, 60)
	if err := w.round(90); err == nil {
		t.Fatal("the round with a failed source gave no error")
	}
	w.rounds(120, 120)
	w.done(150, w.first)
	w.rounds(150, 480)
	item := w.read()[w.first]
	if item.Work == nil || item.Work.InWork != 140 || item.Work.Development != 80 || item.Work.Undivided != 60 || item.tokens() != "unknown" {
		t.Fatalf("work %+v, tokens %s", item.Work, item.tokens())
	}
}

func TestBacklogMeasurementsKeepAMeasurementThatCouldNotBeStoredAsUnobservedTime(t *testing.T) {
	w := newMeasureWorld(t)
	w.open(w.first, w.second)
	work, fresh := w.epic("work", 10, w.first), w.epic("fresh", 10, w.second)
	w.live = func(second int) ([]agentregister.Agent, error) {
		if second <= 120 {
			return []agentregister.Agent{startedAgent("build", "delegate", "codex", work), startedAgent("fresh", "delegate", "codex", fresh)}, nil
		}
		return nil, nil
	}
	w.rounds(30, 60)
	path := filepath.Join(filepath.Dir(w.backlogDir), "backlog-measurements", "items", w.first+".json")
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.round(90); err == nil {
		t.Fatal("the round gave no error for the measurement it could not store")
	}
	frames, err := w.store.read("example", func() time.Time { return historyTime(90).In(time.FixedZone("machine", 10*3600+18*60+26)) })
	if err != nil || len(frames.Frames) != 3 {
		t.Fatalf("Pipeline frames: %+v, %v", frames.Frames, err)
	}
	if err := os.WriteFile(path, stored, 0o600); err != nil {
		t.Fatal(err)
	}
	w.rounds(120, 120)
	w.done(150, w.first, w.second)
	w.rounds(150, 480)
	items := w.read()
	if item := items[w.first]; item.Work == nil || item.Work.InWork != 140 || item.Work.Development != 80 || item.Work.Undivided != 60 || item.tokens() != "unknown" {
		t.Fatalf("the item whose measurement failed: work %+v, tokens %s", item.Work, item.tokens())
	}
	if item := items[w.second]; item.Work == nil || item.Work.InWork != 140 || item.Work.Development != 140 || item.Work.Undivided != 0 {
		t.Fatalf("the item stored in the same rounds: work %+v", item.Work)
	}
}

func TestBacklogMeasurementsKeepAStoredGapWhenTheItemIsReopened(t *testing.T) {
	w := newMeasureWorld(t)
	w.open(w.first, w.second)
	work, fresh := w.epic("work", 10, w.first), w.epic("fresh", 10, w.second)
	w.live = func(second int) ([]agentregister.Agent, error) {
		return []agentregister.Agent{startedAgent("build", "delegate", "codex", work), startedAgent("fresh", "delegate", "codex", fresh)}, nil
	}
	w.rounds(30, 60)
	path := filepath.Join(filepath.Dir(w.backlogDir), "backlog-measurements", "items", w.first+".json")
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.round(90); err == nil {
		t.Fatal("the round gave no error for the measurement it could not store")
	}
	if err := os.WriteFile(path, stored, 0o600); err != nil {
		t.Fatal(err)
	}
	w.done(110, w.first)
	w.rounds(120, 120)
	w.seed(w.first, fmt.Sprintf(`"status":"open","status_changes":[{"at":%q,"value":"done"},{"at":%q,"value":"open"}]`, historyTime(110).Format(time.RFC3339), historyTime(130).Format(time.RFC3339)))
	w.rounds(150, 150)
	w.seed(w.first, fmt.Sprintf(`"status":"done","status_changes":[{"at":%q,"value":"done"},{"at":%q,"value":"open"},{"at":%q,"value":"done"}]`,
		historyTime(110).Format(time.RFC3339), historyTime(130).Format(time.RFC3339), historyTime(180).Format(time.RFC3339)))
	w.done(180, w.second)
	w.rounds(180, 480)
	check := func(name string) {
		t.Helper()
		items := w.read()
		if item := items[w.first]; item.Work == nil || item.Work.InWork != 150 || item.Work.Development != 100 || item.Work.Undivided != 50 {
			t.Fatalf("%s, the reopened item: work %+v, phases %v", name, item.Work, item.PhaseSeconds)
		}
		if item := items[w.second]; item.Work == nil || item.Work.InWork != 170 || item.Work.Development != 170 || item.Work.Undivided != 0 {
			t.Fatalf("%s, the item stored in the same rounds: work %+v", name, item.Work)
		}
	}
	check("done")
	w.backlog(t, "archive", w.first, "--project", "example", "--new-group", "--group", "done")
	check("archived")
}

func TestBacklogMeasurementsOfAnItemInWorkSinceAnUnknownTimeHaveNoStartAndNoTime(t *testing.T) {
	w := newMeasureWorld(t)
	w.open(w.first, w.second)
	w.epic("work", 10, w.first)
	work, err := workspace.DefinedProjectWork(w.root, "example")
	if err != nil {
		t.Fatal(err)
	}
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
	raw, _ := w.backlog(t, "measurements", "--project", "example")
	var doc struct{ Items []measuredItem }
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(doc.Items, func(item measuredItem) bool { return item.ID == w.first })
	if item := doc.Items[i]; item.FirstInWorkAt != nil || item.PhaseSeconds != nil || item.Work != nil || item.tokens() != "unknown" {
		t.Fatalf("item: %s", raw)
	}
}

func TestBacklogMeasurementsOfAProjectWithoutRecordingsAreUndividedAndNeverZero(t *testing.T) {
	w := newPipelineWorld(t)
	writeBacklogItem(t, w.backlogDir, w.first, fmt.Sprintf(`{"id":%q,"title":"Issue","text":"work","created_at":%q,"status":"open","notes":[],"repos":["code"],"agent":"plan"}`, w.first, pipelineAt(0)))
	raw, _ := w.backlog(t, "measurements", "--project", "example")
	var doc struct{ Items []measuredItem }
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Items) != 2 {
		t.Fatalf("items: %s", raw)
	}
	for _, item := range doc.Items {
		switch item.ID {
		case w.first:
			if item.Work == nil || item.Work.Undivided != item.Work.InWork || item.Work.Development != 0 || item.tokens() != "unknown" ||
				item.FirstInWorkAt == nil || *item.FirstInWorkAt != pipelineAt(5) {
				t.Fatalf("item in work: %s", raw)
			}
		default:
			if item.Work != nil || item.Tokens != nil || item.FirstInWorkAt != nil {
				t.Fatalf("item never in work: %s", raw)
			}
		}
	}
	for _, args := range [][]string{
		{"measurements"},
		{"measurements", "--project", "example", "--format", "text"},
		{"measurements", "--project", "example", "extra"},
	} {
		command := newBacklogCommandReading(workspace.SystemDependencies(), w.readers)
		command.SilenceUsage, command.SilenceErrors = true, true
		command.SetArgs(args)
		if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "invalid_arguments") {
			t.Fatalf("%v: %v", args, err)
		}
	}
}

func TestABrokenMeasurementStoreLeavesHistoryAndTheRecordingOfPipelineWorking(t *testing.T) {
	w := newMeasureWorld(t)
	w.open(w.first, w.second)
	w.epic("work", 10, w.first)
	w.live = func(int) ([]agentregister.Agent, error) { return nil, nil }
	path := filepath.Join(filepath.Dir(w.backlogDir), "backlog-measurements")
	if err := os.WriteFile(path, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.round(30); err == nil {
		t.Fatal("the round gave no error for the measurement it could not store")
	}
	frames, err := w.store.read("example", func() time.Time { return historyTime(30).In(time.FixedZone("machine", 10*3600+18*60+26)) })
	if err != nil || len(frames.Frames) != 1 {
		t.Fatalf("Pipeline frames: %+v, %v", frames.Frames, err)
	}
	for _, read := range []string{"history", "pipeline", "list"} {
		if out, _ := w.backlog(t, read, "--project", "example", "--format", "json"); !strings.Contains(out, w.first) {
			t.Fatalf("%s: %s", read, out)
		}
	}
	command := newBacklogCommandReading(workspace.SystemDependencies(), w.readers)
	command.SilenceUsage, command.SilenceErrors = true, true
	command.SetArgs([]string{"measurements", "--project", "example"})
	if err := command.Execute(); err == nil || strings.Contains(err.Error(), w.root) || !strings.Contains(err.Error(), "could not read the measurements of project example") {
		t.Fatalf("measurements: %v", err)
	}
}
