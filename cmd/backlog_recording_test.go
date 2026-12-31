package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func TestBacklogRecordingKeepsObservedPipelineAcrossMachineMidnight(t *testing.T) {
	w := newPipelineWorld(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	machine := time.FixedZone("machine", 3600)
	start := time.Date(2026, 12, 30, 0, 0, 0, 0, machine).Add(-10 * time.Second)
	for i := range 5 {
		id := fmt.Sprintf("20261229-%08x", i)
		w.closed(id)
		since := start.Add(-time.Duration(i+1) * 20 * time.Minute).Format(time.RFC3339)
		w.record(fmt.Sprintf("deliver%d", i), fmt.Sprintf(`"status":"installed","backlog_items":[%q],"installed_at":%q,"integrated_at":%q`, id, since, since))
	}
	synctest.Test(t, func(t *testing.T) {
		anchor := time.Now()
		now := func() time.Time { return start.Add(time.Since(anchor)) }
		readers := w.readers
		readers.now = now
		contextPercent := 21
		readers.agents = func(workspace.ProjectRecord) (pipelineAgents, error) {
			worker := agentregister.Agent{
				Record:   agentregister.Record{Name: "delegate", Actor: "codex:private-session", StartedByAgent: new("plan"), Provider: "codex", Model: "test-model"},
				Observed: agentregister.Observed{Pane: "private-pane", ContextUsedPercent: new(contextPercent)},
			}
			contextPercent++
			return pipelineAgents{workers: []agentregister.Agent{worker}}, nil
		}
		run := func(args ...string) string {
			t.Helper()
			cmd := newBacklogCommandReading(w.d.Dependencies, readers)
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			return out.String()
		}
		type frame struct {
			At    time.Time
			Map   string
			State string
		}
		type recording struct {
			Kind, Date string
			Frames     []frame
			Maps       map[string]json.RawMessage
			States     map[string]struct {
				ProdTimes []struct {
					Since time.Time
					Count int
				} `json:"prod_times"`
				Workers []struct {
					Provider, Model string
					Context         int `json:"context_used_percent"`
				}
			}
		}
		read := func() recording {
			t.Helper()
			raw := run("pipeline", "recording", "--project", "example", "--format", "json")
			if strings.Contains(raw, w.root) || strings.Contains(raw, "private-session") || strings.Contains(raw, "private-pane") {
				t.Fatalf("private fields in recording: %s", raw)
			}
			var doc recording
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatal(err)
			}
			return doc
		}
		if doc := read(); doc.Kind != "PlyPipelineRecording@1" || doc.Date != "2026-12-29" || doc.Frames == nil || len(doc.Frames) != 0 {
			t.Fatalf("empty day: %#v", doc)
		}
		run("pipeline", "record")
		doc := read()
		if doc.Date != "2026-12-30" || len(doc.Frames) != 1 || !doc.Frames[0].At.Equal(start.Add(30*time.Second)) {
			t.Fatalf("rollover: %#v", doc)
		}
		observed := doc.Frames[0]
		state, found := doc.States[observed.State]
		if !found || doc.Maps[observed.Map] == nil {
			t.Fatalf("unresolved frame: %#v", observed)
		}
		app := time.FixedZone("app", -7*3600)
		there := observed.At.In(app)
		midnight := time.Date(there.Year(), there.Month(), there.Day(), 0, 0, 0, 0, app)
		var hour, threeHours, today int
		for _, p := range state.ProdTimes {
			if p.Since.In(machine).Format(time.DateOnly) != "2026-12-29" {
				t.Fatalf("unexpected Prod time: %v", p.Since)
			}
			if !p.Since.Before(observed.At.Add(-time.Hour)) {
				hour += p.Count
			}
			if !p.Since.Before(observed.At.Add(-3 * time.Hour)) {
				threeHours += p.Count
			}
			if !p.Since.Before(midnight) {
				today += p.Count
			}
		}
		if hour != 2 || threeHours != 5 || today != 5 || len(state.Workers) != 1 || state.Workers[0].Provider != "codex" || state.Workers[0].Model != "test-model" || state.Workers[0].Context != 22 {
			t.Fatalf("state at captured time: %#v", state)
		}
	})
}

func TestBacklogRecordingKeepsTwoObservationsAndLeavesFailedProjectGap(t *testing.T) {
	w := newPipelineWorld(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	other := t.TempDir()
	w.workspace(t, "project", "add", "other", "--name", "Other", "--wrapper", other)
	store, err := recordingStore(w.root)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		firstRead := make(chan struct{})
		resume := make(chan struct{})
		var observed time.Time
		readers := w.readers
		readers.agents = func(p workspace.ProjectRecord) (pipelineAgents, error) {
			if p.ID == "example" && observed.IsZero() {
				observed = time.Now()
				close(firstRead)
				<-resume
			}
			if p.ID == "other" && time.Now().Equal(start) {
				return pipelineAgents{}, errors.New("source failed")
			}
			return pipelineAgents{}, nil
		}
		result := make(chan error, 1)
		go func() {
			result <- recordWorkspacePipeline(t.Context(), w.root, store, readers, time.Now)
		}()
		<-firstRead
		if err := recordWorkspacePipeline(t.Context(), w.root, store, readers, time.Now); err != nil {
			t.Fatal(err)
		}
		close(resume)
		if err := <-result; err == nil || !strings.Contains(err.Error(), "record Pipeline for other") {
			t.Fatalf("project error = %v", err)
		}
		example, err := store.read("example", time.Now)
		if err != nil || len(example.Frames) != 2 || len(example.Maps) != 1 || len(example.States) != 1 {
			t.Fatalf("example: %+v, %v", example.Frames, err)
		}
		if !example.Frames[0].At.Equal(start) || !example.Frames[1].At.Equal(start.Add(30*time.Second)) {
			t.Fatalf("observation times: %+v", example.Frames)
		}
		other, err := store.read("other", time.Now)
		if err != nil || len(other.Frames) != 1 || !other.Frames[0].At.Equal(start.Add(30*time.Second)) {
			t.Fatalf("gap: %+v, %v", other.Frames, err)
		}
	})
}

func TestPipelineRecordingPreservesRepeatedLocalHourAndRepairsPartialFrame(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := recordingStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	summer, winter := time.FixedZone("CEST", 7200), time.FixedZone("CET", 3600)
	first := time.Date(2026, 10, 25, 2, 30, 0, 0, summer)
	second := first.Add(time.Hour).In(winter)
	drawing := json.RawMessage(`{"project_id":"one"}`)
	state := json.RawMessage(`{"items":[]}`)
	write := func(at time.Time) error {
		return store.append("one", at, func() time.Time { return at }, drawing, state)
	}
	if err := write(first); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(string(store), first.Format(time.DateOnly), "one", "frames.jsonl")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString(`{"at":`)
	if err := errors.Join(err, file.Close()); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return second }
	read, err := store.read("one", now)
	if err != nil || len(read.Frames) != 1 || !read.Frames[0].At.Equal(first) {
		t.Fatalf("read after interruption: %+v, %v", read.Frames, err)
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if err := write(second); err != nil {
				t.Error(err)
			}
			got, err := store.read("one", now)
			if err != nil || len(got.Frames) != 2 || !got.Frames[1].At.Equal(second) || len(got.Maps) != 1 || len(got.States) != 1 {
				t.Errorf("concurrent read: %+v, %v", got.Frames, err)
			}
		})
	}
	wg.Wait()

	otherWorkspace, err := recordingStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []struct {
		store   pipelineRecordingStore
		project string
	}{{store, "two"}, {otherWorkspace, "one"}} {
		doc, err := scope.store.read(scope.project, now)
		if err != nil || len(doc.Frames) != 0 {
			t.Fatalf("data from another scope: %+v, %v", doc.Frames, err)
		}
	}
	tomorrow := func() time.Time { return second.AddDate(0, 0, 1) }
	if err := store.rollOver(tomorrow); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Dir(filepath.Dir(path))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired day still in active storage, stat error: %v", err)
	}
}

func TestPipelineRecordingMapUsesLiveProjectOrderAndKeepsCrossProjectEnd(t *testing.T) {
	_, root := viewFixture(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, name := range []string{"one", "two"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	defs := workspacedef.Definitions{FormatVersion: 1, Projects: []workspacedef.Project{
		{
			ID: "one", Name: "One", Wrapper: "one",
			Repos: []workspacedef.Repo{
				{ID: "a", Path: "working/a", Wrapper: "working", Category: "app", Parts: []workspacedef.Part{{Path: "forms", Category: "ui"}}},
				{ID: "q", Path: "first/q", Wrapper: "first"},
				{ID: "d", Path: "working/d", Wrapper: "working"},
				{ID: "b", Path: "unwrapped"},
			},
			Companions: []workspacedef.Companion{{Role: "planning", Path: "first/q", Repos: []string{"a:forms"}}},
			Relations: []workspacedef.Relation{
				{Type: "uses", From: workspacedef.Node{Repo: "q"}, To: workspacedef.Node{Repo: "a"}},
				{Type: "uses", From: workspacedef.Node{Repo: "a"}, To: workspacedef.Node{Repo: "remote", Project: "two"}, Label: "reads", Strength: "strong"},
			},
		},
		{ID: "two", Name: "Two", Wrapper: "two", Repos: []workspacedef.Repo{{ID: "remote", Path: "two/repo"}}},
		{ID: "broken", Name: "Broken", Wrapper: "missing-wrapper"},
	}}
	data, err := json.Marshal(defs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), data, 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := recordingStore(root)
	if err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) }
	readers := pipelineReaders{
		agents: func(workspace.ProjectRecord) (pipelineAgents, error) { return pipelineAgents{}, nil },
		jobs:   func() (machine.Queue, error) { return machine.Queue{}, nil },
	}
	runErr := recordPipelineRound(t.Context(), root, store, readers, now)
	if runErr == nil || !strings.Contains(runErr.Error(), "record Pipeline for broken") ||
		strings.Count(runErr.Error(), "record Pipeline for ") != 1 {
		t.Fatalf("expected error for the missing wrapper: %v", runErr)
	}
	doc, err := store.read("one", now)
	if err != nil || len(doc.Frames) != 1 {
		t.Fatalf("recording: %+v, %v (record: %v)", doc.Frames, err, runErr)
	}
	raw := doc.Maps[doc.Frames[0].Map]
	var got struct {
		Companions []struct {
			Repos   []string
			Targets []struct{ Repo, Path string }
		}
		Repositories []struct {
			ID        string `json:"repo_id"`
			Unwrapped bool
			Category  string
		}
		Relations []struct {
			Label, Strength string
			To              struct{ Repo, Project string }
		}
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Companions) != 1 || !slices.Equal(got.Companions[0].Repos, []string{"a"}) || len(got.Companions[0].Targets) != 1 || got.Companions[0].Targets[0] != (struct{ Repo, Path string }{"a", "forms"}) {
		t.Fatalf("recorded companions: %+v", got.Companions)
	}
	var ids []string
	for _, r := range got.Repositories {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"q", "a", "d", "b"}) || got.Repositories[0].Unwrapped ||
		got.Repositories[1].Category != "app" || !got.Repositories[3].Unwrapped ||
		len(got.Relations) != 2 || got.Relations[0].Label != "reads" || got.Relations[0].Strength != "strong" ||
		got.Relations[0].To.Repo != "remote" || got.Relations[0].To.Project != "two" ||
		strings.Contains(string(raw), root) || strings.Contains(string(raw), "working") {
		t.Fatalf("map: %s", raw)
	}
}

func TestPipelineRecordingKeepsProdWithUnknownDeliveryTime(t *testing.T) {
	w := newPipelineWorld(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := recordingStore(w.root)
	if err != nil {
		t.Fatal(err)
	}
	const known, unknown = "20261229-00000001", "20261229-00000002"
	w.closed(known)
	w.closed(unknown)
	w.record("known", fmt.Sprintf(`"status":"installed","backlog_items":[%q],"integrated_at":%q,"installed_at":%q`, known, pipelineAt(8), pipelineAt(9)))
	w.record("unknown", fmt.Sprintf(`"status":"installed","backlog_items":[%q],"integrated_at":%q,"installed_at":null`, unknown, pipelineAt(8)))
	live, _ := w.backlog(t, "pipeline", "--project", "example", "--limit", "3", "--format", "json")
	var liveState recordingPipeline
	if err := json.Unmarshal([]byte(live), &liveState); err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) }
	if err := recordPipelineRound(t.Context(), w.root, store, w.readers, now); err != nil {
		t.Fatal(err)
	}
	doc, err := store.read("example", now)
	if err != nil || len(doc.Frames) != 1 {
		t.Fatalf("recording: %+v, %v", doc.Frames, err)
	}
	var got recordingPipeline
	if err := json.Unmarshal(doc.States[doc.Frames[0].State], &got); err != nil {
		t.Fatal(err)
	}
	row := slices.IndexFunc(got.Items, func(item backlog.PipelineItem) bool { return item.ID == unknown })
	if row < 0 || got.Items[row].Phase != backlog.PipelineProd || got.Items[row].Since != nil ||
		got.Counts.Prod != 2 || got.Counts != liveState.Counts ||
		!slices.Equal(got.ProdTimes, []recordingProdTime{{Since: pipelineAt(9), Count: 1}}) {
		t.Fatalf("recorded Prod count=%d, items=%+v, times=%+v", got.Counts.Prod, got.Items, got.ProdTimes)
	}
}

func TestBacklogRecordingDoesNotMakeUpMissedSecondObservation(t *testing.T) {
	w := newPipelineWorld(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := recordingStore(w.root)
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var advance time.Duration
		now := func() time.Time { return time.Now().Add(advance) }
		readers := w.readers
		readers.agents = func(workspace.ProjectRecord) (pipelineAgents, error) {
			advance = 2 * time.Minute
			return pipelineAgents{}, nil
		}
		start := now()
		if err := recordWorkspacePipeline(t.Context(), w.root, store, readers, now); err != nil {
			t.Fatal(err)
		}
		doc, err := store.read("example", now)
		if err != nil || len(doc.Frames) != 1 || !doc.Frames[0].At.Equal(start) {
			t.Fatalf("after missing the recording window: %+v, %v", doc.Frames, err)
		}
	})
}

func TestPipelineRecordingIsNotStoppedByWhatThePlannersWaitOn(t *testing.T) {
	w := newPipelineWorld(t)
	w.liveAgents(t, pipelineAgentFixture{name: "planner", role: "planner", cwd: w.repo, state: agentstatus.StateDone})
	store, err := recordingStore(w.root)
	if err != nil {
		t.Fatal(err)
	}
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Loop()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "jobs", "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	live, _ := w.backlog(t, "pipeline", "--project", "example", "--format", "json")
	if !strings.Contains(live, `{"source":"waiting","status":"unavailable"`) && !strings.Contains(live, `"source": "waiting",
      "status": "unavailable"`) {
		t.Fatalf("pipeline = %s; want the waiting source unavailable", live)
	}
	now := func() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) }
	if err := recordPipelineRound(t.Context(), w.root, store, w.readers, now); err != nil {
		t.Fatal(err)
	}
	if doc, err := store.read("example", now); err != nil || len(doc.Frames) != 1 {
		t.Fatalf("recording: %+v, %v", doc.Frames, err)
	}
}
