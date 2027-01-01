package agentretire

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type projectAssignments map[string]assignment.ViewItem

func readProjectAssignments(project workspace.ProjectRecord) (projectAssignments, error) {
	dir, err := project.Data().Assignments()
	if err != nil {
		return nil, err
	}
	view, err := assignment.Open(dir).ListAll(assignment.Filter{})
	if err != nil {
		return nil, err
	}
	if len(view.Invalid) != 0 {
		return nil, fmt.Errorf("%s: %s", view.Invalid[0].File, view.Invalid[0].Error)
	}
	items := make(projectAssignments, len(view.Items))
	for _, item := range view.Items {
		items[item.ID] = item
	}
	return items, nil
}

// StartingAssignmentDone reports whether every Assignment in project that
// started the agent r is done, and there is at least one.
func StartingAssignmentDone(project workspace.ProjectRecord, r agentregister.Record) (bool, error) {
	view, err := readProjectAssignments(project)
	if err != nil {
		return false, err
	}
	return view.startingAssignment(r) == assignment.StateDone, nil
}

func (v projectAssignments) startingAssignment(r agentregister.Record) assignment.State {
	var state assignment.State
	for _, item := range v {
		if item.StartedAgent != nil && item.StartedAgent.Actor == r.Actor && item.StartedAgent.Project == r.Project {
			state = item.State
			if state != assignment.StateDone {
				break
			}
		}
	}
	return state
}

func (v projectAssignments) hasOpenMessage(name string) bool {
	for _, item := range v {
		if item.To == name && item.State != assignment.StateDone {
			return true
		}
	}
	return false
}
