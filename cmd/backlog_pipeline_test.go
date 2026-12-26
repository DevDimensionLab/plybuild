package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/machine"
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
		raw := fmt.Sprintf(`{"kind":"PlyDelivery@1","schema_version":1,"id":%q,"project_id":"example","repo_id":"code","epic_id":%q,"target_ref":"refs/heads/main","question_id":null,"publication_key":null,"basis":"mandate","approved_oid":"a","integrated_oid":"b","installed_commit":null,"revert_intent":null,"revert_oid":null,"failure":null,"reverted_at":null,"updated_at":%q,%s}`, id, epic, pipelineAt(9), fields)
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

func TestBacklogPipelineJSONCountsAndListsItemsWithTheirPhaseAndSources(t *testing.T) {
	w := newPipelineWorld(t)
	const installed, pushed, unpushed, failed, reverted, undelivered = "20261220-00000001", "20261220-00000002", "20261220-00000003", "20261220-00000004", "20261220-00000005", "20261220-00000006"
	for _, id := range []string{installed, pushed, unpushed, failed, reverted, undelivered} {
		w.closed(id)
	}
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
		"counts":{"queue":1,"design":0,"development":1,"review":0,"test":0,"prod":2},
		"items":[
			{"id":%q,"title":"second","agent":"plan","repos":[],"phase":"queue","since":%q},
			{"id":%q,"title":"first","agent":"plan","repos":[],"phase":"development","since":%q},
			{"id":%q,"title":"Closed %s","agent":"plan","repos":["code"],"phase":"prod","since":%q},
			{"id":%q,"title":"Closed %s","agent":"plan","repos":["code"],"phase":"prod","since":%q}],
		"sources":[{"source":"epics","status":"ok"},{"source":"deliveries","status":"ok"},{"source":"agents","status":"ok"},{"source":"machine-queue","status":"ok"}],
		"invalid":[]}`, w.second, w.createdAt(t, w.second), w.first, pipelineAt(5), pushed, pushed, pipelineAt(8), installed, installed, pipelineAt(7))
	if err := json.Unmarshal([]byte(wantJSON), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		t.Fatalf("pipeline =\n%s\nwant\n%s", gotJSON, wantJSON)
	}
}

func TestBacklogPipelineAnswersWhenTheDeliveriesCannotBeRead(t *testing.T) {
	w := newPipelineWorld(t)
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
	if got.Counts["queue"] != 1 || got.Counts["development"] != 1 || got.Counts["prod"] != 0 || len(got.Sources) != 4 ||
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
	// A reviewer stands where Herdr sees it, or where it registered when
	// Herdr shows no directory, as ply agent list reads it.
	reviewer := func(registeredCwd, foregroundCwd, registered string) agentregister.Agent {
		return agentregister.Agent{Record: agentregister.Record{Name: "r", Role: "reviewer", Cwd: registeredCwd, RegisteredAt: registered},
			Observed: agentregister.Observed{ForegroundCwd: foregroundCwd}}
	}
	job := func(cwd, queued string) machine.QueueJob {
		return machine.QueueJob{Kind: "go-test", Cwd: &cwd, QueuedAt: queued}
	}
	unreadable := errors.New("unreadable")
	for _, c := range []struct {
		name               string
		reviewers          []agentregister.Agent
		reviewersErr       error
		jobs               machine.Queue
		jobsErr            error
		first, agents, mqs string
	}{
		{"nothing is development", nil, nil, machine.Queue{}, nil, "development " + pipelineAt(5), "ok", "ok"},
		{"a reviewer in the Epic's working copy is review", []agentregister.Agent{reviewer(filepath.Join(epic, "cmd"), "", pipelineAt(8)), reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{}, nil, "review " + pipelineAt(7), "ok", "ok"},
		{"a reviewer elsewhere is development", []agentregister.Agent{reviewer(w.repo, "", pipelineAt(7))}, nil, machine.Queue{}, nil, "development " + pipelineAt(5), "ok", "ok"},
		{"a reviewer seen in the Epic's working copy is review", []agentregister.Agent{reviewer(w.repo, epic, pipelineAt(7))}, nil, machine.Queue{}, nil, "review " + pipelineAt(7), "ok", "ok"},
		{"a reviewer that moved out of the Epic's working copy is development", []agentregister.Agent{reviewer(epic, w.repo, pipelineAt(7))}, nil, machine.Queue{}, nil, "development " + pipelineAt(5), "ok", "ok"},
		{"a job in the Epic's working copy is test", nil, nil, machine.Queue{Waiting: []machine.QueueJob{job(epic, pipelineAt(9))}, Running: []machine.QueueJob{job(epic, pipelineAt(8))}}, nil, "test " + pipelineAt(8), "ok", "ok"},
		{"a job goes before a reviewer", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{Running: []machine.QueueJob{job(epic, pipelineAt(8))}}, nil, "test " + pipelineAt(8), "ok", "ok"},
		{"a job elsewhere is development", nil, nil, machine.Queue{Running: []machine.QueueJob{job(w.repo, pipelineAt(8)), {Kind: "go-test", QueuedAt: pipelineAt(8)}}}, nil, "development " + pipelineAt(5), "ok", "ok"},
		{"unreadable agents fall back to development", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, unreadable, machine.Queue{}, nil, "development " + pipelineAt(5), "unavailable", "ok"},
		{"an unreadable queue falls back to review", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{Running: []machine.QueueJob{job(epic, pipelineAt(8))}}, unreadable, "review " + pipelineAt(7), "ok", "unavailable"},
		{"an unreadable live job falls back to review", []agentregister.Agent{reviewer(epic, "", pipelineAt(7))}, nil, machine.Queue{Running: []machine.QueueJob{job(epic, pipelineAt(8))}, Unreadable: []string{"000002.json"}}, nil, "review " + pipelineAt(7), "ok", "unavailable"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w.readers = pipelineReaders{
				reviewers: func(workspace.ProjectRecord) ([]agentregister.Agent, error) { return c.reviewers, c.reviewersErr },
				jobs:      func() (machine.Queue, error) { return c.jobs, c.jobsErr },
			}
			phases, sources := w.pipelinePhases(t)
			if phases[w.first] != c.first || phases[w.second] != "queue "+w.createdAt(t, w.second) || sources["agents"] != c.agents || sources["machine-queue"] != c.mqs {
				t.Fatalf("phases %v, sources %v; want first %q, agents %s, machine-queue %s", phases, sources, c.first, c.agents, c.mqs)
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
		if _, _, err := store.Hello(agentregister.Record{Actor: actor, Name: post.session, Role: post.role, Project: registered, Provider: "claude", Cwd: cwd, StartedBy: agentregister.StartedByPly}, nil); err != nil {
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
	reviewers, err := liveReviewers(d, project.Project)
	var names []string
	for _, r := range reviewers {
		names = append(names, r.Name)
	}
	slices.Sort(names)
	if err != nil || !reflect.DeepEqual(names, []string{"live", "working"}) {
		t.Fatalf("live reviewers %v, %v", names, err)
	}
	d.herdr = &fakeAgentHerdr{listErr: errors.New("herdr is not running")}
	if reviewers, err := liveReviewers(d, project.Project); err == nil {
		t.Fatalf("without Herdr: %+v", reviewers)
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
		if reviewers, err := liveReviewers(d, project.Project); err == nil {
			t.Fatalf("with %s: %+v", broken, reviewers)
		}
		if err := os.Remove(broken); err != nil {
			t.Fatal(err)
		}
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
		if _, _, err := agentregister.Open(state, func() time.Time { return at }).Hello(agentregister.Record{Actor: "claude:" + post.session, Name: post.session, Role: post.role,
			Project: post.project, Provider: "claude", Cwd: cwd, StartedBy: agentregister.StartedByPly, RegisteredPane: "w1:p1"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	d := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now,
		herdr: &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "old", "w1:p1", "w1:t1", cwd)}}}
	if reviewers, err := liveReviewers(d, project.Project); err != nil || len(reviewers) != 0 {
		t.Fatalf("live reviewers %+v, %v; want the old reviewer gone", reviewers, err)
	}
}
