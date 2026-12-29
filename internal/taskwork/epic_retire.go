package taskwork

import (
	"errors"
	"fmt"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"io/fs"
	"log"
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
		lifecycle, err := showWorkItemLifecycleIn(d, root, "epic", string(input.EpicID))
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

// worktreeRemovable reports whether the worktree of a Task or Epic (kind) is
// present, and refuses one that is not removable: a branch checked out
// anywhere but the registered path, such as after `git worktree move`, also
// when that path is gone; a directory at the path that is not this
// repository's worktree for the branch; a worktree Git has locked; and
// uncommitted or untracked files.
func worktreeRemovable(d Dependencies, kind string, repo workspace.RepoRecord, locator, branch string, ref GitRefObservation) (bool, error) {
	if ref.Exists && ref.CheckedOutAt != "" && ref.CheckedOutAt != locator {
		return false, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("%s branch %s is checked out at %s, not at its registered worktree %s", kind, branch, ref.CheckedOutAt, locator), nil)
	}
	if _, err := d.Files.Lstat(locator); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, workspace.WorkError(workspace.ErrorWorkPathConflict, fmt.Sprintf("cannot inspect %s worktree %s", kind, locator), err)
	}
	observed, err := d.WorkGit.ObserveWorktree(locator)
	if err != nil {
		return false, err
	}
	if observed.Ref != branch || !ref.Exists || observed.OID != ref.OID {
		return false, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("%s worktree %s no longer has its branch %s checked out", kind, locator, branch), nil)
	}
	if observed.GitCommonDir != repo.GitCommonDir {
		return false, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("%s is a worktree of another repository than %s; the %s worktree is not there", locator, repo.Locator, kind), nil)
	}
	// Git lists the worktree once at this path with this branch and commit,
	// and has not locked it.
	if !observed.InventoryMatch {
		return false, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("%s worktree %s is locked or not listed once by Git; run git worktree unlock first", kind, locator), nil)
	}
	if !observed.Clean {
		return false, workspace.WorkError(workspace.ErrorWorkParentDirty, fmt.Sprintf("%s worktree %s has uncommitted or untracked files; commit, integrate or remove them first", kind, locator), nil)
	}
	return true, nil
}

// removeWorktreeAndBranch removes a present worktree that worktreeRemovable
// accepted, after making the directories of its .build writable for Git,
// then deletes the branch while it still points at the observed commit. It
// returns what became of each: removed or deleted, or absent.
func removeWorktreeAndBranch(d Dependencies, projects []workspace.ProjectRecord, repo workspace.RepoRecord, locator string, worktreePresent bool, ref GitRefObservation) (string, string, error) {
	if worktreePresent {
		if err := makeBuildWritable(locator); err != nil {
			return "", "", err
		}
		if outcome := d.WorkGit.RemoveWorktree(repo, locator); outcome.Err != nil {
			return "", "", workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("git worktree remove %s: exit %d; rerun to finish", locator, outcome.Exit), outcome.Err)
		}
	}
	if d.RetireWorktreeAgents != nil {
		if err := d.RetireWorktreeAgents(projects, locator); err != nil {
			log.Printf("warning: could not retire agents in %s: %v", locator, err)
		}
	}
	if ref.Exists {
		if outcome := d.WorkGit.DeleteRef(repo, ref.Ref, ref.OID); outcome.Err != nil {
			return "", "", workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("delete %s at %s: exit %d; rerun to finish", ref.Ref, ref.OID, outcome.Exit), outcome.Err)
		}
	}
	return effectLabel(worktreePresent, "removed"), effectLabel(ref.Exists, "deleted"), nil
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
			return epicRemoval{}, workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("Task %s of Epic %s still has a worktree; run ply workspace task worktree retire when it is delivered, or ply workspace task worktree discard when it is abandoned", task.ID, epic.ID), nil)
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
	worktreePresent, err := worktreeRemovable(d, "Epic", repo, w.Locator, w.Ref, ref)
	if err != nil {
		return epicRemoval{}, err
	}
	result.Worktree, result.Branch = effectLabel(worktreePresent, "would_remove"), effectLabel(ref.Exists, "would_delete")
	if !apply {
		return result, nil
	}
	if result.Worktree, result.Branch, err = removeWorktreeAndBranch(d, projects.Projects, repo, w.Locator, worktreePresent, ref); err != nil {
		return epicRemoval{}, err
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
