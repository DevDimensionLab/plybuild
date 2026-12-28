package taskwork

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type TaskContentReadbackResult struct{ Value canonicaljson.Object }

func MarshalTaskContentReadback(r TaskContentReadbackResult) ([]byte, error) {
	return canonicaljson.Marshal(r.Value)
}
func MarshalTaskContentMutation(r TaskContentMutationResult) ([]byte, error) {
	v, e := contentValue(r)
	if e != nil {
		return nil, e
	}
	m := contentFields(v)
	m["next_transition_authorized"] = false
	return canonicaljson.Marshal(contentEnvelope("WorkspaceTaskContentMutationReadback@1", m))
}
func contentIntegrity(err error) string {
	if err == nil {
		return "valid"
	}
	if errors.Is(err, fs.ErrNotExist) {
		return "missing"
	}
	var contentErr *TaskContentError
	if errors.As(err, &contentErr) && contentErr.Code == "task_content_reader_incompatible" {
		return "incompatible"
	}
	if strings.Contains(err.Error(), "conflict") || strings.Contains(err.Error(), "invalid") {
		return "conflict"
	}
	return "unknown"
}

func contentIntegrityReason(integrity string) string {
	switch integrity {
	case "missing":
		return "task_content_missing"
	case "conflict":
		return "task_content_integrity_conflict"
	case "incompatible":
		return "task_content_reader_incompatible"
	default:
		return "task_content_observation_unknown"
	}
}
func readContentStart(d Dependencies, q TaskContentQuery, missingTask bool) (workspace.ProjectWork, WorkItemRegistry, *TaskRecord, error) {
	d = WithTaskContentScope(d, q.TaskID)
	if _, e := ParseTaskID(string(q.TaskID)); e != nil {
		return workspace.ProjectWork{}, WorkItemRegistry{}, nil, e
	}
	root, e := containingRegistrationWorkspace(d)
	if e != nil {
		return workspace.ProjectWork{}, WorkItemRegistry{}, nil, e
	}
	if d.WorkItems == nil {
		return workspace.ProjectWork{Workspace: root}, WorkItemRegistry{}, nil, contentError("task_content_observation_unknown", "registry reader unavailable", nil)
	}
	work, r, archived, e := locateTaskHistory(d, root, q.TaskID)
	if missingTask && isWorkNotFound(e) {
		return workspace.ProjectWork{Workspace: root}, emptyWorkItemRegistry(), nil, nil
	}
	if e != nil {
		return workspace.ProjectWork{Workspace: root}, WorkItemRegistry{}, nil, e
	}
	if !archived {
		if r, e = d.WorkItems.Snapshot(work); e != nil {
			return work, r, nil, e
		}
	}
	t, _ := findTask(r, q.TaskID)
	if t == nil && !missingTask {
		return work, r, nil, workspace.WorkError(workspace.ErrorWorkNotFound, "Task is not registered", nil)
	}
	return work, r, t, nil
}
func contentReadFreshness(d Dependencies, work workspace.ProjectWork, r WorkItemRegistry) string {
	if work.Dir == "" {
		return "fresh" // No Project holds the Task, so there is no registry to change.
	}
	after, e := d.WorkItems.Snapshot(work)
	if e == nil && after.RawSHA256 == r.RawSHA256 {
		return "fresh"
	}
	if e != nil || len(r.Epics) != 1 {
		return "unknown"
	}
	parts, e := d.WorkItems.SnapshotArchive(work)
	for _, part := range parts {
		if e == nil && part.Epics[0].ID == r.Epics[0].ID && part.RawSHA256 == r.RawSHA256 {
			return "fresh"
		}
	}
	return "unknown"
}
func contentReadEnvelope(kind string, m map[string]canonicaljson.Value) TaskContentReadbackResult {
	m["next_transition_authorized"] = false
	return TaskContentReadbackResult{contentEnvelope(kind, m)}
}
func contentActionValue(action TaskNextAction) canonicaljson.Value {
	v, _ := contentValue(action)
	return v
}
func contentRefValue(value any) canonicaljson.Value { v, _ := contentValue(value); return v }
func contentTaskAction(id TaskID) canonicaljson.Value {
	return contentActionValue(TaskNextAction{"inspect_task", "Inspect the Task and its current basis.", []string{"ply", "workspace", "task", "show", string(id)}})
}
func ShowTaskProblem(d Dependencies, q TaskContentQuery) (TaskContentReadbackResult, error) {
	d = WithTaskContentScope(d, q.TaskID)
	if q.Revision < 0 || q.Revision > 2147483647 {
		return TaskContentReadbackResult{}, contentError("task_content_invalid_input", "revision must be a positive integer", nil)
	}
	work, r, t, e := readContentStart(d, q, false)
	if e != nil {
		return TaskContentReadbackResult{}, e
	}
	var selected *TaskProblemReference
	for _, p := range r.TaskProblemRevisions {
		if p.TaskID == q.TaskID && (q.Revision == 0 || p.Revision == q.Revision) {
			v := p
			selected = &v
		}
	}
	var revision, legacy canonicaljson.Value
	integrity := "not_recorded"
	reasons := []string{}
	if selected == nil {
		if q.Revision != 0 {
			return TaskContentReadbackResult{}, workspace.WorkError(workspace.ErrorWorkNotFound, "problem revision is not registered", nil)
		}
		legacy = contentObject(map[string]canonicaljson.Value{"title": t.Title, "description": t.Description})
	} else {
		o, err := readRegisteredTaskManifest(d.TaskContent, work, r, selected.ManifestSHA256)
		integrity = contentIntegrity(err)
		if err == nil {
			revision = o
			err = verifyManifestDocuments(d.TaskContent, work, o)
			integrity = contentIntegrity(err)
		}
		if err != nil {
			reasons = append(reasons, contentIntegrityReason(integrity))
		}
	}
	return contentReadEnvelope("WorkspaceTaskProblemReadback@1", map[string]canonicaljson.Value{"workspace": work.Workspace, "task_id": string(q.TaskID), "registry_sha256": nullableDigest(r.RawSHA256), "revision": revision, "legacy_problem_summary": legacy, "integrity": integrity, "freshness": contentReadFreshness(d, work, r), "reasons": sortedContentStrings(reasons), "next_action": contentTaskAction(q.TaskID)}), nil
}
func nullableDigest(s string) canonicaljson.Value {
	if s == "" {
		return nil
	}
	return s
}
func verifyManifestDocuments(s *TaskContentStorage, work workspace.ProjectWork, o canonicaljson.Object) error {
	for _, v := range contentArray(contentFields(o), "documents") {
		m := contentFields(v)
		digest := contentString(m, "sha256")
		b, e := s.Read(work, "objects", digest)
		if e != nil {
			return e
		}
		if len(b) != contentInt(m, "size_bytes") || contentString(m, "locator") != taskContentPath(work, "objects", digest) {
			return contentError("task_content_integrity_conflict", "snapshot descriptor differs", nil)
		}
	}
	return nil
}
func selectionReadback(d Dependencies, work workspace.ProjectWork, r WorkItemRegistry, id TaskID) (canonicaljson.Value, string) {
	state := taskContentState(r, id)
	m := map[string]canonicaljson.Value{"event": contentRefValue(state.SelectionEvent), "action": nil, "solution": nil, "freshness": "none"}
	if state.SelectionEvent == nil {
		return contentObject(m), "none"
	}
	o, e := readRegisteredTaskManifest(d.TaskContent, work, r, state.SelectionEvent.ManifestSHA256)
	if e != nil {
		m["freshness"] = "unknown"
		return contentObject(m), "unknown"
	}
	v := contentFields(o)
	m["action"] = v["action"]
	m["solution"] = v["solution"]
	fresh := "current"
	if contentString(v, "action") == "withdraw" {
		fresh = "withdrawn"
	} else {
		sol := contentFields(v["solution"])
		spec := valueRevision(sol["spec"])
		asm := valueDecision(sol["assessment"])
		last := lastTaskAssessment(r, id, contentString(sol, "spec_id"), spec.Revision)
		if !contentTypedEqual(state.ProblemHead, valueRevision(sol["problem"])) || last == nil || last.ID != asm.ID || last.ManifestSHA256 != asm.ManifestSHA256 {
			fresh = "stale"
		}
	}
	m["freshness"] = fresh
	return contentObject(m), fresh
}
func ListTaskSpecs(d Dependencies, q TaskContentQuery) (TaskContentReadbackResult, error) {
	d = WithTaskContentScope(d, q.TaskID)
	work, r, _, e := readContentStart(d, q, false)
	if e != nil {
		return TaskContentReadbackResult{}, e
	}
	selected, fresh := selectionReadback(d, work, r, q.TaskID)
	sol := contentFields(contentFields(selected)["solution"])
	selectedRef := valueRevision(sol["spec"])
	revisions := []canonicaljson.Value{}
	reasons := []string{}
	var specID canonicaljson.Value
	for _, p := range r.TaskSpecRevisions {
		if p.TaskID != q.TaskID {
			continue
		}
		specID = p.SpecID
		o, e := readRegisteredTaskManifest(d.TaskContent, work, r, p.ManifestSHA256)
		m := contentFields(o)
		if e != nil {
			reasons = append(reasons, contentIntegrityReason(contentIntegrity(e)))
		}
		var assessment canonicaljson.Value
		if last := lastTaskAssessment(r, q.TaskID, p.SpecID, p.Revision); last != nil {
			a, e := readRegisteredTaskManifest(d.TaskContent, work, r, last.ManifestSHA256)
			if e == nil {
				assessment = contentObject(map[string]canonicaljson.Value{"id": last.ID, "manifest_sha256": last.ManifestSHA256, "outcome": contentFields(a)["outcome"]})
			} else {
				reasons = append(reasons, contentIntegrityReason(contentIntegrity(e)))
			}
		}
		revisions = append(revisions, contentObject(map[string]canonicaljson.Value{"revision": int64(p.Revision), "manifest_sha256": p.ManifestSHA256, "title": m["title"], "problem": m["problem"], "assessment": assessment, "selected": fresh != "withdrawn" && selectedRef != nil && selectedRef.Revision == p.Revision && selectedRef.ManifestSHA256 == p.ManifestSHA256}))
	}
	return contentReadEnvelope("WorkspaceTaskSpecListReadback@1", map[string]canonicaljson.Value{"workspace": work.Workspace, "task_id": string(q.TaskID), "registry_sha256": nullableDigest(r.RawSHA256), "spec_id": specID, "revisions": revisions, "selection": selected, "freshness": contentReadFreshness(d, work, r), "reasons": sortedContentStrings(sortedReasons(reasons)), "next_action": contentTaskAction(q.TaskID)}), nil
}

// ReadTaskSpecDocument returns the preserved bytes of one document of an exact
// Spec revision, verified against its descriptor.
func ReadTaskSpecDocument(d Dependencies, q TaskContentQuery, id string) ([]byte, error) {
	d = WithTaskContentScope(d, q.TaskID)
	if contentSlug(q.SpecID) != nil || q.Revision < 1 || q.Revision > 2147483647 {
		return nil, contentError("task_content_invalid_input", "--spec and --revision (1..2147483647) are required", nil)
	}
	work, r, _, e := readContentStart(d, q, false)
	if e != nil {
		return nil, e
	}
	for _, p := range r.TaskSpecRevisions {
		if p.TaskID == q.TaskID && p.SpecID == q.SpecID && p.Revision == q.Revision {
			return readManifestDocument(d.TaskContent, work, r, p.ManifestSHA256, id, "Spec")
		}
	}
	return nil, workspace.WorkError(workspace.ErrorWorkNotFound, "Spec revision is not registered", nil)
}

// ReadTaskProblemDocument returns the preserved bytes of one document of an
// exact problem revision, verified against its descriptor.
func ReadTaskProblemDocument(d Dependencies, q TaskContentQuery, id string) ([]byte, error) {
	d = WithTaskContentScope(d, q.TaskID)
	if q.Revision < 1 || q.Revision > 2147483647 {
		return nil, contentError("task_content_invalid_input", "--revision (1..2147483647) is required", nil)
	}
	work, r, _, e := readContentStart(d, q, false)
	if e != nil {
		return nil, e
	}
	for _, p := range r.TaskProblemRevisions {
		if p.TaskID == q.TaskID && p.Revision == q.Revision {
			return readManifestDocument(d.TaskContent, work, r, p.ManifestSHA256, id, "problem")
		}
	}
	return nil, workspace.WorkError(workspace.ErrorWorkNotFound, "problem revision is not registered", nil)
}

// readManifestDocument returns the bytes of document id of the registered
// manifest digest after checking every document of the manifest against its
// descriptor; kind names the revision in the not-found error.
func readManifestDocument(s *TaskContentStorage, work workspace.ProjectWork, r WorkItemRegistry, digest, id, kind string) ([]byte, error) {
	o, e := readRegisteredTaskManifest(s, work, r, digest)
	if e == nil {
		e = verifyManifestDocuments(s, work, o)
	}
	if e != nil {
		return nil, e
	}
	for _, v := range contentArray(contentFields(o), "documents") {
		m := contentFields(v)
		if contentString(m, "id") != id {
			continue
		}
		b, e := s.Read(work, "objects", contentString(m, "sha256"))
		if e != nil {
			return nil, e
		}
		if len(b) != contentInt(m, "size_bytes") {
			return nil, contentError("task_content_integrity_conflict", "snapshot descriptor differs", nil)
		}
		return b, nil
	}
	return nil, workspace.WorkError(workspace.ErrorWorkNotFound, "document is not part of this "+kind+" revision", nil)
}
func ShowTaskSpec(d Dependencies, q TaskContentQuery) (TaskContentReadbackResult, error) {
	d = WithTaskContentScope(d, q.TaskID)
	if contentSlug(q.SpecID) != nil || q.Revision < 1 || q.Revision > 2147483647 {
		return TaskContentReadbackResult{}, contentError("task_content_invalid_input", "--spec and --revision (1..2147483647) are required", nil)
	}
	work, r, t, e := readContentStart(d, q, false)
	if e != nil {
		return TaskContentReadbackResult{}, e
	}
	var ref *TaskRevisionRef
	for _, p := range r.TaskSpecRevisions {
		if p.TaskID == q.TaskID && p.SpecID == q.SpecID && p.Revision == q.Revision {
			ref = &TaskRevisionRef{p.Revision, p.ManifestSHA256}
		}
	}
	if ref == nil {
		return TaskContentReadbackResult{}, workspace.WorkError(workspace.ErrorWorkNotFound, "Spec revision is not registered", nil)
	}
	o, err := readRegisteredTaskManifest(d.TaskContent, work, r, ref.ManifestSHA256)
	integrity := contentIntegrity(err)
	reasons := []string{}
	if err == nil {
		err = verifyManifestDocuments(d.TaskContent, work, o)
		integrity = contentIntegrity(err)
	}
	if err != nil {
		reasons = append(reasons, contentIntegrityReason(integrity))
	}
	assessments := []canonicaljson.Value{}
	selections := []canonicaljson.Value{}
	for _, p := range r.TaskSpecAssessments {
		if p.TaskID == q.TaskID && p.SpecID == q.SpecID && p.SpecRevision == q.Revision {
			v, e := readRegisteredTaskManifest(d.TaskContent, work, r, p.ManifestSHA256)
			if e == nil {
				assessments = append(assessments, v)
			} else {
				integrity = contentIntegrity(e)
				reasons = append(reasons, contentIntegrityReason(integrity))
			}
		}
	}
	for _, p := range r.TaskSolutionSelections {
		if p.TaskID == q.TaskID {
			v, e := readRegisteredTaskManifest(d.TaskContent, work, r, p.ManifestSHA256)
			if e == nil {
				selections = append(selections, v)
			} else {
				integrity = contentIntegrity(e)
				reasons = append(reasons, contentIntegrityReason(integrity))
			}
		}
	}
	if err == nil && isTaskGoalSpec(o) {
		goal, e := loadTaskGoal(d, work, r, q.TaskID, TaskGoalRef{SpecID: q.SpecID, Spec: *ref})
		if e != nil {
			return TaskContentReadbackResult{}, e
		}
		if !contentTypedEqual(taskContentState(r, q.TaskID).ProblemHead, &goal.Problem) {
			reasons = append(reasons, "task_goal_problem_changed")
		}
		return contentReadEnvelope("WorkspaceTaskSpecReadback@2", map[string]canonicaljson.Value{"workspace": work.Workspace, "task_id": string(q.TaskID), "registry_sha256": nullableDigest(r.RawSHA256), "revision": o, "goal": contentRefValue(goal), "assessments": assessments, "selection_history": selections, "integrity": integrity, "selection_freshness": "not_selected", "target_freshness": "late_bound", "required_inputs": contentRefValue(goal.RequiredInputs), "task_spec_binding": nil, "reasons": sortedContentStrings(sortedReasons(reasons)), "next_action": contentActionValue(TaskNextAction{Kind: "inspect", Reason: "Goal documents are available as input to an explicitly chosen operation.", Argv: []string{}})}), nil
	}
	selectionFresh := "unknown"
	targetFresh := "unknown"
	inputs := []TaskSpecRequiredInput{}
	var basis *TaskSpecBasis
	projects, repos, e := d.Projects.Snapshot(work.Workspace)
	if e == nil {
		eval, e := currentTaskSpec(d, work, r, workspace.ProjectSnapshot{Projects: projects, Repos: repos}, *t, true)
		reasons = append(reasons, eval.Reasons...)
		if e != nil {
			reasons = append(reasons, contentIntegrityReason(contentIntegrity(e)))
		} else {
			selectionFresh = eval.SelectionFreshness
		}
		if e == nil && contentString(contentFields(eval.Spec), "spec_id") == q.SpecID && contentInt(contentFields(eval.Spec), "revision") == q.Revision {
			inputs = eval.RequiredInputs
			targetFresh = eval.TargetFreshness
			if eval.SelectionFreshness == "current" && eval.ContentIntegrity == "valid" && targetFresh == "fresh" {
				basis = eval.Basis
			}
		}
	} else {
		reasons = append(reasons, "task_content_observation_unknown")
	}
	if contentReadFreshness(d, work, r) != "fresh" {
		selectionFresh = "unknown"
		targetFresh = "unknown"
		basis = nil
		reasons = append(reasons, "task_content_observation_unknown")
	}
	var revision canonicaljson.Value
	if o != nil {
		revision = o
	}
	return contentReadEnvelope("WorkspaceTaskSpecReadback@1", map[string]canonicaljson.Value{"workspace": work.Workspace, "task_id": string(q.TaskID), "registry_sha256": nullableDigest(r.RawSHA256), "revision": revision, "assessments": assessments, "selection_history": selections, "integrity": integrity, "selection_freshness": selectionFresh, "target_freshness": targetFresh, "required_inputs": contentRefValue(inputs), "task_spec_binding": contentRefValue(basis), "reasons": sortedContentStrings(sortedReasons(reasons)), "next_action": contentTaskAction(q.TaskID)}), nil
}
func ShowTaskPublication(d Dependencies, q TaskContentQuery) (TaskContentReadbackResult, error) {
	d = WithTaskContentScope(d, q.TaskID)
	if e := contentKey(q.PublicationKey); e != nil {
		return TaskContentReadbackResult{}, e
	}
	work, r, _, err := readContentStart(d, q, true)
	if work.Workspace == "" {
		return TaskContentReadbackResult{}, err
	}
	classification := "not_published"
	integrity := "not_recorded"
	var publication, outcome canonicaljson.Value
	if err != nil {
		classification = "unknown"
		integrity = "unknown"
	} else if p := taskPublication(r, q.PublicationKey); p != nil {
		if p.TaskID != q.TaskID {
			return TaskContentReadbackResult{}, contentError("task_content_publication_conflict", "publication key belongs to a different Task", nil)
		}
		publication = contentRefValue(p)
		o, e := readRegisteredTaskManifest(d.TaskContent, work, r, p.OutcomeRef.ManifestSHA256)
		if e == nil {
			outcome = o
			e = verifyManifestDocuments(d.TaskContent, work, o)
		}
		integrity = contentIntegrity(e)
		classification = "published"
		if e != nil {
			classification = "unknown"
		}
	}
	if err == nil && contentReadFreshness(d, work, r) != "fresh" {
		classification = "unknown"
	}
	return contentReadEnvelope("WorkspaceTaskPublicationReadback@1", map[string]canonicaljson.Value{"workspace": work.Workspace, "task_id": string(q.TaskID), "publication_key": q.PublicationKey, "registry_sha256": nullableDigest(r.RawSHA256), "publication": publication, "outcome": outcome, "integrity": integrity, "classification": classification, "durability": "not_observed", "next_action": contentActionValue(contentInspectAction(q.TaskID, q.PublicationKey))}), nil
}

func buildTaskContentReadback(d Dependencies, work workspace.ProjectWork, r WorkItemRegistry, projects workspace.ProjectSnapshot, result TaskReadbackResult) canonicaljson.Object {
	t := result.Task
	state := taskContentState(r, t.ID)
	problem := map[string]canonicaljson.Value{"head": contentRefValue(state.ProblemHead), "title": nil, "summary": nil, "legacy_problem_summary": nil, "manifest_locator": nil, "integrity": "not_recorded"}
	reasons := []string{}
	if state.ProblemHead == nil {
		problem["title"] = t.Title
		problem["summary"] = t.Description
		problem["legacy_problem_summary"] = contentObject(map[string]canonicaljson.Value{"title": t.Title, "description": t.Description})
	} else {
		problem["manifest_locator"] = taskContentPath(work, "manifests", state.ProblemHead.ManifestSHA256)
		o, e := readRegisteredTaskManifest(d.TaskContent, work, r, state.ProblemHead.ManifestSHA256)
		if e == nil {
			e = verifyManifestDocuments(d.TaskContent, work, o)
		}
		if e == nil {
			problem["title"] = contentFields(o)["title"]
			problem["summary"] = contentFields(o)["summary"]
		}
		problem["integrity"] = contentIntegrity(e)
		if e != nil {
			reasons = append(reasons, contentIntegrityReason(contentIntegrity(e)))
		}
	}
	sel, _ := selectionReadback(d, work, r, t.ID)
	sol := contentFields(contentFields(sel)["solution"])
	var specID canonicaljson.Value
	for _, p := range r.TaskSpecRevisions {
		if p.TaskID == t.ID {
			specID = p.SpecID
		}
	}
	selected := valueRevision(sol["spec"])
	newer := selected != nil && state.SpecHead != nil && state.SpecHead.Revision > selected.Revision
	eval, e := currentTaskSpec(d, work, r, projects, t, true)
	sfresh := eval.SelectionFreshness
	if e != nil {
		eval.ContentIntegrity = contentIntegrity(e)
		eval.TargetFreshness = "unknown"
		sfresh = "unknown"
		reasons = append(reasons, contentIntegrityReason(contentIntegrity(e)))
	}
	if eval.ContentIntegrity == "" {
		eval.ContentIntegrity = "not_recorded"
	}
	reasons = append(reasons, eval.Reasons...)
	fresh := contentReadFreshness(d, work, r)
	ready := fresh == "fresh" && sfresh == "current" && eval.ContentIntegrity == "valid" && eval.TargetFreshness == "fresh" && result.WorktreeReady
	if fresh != "fresh" {
		sfresh = "unknown"
		reasons = append(reasons, "task_content_observation_unknown")
	}
	selection := contentFields(sel)
	selection["freshness"] = sfresh
	sel = contentObject(selection)
	action := TaskNextAction{"choose_operation", "Choose the next Task operation; recorded Problem and Spec are optional context.", []string{}}
	if fresh == "unknown" || sfresh == "unknown" || eval.ContentIntegrity == "missing" || eval.ContentIntegrity == "conflict" || eval.ContentIntegrity == "unknown" || problem["integrity"] != "valid" && problem["integrity"] != "not_recorded" {
		action = TaskNextAction{"inspect_task", "Resolve the reported content or basis conflict.", []string{"ply", "workspace", "task", "show", string(t.ID)}}
	}
	resource := result
	resource.Content = nil
	resource.Integration = nil
	b, _ := MarshalTaskReadback(resource)
	rv, _ := canonicaljson.DecodeStrict(b)
	var integration canonicaljson.Value
	if result.Integration != nil {
		bytes, e := MarshalTaskIntegrationReadback(*result.Integration)
		if e == nil {
			integration, _ = canonicaljson.DecodeStrict(bytes)
		}
	}
	m := map[string]canonicaljson.Value{"workspace": work.Workspace, "registry_sha256": nullableDigest(r.RawSHA256), "observed_at_utc": d.WorkClock.Now().UTC().Format(time.RFC3339Nano), "resource": rv, "integration": integration, "problem": contentObject(problem), "solution": contentObject(map[string]canonicaljson.Value{"spec_id": specID, "head": contentRefValue(state.SpecHead), "selected_revision": contentRefValue(selected), "newer_draft_available": newer}), "selection": sel, "ready_for_spec_handoff": ready, "freshness": contentObject(map[string]canonicaljson.Value{"registry": fresh, "content": eval.ContentIntegrity, "selection": sfresh, "target": eval.TargetFreshness}), "reasons": sortedContentStrings(sortedReasons(reasons)), "next_action": contentActionValue(action), "next_transition_authorized": false}
	o := contentFields(contentEnvelope("WorkspaceTaskReadback@3", m))
	o["schema_version"] = int64(3)
	return contentObject(o)
}
func TaskContentText(o canonicaljson.Object) string {
	m := contentFields(o)
	var out strings.Builder
	write := func(format string, args ...any) { fmt.Fprintf(&out, format, args...) }
	revision := func(v canonicaljson.Value) string {
		r := valueRevision(v)
		if r == nil {
			return "Not recorded"
		}
		return fmt.Sprintf("revision %d", r.Revision)
	}
	kind := contentString(m, "kind")
	if kind == "WorkspaceTaskReadback@3" {
		p, s, sel := contentFields(m["problem"]), contentFields(m["solution"]), contentFields(m["selection"])
		title := contentString(p, "title")
		if title == "" {
			title = "Problem content unavailable"
		}
		write("Task: %s\nProblem: %s\n", title, revision(p["head"]))
		if summary := contentString(p, "summary"); summary != "" {
			write("%s\n", summary)
		}
		if s["selected_revision"] != nil {
			write("Selected solution: %s, %s\n", contentString(s, "spec_id"), revision(s["selected_revision"]))
		} else {
			write("Selected solution: Not recorded\n")
		}
		if s["newer_draft_available"] == true {
			write("Newer draft: %s; the current choice has not changed\n", revision(s["head"]))
		}
		write("Selection: %s\n", contentString(sel, "freshness"))
		if m["ready_for_spec_handoff"] == true {
			write("Readiness: Ready for handoff preparation; no agent start authorized\n")
		} else {
			write("Readiness: Not ready for handoff preparation; no agent start authorized\n")
		}
		fresh := contentFields(m["freshness"])
		write("Documents: %s\n", contentString(fresh, "content"))
	} else {
		write("Task: %s\n", contentString(m, "task_id"))
		switch kind {
		case "WorkspaceTaskProblemReadback@1", "WorkspaceTaskSpecReadback@1", "WorkspaceTaskSpecReadback@2":
			r := contentFields(m["revision"])
			if len(r) == 0 {
				legacy := contentFields(m["legacy_problem_summary"])
				write("Problem: %s\n%s\n", contentString(legacy, "title"), contentString(legacy, "description"))
			} else {
				write("%s: revision %d\n", contentString(r, "title"), contentInt(r, "revision"))
				if summary := contentString(r, "summary"); summary != "" {
					write("%s\n", summary)
				}
				parts := contentFields(r["parts"])
				for _, name := range []string{"abstract", "functional", "technical"} {
					if part := contentFields(parts[name]); len(part) > 0 {
						write("%s: %s", strings.ToUpper(name[:1])+name[1:], contentString(part, "state"))
						if reason := contentString(part, "reason"); reason != "" {
							write(" (%s)", reason)
						}
						write("\n")
						for _, v := range contentArray(part, "documents") {
							ref := contentFields(v)
							write("  Document: %s\n", contentString(ref, "document_id"))
						}
					}
				}
				for _, raw := range contentArray(r, "documents") {
					d := contentFields(raw)
					write("Snapshot %s: %s\n", contentString(d, "id"), contentString(d, "locator"))
				}
				for _, raw := range contentArray(r, "requirements") {
					req := contentFields(raw)
					write("Requirement %s: %s\n", contentString(req, "id"), contentString(req, "acceptance"))
				}
			}
			write("Documents: %s\n", contentString(m, "integrity"))
			if kind == "WorkspaceTaskSpecReadback@2" {
				write("Goal contract: implementation details belong to the executor; the execution base is bound at start.\n")
			}
			if kind == "WorkspaceTaskSpecReadback@1" || kind == "WorkspaceTaskSpecReadback@2" {
				write("Selection: %s; target: %s\n", contentString(m, "selection_freshness"), contentString(m, "target_freshness"))
				write("Required handoff inputs: %d preserved files\n", len(contentArray(m, "required_inputs")))
			}
		case "WorkspaceTaskSpecListReadback@1":
			if len(contentArray(m, "revisions")) == 0 {
				write("Solution: Not recorded\n")
			}
			for _, raw := range contentArray(m, "revisions") {
				r := contentFields(raw)
				a := contentFields(r["assessment"])
				write("%s, revision %d: %s; assessment %s; selected %t\n", contentString(m, "spec_id"), contentInt(r, "revision"), contentString(r, "title"), contentString(a, "outcome"), r["selected"] == true)
			}
		case "WorkspaceTaskPublicationReadback@1":
			write("Publication %s: %s; integrity %s; durability %s\n", contentString(m, "publication_key"), contentString(m, "classification"), contentString(m, "integrity"), contentString(m, "durability"))
		}
	}
	write("Next action: %s\n", contentString(contentFields(m["next_action"]), "reason"))
	return out.String()
}
