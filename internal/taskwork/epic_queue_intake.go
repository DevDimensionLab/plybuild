package taskwork

import (
	"errors"
	"fmt"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type EpicQueueIntake struct {
	Agent string
	// Waiting reads the backlog items a question to the owner waits on.
	Waiting func(workspace.ProjectWork) (map[string]bool, error)
}

func CreateEpicFromQueue(d Dependencies, in EpicCreateInput, intake EpicQueueIntake) (EpicCreateResult, error) {
	if len(in.BacklogItems) != 1 || intake.Agent == "" || backlog.ValidateAgent(intake.Agent) != nil || intake.Waiting == nil {
		return EpicCreateResult{Kind: "WorkspaceEpicCreate@1", Effects: EpicCreateEffects{Worktree: "not_attempted"}},
			workspace.WorkInvalidArguments("an Epic from the queue names exactly one backlog item and the agent that takes it")
	}
	return createEpic(d, in, &intake)
}

// idleCreation observes Git now: an unfinished creation that has made nothing holds nothing.
func idleCreation(d Dependencies, projects workspace.ProjectSnapshot, op EpicCreateOperation) bool {
	if op.State != "pending" {
		return false
	}
	_, repo, err := projectAndRepo(projects, op.Request.ProjectID, op.Request.RepoID)
	if err != nil {
		return false
	}
	class, observation := observeEpicCreate(d, repo, op)
	return class == "no_effect" || epicCreateParentMoved(observation)
}

func withoutCreations(r WorkItemRegistry, epics []EpicID) WorkItemRegistry {
	if len(epics) != 0 {
		r.EpicCreateOperations = slices.DeleteFunc(slices.Clone(r.EpicCreateOperations), func(op EpicCreateOperation) bool {
			return slices.Contains(epics, op.Request.EpicID)
		})
	}
	return r
}

// onlyFor reports that the unfinished creation is for item and nothing else.
func onlyFor(op EpicCreateOperation, item string) bool {
	return op.State == "pending" && len(op.Request.BacklogItems) == 1 && op.Request.BacklogItems[0] == item
}

// takenOver allows an unfinished creation to leave the registry only where
// another creation is for the one backlog item it names.
func takenOver(removed EpicCreateOperation, next WorkItemRegistry) bool {
	return slices.ContainsFunc(next.EpicCreateOperations, func(op EpicCreateOperation) bool {
		return op.Request.ProjectID == removed.Request.ProjectID && len(op.Request.BacklogItems) == 1 && onlyFor(removed, op.Request.BacklogItems[0])
	})
}

func queueConflict(format string, args ...any) error {
	return workspace.WorkError(workspace.ErrorWorkBacklogQueueConflict, fmt.Sprintf(format, args...), nil)
}

// taken gives the items in work and the idle creations for the item alone,
// which the start takes over, and refuses when another Epic has the item.
func (q *EpicQueueIntake) taken(d Dependencies, projects workspace.ProjectSnapshot, project workspace.ProjectRecord, work workspace.ProjectWork, r WorkItemRegistry, in EpicCreateInput) (map[string]bool, []EpicID, error) {
	item := in.BacklogItems[0]
	var idle []EpicID
	for _, op := range r.EpicCreateOperations {
		if op.Request.EpicID == in.EpicID || op.Request.ProjectID != project.ID || !op.InProgress() || !slices.Contains(op.Request.BacklogItems, item) {
			continue
		}
		if !idleCreation(d, projects, op) {
			return nil, nil, queueConflict("the unfinished creation of Epic %s has backlog item %s; inspect `ply workspace epic show %s --format json`", op.Request.EpicID, item, op.Request.EpicID)
		}
		if onlyFor(op, item) {
			idle = append(idle, op.Request.EpicID)
		}
	}
	lifecycle, err := readWorkItemLifecycle(work)
	if err != nil {
		return nil, nil, err
	}
	inWork := map[string]bool{}
	for _, other := range r.Epics {
		if other.ProjectID != project.ID || lifecycle.Epic(other.ID) != LifecycleActive {
			continue
		}
		if other.ID != in.EpicID && slices.Contains(other.BacklogItems, item) {
			return nil, nil, queueConflict("backlog item %s is in work in Epic %s", item, other.ID)
		}
		for _, id := range other.BacklogItems {
			inWork[id] = true
		}
	}
	return inWork, idle, nil
}

// hold keeps the backlog lock until release is called, and gives the idle
// creations the start takes over.
func (q *EpicQueueIntake) hold(d Dependencies, projects workspace.ProjectSnapshot, project workspace.ProjectRecord, root string, r WorkItemRegistry, in EpicCreateInput) (func(), []EpicID, error) {
	none := func() {}
	if q == nil {
		return none, nil, nil
	}
	work, err := workspace.DefinedProjectWork(root, project.ID)
	if err != nil {
		return none, nil, err
	}
	inWork, idle, err := q.taken(d, projects, project, work, r, in)
	if err != nil {
		return none, nil, err
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		return none, nil, workspace.WorkError(workspace.ErrorWorkIO, "the backlog of project "+string(project.ID)+" cannot be resolved", err)
	}
	others := func(id string) (backlog.Store, error) {
		other, found := snapshotProject(projects, workspace.ProjectID(id))
		if !found {
			return backlog.Store{}, workspace.WorkError(workspace.ErrorWorkProjectConflict, "project "+id+" is not registered", nil)
		}
		dir, err := other.Data().Backlog()
		return backlog.Open(dir), err
	}
	queue, release, err := backlog.Open(dir).WithProjects(others).HoldQueue(func() (map[string]bool, map[string]bool, error) {
		waiting, err := q.Waiting(work)
		if err != nil {
			err = workspace.WorkError(workspace.ErrorWorkIO, "the questions of project "+string(project.ID)+" cannot be read", err)
		}
		return waiting, inWork, err
	})
	if _, unread := errors.AsType[*backlog.Error](err); unread {
		return none, nil, workspace.WorkError(workspace.ErrorWorkIO, "the queue of project "+string(project.ID)+" cannot be read", err)
	}
	if err != nil {
		return none, nil, err
	}
	item := in.BacklogItems[0]
	next, found := queue.Next(q.Agent)
	file, uncertain := queue.Uncertain(q.Agent)
	switch {
	case uncertain:
		err = workspace.WorkError(workspace.ErrorWorkIO, "backlog file "+file.File+" of project "+string(project.ID)+" cannot be read: "+file.Error, nil)
	case queue.Startable(q.Agent, item):
		return release, idle, nil
	case queue.Full(q.Agent):
		err = queueConflict("agent %s has %d backlog items of the queue of project %s in work, the most it can have, so backlog item %s cannot start; read `ply backlog queue list --project %s --format json`", q.Agent, backlog.QueueItemsInWork, project.ID, item, project.ID)
	case !found:
		err = queueConflict("agent %s has no backlog item to start in the queue of project %s; read `ply backlog queue list --project %s --format json`", q.Agent, project.ID, project.ID)
	default:
		err = queueConflict("backlog item %s is not an item agent %s can start in the queue of project %s; the next is %s", item, q.Agent, project.ID, next)
	}
	release()
	return none, nil, err
}
