package humaninput

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/procenv"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// observe accepts only the physical Ply workspace root. It reads the marker
// and never discovers a workspace from cwd.
func observe(d Dependencies, root string) error {
	if absoluteInput(root) != nil {
		return fail(CodeInvalidArguments, "--workspace must name the physical absolute normalized workspace root")
	}
	if ws, e := workspace.ObserveRoot(d.Workspace.Dependencies, root); e != nil || ws.Root != root {
		return fail(CodeInvalidArguments, "--workspace is not a physical Ply workspace root")
	}
	return nil
}

type registrations struct {
	projects []workspace.ProjectRecord
	repos    []workspace.RepoRecord
	registry taskwork.WorkItemRegistry
}

func readRegistrations(d Dependencies, root string) (registrations, error) {
	var r registrations
	var e error
	if d.Workspace.Projects == nil || d.Workspace.WorkItems == nil {
		return r, invalidState("workspace registration readers are unavailable")
	}
	if r.projects, r.repos, e = d.Workspace.Projects.Snapshot(root); e != nil {
		return r, invalidState("project registrations cannot be read")
	}
	r.registry, e = readWorkItems(d, root)
	return r, e
}

// readScope reads what checkScope needs for s without Git: Project and
// repository IDs from the definitions, and the work-item registers only when
// s names a Task. It has no repos.
func readScope(d Dependencies, root string, s Scope) (registrations, error) {
	var r registrations
	defined, e := workspace.DefinedProjects(d.Workspace.Dependencies, root)
	if e != nil {
		return r, invalidState("project registrations cannot be read")
	}
	r.projects = defined.Projects
	if s.TaskID == nil {
		return r, nil
	}
	if d.Workspace.WorkItems == nil {
		return r, invalidState("workspace registration readers are unavailable")
	}
	r.registry, e = readWorkItems(d, root)
	return r, e
}

func readWorkItems(d Dependencies, root string) (taskwork.WorkItemRegistry, error) {
	registries, e := taskwork.SnapshotWorkspace(d.Workspace, root)
	if e != nil {
		return taskwork.WorkItemRegistry{}, invalidState("work-item registrations cannot be read")
	}
	return taskwork.MergeRegistries(registries), nil
}

// checkScope validates the project, optional repository and optional existing
// Task against the registers. It never creates or rewrites a registration.
func (r registrations) checkScope(s Scope) (*workspace.ProjectRecord, string) {
	var project *workspace.ProjectRecord
	for i := range r.projects {
		if string(r.projects[i].ID) == s.ProjectID {
			project = &r.projects[i]
		}
	}
	if project == nil {
		return nil, "project " + s.ProjectID + " is not registered in this workspace"
	}
	if s.RepoID != nil {
		found := false
		for _, id := range project.RepoIDs {
			found = found || string(id) == *s.RepoID
		}
		if !found {
			return nil, "repository " + *s.RepoID + " does not belong to project " + s.ProjectID
		}
	}
	if s.TaskID != nil {
		if s.RepoID == nil {
			return nil, "a Task question also names the Task's repository"
		}
		found := false
		for _, t := range r.registry.Tasks {
			if string(t.ID) == *s.TaskID {
				found = true
				if string(t.ProjectID) != s.ProjectID || string(t.RepoID) != *s.RepoID {
					return nil, "Task " + *s.TaskID + " belongs to another project or repository"
				}
			}
		}
		if !found {
			return nil, "Task " + *s.TaskID + " is not registered; a question does not create a Task"
		}
	}
	return project, ""
}

// checkOrigin requires the agent's physical cwd to belong to the project: its
// wrapper, repositories, companions or registered Epic/Task worktrees.
func (r registrations) checkOrigin(project *workspace.ProjectRecord, origin string) string {
	if absoluteInput(origin) != nil {
		return "origin_cwd must be a physical absolute normalized directory"
	}
	if info, e := os.Lstat(origin); e != nil || !info.IsDir() {
		return "origin_cwd must be an existing directory"
	}
	if _, matches := r.matchOrigin(*project, origin); matches {
		return ""
	}
	return "origin_cwd does not belong to project " + string(project.ID) + "'s wrapper, repositories, companions or worktrees"
}

func (r registrations) matchOrigin(project workspace.ProjectRecord, origin string) (*string, bool) {
	var repoID *string
	var repoPath string
	matchRepo := func(path string, id workspace.RepoID) {
		if workspace.PathWithin(path, origin) && len(path) > len(repoPath) {
			value := string(id)
			repoID, repoPath = &value, path
		}
	}
	for _, repo := range r.repos {
		for _, id := range project.RepoIDs {
			if repo.ID == id {
				matchRepo(repo.Locator, id)
			}
		}
	}
	for _, epic := range r.registry.Epics {
		if epic.ProjectID == project.ID {
			for _, b := range epic.RepoBindings {
				matchRepo(b.Worktree.Locator, b.RepoID)
			}
		}
	}
	for _, t := range r.registry.Tasks {
		if t.ProjectID == project.ID && t.Worktree != nil {
			matchRepo(t.Worktree.Locator, t.RepoID)
		}
	}
	if repoID != nil || workspace.PathWithin(project.Wrapper, origin) {
		return repoID, true
	}
	for _, c := range project.Companions {
		if workspace.PathWithin(c.Locator, origin) {
			return nil, true
		}
	}
	return nil, false
}

// AskFromOrigin resolves the publication scope from the agent's physical cwd
// using the same registered paths that authorize an explicit draft.
func AskFromOrigin(d Dependencies, root string, draft QuestionDraft) (Question, error) {
	if e := observe(d, root); e != nil {
		return Question{}, e
	}
	regs, e := readRegistrations(d, root)
	if e != nil {
		return Question{}, e
	}
	for _, project := range regs.projects {
		repo, matches := regs.matchOrigin(project, draft.OriginCWD)
		if !matches {
			continue
		}
		if draft.ProjectID != "" {
			return Question{}, fail(CodeScopeInvalid, "the current directory matches more than one registered project")
		}
		draft.ProjectID, draft.RepoID = string(project.ID), repo
	}
	if draft.ProjectID == "" {
		return Question{}, fail(CodeScopeInvalid, "the current directory does not belong to a registered project")
	}
	if e := validateDraft(draft); e != nil {
		return Question{}, e
	}
	return askRegisteredDraft(d, root, draft, regs)
}

// AskDraft creates, or finds again, the one question for this publication key.
// The same key with the same content is idempotent; other content conflicts.
func AskDraft(d Dependencies, root string, draft QuestionDraft) (Question, error) {
	regs, e := readDraftRegistrations(d, root, draft)
	if e != nil {
		return Question{}, e
	}
	return askRegisteredDraft(d, root, draft, regs)
}

// CheckDraft validates a scoped question without publishing it.
func CheckDraft(d Dependencies, root string, draft QuestionDraft) error {
	regs, e := readDraftRegistrations(d, root, draft)
	if e != nil {
		return e
	}
	_, project, e := regs.draftScope(draft)
	if e != nil {
		return e
	}
	return checkPlans(*project, draft.Plans)
}

func readDraftRegistrations(d Dependencies, root string, draft QuestionDraft) (registrations, error) {
	if e := observe(d, root); e != nil {
		return registrations{}, e
	}
	if e := validateDraft(draft); e != nil {
		return registrations{}, e
	}
	return readRegistrations(d, root)
}

func (regs registrations) draftScope(draft QuestionDraft) (Scope, *workspace.ProjectRecord, error) {
	scope := Scope{ProjectID: draft.ProjectID, RepoID: draft.RepoID, TaskID: draft.TaskID, ActivityID: draft.ActivityID, ActivityTitle: draft.ActivityTitle}
	project, problem := regs.checkScope(scope)
	if problem == "" {
		problem = regs.checkOrigin(project, draft.OriginCWD)
	}
	if problem != "" {
		return Scope{}, nil, fail(CodeScopeInvalid, problem)
	}
	return scope, project, checkBacklogItems(*project, draft.BacklogItems)
}

// storedOptions are the agent's choices followed by OtherOption.
func storedOptions(draft QuestionDraft) []Option {
	if draft.AnswerKind != AnswerChoice {
		return draft.Options
	}
	return append(slices.Clip(draft.Options), OtherOption)
}

// StoredOptionIDs are the IDs of the choices a question from draft gets.
func StoredOptionIDs(draft QuestionDraft) []string {
	options := storedOptions(draft)
	ids := make([]string, len(options))
	for i, option := range options {
		ids[i] = option.ID
	}
	return ids
}

func askRegisteredDraft(d Dependencies, root string, draft QuestionDraft, regs registrations) (Question, error) {
	scope, project, e := regs.draftScope(draft)
	if e != nil {
		return Question{}, e
	}
	ws, e := workspace.ObserveWorkspaceRoot(d.Workspace.Files, root)
	if e != nil {
		return Question{}, e
	}
	record := questionRecord{WorkspaceID: ws.ID, DigestBasis: ws.ID, QuestionID: questionIDFor(ws.ID, draft.ProjectID, draft.PublicationKey), PublicationKey: draft.PublicationKey, Scope: scope, Text: draft.Text, Reason: draft.Reason, AnswerKind: draft.AnswerKind, Options: storedOptions(draft), Plans: draft.Plans, BacklogItems: draft.BacklogItems}
	record.QuestionSHA256 = questionDigest(record)
	record.RecordSHA256 = questionProof(record)
	st, found, e := projectStore(root, draft.ProjectID)
	if e != nil {
		return Question{}, e
	}
	if !found {
		return Question{}, fail(CodeScopeInvalid, "project "+draft.ProjectID+" is not defined in the workspace")
	}
	existing := func() (Question, bool, error) {
		q, e := PublicationQuestion(st.work, record.PublicationKey)
		if e == nil && q.QuestionID == "" {
			return q, false, nil
		}
		if e != nil {
			return q, true, e
		}
		expected := record
		original, e := readQuestionRecord(st, q.QuestionID)
		if e != nil {
			return q, true, e
		}
		expected.QuestionID = q.QuestionID
		expected.DigestBasis = original.DigestBasis
		if q.QuestionSHA256 != questionDigest(expected) {
			return q, true, failOn(q, CodePublicationConflict, "this publication key already names a different question; publish a changed question under a new key")
		}
		return q, true, nil
	}
	var out Question
	created := false
	writeQuestion := func() error {
		if q, found, e := existing(); found {
			out = q
			return e
		}
		if e := checkPlans(*project, draft.Plans); e != nil {
			return e
		}
		return withLock(st, func() error {
			q, found, e := existing()
			if found {
				out = q
				return e
			}
			if e := scopeStillRegistered(d, root, draft); e != nil {
				return e
			}
			for _, kind := range stateKinds {
				if _, err := os.Lstat(factPath(st, kind, record.QuestionID)); !os.IsNotExist(err) {
					return invalidState("question " + record.QuestionID + " has remaining state; run workspace clean before publishing it again")
				}
			}
			record.Source, e = questionSource(draft)
			if e != nil {
				return e
			}
			record.Source.OriginCWD = workspace.StorePath(root, record.Source.OriginCWD)
			record.CreatedAtUTC = d.now()
			if e = st.publish(questionPath(st, record.QuestionID), record); e != nil {
				return e
			}
			created = true
			out, e = view(st, record.QuestionID)
			return e
		})
	}
	if d.WithPublication == nil {
		e = writeQuestion()
	} else {
		e = d.WithPublication(*project, draft.PublicationKey, StoredOptionIDs(draft), writeQuestion)
	}
	if e != nil && errorCode(e) == "" {
		return out, fail(CodeOutcomeUnknown, "publication did not complete: "+e.Error()+"; ask again with the same publication key")
	}
	if created && e == nil {
		d.waitingChanged(out)
	}
	return out, e
}

func questionSource(draft QuestionDraft) (Source, error) {
	source := Source{Provider: draft.Provider, SessionID: draft.SessionID, OriginCWD: draft.OriginCWD, Provenance: ProvenanceAgent}
	if draft.SessionID == nil {
		return source, nil
	}
	root, err := procenv.StateRoot(os.Getenv, os.UserHomeDir, true)
	if err != nil {
		return source, err
	}
	post, found, err := agentregister.OpenState(root, time.Now).Find(draft.Provider + ":" + *draft.SessionID)
	if found {
		source.AgentName, source.AgentProject = post.Name, post.Project
	}
	return source, err
}

// scopeStillRegistered checks the scope of draft again under the store lock,
// which ply workspace clean holds while it moves archived Epics, so a question
// about a Task is never created for a Task that has just moved.
func scopeStillRegistered(d Dependencies, root string, draft QuestionDraft) error {
	regs, e := readRegistrations(d, root)
	if e != nil {
		return e
	}
	_, _, e = regs.draftScope(draft)
	return e
}

// checkBacklogItems requires every ID to name an item in project's backlog.
func checkBacklogItems(project workspace.ProjectRecord, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	dir, e := project.Data().Backlog()
	if e != nil {
		return invalidState("the backlog of project " + string(project.ID) + " cannot be resolved")
	}
	items := backlog.Open(dir)
	for _, id := range ids {
		_, e := items.Read(id)
		var be *backlog.Error
		switch {
		case e == nil:
		case errors.As(e, &be) && be.Class == backlog.ClassItemNotFound:
			return fail(CodeScopeInvalid, "backlog item "+id+" is not in the backlog of project "+string(project.ID))
		default:
			return invalidState("backlog item " + id + " cannot be read")
		}
	}
	return nil
}

func errorCode(e error) string {
	var x *Error
	if errors.As(e, &x) {
		return x.Code
	}
	return ""
}

var states = map[string]bool{StateWaiting: true, StateAnswered: true, StateReceived: true, StateContinued: true, StateWithdrawn: true}

func PublicationQuestion(work workspace.ProjectWork, key string) (Question, error) {
	inv, err := openQuestionInventory(store{work})
	if err != nil {
		return Question{}, err
	}
	defer inv.close()
	ids, err := inv.ids()
	if err != nil {
		return Question{}, err
	}
	var found Question
	for _, id := range ids {
		r, err := inv.record(id)
		if errorCode(err) == CodeNotFound {
			continue
		}
		if err != nil {
			return Question{}, err
		}
		if r.PublicationKey != key {
			continue
		}
		if found.QuestionID != "" {
			return Question{}, invalidState("duplicate publication key")
		}
		found, err = viewRecord(inv.store, r)
		if err != nil {
			return Question{}, err
		}
	}
	return found, nil
}

// WaitingQuestions reads only the questions that wait for an answer.
func WaitingQuestions(work workspace.ProjectWork) ([]Question, error) {
	inv, err := openQuestionInventory(store{work})
	if err != nil {
		return nil, err
	}
	defer inv.close()
	ids, err := inv.waitingIDs()
	if err != nil {
		return nil, err
	}
	questions := []Question{}
	for _, id := range ids {
		q, err := inv.view(id)
		if errorCode(err) == CodeNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		if q.State == StateWaiting {
			questions = append(questions, q)
		}
	}
	return questions, nil
}

// WaitingQuestionActors reads only the questions that wait for an answer.
// A failed read returns no actor set, since absence could not be established.
func WaitingQuestionActors(work workspace.ProjectWork) (map[string]bool, error) {
	inv, err := openQuestionInventory(store{work})
	if err != nil {
		return nil, err
	}
	defer inv.close()
	ids, err := inv.waitingIDs()
	if err != nil {
		return nil, err
	}
	actors := make(map[string]bool)
	for _, id := range ids {
		q, err := inv.view(id)
		if errorCode(err) == CodeNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		if q.State == StateWaiting && q.Source.SessionID != nil {
			actors[q.Source.Provider+":"+*q.Source.SessionID] = true
		}
	}
	return actors, nil
}

// WaitingBacklogItems returns the backlog items of the questions that wait for
// an answer, reading only those questions: ply backlog list and show call this
// every time.
func WaitingBacklogItems(work workspace.ProjectWork) (map[string]bool, error) {
	items := make(map[string]bool)
	err := eachLinkedQuestion(work, questionInventory.waitingIDs, hasBacklogItems, func(q Question) error {
		if q.State == StateWaiting {
			for _, id := range q.BacklogItems {
				items[id] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

// BacklogQuestionPeriods reads the time each linked question spent waiting.
func BacklogQuestionPeriods(work workspace.ProjectWork) (backlog.Periods, error) {
	periods := backlog.Periods{}
	err := eachLinkedQuestion(work, questionInventory.ids, hasBacklogItems, func(q Question) error {
		p, err := questionWait(q)
		if err != nil {
			return err
		}
		for _, id := range q.BacklogItems {
			periods[id] = append(periods[id], p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return periods, nil
}

func questionWait(q Question) (backlog.Period, error) {
	start, err := time.Parse(time.RFC3339Nano, q.CreatedAtUTC)
	if err != nil {
		return backlog.Period{}, err
	}
	p := backlog.Period{Start: start}
	switch {
	case q.Answer != nil:
		p.End, err = time.Parse(time.RFC3339Nano, q.Answer.RecordedAtUTC)
	case q.Withdrawal != nil:
		p.End, err = time.Parse(time.RFC3339Nano, q.Withdrawal.WithdrawnAtUTC)
	}
	return p, err
}

func hasBacklogItems(r questionRecord) bool { return len(r.BacklogItems) > 0 }

func eachLinkedQuestion(work workspace.ProjectWork, selected func(questionInventory) ([]string, error), linked func(questionRecord) bool, visit func(Question) error) error {
	inv, err := openQuestionInventory(store{work})
	if err != nil {
		return err
	}
	defer inv.close()
	ids, err := selected(inv)
	if err != nil {
		return err
	}
	for _, id := range ids {
		record, err := inv.record(id)
		if errorCode(err) == CodeNotFound {
			continue
		}
		if err != nil {
			return err
		}
		if !linked(record) {
			continue
		}
		q, err := viewRecord(inv.store, record)
		if errorCode(err) == CodeNotFound {
			continue
		}
		if err != nil {
			return err
		}
		if err := visit(q); err != nil {
			return err
		}
	}
	return nil
}

// time.Parse accepts some extensions to RFC 3339, including comma fractions
// and offsets of +24:00. Check the wire syntax before parsing the date.
var changedSincePattern = regexp.MustCompile(`^\d{4}-\d\d-\d\d[Tt]\d\d:\d\d:\d\d(?:\.(\d+))?(?:[Zz]|[+-](?:[01]\d|2[0-3]):[0-5]\d)$`)

func parseChangedSince(value string) (time.Time, error) {
	match := changedSincePattern.FindStringSubmatch(value)
	if match != nil {
		if at, err := time.Parse(time.RFC3339Nano, strings.ToUpper(value)); err == nil {
			// Stored facts have nanosecond precision. Round the cutoff up so
			// truncation cannot include a fact earlier than the supplied time.
			if fraction := match[1]; len(fraction) > 9 && strings.TrimRight(fraction[9:], "0") != "" {
				at = at.Add(time.Nanosecond)
			}
			return at, nil
		}
	}
	return time.Time{}, fail(CodeInvalidArguments, "--changed-since must be an RFC 3339 timestamp")
}

// List returns one page of a project's questions in immutable ID order. A
// failed scan returns no page; it never implies a missing question is gone.
func List(d Dependencies, root string, in ListQuery) (ListResult, error) {
	out, since, err := prepareList(root, in)
	if err != nil {
		return out, err
	}
	if err := observe(d, root); err != nil {
		return out, err
	}
	st, found, err := projectStore(root, in.ProjectID)
	if err != nil {
		return out, err
	}
	if !found {
		out.Complete = true
		out.ObservedAtUTC = d.now()
		return out, nil
	}
	return listProjectPage(d, st, in, out, since)
}

// ListProjects returns the page of each requested Project in request order.
func ListProjects(d Dependencies, root string, in ListQuery, projects []string) ([]ListResult, []workspace.ProjectOutcome, error) {
	results := make([]ListResult, len(projects))
	var since time.Time
	for i, project := range projects {
		in.ProjectID = project
		page, cutoff, err := prepareList(root, in)
		if err != nil {
			return nil, nil, err
		}
		results[i], since = page, cutoff
	}
	if err := observe(d, root); err != nil {
		return nil, nil, err
	}
	snapshot, err := workspace.DefinedProjects(d.Workspace.Dependencies, root)
	if err != nil {
		return nil, nil, invalidState("the Projects of the workspace cannot be read")
	}
	records := make(map[string]workspace.ProjectRecord, len(snapshot.Projects))
	for _, record := range snapshot.Projects {
		records[string(record.ID)] = record
	}
	for _, project := range projects {
		if _, ok := records[project]; !ok {
			return nil, nil, unknownListProject(project)
		}
	}
	pages := make([]ListResult, 0, len(results))
	outcomes := make([]workspace.ProjectOutcome, 0, len(results))
	for i, project := range projects {
		in.ProjectID = project
		record := records[project]
		work, err := record.Work(root)
		var page ListResult
		if err == nil {
			page, err = listProjectPage(d, store{work}, in, results[i], since)
		}
		outcomes = append(outcomes, workspace.NewProjectOutcome(record.ID, errorCode(err), err))
		if err == nil {
			pages = append(pages, page)
		}
	}
	return pages, outcomes, nil
}

func unknownListProject(id string) error {
	return fail(CodeInvalidArguments, "project "+id+" is not registered")
}

func prepareList(root string, in ListQuery) (ListResult, time.Time, error) {
	out := ListResult{Kind: ListKind, SchemaVersion: SchemaVersion, Mode: Mode, Workspace: root, ProjectID: in.ProjectID, State: in.State, ChangedSince: in.ChangedSince, Limit: in.Limit, Cursor: in.Cursor, Questions: []Question{}}
	if out.Limit == 0 {
		out.Limit = DefaultListLimit
	}
	switch {
	case !projectPattern.MatchString(in.ProjectID):
		return out, time.Time{}, fail(CodeInvalidArguments, "--project must be a project ID")
	case out.Limit < 1 || out.Limit > MaxListLimit:
		return out, time.Time{}, fail(CodeInvalidArguments, "--limit must be between 1 and 20")
	case in.State != nil && !states[*in.State]:
		return out, time.Time{}, fail(CodeInvalidArguments, "--state must be waiting_for_answer, answered, agent_received, agent_reported_continued or withdrawn")
	case in.Cursor != nil && !questionIDPattern.MatchString(*in.Cursor):
		return out, time.Time{}, fail(CodeInvalidArguments, "--cursor must be a next_cursor value returned by list")
	}
	if in.ChangedSince != nil {
		since, err := parseChangedSince(*in.ChangedSince)
		return out, since, err
	}
	return out, time.Time{}, nil
}

func listProjectPage(d Dependencies, st store, in ListQuery, out ListResult, since time.Time) (ListResult, error) {
	inv, e := openQuestionInventory(st)
	if e != nil {
		return out, e
	}
	defer inv.close()
	candidates, e := inv.listCandidates(in, since)
	if e != nil {
		return out, e
	}
	matches := func(q Question) bool {
		if q.Scope.ProjectID != in.ProjectID || (in.State != nil && q.State != *in.State) {
			return false
		}
		changedAt, _ := time.Parse(time.RFC3339Nano, q.ChangedAtUTC) // formatted by view
		return in.ChangedSince == nil || !changedAt.Before(since)
	}
	for len(candidates) > 0 && len(out.Questions) < out.Limit {
		q, e := inv.view(candidates[0])
		candidates = candidates[1:]
		if errorCode(e) == CodeNotFound {
			continue
		}
		if e != nil {
			return out, e
		}
		if matches(q) {
			out.Questions = append(out.Questions, q)
		}
	}
	filtered := in.State != nil || in.ChangedSince != nil
	if slices.ContainsFunc(candidates, func(id string) bool {
		if !filtered {
			return true
		}
		q, e := inv.view(id)
		return errorCode(e) != CodeNotFound && (e != nil || matches(q))
	}) {
		out.HasMore = true
		out.NextCursor = ptr(out.Questions[len(out.Questions)-1].QuestionID)
	}
	out.Complete = !out.HasMore
	out.ObservedAtUTC = d.now()
	return out, nil
}

func (inv questionInventory) listCandidates(in ListQuery, since time.Time) ([]string, error) {
	ids, err := inv.ids()
	if err != nil {
		return nil, err
	}
	if in.Cursor != nil {
		ids = slices.DeleteFunc(ids, func(id string) bool { return id <= *in.Cursor })
	}
	if in.State == nil && in.ChangedSince == nil {
		return ids, nil
	}
	dirs, err := inv.factDirs()
	if err != nil {
		return nil, err
	}
	entries := map[string]os.DirEntry{}
	for _, entry := range inv.entries {
		entries[strings.TrimSuffix(entry.Name(), ".json")] = entry
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		return (in.State != nil && !dirs.mayHaveState(id, *in.State)) || (in.ChangedSince != nil && !inv.mayHaveChangedSince(dirs, entries[id], since))
	}), nil
}

func checkQuestionArgs(d Dependencies, root, id string) error {
	if !questionIDPattern.MatchString(id) {
		return fail(CodeInvalidArguments, "expected one exact hiq_ question ID")
	}
	return observe(d, root)
}

func Show(d Dependencies, root, id string) (Question, error) {
	if e := checkQuestionArgs(d, root, id); e != nil {
		return Question{}, e
	}
	st, e := locate(root, id)
	if e != nil {
		return Question{}, e
	}
	return view(st, id)
}

func validateAnswer(q Question, v AnswerValue) error {
	bad := func(detail string) error { return failOn(q, CodeInvalidAnswer, detail) }
	if v.AnswerKind != q.AnswerKind {
		return bad("this question takes a " + q.AnswerKind + " answer")
	}
	if q.AnswerKind == AnswerText && (v.Text == nil || v.OptionID != nil) {
		return bad("a text answer has text and null option_id")
	}
	if v.Text != nil && !ValidAnswerText(*v.Text) {
		return bad("text must be non-blank UTF-8 without NUL, at most 4000 codepoints and 16000 bytes")
	}
	if q.AnswerKind == AnswerChoice {
		if v.OptionID == nil {
			return bad("a choice answer requires option_id")
		}
		if !slices.ContainsFunc(q.Options, func(o Option) bool { return o.ID == *v.OptionID }) {
			return bad("option " + *v.OptionID + " is not one of this question's options")
		}
	}
	return nil
}

// validateNewAnswer is validateAnswer for an answer not yet recorded: when
// the chosen option is Ply's OtherOption, the answer needs text. A recorded
// answer is never checked against this rule.
func validateNewAnswer(q Question, v AnswerValue) error {
	if e := validateAnswer(q, v); e != nil {
		return e
	}
	if v.Text == nil && slices.ContainsFunc(q.Options, func(o Option) bool { return o == OtherOption && o.ID == *v.OptionID }) {
		return failOn(q, CodeInvalidAnswer, "option "+OtherOption.ID+" needs text that says what you mean")
	}
	return nil
}

func openForAnswer(q Question) error {
	switch q.State {
	case StateWaiting:
		return nil
	case StateWithdrawn:
		return failOn(q, CodeWithdrawn, "the agent withdrew this question; it takes no answer")
	default:
		return failOn(q, CodeAlreadyAnswered, "this question already has its one recorded answer")
	}
}

func scopeAvailable(d Dependencies, root string, q Question) error {
	regs, e := readScope(d, root, q.Scope)
	if e != nil {
		return e
	}
	if _, problem := regs.checkScope(q.Scope); problem != "" {
		return failOn(q, CodeScopeUnavailable, "the question's scope is no longer registered ("+problem+"); history is kept but it takes no new answer")
	}
	return nil
}

// PreviewAnswer returns the exact immutable request for one answer. It writes
// nothing; the caller keeps the request bytes and applies them unchanged.
func PreviewAnswer(d Dependencies, root, id, requestID string, v AnswerValue) (Preview, error) {
	return previewAnswer(d, root, id, requestID, v, false)
}

// PreviewAnswerWithQueue is PreviewAnswer for an answer that also puts the
// question's open backlog items without a place last in the queue. A text
// answer, Avvis and Annet put nothing in the queue.
func PreviewAnswerWithQueue(d Dependencies, root, id, requestID string, v AnswerValue) (Preview, error) {
	return previewAnswer(d, root, id, requestID, v, true)
}

func queues(v AnswerValue) bool {
	return v.OptionID != nil && *v.OptionID != RejectOptionID && *v.OptionID != OtherOption.ID
}

func projectBacklog(d Dependencies, root string, s Scope) (backlog.Store, error) {
	regs, e := readScope(d, root, s)
	if e != nil {
		return backlog.Store{}, e
	}
	project, problem := regs.checkScope(s)
	if problem != "" {
		return backlog.Store{}, fail(CodeScopeUnavailable, "the question's scope is no longer registered ("+problem+")")
	}
	dir, e := project.Data().Backlog()
	if e != nil {
		return backlog.Store{}, invalidState("the backlog of project " + string(project.ID) + " cannot be resolved")
	}
	return backlog.Open(dir), nil
}

// unplacedItems are the question's open backlog items without a place in the queue.
func unplacedItems(d Dependencies, root string, q Question) ([]string, error) {
	if len(q.BacklogItems) == 0 {
		return nil, nil
	}
	items, e := projectBacklog(d, root, q.Scope)
	if e != nil {
		return nil, e
	}
	var unplaced []string
	for _, id := range q.BacklogItems {
		item, e := items.Read(id)
		var be *backlog.Error
		switch {
		case errors.As(e, &be) && be.Class == backlog.ClassItemNotFound:
		case e != nil:
			return nil, invalidState("backlog item " + id + " cannot be read")
		case item.Status == backlog.StatusOpen && item.QueueRank == "":
			unplaced = append(unplaced, id)
		}
	}
	return unplaced, nil
}

func validateQueueItems(q Question, r AnswerRequest) error {
	if len(r.QueueItems) == 0 {
		return nil
	}
	if !queues(r.Answer) {
		return failOn(q, CodeRequestMismatch, "only a choice other than "+RejectOptionID+" and "+OtherOption.ID+" puts items in the queue")
	}
	seen := map[string]bool{}
	for _, id := range r.QueueItems {
		if seen[id] || !slices.Contains(q.BacklogItems, id) {
			return failOn(q, CodeRequestMismatch, "queue_items must be distinct backlog items of the question")
		}
		seen[id] = true
	}
	return nil
}

func previewAnswer(d Dependencies, root, id, requestID string, v AnswerValue, queue bool) (Preview, error) {
	if e := checkQuestionArgs(d, root, id); e != nil {
		return Preview{}, e
	}
	if !requestIDPattern.MatchString(requestID) {
		return Preview{}, fail(CodeInvalidArguments, "--request-id must be 8-128 ASCII letters, digits, dots, underscores or hyphens")
	}
	st, e := locate(root, id)
	if e != nil {
		return Preview{}, e
	}
	q, e := view(st, id)
	if e != nil {
		return Preview{}, e
	}
	if e = openForAnswer(q); e != nil {
		return Preview{}, e
	}
	if e = validateNewAnswer(q, v); e != nil {
		return Preview{}, e
	}
	if e = scopeAvailable(d, root, q); e != nil {
		return Preview{}, e
	}
	r := AnswerRequest{Kind: RequestKind, SchemaVersion: SchemaVersion, Mode: Mode, Purpose: PurposeAnswer, Workspace: root, QuestionID: id, QuestionSHA256: q.QuestionSHA256, Scope: q.Scope, RequestID: requestID, Answer: v}
	if queue && queues(v) {
		if r.QueueItems, e = unplacedItems(d, root, q); e != nil {
			return Preview{}, e
		}
	}
	r.BindingSHA256 = bindingOf(r)
	return Preview{Kind: PreviewKind, SchemaVersion: SchemaVersion, Mode: Mode, Workspace: root, Question: q, Request: r, RequestSHA256: RequestSHA256(r), ObservedAtUTC: d.now()}, nil
}

func statusBase(d Dependencies, root, id, requestID string) AnswerStatus {
	return AnswerStatus{Kind: StatusKind, SchemaVersion: SchemaVersion, Mode: Mode, Workspace: root, QuestionID: id, RequestID: requestID, State: StatusUnknown, Reasons: []Reason{}, ObservedAtUTC: d.now()}
}
func reasonOf(e error) Reason {
	var x *Error
	if errors.As(e, &x) {
		return Reason{x.Code, x.Detail}
	}
	return Reason{CodeOutcomeUnknown, "The outcome could not be read reliably; keep the same request and read its status."}
}

// classify reads the authoritative outcome of (question, request) from a view.
func classify(s AnswerStatus, q Question, e error) AnswerStatus {
	if e != nil {
		s.State = StatusUnknown
		if errorCode(e) == CodeNotFound {
			s.State = StatusUnavailable
		}
		s.Reasons = append(s.Reasons, reasonOf(e))
		return s
	}
	s.Question = &q
	if q.Answer == nil {
		s.State = StatusNotRecorded
		return s
	}
	s.Winner = &WinnerRef{q.Answer.RequestID, q.Answer.RequestSHA256}
	if q.Answer.RequestID == s.RequestID {
		s.State, s.RequestSHA256 = StatusRecorded, &q.Answer.RequestSHA256
	} else {
		s.State = StatusOtherWinner
	}
	return s
}

// Status reads the outcome of one request without effects. not_recorded means
// the question is readable and this request is not its answer; unavailable and
// unknown mean that nothing reliable is known and open no new write.
func Status(d Dependencies, root, id, requestID string) (AnswerStatus, error) {
	s := statusBase(d, root, id, requestID)
	if !requestIDPattern.MatchString(requestID) {
		return s, fail(CodeInvalidArguments, "expected one stable request ID")
	}
	if e := checkQuestionArgs(d, root, id); e != nil {
		if errorCode(e) == CodeInvalidArguments && questionIDPattern.MatchString(id) {
			s.State = StatusUnavailable
			s.Reasons = append(s.Reasons, reasonOf(e))
			return s, nil
		}
		return s, e
	}
	st, e := locate(root, id)
	if e != nil {
		return classify(s, Question{}, e), nil
	}
	q, e := view(st, id)
	return classify(s, q, e), nil
}

// Apply records the request as the question's one winner in the explicit
// workspace root, which must equal the request's immutable workspace. Replay of
// the same request is idempotent; any other request is refused without
// overwriting.
func Apply(d Dependencies, root string, r AnswerRequest) (AnswerStatus, error) {
	s := statusBase(d, root, r.QuestionID, r.RequestID)
	if e := validateRequestShape(r); e != nil {
		s.State = StatusNotRecorded
		s.Reasons = append(s.Reasons, reasonOf(e))
		return s, e
	}
	if root != r.Workspace {
		e := fail(CodeRequestMismatch, "--workspace differs from the request's immutable workspace; nothing was read or changed")
		s.State = StatusNotRecorded
		s.Reasons = append(s.Reasons, reasonOf(e))
		return s, e
	}
	sha := RequestSHA256(r)
	if e := observe(d, r.Workspace); e != nil {
		s.State = StatusUnavailable
		s.Reasons = append(s.Reasons, reasonOf(e))
		return s, e
	}
	id := r.QuestionID
	st, located := locate(root, id)
	// decide returns a final status, or (zero, nil) when this request may win.
	decide := func() (AnswerStatus, error) {
		q, e := Question{}, located
		if e == nil {
			q, e = view(st, id)
		}
		out := classify(s, q, e)
		switch out.State {
		case StatusRecorded:
			if *out.RequestSHA256 != sha {
				e := fail(CodeRequestConflict, "this request ID already names different request bytes")
				out.State, out.RequestSHA256 = StatusOtherWinner, nil
				out.Reasons = append(out.Reasons, reasonOf(e))
				return out, e
			}
			return out, nil
		case StatusOtherWinner:
			e := fail(CodeAlreadyAnswered, "another request is this question's recorded answer; it is not overwritten")
			out.Reasons = append(out.Reasons, reasonOf(e))
			return out, e
		case StatusNotRecorded:
		default:
			return out, errors.New(out.Reasons[0].Detail)
		}
		refuse := func(e error) (AnswerStatus, error) {
			out.Reasons = append(out.Reasons, reasonOf(e))
			return out, e
		}
		if e := openForAnswer(q); e != nil {
			return refuse(e)
		}
		if r.QuestionSHA256 != q.QuestionSHA256 || !sameScope(r.Scope, q.Scope) {
			return refuse(failOn(q, CodeRequestMismatch, "the request was prepared for different question content or scope"))
		}
		if e := validateNewAnswer(q, r.Answer); e != nil {
			return refuse(e)
		}
		if e := validateQueueItems(q, r); e != nil {
			return refuse(e)
		}
		if e := scopeAvailable(d, root, q); e != nil {
			return refuse(e)
		}
		return AnswerStatus{}, nil
	}
	pending := func(out AnswerStatus, e error) bool {
		return e == nil && out.State == StatusRecorded && out.Question.Answer.QueuePending
	}
	if out, e := decide(); out.Kind != "" && !pending(out, e) {
		return out, e
	}
	var out AnswerStatus
	var queued []string
	refused, published, completed := false, false, false
	e := withLock(st, func() error {
		var e error
		out, e = decide()
		switch {
		case pending(out, e):
			queued = out.Question.Answer.QueuedItems
		case out.Kind != "":
			refused = true
			return e
		default:
			if queued, e = openItems(d, root, r); e != nil {
				q, ve := view(st, id)
				out, refused = classify(s, q, ve), true
				out.Reasons = append(out.Reasons, reasonOf(e))
				return e
			}
			if e = d.fault("before_answer_publish"); e != nil {
				return e
			}
			ws, e := workspace.ObserveWorkspaceRoot(d.Workspace.Files, root)
			if e != nil {
				return e
			}
			if e = st.publish(answerPath(st, id), answerRecord{EvidenceSHA256: answerEvidence(ws.ID, r.QuestionSHA256, sha), Request: r, RequestSHA256: sha, RecordedAtUTC: d.now(), QueuedItems: queued}); e != nil {
				return e
			}
			published = true
			if e = d.fault("after_answer_publish"); e != nil {
				return e
			}
		}
		if len(queued) == 0 {
			return nil
		}
		if e = writeQueue(d, root, r.Scope, queued); e != nil {
			return e
		}
		if e = st.publish(queuePath(st, id), queueRecord{RequestID: r.RequestID, RequestSHA256: sha, WrittenAtUTC: d.now()}); e != nil {
			return e
		}
		completed = true
		return nil
	})
	if refused {
		return out, e
	}
	q, ve := view(st, id)
	observed := classify(s, q, ve)
	recorded := observed.State == StatusRecorded
	if recorded && (completed || published && len(queued) == 0) && d.AnswerRecorded != nil {
		d.AnswerRecorded(q)
	}
	if published && recorded {
		d.waitingChanged(q)
	}
	if recorded && q.Answer.QueuePending {
		incomplete := fail(CodeQueueIncomplete, "the answer is recorded, but its queued_items are not all written to the queue; apply the same request again to finish")
		observed.Reasons = append(observed.Reasons, reasonOf(incomplete))
		return observed, errors.Join(e, incomplete)
	}
	// An interrupted write reports only what a fresh read proves.
	if e == nil || recorded || observed.State == StatusOtherWinner {
		return observed, e
	}
	s.Reasons = append(s.Reasons, Reason{CodeOutcomeUnknown, "The apply attempt was interrupted; read status for the same request before any new attempt."})
	return s, e
}

// openItems are the request's queue_items that are open now.
func openItems(d Dependencies, root string, r AnswerRequest) ([]string, error) {
	if len(r.QueueItems) == 0 {
		return nil, nil
	}
	items, e := projectBacklog(d, root, r.Scope)
	if e != nil {
		return nil, e
	}
	var open []string
	for _, id := range r.QueueItems {
		item, e := items.Read(id)
		var be *backlog.Error
		switch {
		case errors.As(e, &be) && be.Class == backlog.ClassItemNotFound:
		case e != nil:
			return nil, invalidState("backlog item " + id + " cannot be read")
		case item.Status == backlog.StatusOpen:
			open = append(open, id)
		}
	}
	return open, nil
}

// writeQueue puts each item last in the queue under the backlog lock; an
// item with a place keeps it and a done item is skipped.
func writeQueue(d Dependencies, root string, scope Scope, ids []string) error {
	items, e := projectBacklog(d, root, scope)
	if e != nil {
		return e
	}
	for _, id := range ids {
		if e = d.fault("before_queue_write " + id); e != nil {
			return e
		}
		if e = items.QueueAddIfOpen(id); e != nil {
			return e
		}
	}
	return nil
}

// Wait polls without a lock until the question leaves waiting_for_answer or
// the technical timeout ends. Timeout means still waiting, never a deadline.
func Wait(d Dependencies, root, id string, timeout time.Duration) (WaitResult, error) {
	if e := checkQuestionArgs(d, root, id); e != nil {
		return WaitResult{}, e
	}
	poll := d.Poll
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	st, e := locate(root, id)
	if e != nil {
		return WaitResult{}, e
	}
	deadline := time.Now().Add(timeout)
	for {
		q, e := view(st, id)
		if e != nil {
			return WaitResult{}, e
		}
		out := WaitResult{Kind: WaitKind, SchemaVersion: SchemaVersion, Mode: Mode, Workspace: root, QuestionID: id, Outcome: WaitStillWaiting, TimeoutSeconds: int(timeout / time.Second), Question: q}
		switch q.State {
		case StateWaiting:
		case StateWithdrawn:
			out.Outcome = WaitWithdrawn
		default:
			out.Outcome = WaitAnswered
		}
		if out.Outcome != WaitStillWaiting || !time.Now().Before(deadline) {
			out.ObservedAtUTC = d.now()
			return out, nil
		}
		sleep := poll
		if left := time.Until(deadline); left < sleep {
			sleep = left
		}
		time.Sleep(sleep)
	}
}

// transition decides on a fresh view, first without and then under the store
// lock. decide returns the fact to publish, or a nil fact when the current
// question already holds it (idempotent replay).
// transition publishes the fact decide gives, if any, under the question
// lock; published says whether this call wrote it.
func transition(d Dependencies, root, id string, decide func(store, Question) (any, string, error)) (q Question, published bool, e error) {
	if e := checkQuestionArgs(d, root, id); e != nil {
		return Question{}, false, e
	}
	st, e := locate(root, id)
	if e != nil {
		return Question{}, false, e
	}
	q, e = view(st, id)
	if e != nil {
		return q, false, e
	}
	fact, _, e := decide(st, q)
	if e != nil || fact == nil {
		return q, false, e
	}
	e = withLock(st, func() error {
		if q, e = view(st, id); e != nil {
			return e
		}
		fact, path, e := decide(st, q)
		if e != nil || fact == nil {
			return e
		}
		if e = st.publish(path, fact); e != nil {
			return e
		}
		published = true
		q, e = view(st, id)
		return e
	})
	if e != nil && errorCode(e) == "" {
		return q, published, fail(CodeOutcomeUnknown, "the report did not complete: "+e.Error()+"; show the question before repeating it")
	}
	return q, published, e
}

func matchesWinner(q Question, requestID, sha string) error {
	switch {
	case q.State == StateWithdrawn:
		return failOn(q, CodeWithdrawn, "the agent withdrew this question")
	case q.Answer == nil:
		return failOn(q, CodeNotAnswered, "this question has no recorded answer yet; wait for it")
	case requestID != "" && (q.Answer.RequestID != requestID || q.Answer.RequestSHA256 != sha):
		return failOn(q, CodeAnswerMismatch, "the request ID and digest must be those of the recorded answer")
	}
	return nil
}

func checkReportArgs(requestID, sha string) error {
	if requestID == "" && sha == "" {
		return nil
	}
	if !requestIDPattern.MatchString(requestID) || !digestPattern.MatchString(sha) {
		return fail(CodeInvalidArguments, "expected the recorded answer's --request-id and --request-sha256")
	}
	return nil
}

// Acknowledge records the agent's own report that it received exactly the
// recorded answer. It attests no new model turn and no delivery.
func Acknowledge(d Dependencies, root, id, requestID, sha string) (Question, error) {
	if e := checkReportArgs(requestID, sha); e != nil {
		return Question{}, e
	}
	q, _, e := transition(d, root, id, func(st store, q Question) (any, string, error) {
		if e := matchesWinner(q, requestID, sha); e != nil || q.Receipt != nil {
			return nil, "", e
		}
		return Receipt{q.Answer.RequestID, q.Answer.RequestSHA256, d.now(), ProvenanceAgent}, receiptPath(st, id), nil
	})
	return q, e
}

// Continue records how the agent used the answer. When the caller leaves the
// answer identity implicit, a successful continuation also records its receipt.
func Continue(d Dependencies, root, id, requestID, sha, summary string) (Question, error) {
	if e := checkReportArgs(requestID, sha); e != nil {
		return Question{}, e
	}
	if !ValidReport(summary) {
		return Question{}, fail(CodeInvalidArguments, "--summary must be non-blank text of at most 1000 codepoints without control characters other than tab and newline")
	}
	q, _, e := transition(d, root, id, func(st store, q Question) (any, string, error) {
		if e := matchesWinner(q, requestID, sha); e != nil {
			return nil, "", e
		}
		if q.Continuation != nil {
			if q.Continuation.Summary != summary {
				return nil, "", failOn(q, CodeReportConflict, "a different continuation summary is already recorded")
			}
			return nil, "", nil
		}
		return Continuation{q.Answer.RequestID, q.Answer.RequestSHA256, summary, d.now(), ProvenanceAgent}, continuationPath(st, id), nil
	})
	if e != nil || requestID != "" || q.Receipt != nil {
		return q, e
	}
	return Acknowledge(d, root, id, q.Answer.RequestID, q.Answer.RequestSHA256)
}

// Withdraw ends an unanswered question without deleting it.
func Withdraw(d Dependencies, root, id, reason string) (Question, error) {
	if !ValidReport(reason) {
		return Question{}, fail(CodeInvalidArguments, "--reason must be non-blank text of at most 1000 codepoints without control characters other than tab and newline")
	}
	q, published, e := transition(d, root, id, func(st store, q Question) (any, string, error) {
		if q.Answer != nil {
			return nil, "", failOn(q, CodeAlreadyAnswered, "an answered question cannot be withdrawn")
		}
		if q.Withdrawal != nil {
			if q.Withdrawal.Reason != reason {
				return nil, "", failOn(q, CodeReportConflict, "the question was withdrawn with a different reason")
			}
			return nil, "", nil
		}
		return Withdrawal{reason, d.now(), ProvenanceAgent}, withdrawalPath(st, id), nil
	})
	if published && e == nil {
		d.waitingChanged(q)
	}
	return q, e
}

// Encode returns the canonical public JSON within the consumer output bound.
func Encode(v any) ([]byte, error) {
	b, e := privatestore.Canonical(v)
	if e != nil {
		return nil, e
	}
	if len(b)+1 > MaxOutputBytes {
		return nil, fail(CodeOutcomeUnknown, "the public result exceeds 4 MiB")
	}
	return b, nil
}

// waitingChanged calls WaitingChanged with q when it is set.
func (d Dependencies) waitingChanged(q Question) {
	if d.WaitingChanged != nil {
		d.WaitingChanged(q)
	}
}
