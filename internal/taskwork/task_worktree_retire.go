package taskwork

import (
	"fmt"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// TaskWorktreeRetireInput selects one Task; without Apply nothing changes.
type TaskWorktreeRetireInput struct {
	TaskID TaskID
	Apply  bool
}

// TaskWorktreeRetireResult reports the observed Git state and each effect:
// Worktree is would_remove, removed or absent; Branch is would_delete,
// deleted or absent. State is the Task worktree_state after the call.
type TaskWorktreeRetireResult struct {
	Workspace string        `json:"workspace"`
	TaskID    TaskID        `json:"task_id"`
	Locator   string        `json:"locator"`
	Ref       string        `json:"ref"`
	OID       string        `json:"oid,omitempty"`
	EpicRef   string        `json:"epic_ref"`
	EpicOID   string        `json:"epic_oid"`
	Applied   bool          `json:"applied"`
	Worktree  string        `json:"worktree"`
	Branch    string        `json:"branch"`
	State     WorkItemState `json:"state"`
}

// RetireTaskWorktree removes a delivered Task's clean worktree and its branch
// once the branch commit is contained in the Epic ref, then marks the binding
// retired. Effects already present are accepted, so a rerun after an
// interruption finishes the remaining steps.
func RetireTaskWorktree(d Dependencies, input TaskWorktreeRetireInput) (TaskWorktreeRetireResult, error) {
	if _, err := ParseTaskID(string(input.TaskID)); err != nil {
		return TaskWorktreeRetireResult{}, err
	}
	if err := requireWorkMutationDependencies(d); err != nil {
		return TaskWorktreeRetireResult{}, err
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return TaskWorktreeRetireResult{}, err
	}
	result := TaskWorktreeRetireResult{Workspace: root, TaskID: input.TaskID}
	err = withTaskWork(d, root, input.TaskID, func(projects workspace.ProjectSnapshot, work workspace.ProjectWork, session WorkItemStoreSession) error {
		registry, err := session.Snapshot()
		if err != nil {
			return err
		}
		return retireTaskWorktreeLocked(d, projects, session, registry, input, &result)
	})
	if err != nil {
		return TaskWorktreeRetireResult{}, mapMutationError(err)
	}
	return result, nil
}

// retireTaskWorktreeLocked removes the Task worktree once the Epic ref
// contains its branch commit.
func retireTaskWorktreeLocked(d Dependencies, projects workspace.ProjectSnapshot, session WorkItemStoreSession, registry WorkItemRegistry, input TaskWorktreeRetireInput, result *TaskWorktreeRetireResult) error {
	removal, err := removeTaskWorktreeLocked(d, projects, session, registry, input.TaskID, input.Apply, func(task TaskRecord, repo workspace.RepoRecord, ref GitRefObservation) error {
		epic, _ := findEpic(registry, task.ParentEpicID)
		if epic == nil {
			return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s is not registered", task.ParentEpicID), nil)
		}
		binding, _ := findEpicRepo(*epic, task.RepoID)
		if binding == nil {
			return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s has no binding for repository %s", epic.ID, task.RepoID), nil)
		}
		epicRef, err := d.WorkGit.ObserveRef(repo, binding.Worktree.Ref)
		if err != nil {
			return err
		}
		if !epicRef.Exists {
			return workspace.WorkError(workspace.ErrorWorkParentStale, fmt.Sprintf("Epic ref %s does not exist", binding.Worktree.Ref), nil)
		}
		result.EpicRef, result.EpicOID = binding.Worktree.Ref, epicRef.OID
		if !ref.Exists {
			return nil
		}
		contained, err := d.WorkGit.IsAncestor(repo, ref.OID, epicRef.OID)
		if err != nil {
			return err
		}
		if !contained {
			return workspace.WorkError(workspace.ErrorWorkRefConflict, fmt.Sprintf("Task branch %s at %s is not contained in Epic ref %s; integrate it before retiring", ref.Ref, ref.OID, binding.Worktree.Ref), nil)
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

// taskWorktreeRemoval is what removeTaskWorktreeLocked observed and did for
// one Task. State is the Task worktree_state after the call.
type taskWorktreeRemoval struct {
	Locator, Ref, OID, Worktree, Branch string
	Applied                             bool
	State                               WorkItemState
}

// taskWorktreeRemovalGuard decides, before any effect, whether the observed
// Task branch may be removed.
type taskWorktreeRemovalGuard func(task TaskRecord, repo workspace.RepoRecord, ref GitRefObservation) error

// removeTaskWorktreeLocked is the shared core of retire and discard: it finds
// the binding, refuses a worktree that worktreeRemovable does not accept,
// runs guard, and with apply removes the worktree, deletes the branch and
// records the binding as retired. A binding already retired is reported as
// absent.
func removeTaskWorktreeLocked(d Dependencies, projects workspace.ProjectSnapshot, session WorkItemStoreSession, registry WorkItemRegistry, id TaskID, apply bool, guard taskWorktreeRemovalGuard) (taskWorktreeRemoval, error) {
	task, index := findTask(registry, id)
	if task == nil {
		return taskWorktreeRemoval{}, workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Task %s is not registered", id), nil)
	}
	if task.Worktree == nil || (task.WorktreeState != WorkItemReady && task.WorktreeState != WorkItemRetired) {
		return taskWorktreeRemoval{}, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("Task %s has no ready worktree binding (state %s)", task.ID, task.WorktreeState), nil)
	}
	w := task.Worktree
	result := taskWorktreeRemoval{Locator: w.Locator, Ref: w.Ref, State: task.WorktreeState}
	if task.WorktreeState == WorkItemRetired {
		result.Worktree, result.Branch = "absent", "absent"
		return result, nil
	}
	_, repo, err := projectAndRepo(projects, task.ProjectID, task.RepoID)
	if err != nil {
		return taskWorktreeRemoval{}, err
	}
	ref, err := d.WorkGit.ObserveRef(repo, w.Ref)
	if err != nil {
		return taskWorktreeRemoval{}, err
	}
	if ref.Exists {
		result.OID = ref.OID
	}
	worktreePresent, err := worktreeRemovable(d, "Task", repo, w.Locator, w.Ref, ref)
	if err != nil {
		return taskWorktreeRemoval{}, err
	}
	if err = guard(*task, repo, ref); err != nil {
		return taskWorktreeRemoval{}, err
	}
	result.Worktree, result.Branch = effectLabel(worktreePresent, "would_remove"), effectLabel(ref.Exists, "would_delete")
	if !apply {
		return result, nil
	}
	const operation = "ply workspace task worktree"
	if _, err := removePendingTasks(d, &registry, operation, operation, func(queued TaskID) bool { return queued == id }); err != nil {
		return taskWorktreeRemoval{}, err
	}
	if result.Worktree, result.Branch, err = removeWorktreeAndBranch(d, projects.Projects, repo, w.Locator, worktreePresent, ref); err != nil {
		return taskWorktreeRemoval{}, err
	}
	registry.Tasks[index].WorktreeState = WorkItemRetired
	if err := session.Publish(registry); err != nil {
		return taskWorktreeRemoval{}, err
	}
	result.Applied, result.State = true, WorkItemRetired
	return result, nil
}

func effectLabel(present bool, planned string) string {
	if present {
		return planned
	}
	return "absent"
}
