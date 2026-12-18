package taskwork

import (
	"fmt"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/workitem"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// EpicIntegrateInput names the Epic, its repository binding and the exact
// target and Epic commits the caller saw; without Apply nothing changes.
type EpicIntegrateInput struct {
	EpicID            EpicID
	RepoID            workspace.RepoID
	TargetRef         string
	ExpectedTargetOID string
	ExpectedEpicOID   string
	Squash            bool
	Message           *string
	Approval          string
	Push              bool
	Apply             bool
}

// EpicIntegrateResult reports the observed refs and the effect:
// would_fast_forward, fast_forwarded, would_squash, squashed or already_integrated.
type EpicIntegrateResult struct {
	Workspace      string           `json:"workspace"`
	EpicID         EpicID           `json:"epic_id"`
	RepoID         workspace.RepoID `json:"repo_id"`
	EpicRef        string           `json:"epic_ref"`
	EpicOID        string           `json:"epic_oid"`
	SquashOID      string           `json:"squash_oid,omitempty"`
	TargetRef      string           `json:"target_ref"`
	TargetOID      string           `json:"target_oid"`
	TargetWorktree string           `json:"target_worktree"`
	Approval       string           `json:"approval,omitempty"`
	PushOutcome    string           `json:"push_outcome,omitempty"`
	PushedOID      string           `json:"pushed_oid,omitempty"`
	Applied        bool             `json:"applied"`
	Effect         string           `json:"effect"`
}

// IntegrateEpic fast-forwards the target ref to the Epic commit or a squash
// commit with the same tree. A checked-out target must be a clean worktree and
// moves with git merge --ff-only. The reflog entry names the Epic.
func IntegrateEpic(d Dependencies, input EpicIntegrateInput) (EpicIntegrateResult, error) {
	if input.Push && !input.Apply {
		return EpicIntegrateResult{}, workspace.WorkInvalidArguments("--push requires --apply")
	}
	if input.Squash && (input.Message == nil || strings.TrimSpace(*input.Message) == "") {
		return EpicIntegrateResult{}, workspace.WorkInvalidArguments("--squash requires a nonblank --message")
	}
	if !input.Squash && input.Message != nil {
		return EpicIntegrateResult{}, workspace.WorkInvalidArguments("--message requires --squash")
	}
	if !validFullBranchRef(input.TargetRef) {
		return EpicIntegrateResult{}, workspace.WorkInvalidArguments("--target-ref must be a full local branch ref such as refs/heads/main")
	}
	if !validOIDText(input.ExpectedTargetOID) || !validOIDText(input.ExpectedEpicOID) {
		return EpicIntegrateResult{}, workspace.WorkInvalidArguments("--expected-target-oid and --expected-epic-oid must be lowercase full Git object IDs")
	}
	if err := requireWorkMutationDependencies(d); err != nil {
		return EpicIntegrateResult{}, err
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return EpicIntegrateResult{}, err
	}
	result := EpicIntegrateResult{Workspace: root, EpicID: input.EpicID, RepoID: input.RepoID, TargetRef: input.TargetRef}
	var repo workspace.RepoRecord
	err = withEpicWork(d, root, input.EpicID, func(projects workspace.ProjectSnapshot, work workspace.ProjectWork, session WorkItemStoreSession) error {
		registry, err := session.Snapshot()
		if err != nil {
			return err
		}
		var project workspace.ProjectRecord
		project, repo, err = projectAndRepo(projects, work.Project, input.RepoID)
		if err != nil {
			return err
		}
		if input.Approval != "" {
			if d.CheckEpicApproval == nil {
				return workspace.WorkError(workspace.ErrorApprovalMissing, "approval reader unavailable", nil)
			}
			if err := d.CheckEpicApproval(d, root, project, input); err != nil {
				return err
			}
			result.Approval = input.Approval
		}
		return integrateEpicLocked(d, repo, work, session, registry, input, &result)
	})
	if err != nil {
		return EpicIntegrateResult{}, mapMutationError(err)
	}
	if input.Push {
		result.PushOutcome, err = d.WorkGit.PushIntegratedRef(repo, input.TargetRef, input.ExpectedTargetOID, result.TargetOID)
		if err != nil {
			return result, err
		}
		result.PushedOID = result.TargetOID
	}
	return result, nil
}

func integrateEpicLocked(d Dependencies, repo workspace.RepoRecord, work workspace.ProjectWork, session WorkItemStoreSession, registry WorkItemRegistry, input EpicIntegrateInput, result *EpicIntegrateResult) error {
	epic, _ := findEpic(registry, input.EpicID)
	if epic == nil {
		return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s is not registered", input.EpicID), nil)
	}
	binding, _ := findEpicRepo(*epic, input.RepoID)
	if binding == nil {
		return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s has no binding for repository %s", epic.ID, input.RepoID), nil)
	}
	if binding.Worktree.Ref == input.TargetRef {
		return workspace.WorkError(workspace.ErrorWorkRefConflict, "target ref is the Epic ref itself", nil)
	}
	epicRef, err := d.WorkGit.ObserveRef(repo, binding.Worktree.Ref)
	if err != nil {
		return err
	}
	result.EpicRef, result.EpicOID = binding.Worktree.Ref, epicRef.OID
	target, err := d.WorkGit.ObserveRef(repo, input.TargetRef)
	if err != nil {
		return err
	}
	result.TargetOID, result.TargetWorktree = target.OID, target.CheckedOutAt
	// A retry uses the original target OID, including after automatic retirement.
	// Accept only the exact Epic result here, never a later target commit.
	guarded := input.Push || input.Approval != ""
	recordedSquash := slices.Contains(binding.SquashIntegrations, workitem.EpicSquashIntegration{EpicOID: input.ExpectedEpicOID, SquashOID: target.OID, TargetRef: input.TargetRef})
	exactRetry := guarded && target.Exists && (target.OID == input.ExpectedEpicOID || recordedSquash)
	if exactRetry && !epicRef.Exists {
		known, err := retiredEpicResult(d, repo, work, input, target.OID, recordedSquash || binding.Worktree.OID == input.ExpectedEpicOID)
		if err != nil {
			return err
		}
		if known {
			result.EpicOID, result.Effect = input.ExpectedEpicOID, "already_integrated"
			return nil
		}
	}
	if !epicRef.Exists || epicRef.OID != input.ExpectedEpicOID {
		return workspace.WorkError(workspace.ErrorWorkParentStale, fmt.Sprintf("Epic ref %s is at %s, not the expected %s", binding.Worktree.Ref, epicRef.OID, input.ExpectedEpicOID), nil)
	}
	if exactRetry {
		result.Effect = "already_integrated"
		return nil
	}
	if !target.Exists || target.OID != input.ExpectedTargetOID {
		return workspace.WorkError(workspace.ErrorWorkParentStale, fmt.Sprintf("target ref %s is at %s, not the expected %s", input.TargetRef, target.OID, input.ExpectedTargetOID), nil)
	}
	if target.OID == epicRef.OID {
		result.Effect = "already_integrated"
		return nil
	}
	forward, err := d.WorkGit.IsAncestor(repo, target.OID, epicRef.OID)
	if err != nil {
		return err
	}
	if !forward {
		contained, err := epicSquashContained(d.WorkGit, repo, *binding, epicRef, target)
		if err != nil {
			return err
		}
		if contained && guarded {
			return workspace.WorkError(workspace.ErrorWorkParentStale, "target has advanced beyond the integrated Epic result", nil)
		}
		if contained {
			result.Effect = "already_integrated"
			return nil
		}
		return workspace.WorkError(workspace.ErrorWorkRefConflict, fmt.Sprintf("%s has commits that are not in Epic %s; integrate them into the Epic first, Ply only fast-forwards", input.TargetRef, epic.ID), nil)
	}
	if target.CheckedOutAt != "" {
		observed, err := d.WorkGit.ObserveWorktree(target.CheckedOutAt)
		if err != nil {
			return err
		}
		if observed.Ref != input.TargetRef || observed.OID != target.OID {
			return workspace.WorkError(workspace.ErrorWorkParentStale, fmt.Sprintf("worktree %s no longer has %s at the expected commit", target.CheckedOutAt, input.TargetRef), nil)
		}
		if !observed.Clean {
			return workspace.WorkError(workspace.ErrorWorkParentDirty, fmt.Sprintf("target worktree %s has uncommitted or untracked files", target.CheckedOutAt), nil)
		}
	}
	result.Effect = "would_fast_forward"
	if input.Squash {
		result.Effect = "would_squash"
	}
	if !input.Apply {
		return nil
	}
	destination := epicRef.OID
	if input.Squash {
		destination, err = prepareEpicSquash(d.WorkGit, repo, session, registry, binding, epicRef, target, *input.Message)
		if err != nil {
			return err
		}
	}
	outcome := d.WorkGit.FastForwardRef(GitFastForwardInput{Repository: repo, Ref: input.TargetRef, Worktree: target.CheckedOutAt, From: target.OID, To: destination, Reason: epicIntegrationAction(epic.ID)})
	after, err := d.WorkGit.ObserveRef(repo, input.TargetRef)
	if err != nil {
		return workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("fast-forward of %s ran (exit %d) but its result could not be read; inspect %s before retrying", input.TargetRef, outcome.Exit, input.TargetRef), err)
	}
	result.TargetOID = after.OID
	if after.OID != destination {
		return workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("fast-forward of %s failed (exit %d); it is still at %s", input.TargetRef, outcome.Exit, after.OID), outcome.Err)
	}
	if input.Squash {
		if after.Tree != epicRef.Tree {
			return workspace.WorkError(workspace.ErrorWorkGitEffect, fmt.Sprintf("target %s advanced to %s but its tree does not match Epic %s", input.TargetRef, after.OID, epicRef.OID), nil)
		}
		result.Applied, result.Effect, result.SquashOID = true, "squashed", destination
	} else {
		result.Applied, result.Effect = true, "fast_forwarded"
	}
	return nil
}

// Once retired, the live Epic ref is gone. If the Epic advanced after
// registration, its fast-forward reflog entry binds the target to that Epic.
func retiredEpicResult(d Dependencies, repo workspace.RepoRecord, work workspace.ProjectWork, input EpicIntegrateInput, targetOID string, recorded bool) (bool, error) {
	lifecycle, err := ReadProjectLifecycle(work)
	if err != nil || lifecycle.Epic(input.EpicID) != LifecycleArchived {
		return false, err
	}
	if recorded {
		return true, nil
	}
	entries, err := d.IntegrationGit.ObserveParentReflog(repo.Locator, input.TargetRef, 1)
	if err != nil {
		return false, err
	}
	return len(entries) == 1 && entries[0].OID == targetOID && entries[0].Action == epicIntegrationAction(input.EpicID)+": Fast-forward", nil
}

func epicIntegrationAction(id EpicID) string { return "ply-workspace-epic-integrate:" + string(id) }

func prepareEpicSquash(git WorkItemGit, repo workspace.RepoRecord, session WorkItemStoreSession, registry WorkItemRegistry, binding *EpicRepoBinding, epic, target GitRefObservation, message string) (string, error) {
	oid, err := git.CommitTree(repo, epic.Tree, target.OID, message)
	if err != nil {
		return "", err
	}
	record := workitem.EpicSquashIntegration{EpicOID: epic.OID, SquashOID: oid, TargetRef: target.Ref}
	if !slices.Contains(binding.SquashIntegrations, record) {
		// Publish before moving the ref so a retry can identify a squash even
		// if interrupted after the Git move. The record is evidence only when
		// the target contains the squash and the trees match.
		binding.SquashIntegrations = append(binding.SquashIntegrations, record)
		if _, err := publishWorkItemRegistryRecover(session, registry); err != nil {
			return "", err
		}
	}
	return oid, nil
}

func epicSquashContained(git WorkItemGit, repo workspace.RepoRecord, binding EpicRepoBinding, epic, target GitRefObservation) (bool, error) {
	for _, record := range binding.SquashIntegrations {
		if record.EpicOID != epic.OID || record.TargetRef != target.Ref {
			continue
		}
		tree, err := git.ObserveCommitTree(repo, record.SquashOID)
		if err != nil {
			return false, err
		}
		if tree != epic.Tree {
			continue
		}
		contained, err := git.IsAncestor(repo, record.SquashOID, target.OID)
		if err != nil || contained {
			return contained, err
		}
	}
	return false, nil
}
