package engagement

import (
	"reflect"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

type folders map[string]taskwork.ActiveEpic

func (f folders) Epic(dir string) (taskwork.ActiveEpic, bool) {
	epic, ok := f[dir]
	return epic, ok
}

func at(hour int) time.Time { return time.Date(2026, 12, 31, hour, 0, 0, 0, time.UTC) }

func agent(name, role, cwd, foreground string, registered int) agentregister.Agent {
	return agentregister.Agent{
		Record:   agentregister.Record{Actor: "claude:" + name, Name: name, Role: role, Cwd: cwd, RegisteredAt: at(registered).Format(time.RFC3339Nano)},
		Observed: agentregister.Observed{ForegroundCwd: foreground},
	}
}

func held(holder string, takenAt int, refs ...string) assignment.ViewItem {
	return assignment.ViewItem{Summary: assignment.Summary{Refs: refs}, State: assignment.StateTaken, Actor: "claude:" + holder, TakenAt: at(takenAt).Format(time.RFC3339)}
}

func TestEngagementsAreTheWorkOfLiveAgentsFromAssignmentsAndWorkingCopies(t *testing.T) {
	gone := agent("gone", "delegate", "/epic", "", 1)
	gone.Deviations = []string{agentregister.DeviationGone}
	done := agent("done", "delegate", "/epic", "", 1)
	done.Status = &agentregister.Status{Item: agentstatus.Item{State: agentstatus.StateDone}}
	working := agent("working", "planner", "/plan", "", 2)
	working.Status = &agentregister.Status{Item: agentstatus.Item{State: agentstatus.StateWorking}}
	message := held("working", 5, "message")
	message.To, message.From = "working", "owner"
	available := held("working", 5, "available")
	available.State = assignment.StateAvailable
	finished := held("working", 5, "finished")
	finished.State = assignment.StateDone
	facts := Facts{
		Project: "ply",
		Agents: []agentregister.Agent{
			agent("developer", "developer", "/elsewhere", "/epic", 3),
			agent("reviewer", "reviewer", "/epic", "", 4),
			agent("moved", "developer", "/epic", "/elsewhere", 1),
			gone, done, working,
		},
		Assignments: []assignment.ViewItem{
			held("working", 6, "20991231-00000000", "plan", "ply:qualified", "plan", "elsewhere:foreign", "unknown"),
			held("reviewer", 7, "plan"),
			held("gone", 5, "gone"), held("done", 5, "done"), held("absent", 5, "absent"), held("working", 5, "closed"),
			message, available, finished,
		},
		Folders: folders{"/epic": {ID: "epic", BacklogItems: []string{"first", "closed", "second"}}},
		Items: map[string]bool{"first": true, "second": true, "plan": true, "qualified": true, "foreign": true, "gone": true, "done": true, "absent": true,
			"message": true, "available": true, "finished": true},
	}
	want := []Engagement{
		{Agent: "developer", Actor: "claude:developer", Role: "developer", Item: "first", Start: at(3), Source: SourceWorkingCopy},
		{Agent: "reviewer", Actor: "claude:reviewer", Role: "reviewer", Item: "first", Start: at(4), Source: SourceWorkingCopy},
		{Agent: "reviewer", Actor: "claude:reviewer", Role: "reviewer", Item: "plan", Start: at(7), Source: SourceAssignment},
		{Agent: "working", Actor: "claude:working", Role: "planner", Item: "plan", Start: at(6), Source: SourceAssignment},
		{Agent: "working", Actor: "claude:working", Role: "planner", Item: "qualified", Start: at(6), Source: SourceAssignment},
		{Agent: "developer", Actor: "claude:developer", Role: "developer", Item: "second", Start: at(3), Source: SourceWorkingCopy},
		{Agent: "reviewer", Actor: "claude:reviewer", Role: "reviewer", Item: "second", Start: at(4), Source: SourceWorkingCopy},
	}
	if got := List(facts); !reflect.DeepEqual(got, want) {
		t.Errorf("engagements\n got %+v\nwant %+v", got, want)
	}
}

func TestEngagementsWithoutReadableAssignmentsComeFromWorkingCopies(t *testing.T) {
	facts := Facts{
		Project: "ply",
		Agents:  []agentregister.Agent{agent("developer", "developer", "/epic", "", 3)},
		Folders: folders{"/epic": {ID: "epic", BacklogItems: []string{"first"}}},
		Items:   map[string]bool{"first": true},
	}
	want := []Engagement{{Agent: "developer", Actor: "claude:developer", Role: "developer", Item: "first", Start: at(3), Source: SourceWorkingCopy}}
	if got := List(facts); !reflect.DeepEqual(got, want) {
		t.Errorf("engagements %+v, want %+v", got, want)
	}
}

func TestEngagementStartWithoutAReadableTimeIsZero(t *testing.T) {
	developer := agent("developer", "developer", "/epic", "", 3)
	developer.RegisteredAt = ""
	taken := held("developer", 5, "first")
	taken.TakenAt = "yesterday"
	got := List(Facts{Project: "ply", Agents: []agentregister.Agent{developer}, Assignments: []assignment.ViewItem{taken},
		Folders: folders{"/epic": {ID: "epic", BacklogItems: []string{"first"}}}, Items: map[string]bool{"first": true}})
	if len(got) != 2 || !got[0].Start.IsZero() || !got[1].Start.IsZero() {
		t.Errorf("engagements %+v, want two with a zero start", got)
	}
}

func TestAMessageFromTheHoldersOwnWakeJobIsWorkOnItsItems(t *testing.T) {
	planner := agent("ply-plan", "planner", "/plan", "", 1)
	wake := func(from string, refs ...string) assignment.ViewItem {
		message := held("ply-plan", 5, refs...)
		message.To, message.From = "ply-plan", from
		return message
	}
	facts := Facts{
		Project: "ply",
		Agents:  []agentregister.Agent{planner},
		Assignments: []assignment.ViewItem{
			wake("loop:wake", "loop:ply/wake", "loop-run:r1", "own"),
			wake("loop:other", "loop:ply/other", "loop-run:r2", "others"),
			wake("loop:wake", "loop:ply/missing", "loop-run:r3", "missing"),
			wake("loop:wake", "loop:ply/ply", "loop-run:r4", "model"),
		},
		WakeJobs: map[string]string{"loop:ply/wake": "ply-plan", "loop:ply/other": "other-plan"},
		Folders:  folders{},
		Items:    map[string]bool{"own": true, "others": true, "missing": true, "model": true},
	}
	want := []Engagement{{Agent: "ply-plan", Actor: "claude:ply-plan", Role: "planner", Item: "own", Start: at(5), Source: SourceAssignment}}
	if got := List(facts); !reflect.DeepEqual(got, want) {
		t.Errorf("engagements %+v, want %+v", got, want)
	}
}
