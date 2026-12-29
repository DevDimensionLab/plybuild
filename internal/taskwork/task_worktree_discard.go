package taskwork

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// TaskWorktreeDiscardInput names one Task and the commit its branch must
// point at when it is deleted; without Apply nothing changes. Record, when
// set, stores the discard durably, and Recorded returns the commit of the
// latest discard stored for the Task, or "" without one; see
// DiscardTaskWorktree.
type TaskWorktreeDiscardInput struct {
	TaskID      TaskID
	ExpectedOID string
	Actor       string
	Apply       bool
	Record      func(TaskWorktreeDiscardResult) error
	Recorded    func() (string, error)
}

// TaskWorktreeDiscardResult reports the observed branch and each effect:
// Worktree is would_remove, removed or absent; Branch is would_delete,
// deleted or absent. State is the Task worktree_state and Lifecycle the Task
// lifecycle after the call.
type TaskWorktreeDiscardResult struct {
	Workspace   string         `json:"workspace"`
	TaskID      TaskID         `json:"task_id"`
	Locator     string         `json:"locator"`
	Ref         string         `json:"ref"`
	OID         string         `json:"oid,omitempty"`
	ExpectedOID string         `json:"expected_oid"`
	Applied     bool           `json:"applied"`
	Worktree    string         `json:"worktree"`
	Branch      string         `json:"branch"`
	State       WorkItemState  `json:"state"`
	Lifecycle   LifecycleState `json:"lifecycle"`
}

// DiscardTaskWorktree removes an abandoned Task's clean worktree and deletes
// its branch while it points at the expected commit, whether or not the Epic
// contains it. Commits only on the branch are lost; ExpectedOID names the
// last one.
//
// One hold of the Project work lock covers the whole discard: the check,
// then archiving the Task, then Record, then the Git effects, then marking
// the binding retired. An error stops it at that step, and a rerun finishes
// what is left; Record is called again and must accept a discard it already
// stored. When the branch is already gone, Git cannot confirm ExpectedOID, so
// the rerun must name the commit Recorded returns. A binding already retired
// is left as it is: nothing is archived or recorded.
func DiscardTaskWorktree(d Dependencies, input TaskWorktreeDiscardInput) (TaskWorktreeDiscardResult, error) {
	if _, err := ParseTaskID(string(input.TaskID)); err != nil {
		return TaskWorktreeDiscardResult{}, err
	}
	if !validOIDText(input.ExpectedOID) || input.Actor == "" {
		return TaskWorktreeDiscardResult{}, workspace.WorkError(workspace.ErrorWorkInvalidArguments, "a full expected commit OID and an actor are required", nil)
	}
	archive := WorkItemLifecycleInput{SubjectKind: "task", SubjectID: string(input.TaskID), State: LifecycleArchived, ActorClaim: input.Actor}
	if err := archive.Validate(); err != nil {
		return TaskWorktreeDiscardResult{}, err
	}
	if err := requireWorkMutationDependencies(d); err != nil {
		return TaskWorktreeDiscardResult{}, err
	}
	if d.WorkClock == nil {
		return TaskWorktreeDiscardResult{}, workspace.WorkError(workspace.ErrorWorkIO, "clock dependency is required", nil)
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return TaskWorktreeDiscardResult{}, err
	}
	result := TaskWorktreeDiscardResult{Workspace: root, TaskID: input.TaskID, ExpectedOID: input.ExpectedOID}
	err = withTaskWork(d, root, input.TaskID, func(projects workspace.ProjectSnapshot, work workspace.ProjectWork, session WorkItemStoreSession) error {
		return discardTaskWorktreeLocked(d, projects, work, session, input, archive, &result)
	})
	if err != nil {
		return TaskWorktreeDiscardResult{}, mapMutationError(err)
	}
	return result, nil
}

// discardTaskWorktreeLocked checks the discard and, with Apply, archives the
// Task, records the discard and removes the worktree and branch, all under
// the work lock its caller holds.
func discardTaskWorktreeLocked(d Dependencies, projects workspace.ProjectSnapshot, work workspace.ProjectWork, session WorkItemStoreSession, input TaskWorktreeDiscardInput, archive WorkItemLifecycleInput, result *TaskWorktreeDiscardResult) error {
	registry, err := session.Snapshot()
	if err != nil {
		return err
	}
	remove := func(apply bool) error {
		removal, err := removeTaskWorktreeLocked(d, projects, session, registry, input.TaskID, apply, func(_ TaskRecord, _ workspace.RepoRecord, ref GitRefObservation) error {
			if ref.Exists && ref.OID != input.ExpectedOID {
				return workspace.WorkError(workspace.ErrorWorkRefConflict, fmt.Sprintf("Task branch %s is at %s, not the expected %s", ref.Ref, ref.OID, input.ExpectedOID), nil)
			}
			if ref.Exists || input.Recorded == nil {
				return nil
			}
			recorded, err := input.Recorded()
			if err != nil {
				return err
			}
			if recorded != "" && recorded != input.ExpectedOID {
				return workspace.WorkError(workspace.ErrorWorkRefConflict, fmt.Sprintf("Task branch %s is gone and its discard is recorded at %s, not the expected %s", ref.Ref, recorded, input.ExpectedOID), nil)
			}
			return nil
		})
		if err != nil {
			return err
		}
		result.Locator, result.Ref, result.OID = removal.Locator, removal.Ref, removal.OID
		result.Worktree, result.Branch, result.Applied, result.State = removal.Worktree, removal.Branch, removal.Applied, removal.State
		return nil
	}
	if err = remove(false); err != nil {
		return err
	}
	lifecycle, err := readWorkItemLifecycle(work)
	if err != nil {
		return err
	}
	result.Lifecycle = lifecycle.State(archive.SubjectKind, archive.SubjectID)
	if !input.Apply || result.State == WorkItemRetired {
		return nil
	}
	if result.Lifecycle != LifecycleArchived {
		var archived WorkItemLifecycleMutation
		if err = publishLifecycle(d, work, archive, workspaceMetadataPublisher{}, &archived, func() error {
			return publishPendingTaskRemoval(d, session, registry, input.Actor, "ply workspace task worktree discard",
				func(id TaskID) bool { return id == input.TaskID })
		}); err != nil {
			return err
		}
		result.Lifecycle = archived.Lifecycle
		registry, err = session.Snapshot()
		if err != nil {
			return err
		}
	}
	if input.Record != nil {
		if err = input.Record(*result); err != nil {
			return err
		}
	}
	return remove(true)
}
