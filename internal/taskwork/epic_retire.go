package taskwork

import (
	"errors"
	"fmt"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"io/fs"
)

// EpicRetireInput names one repository binding of an integrated Epic and the
// target ref, such as refs/heads/main, that must contain its branch.
type EpicRetireInput struct {
	EpicID    EpicID
	RepoID    workspace.RepoID
	TargetRef string
	Actor     string
	Apply     bool
}

// EpicRetireResult reports the observed refs and each effect: Worktree is
// would_remove, removed or absent; Branch is would_delete, deleted or absent;
// Lifecycle is the Epic lifecycle after the call.
type EpicRetireResult struct {
	Workspace string           `json:"workspace"`
	EpicID    EpicID           `json:"epic_id"`
	RepoID    workspace.RepoID `json:"repo_id"`
	Locator   string           `json:"locator"`
	Ref       string           `json:"ref"`
	OID       string           `json:"oid,omitempty"`
	TargetRef string           `json:"target_ref"`
	TargetOID string           `json:"target_oid"`
	Applied   bool             `json:"applied"`
	Worktree  string           `json:"worktree"`
	Branch    string           `json:"branch"`
	Lifecycle LifecycleState   `json:"lifecycle"`
}

// RetireEpic removes an integrated Epic's clean worktree and its branch once
// the target ref contains the branch commit or its recorded squash, and no
// Task of the Epic still has a worktree. It archives the Epic before any Git effect. The
// registry keeps the binding as history. A rerun finishes what an
// interrupted run left.
func RetireEpic(d Dependencies, input EpicRetireInput) (EpicRetireResult, error) {
	if _, err := ParseEpicID(string(input.EpicID)); err != nil {
		return EpicRetireResult{}, err
	}
	if input.TargetRef == "" || input.Actor == "" {
		return EpicRetireResult{}, workspace.WorkError(workspace.ErrorWorkInvalidArguments, "target ref and actor are required", nil)
	}
	if err := requireWorkMutationDependencies(d); err != nil {
		return EpicRetireResult{}, err
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return EpicRetireResult{}, err
	}
	run := func(apply bool) (EpicRetireResult, error) {
		result := EpicRetireResult{Workspace: root, EpicID: input.EpicID, RepoID: input.RepoID, TargetRef: input.TargetRef}
		step := input
		step.Apply = apply
		err := withEpicWork(d, root, input.EpicID, func(projects workspace.ProjectSnapshot, work workspace.ProjectWork, session WorkItemStoreSession) error {
			registry, err := session.Snapshot()
			if err != nil {
				return err
			}
			return retireEpicLocked(d, projects, registry, step, &result)
		})
		if err != nil {
			return EpicRetireResult{}, mapMutationError(err)
		}
		lifecycle, err := ShowWorkItemLifecycle(d, "epic", string(input.EpicID))
		if err != nil {
			return result, err
		}
		result.Lifecycle = lifecycle.Lifecycle
		return result, nil
	}
	result, err := run(false)
	if err != nil || !input.Apply {
		return result, err
	}
	if result.Lifecycle != LifecycleArchived {
		if _, err = SetWorkItemLifecycle(d, WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: string(input.EpicID), State: LifecycleArchived, ActorClaim: input.Actor}); err != nil {
			return result, err
		}
	}
	return run(true)
}

// epicWorktreeRemovable reports whether the Epic worktree is present, and
// refuses one that no longer has its branch checked out or is not clean. A
// branch checked out anywhere but the registered path, such as after
// `git worktree move`, is refused even when that path is gone.
func epicWorktreeRemovable(d Dependencies, w EpicWorktreeBinding, ref GitRefObservation) (bool, error) {
	if ref.Exists && ref.CheckedOutAt != "" && ref.CheckedOutAt != w.Locator {
		return false, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("Epic branch %s is checked out at %s, not at its registered worktree %s", w.Ref, ref.CheckedOutAt, w.Locator), nil)
	}
	if _, err := d.Files.Lstat(w.Locator); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, workspace.WorkError(workspace.ErrorWorkPathConflict, fmt.Sprintf("cannot inspect Epic worktree %s", w.Locator), err)
	}
	observed, err := d.WorkGit.ObserveWorktree(w.Locator)
	if err != nil {
		return false, err
	}
	if observed.Ref != w.Ref || !ref.Exists || observed.OID != ref.OID {
		return false, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("Epic worktree %s no longer has its branch %s checked out", w.Locator, w.Ref), nil)
	}
	if !observed.Clean {
		return false, workspace.WorkError(workspace.ErrorWorkParentDirty, fmt.Sprintf("Epic worktree %s has uncommitted or untracked files; commit, integrate or remove them first", w.Locator), nil)
	}
	return true, nil
}

// epicRemoval is what removeEpicLocked observed and did for one Epic binding.
type epicRemoval struct {
	Locator, Ref, OID, Worktree, Branch string
	Applied                             bool
}

// epicRemovalGuard decides, before any effect, whether the observed Epic
// branch may be removed.
type epicRemovalGuard func(epic EpicRecord, binding EpicRepoBinding, repo workspace.RepoRecord, ref GitRefObservation) error

// removeEpicLocked is the shared core of retire and discard: it finds the
// binding, stops while a Task of the Epic has a worktree or the binding is
// the repository's main worktree, runs guard, checks the worktree, and with
// apply removes the worktree and deletes the branch.
func removeEpicLocked(d Dependencies, projects workspace.ProjectSnapshot, registry WorkItemRegistry, epicID EpicID, repoID workspace.RepoID, apply bool, guard epicRemovalGuard) (epicRemoval, error) {
	epic, _ := findEpic(registry, epicID)
	if epic == nil {
		return epicRemoval{}, workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s is not registered", epicID), nil)
	}
	binding, _ := findEpicRepo(*epic, repoID)
	if binding == nil {
		return epicRemoval{}, workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s has no binding for repository %s", epic.ID, repoID), nil)
	}
	w := binding.Worktree
	result := epicRemoval{Locator: w.Locator, Ref: w.Ref}
	for _, task := range registry.Tasks {
		if task.ParentEpicID == epic.ID && task.WorktreeState == WorkItemReady {
			return epicRemoval{}, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("Task %s of Epic %s still has a worktree; retire it first", task.ID, epic.ID), nil)
		}
	}
	_, repo, err := projectAndRepo(projects, epic.ProjectID, repoID)
	if err != nil {
		return epicRemoval{}, err
	}
	if repo.Locator == w.Locator {
		return epicRemoval{}, workspace.WorkError(workspace.ErrorWorkInvalidArguments, fmt.Sprintf("Epic %s uses the repository's main worktree %s, which is never removed", epic.ID, w.Locator), nil)
	}
	ref, err := d.WorkGit.ObserveRef(repo, w.Ref)
	if err != nil {
		return epicRemoval{}, err
	}
	if ref.Exists {
		result.OID = ref.OID
	}
	if err = guard(*epic, *binding, repo, ref); err != nil {
		return epicRemoval{}, err
	}
	worktreePresent, err := epicWorktreeRemovable(d, w, ref)
	if err != nil {
		return epicRemoval{}, err
	}
	result.Worktree, result.Branch = effectLabel(worktreePresent, "would_remove"), effectLabel(ref.Exists, "would_delete")
	if !apply {
		return result, nil
	}
	if worktreePresent {
		if outcome := d.WorkGit.RemoveWorktree(repo, w.Locator); outcome.Err != nil {
			return epicRemoval{}, workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("git worktree remove %s: exit %d; rerun to finish", w.Locator, outcome.Exit), outcome.Err)
		}
		result.Worktree = "removed"
	}
	if ref.Exists {
		if outcome := d.WorkGit.DeleteRef(repo, w.Ref, ref.OID); outcome.Err != nil {
			return epicRemoval{}, workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("delete %s at %s: exit %d; rerun to finish", w.Ref, ref.OID, outcome.Exit), outcome.Err)
		}
		result.Branch = "deleted"
	}
	result.Applied = true
	return result, nil
}

// retireEpicLocked removes the Epic once the target ref contains its branch
// commit or its recorded squash.
func retireEpicLocked(d Dependencies, projects workspace.ProjectSnapshot, registry WorkItemRegistry, input EpicRetireInput, result *EpicRetireResult) error {
	removal, err := removeEpicLocked(d, projects, registry, input.EpicID, input.RepoID, input.Apply, func(epic EpicRecord, binding EpicRepoBinding, repo workspace.RepoRecord, ref GitRefObservation) error {
		if binding.Worktree.Ref == input.TargetRef {
			return workspace.WorkError(workspace.ErrorWorkInvalidArguments, fmt.Sprintf("Epic %s is on the target %s itself", epic.ID, input.TargetRef), nil)
		}
		target, err := d.WorkGit.ObserveRef(repo, input.TargetRef)
		if err != nil {
			return err
		}
		if !target.Exists {
			return workspace.WorkError(workspace.ErrorWorkParentStale, fmt.Sprintf("target ref %s does not exist", input.TargetRef), nil)
		}
		result.TargetOID = target.OID
		if !ref.Exists {
			return nil
		}
		contained, err := d.WorkGit.IsAncestor(repo, ref.OID, target.OID)
		if err != nil {
			return err
		}
		if !contained {
			contained, err = epicSquashContained(d.WorkGit, repo, binding, ref, target)
			if err != nil {
				return err
			}
		}
		if !contained {
			return workspace.WorkError(workspace.ErrorWorkRefConflict, fmt.Sprintf("Epic branch %s at %s is not contained in %s; integrate the Epic before retiring", binding.Worktree.Ref, ref.OID, input.TargetRef), nil)
		}
		return nil
	})
	if err != nil {
		return err
	}
	result.Locator, result.Ref, result.OID = removal.Locator, removal.Ref, removal.OID
	result.Worktree, result.Branch, result.Applied = removal.Worktree, removal.Branch, removal.Applied
	return nil
}
