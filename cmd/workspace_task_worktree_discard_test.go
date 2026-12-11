package cmd

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

const discardTestOID = "54f3631cbea789f25a4134945c7ca16d343139df"

type discardCommandRun struct {
	inputs  []taskwork.TaskWorktreeDiscardInput
	records []taskjournal.PlyAction
	actors  []string
}

func (r *discardCommandRun) services() workspaceTaskServices {
	return workspaceTaskServices{discardWorktree: func(input taskwork.TaskWorktreeDiscardInput) (taskwork.TaskWorktreeDiscardResult, error) {
		r.inputs = append(r.inputs, input)
		result := taskwork.TaskWorktreeDiscardResult{TaskID: input.TaskID, Locator: "/w/task", Ref: "refs/heads/task", OID: discardTestOID, ExpectedOID: input.ExpectedOID, Worktree: "would_remove", Branch: "would_delete", State: taskwork.WorkItemReady, Lifecycle: taskwork.LifecycleActive}
		if input.Apply {
			// As DiscardTaskWorktree does: the record comes before the Git effect.
			result.Lifecycle = taskwork.LifecycleArchived
			if err := input.Record(result); err != nil {
				return taskwork.TaskWorktreeDiscardResult{}, err
			}
			result.Applied, result.Worktree, result.Branch, result.State = true, "removed", "deleted", taskwork.WorkItemRetired
		}
		return result, nil
	}, record: func(task, actor, done string, records ...taskjournal.PlyAction) error {
		r.actors = append(r.actors, task+"/"+actor)
		r.records = append(r.records, records...)
		return nil
	}}
}

func (r *discardCommandRun) execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	c := newWorkspaceTaskCommandWithServices(r.services())
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SetArgs(append([]string{"worktree", "discard"}, args...))
	err := c.Execute()
	return out.String(), err
}

func TestTaskWorktreeDiscardChecksWithoutRecording(t *testing.T) {
	var r discardCommandRun
	out, err := r.execute(t, "task", "--expected-oid", discardTestOID)
	if err != nil || !strings.Contains(out, "worktree /w/task: would_remove") || !strings.Contains(out, "Branch refs/heads/task at "+discardTestOID+": would_delete") || !strings.Contains(out, "Lifecycle: active") {
		t.Fatalf("check %q %v", out, err)
	}
	if len(r.inputs) != 1 || r.inputs[0].Apply || r.inputs[0].TaskID != "task" || r.inputs[0].ExpectedOID != discardTestOID || len(r.records) != 0 {
		t.Fatalf("inputs %+v records %+v", r.inputs, r.records)
	}
}

func TestTaskWorktreeDiscardAppliesRendersJSONAndRecordsTheDiscard(t *testing.T) {
	var r discardCommandRun
	out, err := r.execute(t, "task", "--expected-oid", discardTestOID, "--actor", "planner-a", "--apply", "--format", "json")
	if err != nil || !strings.Contains(out, `"kind": "WorkspaceTaskWorktreeDiscard@1"`) || !strings.Contains(out, `"expected_oid": "`+discardTestOID+`"`) || !strings.Contains(out, `"lifecycle": "archived"`) || strings.Contains(out, "epic_") {
		t.Fatalf("apply %q %v", out, err)
	}
	if len(r.inputs) != 1 || !r.inputs[0].Apply || r.inputs[0].Actor != "planner-a" {
		t.Fatalf("inputs %+v", r.inputs)
	}
	if len(r.records) != 1 || r.actors[0] != "task/planner-a" {
		t.Fatalf("records %+v by %v", r.records, r.actors)
	}
	record := r.records[0]
	// The references are the same on every run, so that the journal keeps
	// one record of a discard that is run again.
	want := map[string]string{"expected_oid": discardTestOID, "ref": "refs/heads/task", "locator": "/w/task"}
	if record.Operation != "worktree_discard" || !reflect.DeepEqual(record.Refs, want) {
		t.Fatalf("record %+v", record)
	}
}

func TestTaskWorktreeDiscardRequiresExpectedOID(t *testing.T) {
	var r discardCommandRun
	if _, err := r.execute(t, "task", "--apply"); err == nil || !strings.Contains(err.Error(), "expected-oid") || len(r.inputs) != 0 {
		t.Fatalf("missing --expected-oid: %v, inputs %+v", err, r.inputs)
	}
}

// A journal that cannot be written stops the discard: the command reports
// the error and no result.
func TestTaskWorktreeDiscardStopsWhenTheRecordFails(t *testing.T) {
	var r discardCommandRun
	services := r.services()
	services.record = func(string, string, string, ...taskjournal.PlyAction) error {
		return errors.New("journal is read-only")
	}
	c := newWorkspaceTaskCommandWithServices(services)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SetArgs([]string{"worktree", "discard", "task", "--expected-oid", discardTestOID, "--apply"})
	if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "journal is read-only") || strings.Contains(out.String(), "/w/task") {
		t.Fatalf("failed record gave %v and output %q", err, out.String())
	}
}

// With the branch gone, a rerun is checked against the commit the journal
// records for the Task.
func TestTaskWorktreeDiscardPassesTheRecordedCommit(t *testing.T) {
	var asked []string
	services := workspaceTaskServices{discardWorktree: func(input taskwork.TaskWorktreeDiscardInput) (taskwork.TaskWorktreeDiscardResult, error) {
		recorded, err := input.Recorded()
		return taskwork.TaskWorktreeDiscardResult{TaskID: input.TaskID, OID: recorded}, err
	}, recordedDiscard: func(task string) (string, error) {
		asked = append(asked, task)
		return discardTestOID, nil
	}}
	c := newWorkspaceTaskCommandWithServices(services)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SetArgs([]string{"worktree", "discard", "task", "--expected-oid", discardTestOID, "--format", "json"})
	if err := c.Execute(); err != nil || len(asked) != 1 || asked[0] != "task" || !strings.Contains(out.String(), `"oid": "`+discardTestOID+`"`) {
		t.Fatalf("recorded commit not passed: %v, asked %v, output %q", err, asked, out.String())
	}
}
