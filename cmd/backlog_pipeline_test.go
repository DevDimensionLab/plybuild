package cmd

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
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
		"sources":[{"source":"epics","status":"ok"},{"source":"deliveries","status":"ok"}],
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
	if got.Counts["queue"] != 1 || got.Counts["development"] != 1 || got.Counts["prod"] != 0 || len(got.Sources) != 2 ||
		got.Sources[0] != (source{"epics", "ok", ""}) || got.Sources[1].Source != "deliveries" || got.Sources[1].Status != "unavailable" || got.Sources[1].Error == "" {
		t.Fatalf("pipeline = %s", out)
	}
	for _, item := range got.Items {
		if item.ID == delivered {
			t.Fatalf("%s is listed without readable deliveries: %s", delivered, out)
		}
	}
}
