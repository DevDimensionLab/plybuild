package taskwork

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// GoalDocumentInput names supplied product bytes. Ply computes native descriptors.
type GoalDocumentInput struct {
	ID      string `json:"id"`
	Locator string `json:"locator"`
}
type FirstGoalInput struct {
	TaskID      TaskID                 `json:"task_id"`
	SpecID      string                 `json:"spec_id"`
	Title       string                 `json:"title"`
	Objective   string                 `json:"objective"`
	Criteria    []string               `json:"criteria"`
	Constraints []string               `json:"constraints"`
	Documents   []GoalDocumentInput    `json:"documents"`
	Target      QueueTargetInput       `json:"target"`
	Executor    TaskExecutorAssignment `json:"executor"`
}
type GoalSourceBinding struct {
	ID        string `json:"id"`
	Locator   string `json:"locator"`
	SHA256    string `json:"sha256"`
	SizeBytes int    `json:"size_bytes"`
}
type FirstGoalResult struct {
	Title        string                     `json:"title"`
	Objective    string                     `json:"objective"`
	Criteria     []string                   `json:"criteria"`
	Constraints  []string                   `json:"constraints"`
	Executor     TaskExecutorAssignment     `json:"executor"`
	Kind         string                     `json:"kind"`
	TaskID       TaskID                     `json:"task_id"`
	Problem      *TaskRevisionRef           `json:"problem"`
	Goal         TaskGoalRef                `json:"goal"`
	Target       QueueTarget                `json:"target"`
	Sources      []GoalSourceBinding        `json:"sources"`
	CheckCwd     string                     `json:"check_cwd"`
	Readiness    string                     `json:"readiness"`
	Effects      []string                   `json:"effects"`
	Confirmation string                     `json:"confirmation"`
	Applied      bool                       `json:"applied"`
	Phase        string                     `json:"phase"`
	Contract     *TaskGoalContract          `json:"contract"`
	Queue        WorkspaceTaskQueueReadback `json:"queue"`
	NextArgv     []string                   `json:"next_argv"`
	Run          *string                    `json:"run"`
}

// RegisterFirstGoal publishes metadata under the existing registry CAS lock. The
// native Goal publication fences supplied intent for existing Tasks; content and
// queue publications supply recovery receipts, including after a lost response.
func RegisterFirstGoal(d Dependencies, in FirstGoalInput, apply bool, confirmation string) (out FirstGoalResult, err error) {
	if err = validateFirstGoalInput(in); err != nil {
		return out, err
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return out, err
	}
	work, err := workspace.DefinedProjectWork(root, in.Target.ProjectID)
	if err != nil {
		return out, err
	}
	docs := []canonicaljson.Value{}
	for _, doc := range in.Documents {
		b, e := d.TaskContent.ReadSource(doc.Locator, taskDocumentLimit)
		if e != nil {
			return out, e
		}
		if e = taskDocumentBytesValid(b); e != nil {
			return out, e
		}
		media := "text/plain"
		if filepath.Ext(doc.Locator) == ".md" {
			media = "text/markdown"
		}
		docs = append(docs, contentRefValue(map[string]any{"id": doc.ID, "source": map[string]any{"kind": "file", "locator": doc.Locator, "sha256": digestTaskBytes(b), "size_bytes": len(b), "media_type": media, "git_provenance": nil}}))
	}
	sort.Slice(docs, func(i, j int) bool { return contentIDKey(docs[i]) < contentIDKey(docs[j]) })
	run := func(projects workspace.ProjectSnapshot, session WorkItemStoreSession, r WorkItemRegistry) (runErr error) {
		target, _, e := resolveQueueTarget(d, work, r, projects, in.Target)
		if e != nil {
			return e
		}
		observed, e := d.WorkGit.ObserveWorktree(target.ParentLocator)
		if e != nil {
			return e
		}
		if observed.Ref != target.ParentRef {
			return queueError("first_goal_target_conflict", "registered return ref is not checked out")
		}
		// Only real input and the stable registered return identity enter this digest.
		token := queueDigest(struct {
			Input     FirstGoalInput
			Documents []canonicaljson.Value
			Target    QueueTarget
		}{in, docs, target})
		key := "first-goal/" + string(in.TaskID)
		if contentKey(key+"/queue") != nil {
			return workspace.WorkInvalidArguments("Task ID is too long for the native registration key")
		}
		task := TaskRecord{ID: in.TaskID, Title: in.Title, Description: "First Goal registration " + token, ProjectID: target.ProjectID, RepoID: target.RepoID, ParentEpicID: target.EpicID, GitCommonDir: target.GitCommonDir, WorktreeState: WorkItemUnbound}
		existing, _ := findTask(r, in.TaskID)
		identity := task
		if existing != nil {
			identity.Worktree, identity.WorktreeState = existing.Worktree, existing.WorktreeState
		}
		// A Task created by this helper keeps its original input fence. Imported
		// Tasks retain their own labels and Problem history instead.
		problemKey := "task-create/" + string(in.TaskID)
		createdHere := existing == nil
		if existing != nil {
			marker, hasMarker := strings.CutPrefix(existing.Description, "First Goal registration ")
			if create := taskPublication(r, problemKey); hasMarker && digestPattern.MatchString(marker) && create != nil {
				v, err := readRegisteredTaskManifest(d.TaskContent, work, r, create.OutcomeRef.ManifestSHA256)
				if err != nil {
					return err
				}
				initial := contentFields(v)
				createdHere = contentString(contentFields(initial["origin"]), "kind") == "task_create_summary" && contentString(initial, "summary") == existing.Description
			}
		}
		if !createdHere {
			problemKey = key + "/problem"
		}
		initialProblem := taskPublication(r, problemKey)
		if !createdHere && initialProblem != nil && (initialProblem.TaskID != in.TaskID || initialProblem.Operation != "task_create") {
			initialProblem = nil
		}
		unbound := existing != nil && existing.Worktree == nil && existing.WorktreeState == WorkItemUnbound
		state := taskContentState(r, in.TaskID)
		goalPub := taskPublication(r, key+"/goal")
		var goalManifest map[string]canonicaljson.Value
		basis := state.ProblemHead
		if goalPub != nil {
			v, err := readRegisteredTaskManifest(d.TaskContent, work, r, goalPub.OutcomeRef.ManifestSHA256)
			if err != nil {
				return err
			}
			goalManifest = contentFields(v)
			basis = valueRevision(goalManifest["problem"])
		}
		publishProblem := existing == nil || !createdHere && initialProblem == nil && basis == nil && goalPub == nil && unbound
		if existing != nil {
			if existing.ProjectID != target.ProjectID || existing.RepoID != target.RepoID || existing.ParentEpicID != target.EpicID || existing.GitCommonDir != target.GitCommonDir {
				return queueError("first_goal_identity_conflict", "Task scope differs from the selected Project/Repo/Epic; inspect the existing Task")
			}
			if createdHere {
				if !contentTypedEqual(*existing, identity) || initialProblem == nil {
					return queueError("first_goal_identity_conflict", "Task ID already belongs to different first-registration input")
				}
			} else if publishProblem || initialProblem != nil {
				// The Task summary is the basis before the Problem exists. Use
				// the same confirmation after our own initial publication.
				token = queueDigest(struct {
					Intent      string
					Title       string
					Description string
				}{token, existing.Title, existing.Description})
			} else {
				if basis == nil {
					return queueError("first_goal_identity_conflict", "existing Task needs a native current Problem; inspect Task content before registration")
				}
				token = queueDigest(struct {
					Intent  string
					Problem *TaskRevisionRef
				}{token, basis})
			}
			task = *existing
		}
		reserved, err := withArchive(d, work, r)
		if err != nil {
			return err
		}
		for _, s := range reserved.TaskSpecRevisions {
			if s.SpecID == in.SpecID && s.TaskID != in.TaskID {
				return queueError("first_goal_identity_conflict", "Spec ID belongs to another Task")
			}
		}
		goalEffect := "publish first Goal"
		if len(docs) > 0 {
			goalEffect = "preserve supplied documents and publish first Goal"
		}
		out = FirstGoalResult{Title: in.Title, Objective: in.Objective, Criteria: in.Criteria, Constraints: in.Constraints, Executor: in.Executor, Kind: "ply.workspace.first-goal", TaskID: in.TaskID, Goal: TaskGoalRef{SpecID: in.SpecID, Spec: TaskRevisionRef{Revision: 1}}, Target: target, Sources: []GoalSourceBinding{}, CheckCwd: target.ParentLocator, Readiness: "not_checked", Effects: []string{"publish Task and initial Problem", goalEffect, "append exact Goal to queue"}, Confirmation: token, Phase: "preview", NextArgv: []string{}}
		if !createdHere {
			out.Problem = basis
			out.Effects = []string{goalEffect, "append exact Goal to queue"}
			if publishProblem {
				out.Effects = append([]string{"publish initial Problem"}, out.Effects...)
			}
		}
		for _, v := range docs {
			m := contentFields(v)
			src := contentFields(m["source"])
			out.Sources = append(out.Sources, GoalSourceBinding{ID: contentString(m, "id"), Locator: contentString(src, "locator"), SHA256: contentString(src, "sha256"), SizeBytes: contentInt(src, "size_bytes")})
		}
		readback := func() error {
			if pub := taskPublication(r, problemKey); pub != nil && pub.TaskID == in.TaskID && pub.Operation == "task_create" && out.Problem == nil {
				out.Problem = &TaskRevisionRef{Revision: *pub.OutcomeRef.Revision, ManifestSHA256: pub.OutcomeRef.ManifestSHA256}
			}
			if pub := taskPublication(r, key+"/goal"); pub != nil {
				out.Goal.Spec = TaskRevisionRef{Revision: *pub.OutcomeRef.Revision, ManifestSHA256: pub.OutcomeRef.ManifestSHA256}
				c, e := loadTaskGoal(d, work, r, in.TaskID, out.Goal)
				if e != nil {
					return e
				}
				out.Contract = &c
				out.Problem = &c.Problem
			}
			var e error
			out.Queue, e = buildQueueReadback(d, work, r, projects, in.Target, false)
			return e
		}
		if e = readback(); e != nil {
			return e
		}
		effectsStarted := false
		defer func() {
			if runErr != nil && effectsStarted && session != nil {
				out.Phase = "partial"
				observed, readErr := session.Snapshot()
				if readErr == nil {
					r = observed
					readErr = readback()
				}
				if readErr != nil {
					runErr = fmt.Errorf("%w; after-state readback failed: %v", runErr, readErr)
				}
			}
		}()
		// A completed append is historical success even if a later execution has
		// prepared, removed or completed this Goal. Never reconstruct its old queue.
		completed := false
		for _, ev := range r.TaskQueueEvents {
			if ev.Kind == "set" && contentString(contentFields(queueRequestValue(ev.Request)), "publication_key") == key+"/queue" {
				entries := decodeQueueDraft(queueRequestValue(ev.Request)).Entries
				if out.Contract == nil || ev.QueueID != queueID(work.Workspace, target) || len(entries) == 0 || !contentTypedEqual(entries[len(entries)-1], TaskGoalQueueEntry{TaskID: in.TaskID, Goal: &out.Goal}) {
					return queueError("first_goal_publication_conflict", "append receipt differs from the exact registered Goal")
				}
				completed = true
			}
		}
		if apply && confirmation != token {
			return queueError("first_goal_confirmation_conflict", "preview confirmation differs from supplied product, document bytes, current Problem or selected target/policy/executor; preview again and inspect the changed basis")
		}
		if !completed {
			lifecycle, e := readWorkItemLifecycle(work)
			if e != nil {
				return e
			}
			if lifecycle.Task(in.TaskID) != LifecycleActive || lifecycle.Epic(target.EpicID) != LifecycleActive {
				return queueError("first_goal_inactive", "Task and Epic must be active")
			}
			nativeReady := existing != nil && existing.Worktree != nil && existing.Worktree.NativeReceiptVersion == nativeReceiptVersion && existing.WorktreeState == WorkItemReady
			if existing != nil && !unbound && !nativeReady {
				return queueError("first_goal_task_bound", "Task already has started or bound work without a completed registration")
			}
			if op, _ := findOperation(r, in.TaskID); op != nil {
				return queueError("first_goal_task_bound", "Task already has a worktree operation without a completed registration")
			}
			initialProblemMatches := initialProblem == nil || firstGoalHeadMatches(r, state.ProblemHead, problemKey)
			if existing != nil && (!publishProblem && state.ProblemHead == nil || !initialProblemMatches || !contentTypedEqual(state.ProblemHead, basis) || !firstGoalHeadMatches(r, state.SpecHead, key+"/goal")) {
				return queueError("first_goal_identity_conflict", "Task history is not this first registration")
			}
			for _, revision := range r.TaskSpecRevisions {
				if revision.TaskID == in.TaskID && (goalPub == nil || revision.Revision != 1 || revision.ManifestSHA256 != goalPub.OutcomeRef.ManifestSHA256) {
					return queueError("first_goal_identity_conflict", "Task already has Spec history; inspect its existing Goal")
				}
			}
		}
		q := foldQueue(r, queueID(work.Workspace, target))
		if !completed && len(q.Pending) >= 256 {
			return queueError("first_goal_queue_full", "queue append exceeds 256 entries")
		}
		for _, entry := range q.Pending {
			if !completed && entry.TaskID == in.TaskID {
				return queueError("first_goal_identity_conflict", "Task is already queued without this registration receipt")
			}
		}
		requirements := []TaskGoalRequirement{}
		for i, c := range in.Criteria {
			requirements = append(requirements, TaskGoalRequirement{ID: fmt.Sprintf("ac-%03d", i+1), Acceptance: c})
		}
		constraints := append([]string{}, in.Constraints...)
		sort.Strings(constraints)
		design := []canonicaljson.Value{}
		for _, doc := range docs {
			design = append(design, contentRefValue(map[string]any{"document_id": contentIDKey(doc), "section": nil}))
		}
		// Validate all caller content before creating the Task. The real Problem
		// head and original publication time replace these schema-valid placeholders.
		when := queueNow(d)
		problem := TaskRevisionRef{Revision: 1, ManifestSHA256: "sha256:" + fmt.Sprintf("%064d", 0)}
		if initialProblem != nil {
			when = initialProblem.RecordedAtUTC
			problem = TaskRevisionRef{Revision: *initialProblem.OutcomeRef.Revision, ManifestSHA256: initialProblem.OutcomeRef.ManifestSHA256}
		}
		if basis != nil {
			problem = *basis
		}
		if goalManifest != nil {
			when = contentString(contentFields(goalManifest["recorder"]), "recorded_at_utc")
		}
		draft := func() canonicaljson.Object {
			m := contentFields(contentEnvelope("WorkspaceTaskSpecDraft@2", map[string]canonicaljson.Value{"publication_key": key + "/goal", "task_id": string(in.TaskID), "registry_upgrade": nil, "expected_previous": nil, "title": in.Title, "change_reason": "Register the supplied first Goal.", "contract_kind": "goal", "objective": in.Objective, "problem": contentRefValue(problem), "requirements": contentRefValue(requirements), "design": design, "constraints": contentRefValue(constraints), "executor": contentRefValue(in.Executor), "documents": docs, "recorder": contentRefValue(TaskGoalQueueRecorder{ActorClaim: "local_cli_user", ControlSurface: "ply workspace task goal register", RecordedAtUTC: when})}))
			m["schema_version"] = int64(2)
			m["spec_id"] = in.SpecID
			return contentObject(m)
		}
		raw, e := canonicaljson.Marshal(draft())
		if e != nil {
			return e
		}
		if _, e = decodeTaskContent(raw, "spec_record", false, false); e != nil {
			return e
		}
		if goalPub != nil && (goalPub.TaskID != in.TaskID || goalPub.RequestSHA256 != digestTaskBytes(raw)) {
			return queueError("first_goal_publication_conflict", "supplied input differs from the immutable first Goal publication; repeat the original input")
		}
		if completed {
			out.Applied = true
			out.Phase = "registered"
			return nil
		}
		if !apply {
			return nil
		}
		// Return actual durable refs after a failed acknowledgement. The caller must
		// inspect these and repeat identical input; no rollback or dependent retry.
		effectsStarted = true
		if publishProblem {
			_, e = createTaskProblem(d, work, session, r, projects, task, problemKey)
			if e != nil {
				return fmt.Errorf("Task/Problem may be published; inspect Task %s, then repeat identical registration: %w", in.TaskID, e)
			}
			r, e = session.Snapshot()
			if e != nil {
				return e
			}
			initialProblem = taskPublication(r, problemKey)
			when = initialProblem.RecordedAtUTC
			problem = TaskRevisionRef{Revision: *initialProblem.OutcomeRef.Revision, ManifestSHA256: initialProblem.OutcomeRef.ManifestSHA256}
		}
		out.Phase = "task_published"
		raw, e = canonicaljson.Marshal(draft())
		if e != nil {
			return e
		}
		mutation := newTaskContentMutation(work.Workspace, in.TaskID, key+"/goal", digestTaskBytes(raw))
		e = publishTaskContent(d, work, session, r, task, projects, draft(), "spec_record", raw, &mutation, false)
		if e != nil {
			return fmt.Errorf("Goal may be published; inspect Task %s key %s/goal, then repeat identical registration: %w", in.TaskID, key, e)
		}
		r, e = session.Snapshot()
		if e != nil {
			return e
		}
		if e = readback(); e != nil {
			return e
		}
		out.Phase = "goal_published"
		// The same registry lock encloses read + append. CAS in Publish protects
		// against stale replacement; unrelated current/pending entries survive.
		q = foldQueue(r, queueID(work.Workspace, target))
		entries := append(append([]TaskGoalQueueEntry{}, q.Pending...), TaskGoalQueueEntry{TaskID: in.TaskID, Goal: &out.Goal})
		v := contentRefValue(WorkspaceTaskGoalQueueDraft{Kind: "WorkspaceTaskQueueDraft@2", SchemaVersion: 2, PublicationKey: key + "/queue", ProjectID: target.ProjectID, RepoID: target.RepoID, EpicID: target.EpicID, ExpectedRevision: q.Revision, Entries: entries, Recorder: TaskGoalQueueRecorder{ActorClaim: "local_cli_user", ControlSurface: "ply workspace task goal register", RecordedAtUTC: when}})
		if e = goalQueueDraftRule()(v); e != nil {
			return e
		}
		request := queueRequest(v)
		r.TaskQueueEvents = append(r.TaskQueueEvents, TaskQueueEvent{queueID(work.Workspace, target), q.Revision + 1, "set", queueDigest(request), request, queueNow(d)})
		sortQueueRegistry(&r)
		if e = session.Publish(r); e != nil {
			return fmt.Errorf("queue append may be published; inspect Task %s and queue, then repeat identical registration: %w", in.TaskID, e)
		}
		r, e = session.Snapshot()
		if e != nil {
			return e
		}
		out.Applied = true
		out.Phase = "registered"
		return readback()
	}
	if apply {
		err = d.ProjectLocks.WithSnapshotLock(root, func(p workspace.ProjectSnapshot) error {
			return withNewWorkID(d, work, "Task "+string(in.TaskID), func(r WorkItemRegistry) bool { return hasTask(r, in.TaskID) }, func() error {
				return d.WorkItems.WithLock(work, func(s WorkItemStoreSession) error {
					r, e := s.Snapshot()
					if e != nil {
						return e
					}
					return run(p, s, r)
				})
			})
		})
	} else {
		err = WithTaskSpecSnapshot(d, work, func(s *TaskSpecSession) error { return run(s.Projects, nil, s.Registry) })
	}
	return out, err
}

func validateFirstGoalInput(in FirstGoalInput) error {
	if missing := in.Executor.MissingFields(); len(missing) > 0 {
		return contentError(GoalExecutorRequired, "provide --"+strings.Join(missing, ", --"), nil)
	}
	if contentSlug(string(in.TaskID)) != nil || contentSlug(in.SpecID) != nil || contentText(128)(in.Title) != nil || contentText(8000)(in.Objective) != nil {
		return workspace.WorkInvalidArguments("explicit valid Task/Spec IDs, title and objective are required")
	}
	if in.Target.ProjectID == "" || in.Target.RepoID == "" || in.Target.EpicID == "" {
		return workspace.WorkInvalidArguments("explicit --project, --repo and --epic are required")
	}
	if len(in.Criteria) < 1 || len(in.Criteria) > 128 || len(in.Documents) > 31 {
		return workspace.WorkInvalidArguments("provide 1..128 observable criteria and at most 31 supplied documents")
	}
	for _, c := range in.Criteria {
		if e := contentText(2000)(c); e != nil {
			return workspace.WorkInvalidArguments("invalid observable criterion: " + e.Error())
		}
	}
	seen := map[string]bool{}
	for _, doc := range in.Documents {
		if contentKey(doc.ID) != nil || seen[doc.ID] || contentPath(doc.Locator) != nil {
			return workspace.WorkInvalidArguments("documents require unique IDs and absolute physical file paths")
		}
		seen[doc.ID] = true
	}
	return nil
}

// Before the append receipt, a changed Goal head is a conflict, never an
// invitation to queue a stale first revision. Completed historical retries are
// handled earlier and may legitimately observe a derived execution head.
func firstGoalHeadMatches(r WorkItemRegistry, head *TaskRevisionRef, key string) bool {
	pub := taskPublication(r, key)
	if pub == nil {
		return head == nil
	}
	return contentTypedEqual(head, &TaskRevisionRef{Revision: *pub.OutcomeRef.Revision, ManifestSHA256: pub.OutcomeRef.ManifestSHA256})
}
