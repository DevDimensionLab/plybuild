package taskwork

import (
	"errors"
	"fmt"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"path/filepath"
	"reflect"
	"sort"
)

// EpicCreateInput selects an ordinary parent explicitly; it never infers one
// from the registered locator or represents it as an owned WorktreeID.
type EpicCreateInput struct {
	EpicID            EpicID              `yaml:"epic_id" json:"epic_id"`
	Title             string              `yaml:"title" json:"title"`
	ProjectID         workspace.ProjectID `yaml:"project_id" json:"project_id"`
	RepoID            workspace.RepoID    `yaml:"repo_id" json:"repo_id"`
	ParentRef         string              `yaml:"parent_ref" json:"parent_ref"`
	ExpectedParentOID string              `yaml:"expected_parent_oid" json:"expected_parent_oid"`
	Branch            string              `yaml:"branch" json:"branch"`
	Path              string              `yaml:"path" json:"path"`
	// BacklogItems are the backlog items the new Epic names; none when empty.
	BacklogItems []string `yaml:"backlog_items,omitempty" json:"backlog_items,omitempty"`
}

type EpicCreateAttempt struct {
	Exit   int    `yaml:"exit" json:"exit"`
	Stdout string `yaml:"stdout" json:"stdout"`
	Stderr string `yaml:"stderr" json:"stderr"`
	Error  string `yaml:"error" json:"error"`
}

type EpicCreateOperation struct {
	Attempts      []EpicCreateAttempt         `yaml:"attempts" json:"attempts"`
	ID            WorktreeOperationID         `yaml:"id" json:"id"`
	WorktreeID    WorktreeID                  `yaml:"worktree_id" json:"worktree_id"`
	Request       EpicCreateInput             `yaml:"request" json:"request"`
	GitCommonDir  string                      `yaml:"git_common_dir" json:"git_common_dir"`
	ParentLocator string                      `yaml:"parent_locator" json:"parent_locator"`
	ParentTree    string                      `yaml:"parent_tree" json:"parent_tree"`
	IntentDigest  string                      `yaml:"intent_digest" json:"intent_digest"`
	State         string                      `yaml:"state" json:"state"`
	Observations  []WorktreeObservationRecord `yaml:"observations" json:"observations"`
}

// InProgress reports whether the creation has yet to publish an Epic.
func (op EpicCreateOperation) InProgress() bool { return op.State != "completed" }

type EpicCreateResult struct {
	Kind       string              `json:"kind"`
	Workspace  string              `json:"workspace"`
	Outcome    string              `json:"outcome"`
	Operation  EpicCreateOperation `json:"operation"`
	Epic       *EpicRecord         `json:"epic"`
	Effects    EpicCreateEffects   `json:"effects"`
	NextAction string              `json:"next_action"`
}

type EpicCreateEffects struct {
	Worktree string `json:"worktree"`
}

func validateEpicCreateInput(in EpicCreateInput) error {
	if _, err := ParseEpicAdoptInput(string(in.EpicID), in.Title, string(in.ProjectID), string(in.RepoID), in.Path, in.ParentRef, in.ExpectedParentOID); err != nil {
		return err
	}
	if _, err := ParseTaskWorktreeCreateInput("epic-create", in.Branch, in.Path, in.ExpectedParentOID); err != nil {
		return err
	}
	return validateEpicBacklogItemIDs(in.BacklogItems)
}
func epicCreateDigest(op EpicCreateOperation) string {
	op.State = ""
	op.Observations = nil
	op.Attempts = nil
	op.IntentDigest = ""
	return queueDigest(op)
}
func findEpicCreate(r WorkItemRegistry, id EpicID) (*EpicCreateOperation, int) {
	for i := range r.EpicCreateOperations {
		if r.EpicCreateOperations[i].Request.EpicID == id {
			return &r.EpicCreateOperations[i], i
		}
	}
	return nil, -1
}

// epicCreateReservation checks branch, parent and path when they are not
// empty. Unfinished creates share a parent; a parent is taken only as the
// branch an unfinished create makes.
func epicCreateReservation(r WorkItemRegistry, common, branch, parent, path string, id EpicID) error {
	for _, op := range r.EpicCreateOperations {
		opBranch := "refs/heads/" + op.Request.Branch
		branchTaken := branch != "" && (op.Request.ParentRef == branch || opBranch == branch)
		parentTaken := parent != "" && opBranch == parent
		pathTaken := path != "" && (workspace.PathOverlap(op.Request.Path, path) || op.ParentLocator == path)
		if op.Request.EpicID == id || op.GitCommonDir == common && (branchTaken || parentTaken || pathTaken) && op.State != "completed" {
			return workspace.WorkError(workspace.ErrorWorkIdentityConflict, fmt.Sprintf("Epic create %s reserves this identity, branch or path; inspect `ply workspace epic show %s --format json` and retry its exact request", op.ID, op.Request.EpicID), nil)
		}
	}
	return nil
}
func CreateEpic(d Dependencies, in EpicCreateInput) (EpicCreateResult, error) {
	return createEpic(d, in, nil)
}

func createEpic(d Dependencies, in EpicCreateInput, intake *EpicQueueIntake) (EpicCreateResult, error) {
	out := EpicCreateResult{Kind: "WorkspaceEpicCreate@1", Effects: EpicCreateEffects{Worktree: "not_attempted"}}
	if len(in.BacklogItems) == 0 {
		in.BacklogItems = nil
	}
	if e := validateEpicCreateInput(in); e != nil {
		return out, e
	}
	if e := requireWorkMutationDependencies(d); e != nil {
		return out, e
	}
	if len(in.BacklogItems) > 0 && d.WorkClock == nil {
		return out, workspace.WorkError(workspace.ErrorWorkIO, "clock dependency is required", nil)
	}
	if e := requireAbsoluteWorktreePath(d.Files, in.Path); e != nil {
		return out, e
	}
	// Reuse the native Git adapter, with a bounded environment for every read and write.
	if g, ok := d.WorkGit.(*systemWorkItemGit); ok {
		copy := *g
		copy.run = runEpicCreateGit
		d.WorkGit = &copy
	}
	if e := d.WorkGit.ValidateBranch(in.Branch); e != nil {
		return out, e
	}
	root, e := containingRegistrationWorkspace(d)
	if e != nil {
		return out, e
	}
	out.Workspace = root
	target, exists, e := canonicalWorktreeTarget(d.Files, in.Path)
	if e != nil {
		return out, e
	}
	in.Path = target
	e = d.ProjectLocks.WithSnapshotLock(root, func(projects workspace.ProjectSnapshot) error {
		work, e := workspace.DefinedProjectWork(root, in.ProjectID)
		if e != nil {
			return e
		}
		return withNewWorkID(d, work, "Epic "+string(in.EpicID), func(r WorkItemRegistry) bool { return hasEpic(r, in.EpicID) }, func() error {
			return d.WorkItems.WithLock(work, func(s WorkItemStoreSession) error {
				return createEpicLocked(d, s, projects, root, target, exists, in, intake, &out)
			})
		})
	})
	return out, e
}
func epicCreatePending(out *EpicCreateResult, op EpicCreateOperation, next string) error {
	out.Operation = op
	out.Outcome = op.State
	out.NextAction = next
	return workspace.WorkError(workspace.ErrorWorkReconciliation, next, nil)
}

var epicCreateWorktreeEffects = map[string]string{"no_effect": "no_effect", "branch_only": "partial", "exact_effect": "completed", "partial_or_unknown": "unknown"}

// observeEpicCreate reads the parent only as ref and OID, never its checkout.
func observeEpicCreate(d Dependencies, repo workspace.RepoRecord, op EpicCreateOperation) (string, WorktreeObservationRecord) {
	obs := emptyCreateObservation("partial_or_unknown")
	reasons := []string{}
	oid, tree := op.Request.ExpectedParentOID, op.ParentTree
	parent, parentErr := d.WorkGit.ObserveRef(repo, op.Request.ParentRef)
	refExact := false
	if parentErr == nil && parent.Exists {
		obs.ParentRefOID = stringPointer(parent.OID)
		obs.ParentRefTree = stringPointer(parent.Tree)
		refExact = parent.OID == oid && parent.Tree == tree
		if !refExact {
			reasons = append(reasons, "parent_ref_stale")
		}
	} else {
		reasons = append(reasons, "parent_observation_unknown")
	}
	effect := observeCreateEffect(d, repo, createIntent{SourceRef: "refs/heads/" + op.Request.Branch, Target: op.Request.Path, OID: oid, Tree: tree, GitCommonDir: op.GitCommonDir}, &obs, &reasons)
	return effect.classify(refExact, &obs, reasons), obs
}

// epicCreateParentMoved reports an observation where only the parent ref
// differs from the intent and nothing was created, so the intent can wait.
func epicCreateParentMoved(obs WorktreeObservationRecord) bool {
	return obs.Classification == "partial_or_unknown" && len(obs.Reasons) == 1 && obs.Reasons[0] == "parent_ref_stale" && obs.TargetKind == "absent" && obs.SourceRefOID == nil
}

// validateEpicCreateObservation also accepts observations recorded before
// 6.12.2026, which observed the parent checkout (checkout is true). An
// operation stored then gets new observations without it when retried.
func validateEpicCreateObservation(obs WorktreeObservationRecord, state string, checkout bool) error {
	if checkout || state != "ready" {
		return validateObservation(obs, state)
	}
	if e := validateObservation(obs, ""); e != nil {
		return e
	}
	if obs.Classification != "exact_effect" || len(obs.Reasons) != 0 || obs.TargetKind != "worktree" || obs.ParentRefOID == nil || obs.ParentRefTree == nil || obs.SourceRefOID == nil || obs.SourceRefTree == nil || obs.SourceRefCheckedOutAt == nil || obs.TargetLocator == nil || obs.TargetRef == nil || obs.TargetOID == nil || obs.TargetTree == nil || obs.TargetGitCommonDir == nil || obs.TargetClean == nil || obs.InventoryMatch == nil {
		return errors.New("ready operation must have exact_effect observation")
	}
	return nil
}

func validateEpicCreates(r WorkItemRegistry) error {
	if r.EpicCreateOperations == nil {
		return fmt.Errorf("epic_create_operations must be an explicit array")
	}
	seen := map[EpicID]bool{}
	ids := map[WorktreeOperationID]bool{}
	wids := map[WorktreeID]bool{}
	previous := WorktreeOperationID("")
	for _, op := range r.EpicCreateOperations {
		if validateEpicCreateInput(op.Request) != nil || !operationIDPattern.MatchString(string(op.ID)) || !worktreeIDPattern.MatchString(string(op.WorktreeID)) || seen[op.Request.EpicID] || ids[op.ID] || wids[op.WorktreeID] || op.ID <= previous || !workspace.ValidStoredPath(op.Request.Path) || op.ParentLocator != "" && !workspace.ValidStoredPath(op.ParentLocator) || !workspace.ValidStoredPath(op.GitCommonDir) || !validOIDText(op.ParentTree) || epicCreateDigest(op) != op.IntentDigest || len(op.Observations) == 0 {
			return fmt.Errorf("invalid Epic create intent %s", op.ID)
		}
		for _, obs := range op.Observations {
			state := "creating"
			if obs.Classification == "exact_effect" {
				state = "ready"
			} else if obs.Classification == "partial_or_unknown" {
				state = "reconciliation_required"
			}
			if e := validateEpicCreateObservation(obs, state, obs.ParentWorktreeLocator != nil); e != nil {
				return e
			}
		}
		if op.Attempts == nil {
			return fmt.Errorf("Epic create requires explicit attempts")
		}
		for _, t := range r.Tasks {
			if w := t.Worktree; w != nil && w.NativeReceiptVersion == nativeReceiptVersion && (w.OperationID == op.ID || w.ID == op.WorktreeID) {
				return fmt.Errorf("Epic create reuses native receipt ID")
			}
		}
		if err := nativeReceiptReservation(r, op.GitCommonDir, "refs/heads/"+op.Request.Branch, op.Request.Path); err != nil {
			return err
		}
		previous = op.ID
		seen[op.Request.EpicID] = true
		ids[op.ID] = true
		wids[op.WorktreeID] = true
		if op.State != "pending" && op.State != "completed" && op.State != "reconciliation_required" {
			return fmt.Errorf("invalid Epic create state")
		}
		for _, t := range r.WorktreeOperations {
			if t.ID == op.ID || t.WorktreeID == op.WorktreeID || t.GitCommonDir == op.GitCommonDir && (t.SourceRef == "refs/heads/"+op.Request.Branch || workspace.PathOverlap(t.TargetLocator, op.Request.Path)) {
				return fmt.Errorf("Epic create conflicts with Task intent")
			}
		}
		epic, _ := findEpic(r, op.Request.EpicID)
		if op.State == "completed" {
			if epic == nil || len(epic.RepoBindings) != 1 {
				return fmt.Errorf("completed create lacks exact Epic")
			}
			b := epic.RepoBindings[0]
			w := b.Worktree
			if epic.Title != op.Request.Title || epic.ProjectID != op.Request.ProjectID || b.RepoID != op.Request.RepoID || w.ID != op.WorktreeID || w.Origin != "ply_created" || w.Locator != op.Request.Path || w.Ref != "refs/heads/"+op.Request.Branch || w.OID != op.Request.ExpectedParentOID || w.Tree != op.ParentTree || w.GitCommonDir != op.GitCommonDir {
				return fmt.Errorf("completed create differs from Epic provenance")
			}
		} else if epic != nil {
			return fmt.Errorf("pending create cannot have an Epic")
		}
	}
	for _, ep := range r.Epics {
		for _, b := range ep.RepoBindings {
			if b.Worktree.Origin == "ply_created" && !seen[ep.ID] {
				return fmt.Errorf("created Epic lacks operation")
			}
		}
	}
	return nil
}
func validateEpicCreateTransition(old, next WorkItemRegistry) error {
	for _, a := range old.EpicCreateOperations {
		b, _ := findEpicCreate(next, a.Request.EpicID)
		if b == nil && takenOver(a, next) {
			continue
		}
		if b == nil || a.IntentDigest != b.IntentDigest || epicCreateDigest(*b) != a.IntentDigest || len(b.Observations) < len(a.Observations) || !reflect.DeepEqual(a.Observations, b.Observations[:len(a.Observations)]) || len(b.Attempts) < len(a.Attempts) || !reflect.DeepEqual(a.Attempts, b.Attempts[:len(a.Attempts)]) {
			return fmt.Errorf("Epic creation intent and observations are immutable")
		}
		if a.State == "completed" && !reflect.DeepEqual(a, *b) || a.State == "reconciliation_required" && !reflect.DeepEqual(a, *b) {
			return fmt.Errorf("terminal Epic create operation is immutable")
		}
	}
	return nil
}

func createEpicLocked(d Dependencies, s WorkItemStoreSession, projects workspace.ProjectSnapshot, root, target string, exists bool, in EpicCreateInput, intake *EpicQueueIntake, out *EpicCreateResult) error {
	r, e := s.Snapshot()
	if e != nil {
		return e
	}
	op, index := findEpicCreate(r, in.EpicID)
	if op != nil {
		if !reflect.DeepEqual(op.Request, in) {
			return workspace.WorkError(workspace.ErrorWorkIdentityConflict, "Epic create request differs from the preserved intent; inspect epic show --format json", nil)
		}
		out.Operation = *op
		if op.State == "completed" {
			epic, _ := findEpic(r, in.EpicID)
			out.Epic = epic
			out.Outcome = "already_created"
			out.NextAction = "Inspect current readiness with ply workspace epic show; creation is historical and will not repair or reset Git."
			return nil
		}
		if op.State == "reconciliation_required" {
			return epicCreatePending(out, *op, "Preserved partial/unknown effect requires inspection; no supported automatic retry until producer reconciliation.")
		}
	}
	project, repo, e := projectAndRepo(projects, in.ProjectID, in.RepoID)
	if e != nil {
		return e
	}
	// A new intent checks the items before it is stored; a retry that would
	// run Git checks them again below.
	replay := op != nil
	var superseded []EpicID
	if !replay {
		if e = checkEpicBacklogItems(project, in.BacklogItems); e != nil {
			return e
		}
		if intake != nil {
			work, e := workspace.DefinedProjectWork(root, in.ProjectID)
			if e != nil {
				return e
			}
			if _, superseded, e = intake.taken(d, projects, project, work, r, in); e != nil {
				return e
			}
		}
	}
	observedRepo, e := d.WorkGit.ObserveRepo(repo)
	if e != nil {
		return e
	}
	if observedRepo.GitCommonDir != repo.GitCommonDir || observedRepo.Locator != repo.Locator {
		return workspace.WorkError(workspace.ErrorWorkProjectConflict, "registered repository changed; inspect Project binding", nil)
	}
	if op == nil {
		parent, e := d.WorkGit.ObserveRef(repo, in.ParentRef)
		if e != nil {
			return e
		}
		if !parent.Exists {
			return workspace.WorkError(workspace.ErrorWorkParentStale, fmt.Sprintf("parent %s has no commit; a repository without commits needs a first commit on that branch before Epic create or adopt", in.ParentRef), nil)
		}
	}
	if g, ok := d.WorkGit.(*systemWorkItemGit); ok {
		if e = g.checkEpicMaterialization(repo, in.ExpectedParentOID); e != nil {
			return e
		}
	}
	if op == nil {
		if ep, _ := findEpic(r, in.EpicID); ep != nil {
			return workspace.WorkError(workspace.ErrorWorkIdentityConflict, "Epic ID already registered; use epic show or select a new ID", nil)
		}
		if e = refuseDeliveredEpicID(projects.Projects, in.EpicID); e != nil {
			return e
		}
		if exists {
			return workspace.WorkError(workspace.ErrorWorkPathConflict, "target already exists; select a vacant leaf without moving or deleting it", nil)
		}
		if e = memberPathConflict(d.Files, projects, target); e != nil {
			return e
		}
		work, e := workspace.DefinedProjectWork(root, in.ProjectID)
		if e != nil {
			return e
		}
		reserved, e := withArchive(d, work, r)
		if e != nil {
			return e
		}
		if e = epicCreateReservation(reserved, repo.GitCommonDir, "refs/heads/"+in.Branch, "", target, in.EpicID); e != nil {
			return e
		}
		parent, e := d.WorkGit.ObserveRef(repo, in.ParentRef)
		if e != nil {
			return e
		}
		if !parent.Exists || parent.OID != in.ExpectedParentOID {
			return workspace.WorkError(workspace.ErrorWorkParentStale, fmt.Sprintf("explicit parent %s must point at the expected OID; inspect git show-ref", in.ParentRef), nil)
		}
		if e = epicCreateReservation(withoutCreations(reserved, superseded), repo.GitCommonDir, "", in.ParentRef, "", in.EpicID); e != nil {
			return e
		}
		for _, ep := range reserved.Epics {
			for _, b := range ep.RepoBindings {
				if b.GitCommonDir == repo.GitCommonDir && (b.Worktree.Ref == in.ParentRef || b.Worktree.Ref == "refs/heads/"+in.Branch || workspace.PathOverlap(b.Worktree.Locator, target)) {
					return workspace.WorkError(workspace.ErrorWorkIdentityConflict, "parent or target belongs to an Epic; select an ordinary parent and vacant target", nil)
				}
			}
		}
		if e = nativeReceiptReservation(reserved, repo.GitCommonDir, in.ParentRef, ""); e != nil {
			return e
		}
		if e = nativeReceiptReservation(reserved, repo.GitCommonDir, "refs/heads/"+in.Branch, target); e != nil {
			return e
		}
		for _, t := range reserved.WorktreeOperations {
			if t.GitCommonDir == repo.GitCommonDir && (t.SourceRef == in.ParentRef || t.SourceRef == "refs/heads/"+in.Branch || workspace.PathOverlap(t.TargetLocator, target)) {
				return workspace.WorkError(workspace.ErrorWorkIdentityConflict, "parent or target reserved by a Task; inspect task show", nil)
			}
		}
		inventory, e := d.WorkGit.ListWorktrees(repo)
		if e != nil {
			return e
		}
		for _, entry := range inventory.Entries {
			if workspace.PathWithin(entry.Locator, target) {
				return workspace.WorkError(workspace.ErrorWorkPathConflict, "target is nested inside a Git worktree; select a sibling path", nil)
			}
		}
		if workspace.PathOverlap(repo.GitCommonDir, target) || workspace.PathOverlap(filepath.Join(root, workspace.MarkerDirectory), target) {
			return workspace.WorkError(workspace.ErrorWorkPathConflict, "target overlaps Git administration or .ply; select a vacant sibling path", nil)
		}
		id, e := d.WorkIDs.NewOperationID()
		if e != nil {
			return e
		}
		wid, e := d.WorkIDs.NewWorktreeID()
		if e != nil {
			return e
		}
		created := EpicCreateOperation{ID: id, WorktreeID: wid, Request: in, GitCommonDir: repo.GitCommonDir, ParentTree: parent.Tree, State: "pending", Attempts: []EpicCreateAttempt{}, Observations: []WorktreeObservationRecord{}}
		created.IntentDigest = epicCreateDigest(created)
		class, obs := observeEpicCreate(d, repo, created)
		if class != "no_effect" {
			return workspace.WorkError(workspace.ErrorWorkParentStale, "parent ref or target is not exact and vacant; inspect parent ref, branch and inventory before retrying", nil)
		}
		created.Observations = append(created.Observations, obs)
		r.EpicCreateOperations = append(r.EpicCreateOperations, created)
		sort.Slice(r.EpicCreateOperations, func(i, j int) bool { return r.EpicCreateOperations[i].ID < r.EpicCreateOperations[j].ID })
		release, superseded, e := intake.hold(d, projects, project, root, r, in)
		if e != nil {
			return e
		}
		defer release()
		r = withoutCreations(r, superseded)
		if e = s.Publish(r); e != nil {
			return e
		}
		op, index = findEpicCreate(r, in.EpicID)
	} else if intake != nil {
		if class, _ := observeEpicCreate(d, repo, *op); class == "no_effect" {
			release, superseded, e := intake.hold(d, projects, project, root, r, in)
			if e != nil {
				return e
			}
			defer release()
			r = withoutCreations(r, superseded)
			op, index = findEpicCreate(r, in.EpicID)
		}
	}
	class, obs := observeEpicCreate(d, repo, *op)
	out.Effects.Worktree = epicCreateWorktreeEffects[class]
	// A parent ref that moved after the intent is not an unknown Git effect:
	// nothing was created, so keep the intent and attempt no Git.
	if epicCreateParentMoved(obs) {
		r.EpicCreateOperations[index].Observations = append(r.EpicCreateOperations[index].Observations, obs)
		if e = s.Publish(r); e != nil {
			return e
		}
		out.Operation = r.EpicCreateOperations[index]
		out.Outcome = "pending"
		out.NextAction = "The selected branch and target are still absent; no Git attempt was made. Move the parent ref back to the expected OID, then retry the identical create request."
		return workspace.WorkError(workspace.ErrorWorkParentStale, out.NextAction, nil)
	}
	if class == "no_effect" || class == "branch_only" {
		if replay {
			if e = checkEpicBacklogItems(project, in.BacklogItems); e != nil {
				return e
			}
		}
		input := GitCreateInput{Repository: repo, Branch: in.Branch, SourceRef: "refs/heads/" + in.Branch, TargetLocator: target, ParentOID: in.ExpectedParentOID}
		var outcome GitCommandOutcome
		if class == "branch_only" {
			outcome = d.WorkGit.AddWorktreeForExistingBranch(input)
		} else {
			outcome = d.WorkGit.CreateBranchAndWorktree(input)
		}
		attempt := EpicCreateAttempt{Exit: outcome.Exit, Stdout: string(outcome.Stdout), Stderr: string(outcome.Stderr)}
		if outcome.Err != nil {
			attempt.Error = outcome.Err.Error()
		}
		r.EpicCreateOperations[index].Attempts = append(r.EpicCreateOperations[index].Attempts, attempt)
		// The actual effect, including a lost/nonzero response, determines recovery.
		class, obs = observeEpicCreate(d, repo, *op)
		out.Effects.Worktree = epicCreateWorktreeEffects[class]
	}
	r.EpicCreateOperations[index].Observations = append(r.EpicCreateOperations[index].Observations, obs)
	switch class {
	case "exact_effect":
		epic := EpicRecord{ID: in.EpicID, Title: in.Title, ProjectID: in.ProjectID, RepoBindings: []EpicRepoBinding{{RepoID: in.RepoID, GitCommonDir: op.GitCommonDir, Worktree: EpicWorktreeBinding{ID: op.WorktreeID, OwnerKind: "epic", OwnerID: in.EpicID, Origin: "ply_created", Locator: target, Ref: "refs/heads/" + in.Branch, OID: in.ExpectedParentOID, Tree: op.ParentTree, GitCommonDir: op.GitCommonDir}}}}
		if e = recordEpicBacklogItems(&epic, in.BacklogItems, d.WorkClock); e != nil {
			return e
		}
		r.Epics = append(r.Epics, epic)
		r.EpicBaseVersions = append(r.EpicBaseVersions, adoptedEpicBase(epic, epic.RepoBindings[0]))
		r.EpicCreateOperations[index].State = "completed"
		sortWorkRegistry(&r)
		sortQueueRegistry(&r)
		if e = s.Publish(r); e != nil {
			return e
		}
		out.Operation = r.EpicCreateOperations[index]
		out.Epic = &epic
		out.Outcome = "created"
		return nil
	case "no_effect", "branch_only":
		if e = s.Publish(r); e != nil {
			return e
		}
		return epicCreatePending(out, r.EpicCreateOperations[index], "Inspect epic show --format json, then repeat the identical create request to resume the observed no-effect or branch-only state.")
	default:
		r.EpicCreateOperations[index].State = "reconciliation_required"
		if e = s.Publish(r); e != nil {
			return e
		}
		return epicCreatePending(out, r.EpicCreateOperations[index], "Inspect epic show --format json; preserve the partial/unknown effect for producer reconciliation without cleanup or blind retry.")
	}
}
