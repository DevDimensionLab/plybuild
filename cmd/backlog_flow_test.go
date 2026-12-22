package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestBacklogFlowShowsStuckWaitingAndBurndown(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("flow test", 3600)
	t.Cleanup(func() { time.Local = local })
	root := newAssignmentWorkspace(t)
	wrapper := filepath.Join(root, "b")
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	created := now.Add(-72 * time.Hour)
	stamp := func(at time.Time) string { return at.Format(time.RFC3339) }
	const (
		unowned     = "20261220-00000001"
		ready       = "20261220-00000002"
		touched     = "20261220-00000003"
		awaits      = "20261220-00000004"
		target      = "20261220-00000005"
		asked       = "20261220-00000006"
		young       = "20261220-00000007"
		closed      = "20261220-00000008"
		released    = "20261220-00000009"
		disabled    = "20261220-00000010"
		secondOwner = "20261220-00000011"
	)
	write := func(id, agent, status, suffix string) {
		t.Helper()
		writeBacklogItem(t, filepath.Join(wrapper, "data", "backlog"), id,
			`{"id":"`+id+`","title":"Item `+id+`","text":"Work","status":"`+status+`","agent":"`+agent+`","created_at":"`+stamp(created)+`"`+suffix+`}`)
	}
	assessed := stamp(now.Add(-26 * time.Hour))
	assessment := `,"assessments":[{"at":"` + assessed + `","outcome":"ready","agent":"b-plan"}]`
	write(unowned, "", "open", "")
	write(ready, "b-plan", "open", assessment+`,"notes":[{"at":"`+stamp(now.Add(-time.Hour))+`","text":"automated note","author":"loop:backlog-assess"}]`)
	write(touched, "b-plan", "open", assessment+`,"notes":[{"at":"`+stamp(now.Add(-time.Hour))+`","text":"touch","author":"b-plan"}]`)
	write(awaits, "b-plan", "open", `,"waits_on":{"item":"`+target+`","at":"`+stamp(now.Add(-3*time.Hour))+`"}`)
	write(target, "other", "open", "")
	write(asked, "b-plan", "open", "")
	write(young, "b-plan", "open", "")
	write(closed, "b-plan", "done", `,"status_changes":[{"at":"`+stamp(now.Add(-4*time.Hour))+`","value":"done"}]`)
	write(released, "b-plan", "open", `,"waits_on":{"item":"`+closed+`","at":"`+stamp(now.Add(-5*time.Hour))+`"}`)
	write(disabled, "idle-plan", "open", "")
	write(secondOwner, "other", "open", "")
	for _, repo := range []string{"a/app", "a/lib", "b/app"} {
		gitInit(t, filepath.Join(root, repo))
	}
	ask := func(key string, age time.Duration, sessionID *string, itemIDs ...string) string {
		t.Helper()
		d := humaninput.SystemDependencies()
		d.Now = func() time.Time { return now.Add(-age) }
		q, err := humaninput.AskDraft(d, root, humaninput.QuestionDraft{
			Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion,
			PublicationKey: key, ActivityID: "backlog", ActivityTitle: "Backlog",
			ProjectID: "b", Provider: "claude", SessionID: sessionID, OriginCWD: wrapper,
			Text: "Choose the next action", Reason: "The item needs a decision.",
			AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{}, BacklogItems: itemIDs,
		})
		if err != nil {
			t.Fatal(err)
		}
		return q.QuestionID
	}
	session := "flow-test"
	oldQuestion := ask("old-card", 49*time.Hour, &session, asked, young, closed)
	youngQuestion := ask("young-card", time.Hour, &session, young)
	mixedQuestion := ask("mixed-card", 30*time.Minute, &session, asked, secondOwner)
	unlinkedQuestion := ask("unlinked-card", 50*time.Hour, &session)
	closedQuestion := ask("closed-card", 51*time.Hour, nil, closed)
	writeFlowWakeJob(t, wrapper, now, []string{loop.BacklogNotActionable, loop.BacklogNotActionable, loop.BacklogNotActionable})
	writeFlowJob(t, wrapper, loop.Job{ID: "disabled", Owner: "idle-plan", CreatedAt: created})
	t.Chdir(root)
	out, err := runBacklogFlowAtRoot(root, now, "--project", "b", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Kind     string
		Timezone json.RawMessage
		Rules    []struct{ ID string }
		Stuck    []struct {
			Item, Rule, Agent, Cause string
			Since                    *string
			Question                 *struct {
				ID    string
				Items []string
			}
		}
		Waiting []struct {
			Item     string
			Age      string
			WaitsOn  *struct{ Item string } `json:"waits_on"`
			Question *struct {
				ID, Age string
				Items   []string
			}
		}
		Burndown []struct {
			Day, Start string
			Open       int `json:"open_at_end"`
			Out        int
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("flow response: %v: %s", err, out)
	}
	t.Run("closed target releases new item", func(t *testing.T) {
		for _, row := range got.Stuck {
			if row.Item == released && row.Rule == "new_not_assessed" {
				return
			}
		}
		t.Errorf("released item missing new_not_assessed: %+v", got.Stuck)
	})
	t.Run("burndown gives local midnight", func(t *testing.T) {
		last := got.Burndown[len(got.Burndown)-1]
		if got.Timezone != nil || last.Start != "2026-12-23T00:00:00+01:00" {
			t.Errorf("timezone = %s, day start = %q", got.Timezone, last.Start)
		}
	})
	t.Run("disabled wake job", func(t *testing.T) {
		for _, row := range got.Stuck {
			if row.Item == disabled && row.Rule == "no_wake_job" && row.Cause == "wake_job_disabled" && row.Since == nil {
				return
			}
		}
		t.Errorf("missing disabled wake job cause: %+v", got.Stuck)
	})
	t.Run("loop note does not touch ready item", func(t *testing.T) {
		for _, row := range got.Stuck {
			if row.Item == ready && row.Rule == "ready_untouched" && row.Since != nil && *row.Since == assessed {
				return
			}
		}
		t.Errorf("missing ready_untouched since assessment: %+v", got.Stuck)
	})
	t.Run("one row per unanswered card", func(t *testing.T) {
		stuck, waiting := map[string]int{}, map[string]int{}
		expected := map[string][]string{oldQuestion: {asked, young}, youngQuestion: {young}, mixedQuestion: {asked, secondOwner}, unlinkedQuestion: {}, closedQuestion: {}}
		for _, row := range got.Stuck {
			if q := row.Question; q != nil {
				stuck[q.ID]++
				if row.Item != "" || !reflect.DeepEqual(q.Items, expected[q.ID]) {
					t.Errorf("stuck card %s: item=%q items=%#v", q.ID, row.Item, q.Items)
				}
			}
		}
		for _, row := range got.Waiting {
			if q := row.Question; q != nil {
				waiting[q.ID]++
				if row.Item != "" || !reflect.DeepEqual(q.Items, expected[q.ID]) {
					t.Errorf("waiting card %s: item=%q items=%#v", q.ID, row.Item, q.Items)
				}
			}
		}
		if !reflect.DeepEqual(stuck, map[string]int{oldQuestion: 1, unlinkedQuestion: 1, closedQuestion: 1}) ||
			!reflect.DeepEqual(waiting, map[string]int{oldQuestion: 1, youngQuestion: 1, mixedQuestion: 1, unlinkedQuestion: 1, closedQuestion: 1}) {
			t.Errorf("card row counts: stuck=%v waiting=%v", stuck, waiting)
		}
	})
	t.Run("waiting ages and nullable agents", func(t *testing.T) {
		var wire struct {
			Stuck []struct {
				Rule        string
				Item, Agent json.RawMessage
				Question    *struct{ ID string }
			}
			Waiting []struct {
				Item, Agent json.RawMessage
				Age         string
				Question    *struct{ ID, Age string }
			}
		}
		if err := json.Unmarshal([]byte(out), &wire); err != nil {
			t.Fatal(err)
		}
		unknownCard := false
		for _, row := range wire.Waiting {
			if row.Age == "" || row.Question != nil && (row.Age != row.Question.Age || string(row.Item) != "null") {
				t.Errorf("missing or incorrect waiting age: %+v", row)
			}
			if row.Question != nil && row.Question.ID == closedQuestion {
				unknownCard = string(row.Agent) == "null"
			}
		}
		if !unknownCard {
			t.Error("missing waiting card with null agent")
		}
		for _, row := range wire.Stuck {
			if row.Rule == "no_owner" && string(row.Agent) != "null" {
				t.Errorf("no_owner agent = %s, want null", row.Agent)
			}
			if row.Question != nil && (string(row.Item) != "null" ||
				row.Question.ID == closedQuestion && string(row.Agent) != "null") {
				t.Errorf("unexpected stuck card item=%s agent=%s", row.Item, row.Agent)
			}
		}
	})
	t.Run("unowned timeline has null agent", func(t *testing.T) {
		out, err := runBacklogFlowAtRoot(root, now, "item", unowned, "--project", "b")
		if err != nil {
			t.Fatal(err)
		}
		var timeline struct{ Agent json.RawMessage }
		if err := json.Unmarshal([]byte(out), &timeline); err != nil {
			t.Fatal(err)
		}
		if string(timeline.Agent) != "null" {
			t.Errorf("agent = %s, want null", timeline.Agent)
		}
	})
	if got.Kind != "PlyBacklogFlow@1" || len(got.Rules) != 6 || len(got.Burndown) == 0 {
		t.Fatal(out)
	}
	want := []string{
		unowned + ":no_owner", unowned + ":new_not_assessed", ready + ":ready_untouched",
		secondOwner + ":no_wake_job", target + ":no_wake_job", target + ":new_not_assessed", released + ":new_not_assessed",
		disabled + ":no_wake_job", disabled + ":new_not_assessed",
		":wake_without_work", ":owner_card_age", ":owner_card_age", ":owner_card_age",
	}
	var actual []string
	for _, row := range got.Stuck {
		actual = append(actual, row.Item+":"+row.Rule)
		if (row.Rule == "no_wake_job") != (row.Since == nil) || row.Cause == "" ||
			row.Rule == "wake_without_work" && row.Agent != "b-plan" ||
			row.Rule == "no_wake_job" && row.Item == target && row.Cause != "no_wake_job" {
			t.Fatal(row)
		}
		if row.Question != nil && row.Question.ID == unlinkedQuestion && row.Agent != "claude:flow-test" {
			t.Fatal(row)
		}
	}
	slices.Sort(want)
	slices.Sort(actual)
	if !slices.Equal(actual, want) {
		t.Fatalf("stuck = %v, want %v", actual, want)
	}
	dependencies := map[string]string{}
	for _, row := range got.Waiting {
		if row.WaitsOn != nil {
			dependencies[row.Item] = row.WaitsOn.Item
		}
	}
	if !reflect.DeepEqual(dependencies, map[string]string{awaits: target}) {
		t.Fatal(dependencies)
	}
	if left := got.Burndown[len(got.Burndown)-1]; left.Open != 10 || left.Day != now.In(time.Local).Format(time.DateOnly) {
		t.Fatalf("last burndown day: %+v", left)
	}
	filtered, err := runBacklogFlowAtRoot(root, now, "--project", "b", "--format", "json", "--agent", "b-plan")
	if err != nil {
		t.Fatal(err)
	}
	var filteredFlow struct {
		Waiting []struct {
			Question *struct {
				ID    string
				Items []string
			}
		}
		Stuck    []struct{ Agent *string }
		Burndown []struct {
			OpenAtEnd int `json:"open_at_end"`
		}
	}
	if err := json.Unmarshal([]byte(filtered), &filteredFlow); err != nil {
		t.Fatal(err)
	}
	for _, row := range filteredFlow.Stuck {
		if row.Agent == nil || *row.Agent != "b-plan" {
			t.Fatal(filtered)
		}
	}
	t.Run("agent filter includes cards that mention its open items", func(t *testing.T) {
		for _, row := range filteredFlow.Waiting {
			if q := row.Question; q != nil && q.ID == mixedQuestion && slices.Equal(q.Items, []string{asked, secondOwner}) {
				return
			}
		}
		t.Errorf("mixed-owner card %s missing from owner filter", mixedQuestion)
	})
	if last := filteredFlow.Burndown[len(filteredFlow.Burndown)-1]; last.OpenAtEnd != 6 {
		t.Fatalf("filtered burndown: %+v", last)
	}
}

func TestBacklogFlowItemReportsRecordedEventsInOrder(t *testing.T) {
	root := newAssignmentWorkspace(t)
	wrapper := filepath.Join(root, "b")
	const id = "20261220-00000001"
	now := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	writeBacklogItem(t, filepath.Join(wrapper, "data", "backlog"), id, `{"id":"`+id+`","title":"Item","text":"Work","status":"done","agent":"b-plan","created_at":"2026-12-20T15:00:00Z","assessments":[{"at":"2026-12-20T16:00:00Z","outcome":"ready","agent":"b-plan"}],"notes":[{"at":"2026-12-20T17:00:00Z","text":"note","author":"b-plan"}],"status_changes":[{"at":"2026-12-22T11:30:00Z","value":"done"},{"at":"2026-12-22T12:30:00Z","value":"open"},{"at":"2026-12-22T13:30:00Z","value":"done"}]}`)
	store := assignment.Open(filepath.Join(wrapper, "data", "assignments"))
	message, err := store.AddMessage("Work on item", "Work", []string{"b-app"}, nil, "b-plan", "other", "b:"+id)
	if err != nil {
		t.Fatal(err)
	}
	message.CreatedAt = "2026-12-21T13:00:00Z"
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wrapper, "data", "assignments", message.ID+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	const deliveredCommit = "0123456789abcdef0123456789abcdef01234567"
	dir := filepath.Join(wrapper, "data", "deliveries")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := struct {
		Kind          string `json:"kind"`
		SchemaVersion int    `json:"schema_version"`
		delivery.Record
	}{
		Kind: delivery.RecordKind, SchemaVersion: 1,
		Record: delivery.Record{ID: "delivered-epic.b-app", ProjectID: "b", RepoID: "b-app",
			EpicID: "delivered-epic", IntegratedOID: deliveredCommit, IntegratedAt: "2026-12-22T09:00:00Z",
			Status: delivery.StatusIntegrated, BacklogItems: []string{id}},
	}
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, record.ID+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	reverted := record
	reverted.ID, reverted.EpicID, reverted.Status = "reverted-epic.b-app", "reverted-epic", delivery.StatusReverted
	reverted.RevertedAt, reverted.RevertOID = new("2026-12-22T12:15:00Z"), new("123456789abcdef0123456789abcdef012345678")
	raw, err = json.Marshal(reverted)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, reverted.ID+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	writeFlowWakeJob(t, wrapper, now, []string{"owner_not_running", "owner_not_running", "owner_not_running"})
	t.Chdir(root)
	out, err := runBacklogFlowAtRoot(root, now, "item", id, "--project", "b", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Kind, Item, Agent string
		Events            []struct{ At, Type, Job, Assignment, Run, Epic, Commit string }
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("flow item: %v: %s", err, out)
	}
	if got.Kind != "PlyBacklogFlowItem@1" || got.Item != id || got.Agent != "b-plan" {
		t.Fatal(out)
	}
	t.Run("reverted delivery", func(t *testing.T) {
		for _, event := range got.Events {
			if event.Epic == reverted.EpicID && event.Type == "delivered" {
				t.Errorf("reverted delivery reported as delivered: %+v", event)
			}
			if event.Epic == reverted.EpicID && event.Type == "reverted" &&
				event.At == *reverted.RevertedAt && event.Commit == *reverted.RevertOID {
				return
			}
		}
		t.Errorf("missing revert event: %+v", got.Events)
	})
	t.Run("wake runs only while open", func(t *testing.T) {
		var runs []string
		for _, event := range got.Events {
			if event.Type == "wake" {
				runs = append(runs, event.Run)
			}
		}
		if !slices.Equal(runs, []string{"first", "third"}) {
			t.Errorf("wake runs = %v, want [first third]", runs)
		}
	})
	seen := map[string]bool{}
	var previous time.Time
	for _, event := range got.Events {
		at, err := time.Parse(time.RFC3339Nano, event.At)
		if err != nil || at.Before(previous) {
			t.Fatalf("out-of-order event %+v after %s", event, previous)
		}
		previous = at
		seen[event.Type] = true
		if event.Type == "delivered" && (event.Epic != "delivered-epic" || event.Commit != deliveredCommit || event.At != record.IntegratedAt) {
			t.Fatal(event)
		}
		if event.Type == "message" && event.Assignment != message.ID || event.Type == "wake" && (event.Job != "wake" || event.Run == "") {
			t.Fatal(event)
		}
	}
	for _, typ := range []string{"created", "assessed", "note", "phase", "wake", "message", "delivered", "done"} {
		if !seen[typ] {
			t.Fatalf("missing %s in %s", typ, out)
		}
	}
}

func TestBacklogFlowTaskIntegrationEvent(t *testing.T) {
	at := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	registry := taskwork.WorkItemRegistry{
		IntegrationIntents: []taskwork.IntegrationIntent{{ID: "intent", EpicID: "epic"}},
		IntegrationResults: []taskwork.IntegrationResult{{
			IntentID: "intent", Outcome: "exact_effect", GitChanged: new(true), RecordedAtUTC: flowTime(at),
			AfterObservation: taskwork.IntegrationObservation{OID: "commit"},
		}},
	}
	got := flowDeliveryEvents(registry, []taskwork.EpicBacklogBinding{{Epic: "epic", Period: backlog.Period{Start: at.Add(-time.Hour)}}})
	if len(got) != 1 || got[0].Type != "integrated" || got[0].Epic != "epic" || got[0].Commit != "commit" {
		t.Fatalf("task integration events: %+v", got)
	}
}

func runBacklogFlowAtRoot(root string, now time.Time, args ...string) (string, error) {
	command := newBacklogFlowCommand(backlogDirectory(func(id workspace.ProjectID) (workspace.ProjectResult, error) {
		return workspace.ShowProject(workspace.SystemDependenciesAt(root), id)
	}), func() time.Time { return now })
	command.SilenceUsage, command.SilenceErrors = true, true
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func writeFlowWakeJob(t *testing.T, wrapper string, now time.Time, codes []string) {
	t.Helper()
	loopDir := filepath.Join(wrapper, "data", "loop")
	write := func(path string, value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeFlowJob(t, wrapper, loop.Job{ID: "wake", Owner: "b-plan", Enabled: true, CreatedAt: now.Add(-48 * time.Hour)})
	for i, code := range codes {
		id := []string{"first", "second", "third"}[i]
		start := now.Add(time.Duration(i-len(codes)) * time.Hour)
		write(filepath.Join(loopDir, "runs", "wake", id+".json"), loop.Run{
			Kind: loop.RunKind, SchemaVersion: 1, ID: id, Project: "b", Job: "wake", Status: loop.Skipped, StartedAt: start, EndedAt: &start,
			Error: &loop.Error{Code: code},
		})
	}
}

func writeFlowJob(t *testing.T, wrapper string, job loop.Job) {
	t.Helper()
	job.Kind, job.SchemaVersion, job.Project, job.Type = loop.JobKind, 1, "b", loop.WakeJob
	job.Schedule, job.UpdatedAt = "0 * * * *", job.CreatedAt
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(wrapper, "data", "loop", "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, job.ID+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}
