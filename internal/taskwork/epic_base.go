package taskwork

import (
	"fmt"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

func adoptedEpicBase(e EpicRecord, b EpicRepoBinding) EpicBaseVersion {
	w := b.Worktree
	return EpicBaseVersion{ProjectID: e.ProjectID, RepoID: b.RepoID, EpicID: e.ID, Revision: 1, WorktreeID: w.ID, Locator: w.Locator, Ref: w.Ref, GitCommonDir: b.GitCommonDir, OID: w.OID, Tree: w.Tree}
}
func epicBases(r WorkItemRegistry, e EpicRecord, b EpicRepoBinding) []EpicBaseVersion {
	out := []EpicBaseVersion{}
	for _, v := range r.EpicBaseVersions {
		if v.EpicID == e.ID && v.RepoID == b.RepoID {
			out = append(out, v)
		}
	}
	return out
}
func currentEpicBase(r WorkItemRegistry, e EpicRecord, b EpicRepoBinding) EpicBaseVersion {
	v := epicBases(r, e, b)
	return v[len(v)-1]
}
func currentEpicBinding(r WorkItemRegistry, e EpicRecord, b EpicRepoBinding) EpicRepoBinding {
	v := currentEpicBase(r, e, b)
	b.Worktree.OID = v.OID
	b.Worktree.Tree = v.Tree
	return b
}
func historicalEpicBaseMatches(r WorkItemRegistry, epic EpicID, repo workspace.RepoID, wt WorktreeID, ref, oid, tree string) bool {
	e, _ := findEpic(r, epic)
	if e == nil {
		return false
	}
	b, _ := findEpicRepo(*e, repo)
	if b == nil {
		return false
	}
	for _, v := range epicBases(r, *e, *b) {
		if v.WorktreeID == wt && v.Ref == ref && v.OID == oid && v.Tree == tree {
			return true
		}
	}
	return false
}
func historicalEpicBinding(r WorkItemRegistry, e EpicRecord, b EpicRepoBinding, oid, tree string) (EpicRepoBinding, bool) {
	if !historicalEpicBaseMatches(r, e.ID, b.RepoID, b.Worktree.ID, b.Worktree.Ref, oid, tree) {
		return b, false
	}
	b.Worktree.OID = oid
	b.Worktree.Tree = tree
	return b, true
}

// Readbacks keep their published shape: a stored registry never requires an upgrade.
func registryReadback(r WorkItemRegistry) QueueRegistryReadback {
	return QueueRegistryReadback{RegistryFormat, r.RawSHA256, nil}
}
func queueError(code, detail string) error { return contentError(code, detail, nil) }
func queueNow(d Dependencies) string       { return d.WorkClock.Now().UTC().Format(time.RFC3339Nano) }
func queueDigest(v any) string {
	b, e := contentCanonical(v)
	if e != nil {
		return ""
	}
	return digestTaskBytes(b)
}
func queueID(root string, t QueueTarget) string {
	return "que_" + strings.TrimPrefix(queueDigest(map[string]any{"workspace_root": root, "project_id": t.ProjectID, "repo_id": t.RepoID, "epic_id": t.EpicID}), "sha256:")
}
func queueWorkspace(d Dependencies, root string) (IntegrationPlanWorkspace, error) {
	b, e := d.Files.ReadFile(workspace.MarkerPath(root))
	return IntegrationPlanWorkspace{Root: root, MarkerSHA256: digestTaskBytes(b)}, e
}

type QueueTargetInput struct {
	ProjectID workspace.ProjectID `json:"project_id"`
	RepoID    workspace.RepoID    `json:"repo_id"`
	EpicID    EpicID              `json:"epic_id"`
}

// queueTargetWork is the work of the Project a queue target belongs to: the
// named Project, or else the one whose repository holds the Git worktree of
// the current directory. A repository belongs to exactly one Project.
func queueTargetWork(d Dependencies, in QueueTargetInput) (workspace.ProjectWork, error) {
	root, e := containingRegistrationWorkspace(d)
	if e != nil {
		return workspace.ProjectWork{}, e
	}
	if in.ProjectID != "" {
		return workspace.DefinedProjectWork(root, in.ProjectID)
	}
	cwd, e := workspace.ProjectPhysicalWorkingDirectory(d.Files)
	if e != nil {
		return workspace.ProjectWork{}, e
	}
	for dir := cwd; dir == root || strings.HasPrefix(dir, root+string(filepath.Separator)); dir = filepath.Dir(dir) {
		if _, err := d.Files.Lstat(filepath.Join(dir, ".git")); err == nil {
			o, err := d.WorkGit.ObserveWorktree(dir)
			if err != nil {
				break
			}
			projects, repos, err := d.Projects.Snapshot(root)
			if err != nil {
				return workspace.ProjectWork{}, err
			}
			for _, repo := range repos {
				if repo.GitCommonDir != o.GitCommonDir {
					continue
				}
				for _, project := range projects {
					if slices.Contains(project.RepoIDs, repo.ID) {
						return workspace.DefinedProjectWork(root, project.ID)
					}
				}
			}
			break
		}
		if dir == root {
			break
		}
	}
	return workspace.ProjectWork{}, queueError("task_queue_context_required", "provide --project <id> --repo <id> --epic <id> for exactly one registered Epic worktree")
}

func resolveQueueTarget(d Dependencies, work workspace.ProjectWork, r WorkItemRegistry, projects workspace.ProjectSnapshot, in QueueTargetInput) (QueueTarget, workspace.RepoRecord, error) {
	return resolveGoalQueueTarget(d, work, r, projects, in, "")
}

// queueHasGoalSpec includes a goal's selected execution solution: publication
// may have completed before its Task preparation was reserved.
func queueHasGoalSpec(d Dependencies, r WorkItemRegistry, work workspace.ProjectWork, t QueueTarget, specID string) (bool, error) {
	q := foldQueue(r, queueID(work.Workspace, t))
	for _, entry := range q.Pending {
		if entry.Goal != nil && entry.Goal.SpecID == specID {
			return true, nil
		}
		if entry.Selection != nil {
			selection, err := readRegisteredTaskManifest(d.TaskContent, work, r, entry.Selection.ManifestSHA256)
			if err != nil {
				return false, err
			}
			solution := contentFields(contentFields(selection)["solution"])
			ref := valueRevision(solution["spec"])
			if contentString(solution, "spec_id") != specID || ref == nil {
				continue
			}
			spec, err := registeredTaskSpec(d, work, r, entry.TaskID, specID, ref)
			if err != nil {
				return false, err
			}
			if contentString(contentFields(spec), "contract_kind") == "execution" {
				return true, nil
			}
		}
	}
	return false, nil
}

// resolveGoalQueueTarget also lets a unique goal Spec choose among Epics that
// share the caller's directory. Explicit flags and unshared directories behave
// exactly as resolveQueueTarget.
func resolveGoalQueueTarget(d Dependencies, work workspace.ProjectWork, r WorkItemRegistry, projects workspace.ProjectSnapshot, in QueueTargetInput, specID string) (QueueTarget, workspace.RepoRecord, error) {
	explicit := in.ProjectID != "" || in.RepoID != "" || in.EpicID != ""
	if explicit && (in.ProjectID == "" || in.RepoID == "" || in.EpicID == "") {
		return QueueTarget{}, workspace.RepoRecord{}, queueError("task_queue_context_required", "provide all of --project <id> --repo <id> --epic <id>")
	}
	cwd, e := workspace.ProjectPhysicalWorkingDirectory(d.Files)
	if e != nil {
		return QueueTarget{}, workspace.RepoRecord{}, e
	}
	actualRoot := ""
	if !explicit {
		for dir := cwd; dir == work.Workspace || strings.HasPrefix(dir, work.Workspace+string(filepath.Separator)); dir = filepath.Dir(dir) {
			if _, err := d.Files.Lstat(filepath.Join(dir, ".git")); err == nil {
				o, err := d.WorkGit.ObserveWorktree(dir)
				if err != nil {
					return QueueTarget{}, workspace.RepoRecord{}, queueError("task_queue_context_required", "inspect the current Git worktree or supply --project <id> --repo <id> --epic <id>")
				}
				actualRoot = o.Locator
				break
			}
			if dir == work.Workspace {
				break
			}
		}
	}

	matches, current := []QueueTarget{}, []QueueTarget{}
	for _, ep := range r.Epics {
		for _, b := range ep.RepoBindings {
			if explicit && (ep.ID != in.EpicID || ep.ProjectID != in.ProjectID || b.RepoID != in.RepoID) {
				continue
			}
			if !explicit && actualRoot != b.Worktree.Locator {
				continue
			}
			target := QueueTarget{ep.ProjectID, b.RepoID, ep.ID, b.GitCommonDir, b.Worktree.ID, b.Worktree.Locator, b.Worktree.Ref}
			if !explicit {
				o, err := d.WorkGit.ObserveWorktree(b.Worktree.Locator)
				if err != nil || o.Locator != b.Worktree.Locator || o.GitCommonDir != b.GitCommonDir {
					continue
				}
				if o.Ref == b.Worktree.Ref {
					current = append(current, target)
				}
			}
			matches = append(matches, target)
		}
	}
	// A historical Epic whose ref is no longer checked out here never wins
	// over an Epic that names the current branch of the shared directory.
	if len(matches) > 1 && len(current) > 0 {
		matches = current
	}
	if len(matches) > 1 && specID != "" {
		withSpec := []QueueTarget{}
		for _, m := range matches {
			hasSpec, err := queueHasGoalSpec(d, r, work, m, specID)
			if err != nil {
				return QueueTarget{}, workspace.RepoRecord{}, err
			}
			if hasSpec {
				withSpec = append(withSpec, m)
			}
		}
		if len(withSpec) == 1 {
			matches = withSpec
		}
	}
	if len(matches) > 1 {
		commands := make([]string, len(matches))
		for i, m := range matches {
			commands[i] = fmt.Sprintf("--project %s --repo %s --epic %s", m.ProjectID, m.RepoID, m.EpicID)
		}
		return QueueTarget{}, workspace.RepoRecord{}, queueError("task_queue_context_required", "this worktree is the shared base of several Epics; choose one explicitly, or a goal Spec pending in only one of them: "+strings.Join(commands, " | "))
	}
	if len(matches) != 1 {
		return QueueTarget{}, workspace.RepoRecord{}, queueError("task_queue_context_required", "provide --project <id> --repo <id> --epic <id> for exactly one registered Epic worktree")
	}
	t := matches[0]
	_, repo, e := projectAndRepo(projects, t.ProjectID, t.RepoID)
	if e != nil {
		return t, repo, e
	}
	physical, e := filepath.EvalSymlinks(t.ParentLocator)
	if e != nil || physical != t.ParentLocator || repo.GitCommonDir != t.GitCommonDir {
		return t, repo, queueError("task_queue_target_conflict", "physical Epic or repository anchor changed")
	}
	obs, e := d.WorkGit.ObserveWorktree(t.ParentLocator)
	if e != nil {
		return t, repo, e
	}
	if obs.Locator != t.ParentLocator || obs.GitCommonDir != t.GitCommonDir {
		return t, repo, queueError("task_queue_target_conflict", "Epic worktree identity changed")
	}
	return t, repo, nil
}
func queueTargetBinding(r WorkItemRegistry, t QueueTarget) (EpicRecord, EpicRepoBinding) {
	e, _ := findEpic(r, t.EpicID)
	b, _ := findEpicRepo(*e, t.RepoID)
	return *e, *b
}
func queueParentObservation(d Dependencies, t QueueTarget) (PlanWorktreeObservation, error) {
	o, e := d.WorkGit.ObserveWorktree(t.ParentLocator)
	if e != nil {
		return PlanWorktreeObservation{}, e
	}
	if !o.InventoryMatch || o.Locator != t.ParentLocator || o.Ref != t.ParentRef || o.GitCommonDir != t.GitCommonDir || !o.Clean {
		return PlanWorktreeObservation{}, queueError("epic_base_stale", "Epic must have the same clean worktree, branch and repository")
	}
	if d.IntegrationGit == nil {
		return PlanWorktreeObservation{}, queueError("task_queue_observation_unknown", "integration Git observer is unavailable")
	}
	full, e := d.IntegrationGit.ObserveIntegrationWorktree(t.ParentLocator, t.ParentRef)
	if e != nil {
		return PlanWorktreeObservation{}, e
	}
	if full.OID != o.OID || full.Tree != o.Tree || !full.Symbolic || !full.Clean || len(full.InProgress) != 0 {
		return PlanWorktreeObservation{}, queueError("task_queue_observation_unknown", "Epic observation changed or has an operation in progress")
	}
	if full.ObjectFormat != "sha1" && full.ObjectFormat != "sha256" {
		return PlanWorktreeObservation{}, queueError("task_queue_git_capability_unsupported", fmt.Sprintf("Git observation for rev-parse --show-object-format=storage returned %q; this Task path requires \"sha1\" or \"sha256\" storage", full.ObjectFormat))
	}
	if full.RefFormat != "files" {
		return PlanWorktreeObservation{}, queueError("task_queue_git_capability_unsupported", fmt.Sprintf("Git observation for rev-parse --show-ref-format returned %q; this Task path requires \"files\" storage", full.RefFormat))
	}
	return planObservation(full), nil
}
func queueUnresolved(r WorkItemRegistry, t QueueTarget) []string {
	out := []string{}
	for _, o := range r.WorktreeOperations {
		if o.ParentEpicID == t.EpicID && o.RepoID == t.RepoID && o.State != "ready" {
			out = append(out, string(o.ID))
		}
	}
	for _, a := range r.IntegrationAuthorities {
		sameEpic := a.Plan.Epic.EpicID == t.EpicID && a.Plan.Repository.RepoID == t.RepoID
		sharedRef := a.Plan.Repository.GitCommonDir == t.GitCommonDir && a.Plan.Epic.ParentRef == t.ParentRef
		if (sameEpic || sharedRef) && !taskIntegrationAuthorityComplete(r, a.ID) {
			out = append(out, string(a.ID))
		}
	}
	for _, u := range r.EpicBaseUpdates {
		if u.Plan.Target == t && u.Phase == "intent" {
			out = append(out, u.ID)
		}
	}
	sort.Strings(out)
	return out
}
func pendingBaseUpdate(r WorkItemRegistry, epic EpicID, repo workspace.RepoID) bool {
	for _, u := range r.EpicBaseUpdates {
		if u.Plan.Target.EpicID == epic && u.Plan.Target.RepoID == repo && u.Phase == "intent" {
			return true
		}
	}
	return false
}

// Base updates publish metadata only. Git remains an independently observed input.
type EpicBaseInput struct {
	EpicID       EpicID
	RepoID       workspace.RepoID
	Apply        bool
	Confirmation string
}
type EpicBaseResult struct {
	Observed        *PlanWorktreeObservation     `json:"observed"`
	PersistedBefore *QueueRegistryReadback       `json:"persisted_before"`
	PersistedAfter  *QueueRegistryReadback       `json:"persisted_after"`
	Kind            string                       `json:"kind"`
	SchemaVersion   int                          `json:"schema_version"`
	Workspace       string                       `json:"workspace"`
	Target          QueueTarget                  `json:"target"`
	Versions        []EpicBaseVersion            `json:"versions"`
	Plan            *WorkspaceEpicBaseUpdatePlan `json:"plan"`
	Confirmation    *string                      `json:"confirmation"`
	Operation       *EpicBaseUpdate              `json:"operation"`
	State           string                       `json:"state"`
	Freshness       string                       `json:"freshness"`
	Reasons         []QueueReason                `json:"reasons"`
	BackupSHA256    *string                      `json:"backup_sha256"`
}

func baseResult(d Dependencies, work workspace.ProjectWork, r WorkItemRegistry, t QueueTarget) EpicBaseResult {
	ep, b := queueTargetBinding(r, t)
	v := epicBases(r, ep, b)
	out := EpicBaseResult{Kind: "WorkspaceEpicBaseReadback@1", SchemaVersion: 1, Workspace: work.Workspace, Target: t, Versions: v, State: "recorded", Freshness: "unknown", Reasons: []QueueReason{}}
	if d.IntegrationGit != nil {
		if full, e := d.IntegrationGit.ObserveIntegrationWorktree(t.ParentLocator, t.ParentRef); e == nil {
			o := planObservation(full)
			out.Observed = &o
		}
	}
	if o, e := queueParentObservation(d, t); e == nil {
		last := v[len(v)-1]
		out.Freshness = freshness(o.OID == last.OID && o.Tree == last.Tree)
	}
	return out
}
func buildBasePlan(d Dependencies, work workspace.ProjectWork, r WorkItemRegistry, projects workspace.ProjectSnapshot, in EpicBaseInput) (EpicBaseResult, error) {
	ep, _ := findEpic(r, in.EpicID)
	if ep == nil {
		return EpicBaseResult{}, queueError("epic_not_found", "Epic is not registered")
	}
	t, repo, e := resolveQueueTarget(d, work, r, projects, QueueTargetInput{ep.ProjectID, in.RepoID, in.EpicID})
	if e != nil {
		return EpicBaseResult{}, e
	}
	out := baseResult(d, work, r, t)
	obs, e := queueParentObservation(d, t)
	if e != nil {
		return out, e
	}
	b := out.Versions[len(out.Versions)-1]
	if obs.OID == b.OID {
		out.State = "unchanged"
		return out, nil
	}
	if b.Revision == 2147483647 {
		return out, queueError("epic_base_conflict", "base revision exhausted")
	}
	ancestor, e := d.IntegrationGit.CheckAncestor(repo, b.OID, obs.OID)
	if e != nil {
		return out, e
	}
	if !ancestor {
		return out, queueError("epic_base_conflict", "new Epic commit must descend from the current base")
	}
	unresolved := queueUnresolved(r, t)
	if len(unresolved) > 0 {
		return out, queueError("epic_base_blocked", "resolve pending operations before updating the base: "+strings.Join(unresolved, ", "))
	}
	w, e := queueWorkspace(d, work.Workspace)
	if e != nil {
		return out, e
	}
	affected := []EpicAffectedSelection{}
	for _, task := range r.Tasks {
		if task.ParentEpicID == t.EpicID && task.RepoID == t.RepoID {
			affected = append(affected, EpicAffectedSelection{task.ID, taskContentState(r, task.ID).SelectionEvent})
		}
	}
	p := WorkspaceEpicBaseUpdatePlan{Kind: "WorkspaceEpicBaseUpdatePlan@3", SchemaVersion: currentEpicBaseUpdatePlanSchema, Workspace: w, Target: t, RegistryFormatVersion: RegistryFormat, ExpectedRevision: b.Revision, PreviousOID: b.OID, PreviousTree: b.Tree, NextOID: obs.OID, NextTree: obs.Tree, ObservedParent: obs, AffectedSelections: affected, UnresolvedOperations: unresolved}
	h := queueDigest(p)
	out.Plan = &p
	out.Confirmation = &h
	out.State = "preview"
	return out, nil
}

// locateBaseEpic is the work of the Project that owns the Epic of a base
// read or update.
func locateBaseEpic(d Dependencies, id EpicID) (workspace.ProjectWork, error) {
	root, e := containingRegistrationWorkspace(d)
	if e != nil {
		return workspace.ProjectWork{}, e
	}
	work, e := LocateEpic(d, root, id)
	if isWorkNotFound(e) {
		return workspace.ProjectWork{}, queueError("epic_not_found", "Epic is not registered")
	}
	return work, e
}
func ShowEpicBase(d Dependencies, in EpicBaseInput) (EpicBaseResult, error) {
	root, e := containingRegistrationWorkspace(d)
	if e != nil {
		return EpicBaseResult{}, e
	}
	work, _, archived, e := locateEpicHistory(d, root, in.EpicID)
	if isWorkNotFound(e) {
		return EpicBaseResult{}, queueError("epic_not_found", "Epic is not registered")
	}
	if e != nil {
		return EpicBaseResult{}, e
	}
	var out EpicBaseResult
	e = withBaseRead(d, work, archived, func(registry WorkItemRegistry, projects workspace.ProjectSnapshot) error {
		ep, _ := findEpic(registry, in.EpicID)
		if ep == nil {
			return queueError("epic_not_found", "Epic is not registered")
		}
		t, _, e := resolveQueueTarget(d, work, registry, projects, QueueTargetInput{ep.ProjectID, in.RepoID, in.EpicID})
		if e != nil {
			return e
		}
		out = baseResult(d, work, registry, t)
		return nil
	})
	return out, e
}

// withBaseRead runs read with the registry of work under its lock, joined
// with the archive when archived, so the base of an Epic in the archive reads
// as before it moved.
func withBaseRead(d Dependencies, work workspace.ProjectWork, archived bool, read func(WorkItemRegistry, workspace.ProjectSnapshot) error) error {
	return WithTaskSpecSnapshot(d, work, func(s *TaskSpecSession) error {
		if !archived {
			return read(s.Registry, s.Projects)
		}
		registry, err := withArchive(d, work, s.Registry)
		if err != nil {
			return err
		}
		return read(registry, s.Projects)
	})
}
func UpdateEpicBase(d Dependencies, in EpicBaseInput) (EpicBaseResult, error) {
	work, e := locateBaseEpic(d, in.EpicID)
	if e != nil {
		return EpicBaseResult{}, e
	}
	var out EpicBaseResult
	if !in.Apply {
		e = WithTaskSpecSnapshot(d, work, func(s *TaskSpecSession) error {
			var e error
			out, e = buildBasePlan(d, work, s.Registry, s.Projects, in)
			return e
		})
		return out, e
	}
	if !digestPattern.MatchString(in.Confirmation) {
		return out, queueError("epic_base_confirmation_required", "apply requires the exact preview digest")
	}
	e = d.ProjectLocks.WithSnapshotLock(work.Workspace, func(projects workspace.ProjectSnapshot) error {
		return d.WorkItems.WithLock(work, func(session WorkItemStoreSession) error {
			r, e := session.Snapshot()
			if e != nil {
				return e
			}
			before := registryReadback(r)
			defer func() {
				out.PersistedBefore = &before
				if after, err := session.Snapshot(); err == nil {
					after := registryReadback(after)
					out.PersistedAfter = &after
				}
			}()
			id := "ebu_" + strings.TrimPrefix(in.Confirmation, "sha256:")
			for i, u := range r.EpicBaseUpdates {
				if u.ID == id {
					if u.Plan.Target.EpicID != in.EpicID || u.Plan.Target.RepoID != in.RepoID {
						return queueError("epic_base_conflict", "confirmation belongs to another target")
					}
					out = baseResult(d, work, r, u.Plan.Target)
					out.Operation = &u
					out.State = u.Phase
					if u.Phase == "conflict" {
						return queueError("epic_base_conflict", "preserved request closed without a new base; inspect ply workspace epic base operation show "+u.ID)
					}
					if u.Phase != "intent" {
						return nil
					}
					return finishBaseUpdate(d, work, projects, session, &r, i, &out)
				}
			}
			out, e = buildBasePlan(d, work, r, projects, in)
			if e != nil {
				return e
			}
			if out.Confirmation == nil || *out.Confirmation != in.Confirmation {
				return queueError("epic_base_conflict", "preview changed; inspect a new preview")
			}
			p := *out.Plan
			r.EpicBaseUpdates = append(r.EpicBaseUpdates, EpicBaseUpdate{ID: id, PlanSHA256: in.Confirmation, Plan: p, Phase: "intent", RecordedAtUTC: queueNow(d)})
			sortQueueRegistry(&r)
			if e = session.Publish(r); e != nil {
				observeBasePublication(d, work, session, p.Target, id, &out)
				return fmt.Errorf("%w; inspect ply workspace epic base operation show %s", e, id)
			}
			for i := range r.EpicBaseUpdates {
				if r.EpicBaseUpdates[i].ID == id {
					return finishBaseUpdate(d, work, projects, session, &r, i, &out)
				}
			}
			return fmt.Errorf("missing published base request")
		})
	})
	return out, e
}
func finishBaseUpdate(d Dependencies, work workspace.ProjectWork, projects workspace.ProjectSnapshot, session WorkItemStoreSession, r *WorkItemRegistry, index int, out *EpicBaseResult) error {
	u := r.EpicBaseUpdates[index]
	p := u.Plan
	ep, b := queueTargetBinding(*r, p.Target)
	previous := currentEpicBase(*r, ep, b)
	obs, e := queueParentObservation(d, p.Target)
	conflict := e != nil || !contentTypedEqual(obs, p.ObservedParent) || previous.Revision != p.ExpectedRevision || previous.OID != p.PreviousOID
	if !conflict {
		candidate := *r
		candidate.EpicBaseUpdates = []EpicBaseUpdate{}
		for _, v := range r.EpicBaseUpdates {
			if v.ID != u.ID {
				candidate.EpicBaseUpdates = append(candidate.EpicBaseUpdates, v)
			}
		}
		fresh, err := buildBasePlan(d, work, candidate, projects, EpicBaseInput{EpicID: p.Target.EpicID, RepoID: p.Target.RepoID})
		if err != nil || fresh.Plan == nil {
			conflict = true
		} else {
			conflict = !contentTypedEqual(*fresh.Plan, p)
		}
	}
	if conflict {
		u.Phase = "conflict"
		u.Outcome = &EpicBaseUpdateOutcome{Reasons: []QueueReason{{"epic_base_conflict", "target changed after intent publication"}}}
	} else {
		v := previous
		v.PreviousRevision = &previous.Revision
		v.Revision++
		v.OID = p.NextOID
		v.Tree = p.NextTree
		v.UpdateID = &u.ID
		r.EpicBaseVersions = append(r.EpicBaseVersions, v)
		u.Phase = "committed"
		u.Outcome = &EpicBaseUpdateOutcome{Revision: &v.Revision, Reasons: []QueueReason{}}
	}
	r.EpicBaseUpdates[index] = u
	sortQueueRegistry(r)
	out.Operation = &u
	out.State = "unknown"
	if e = session.Publish(*r); e != nil {
		observeBasePublication(d, work, session, p.Target, u.ID, out)
		return fmt.Errorf("%w; inspect ply workspace epic base operation show %s", e, u.ID)
	}
	actual, e := session.Snapshot()
	if e != nil {
		return e
	}
	*out = baseResult(d, work, actual, p.Target)
	out.Operation = &u
	out.State = u.Phase
	if conflict {
		return queueError("epic_base_conflict", "preserved request closed without a new base; inspect a new preview")
	}
	return nil
}
func ShowEpicBaseOperation(d Dependencies, id string) (EpicBaseResult, error) {
	root, e := containingRegistrationWorkspace(d)
	if e != nil {
		return EpicBaseResult{}, e
	}
	work, _, archived, e := locateHistory(d, root, "base request "+id, func(r WorkItemRegistry) bool {
		for _, u := range r.EpicBaseUpdates {
			if u.ID == id {
				return true
			}
		}
		return false
	})
	if isWorkNotFound(e) {
		return EpicBaseResult{}, queueError("epic_base_operation_not_found", "base request is not recorded")
	}
	if e != nil {
		return EpicBaseResult{}, e
	}
	var out EpicBaseResult
	e = withBaseRead(d, work, archived, func(registry WorkItemRegistry, _ workspace.ProjectSnapshot) error {
		for _, u := range registry.EpicBaseUpdates {
			if u.ID == id {
				out = baseResult(d, work, registry, u.Plan.Target)
				out.Operation = &u
				out.State = u.Phase
				if u.Phase == "intent" {
					out.State = "not_committed"
				}
				return nil
			}
		}
		return queueError("epic_base_operation_not_found", "base request is not recorded")
	})
	return out, e
}

func observeBasePublication(d Dependencies, work workspace.ProjectWork, session WorkItemStoreSession, target QueueTarget, id string, out *EpicBaseResult) {
	r, e := session.Snapshot()
	if e != nil {
		out.State = "unknown"
		return
	}
	*out = baseResult(d, work, r, target)
	out.State = "not_recorded"
	after := registryReadback(r)
	out.PersistedAfter = &after
	for _, u := range r.EpicBaseUpdates {
		if u.ID == id {
			out.Operation = &u
			out.State = u.Phase
			return
		}
	}
}
