package taskwork

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// EpicDiscardInput names one repository binding of an Epic and the commit
// its branch must point at when it is deleted.
type EpicDiscardInput struct {
	EpicID      EpicID
	RepoID      workspace.RepoID
	ExpectedOID string
	Actor       string
	Apply       bool
}

// EpicDiscardResult reports the observed branch and each effect: Worktree is
// would_remove, removed or absent; Branch is would_delete, deleted or absent;
// Lifecycle is the Epic lifecycle after the call.
type EpicDiscardResult struct {
	Workspace   string           `json:"workspace"`
	EpicID      EpicID           `json:"epic_id"`
	RepoID      workspace.RepoID `json:"repo_id"`
	Locator     string           `json:"locator"`
	Ref         string           `json:"ref"`
	OID         string           `json:"oid,omitempty"`
	ExpectedOID string           `json:"expected_oid"`
	Applied     bool             `json:"applied"`
	Worktree    string           `json:"worktree"`
	Branch      string           `json:"branch"`
	Lifecycle   LifecycleState   `json:"lifecycle"`
}

// DiscardEpic removes an Epic's clean worktree and deletes its branch while
// it points at the expected commit, whether or not the branch was
// integrated. Commits on the branch are lost. It stops while a Task of the
// Epic has a worktree, and never removes the repository's main worktree. It
// archives the Epic before any Git effect; the registry keeps the binding as
// history. A rerun finishes what an interrupted run left.
func DiscardEpic(d Dependencies, input EpicDiscardInput) (EpicDiscardResult, error) {
	if _, err := ParseEpicID(string(input.EpicID)); err != nil {
		return EpicDiscardResult{}, err
	}
	if !validOIDText(input.ExpectedOID) || input.Actor == "" {
		return EpicDiscardResult{}, workspace.WorkError(workspace.ErrorWorkInvalidArguments, "a full expected commit OID and an actor are required", nil)
	}
	if err := requireWorkMutationDependencies(d); err != nil {
		return EpicDiscardResult{}, err
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return EpicDiscardResult{}, err
	}
	run := func(apply bool) (EpicDiscardResult, error) {
		result := EpicDiscardResult{Workspace: root, EpicID: input.EpicID, RepoID: input.RepoID, ExpectedOID: input.ExpectedOID}
		err := withEpicWork(d, root, input.EpicID, func(projects workspace.ProjectSnapshot, _ workspace.ProjectWork, session WorkItemStoreSession) error {
			registry, err := session.Snapshot()
			if err != nil {
				return err
			}
			return discardEpicLocked(d, projects, registry, input, apply, &result)
		})
		if err != nil {
			return EpicDiscardResult{}, mapMutationError(err)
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

// discardEpicLocked removes the Epic while its branch points at the
// expected commit.
func discardEpicLocked(d Dependencies, projects workspace.ProjectSnapshot, registry WorkItemRegistry, input EpicDiscardInput, apply bool, result *EpicDiscardResult) error {
	removal, err := removeEpicLocked(d, projects, registry, input.EpicID, input.RepoID, apply, func(_ EpicRecord, binding EpicRepoBinding, _ workspace.RepoRecord, ref GitRefObservation) error {
		if ref.Exists && ref.OID != input.ExpectedOID {
			return workspace.WorkError(workspace.ErrorWorkRefConflict, fmt.Sprintf("Epic branch %s is at %s, not the expected %s", binding.Worktree.Ref, ref.OID, input.ExpectedOID), nil)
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
