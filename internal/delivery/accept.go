package delivery

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const ApprovalOptionID = "godta"

// Ports are the operations a delivery borrows from the workspace: reading a
// question and its review package, the Epic squash integration, the Task
// journals and the push of the target branch to the registered remote.
type Ports struct {
	Question        func(id string) (humaninput.Question, error)
	ReviewHasChange func(publicationKey, repo, oid string) (bool, error)
	// Integrate squash-integrates the Epic at epicOID onto targetOID and
	// returns the new target commit; "" when the target did not move.
	Integrate func(targetRef, targetOID, epicOID, message string) (string, error)
	// Journal records the integration in the journals of the Tasks it
	// delivers; a repeated call records nothing twice.
	Journal             func(targetRef, baseOID, epicOID, squashOID string) error
	Push                func(ref, expected, result string) (string, error)
	Backlog             func() (backlog.Store, error)
	ArchivedBacklogItem func(id string) (backlog.ArchivedItem, error)
	PendingBacklogItems func() (map[string]bool, error)
	// BacklogWorkStarted gives when an Epic first named each backlog item.
	BacklogWorkStarted func() (map[string]time.Time, error)
	// StartedAgents gives the names of the agents that agent started.
	StartedAgents func(agent string) (map[string]bool, error)
	Now           func() time.Time
	After         func(time.Duration) <-chan time.Time
	Turn          func() (leave func(), err error)
	Squashes      func() ([]Squash, error)
	Log           io.Writer // output of the recipe commands and delivery warnings
}

// Squash is one squash integration the Epic binding recorded before its
// target moved: Git evidence of an integration that may have been cut off.
type Squash struct{ EpicOID, SquashOID, TargetRef string }

// AcceptInput names one Epic repository binding. EpicWorktree holds EpicRef;
// Target is the repository's own checkout, which must have the default
// branch of Remote checked out.
type AcceptInput struct {
	Dir          string // the Project's delivery directory
	ProjectID    string
	RepoID       string
	EpicID       string
	Title        string
	EpicWorktree string
	EpicRef      string
	Target       string
	Remote       string
	BacklogItems []string
	Approval     string
	Mandate      bool
	Message      string
}

// Accept delivers the Epic, or continues a delivery that stopped after its
// integration. The approval must be a godta answer whose review package
// holds the Epic commit, or the commit under the clean merges of the target
// on top of it. A target that has moved on is merged into the Epic before the
// check. A record is written only for a confirmed outcome: install_failed, or
// the pushed delivery.
func Accept(in AcceptInput, p Ports) (Record, error) {
	if (in.Approval == "") == !in.Mandate {
		return Record{}, fail(ClassInvalidArguments, "give exactly one of --approval or --mandate")
	}
	id, err := RecordID(in.EpicID, in.RepoID)
	if err != nil {
		return Record{}, err
	}
	if strings.TrimSpace(in.Message) == "" {
		return Record{}, fail(ClassInvalidArguments, "the squash commit needs a message")
	}
	if !in.Mandate {
		rec, found, err := load(in.Dir, id)
		if err != nil {
			return Record{}, err
		}
		if !found || rec.Status == StatusInstallFailed && rec.RevertIntent == nil {
			if _, err := readApproval(p, in.Approval, in.ProjectID, rec); err != nil {
				return rec, err
			}
		}
	}
	run := CheckRun{RepoID: in.RepoID, EpicID: in.EpicID, QueuedAt: stamp(p.Now())}
	startedWith, err := branchHead(in.Target, in.EpicRef)
	if err != nil {
		return Record{}, err
	}
	leave, err := p.Turn()
	if err != nil {
		return Record{}, err
	}
	defer leave()
	run.StartedAt = stamp(p.Now())
	unlock, err := lock(in.Dir, in.RepoID)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	rec, found, err := load(in.Dir, id)
	if err != nil {
		return Record{}, err
	}
	if found {
		if rec.Status == StatusReverted || rec.RevertIntent != nil {
			return rec, fail(ClassState, "delivery %s is reverted or being reverted; run ply delivery revert %s", id, id)
		}
		if err := checkRecordedEpic(in, rec); err != nil {
			return Record{}, err
		}
		if rec.Status != StatusInstallFailed {
			return rec, nil
		}
		firstApproved := rec.ApprovedOID
		reapproved, err := authorize(&rec, in, p, rec.CheckedOID, func() ([]string, error) { return []string{firstApproved}, nil })
		if err != nil {
			return rec, err
		}
		if err := remoteAt(in.Target, in.Remote, rec.TargetRef, rec.IntegratedOID+"^", rec.IntegratedOID); err != nil {
			return rec, err
		}
		return complete(in.Dir, in.Target, &rec, rec.IntegratedOID+"^", StatusInstalled, reapproved, p)
	}
	targetRef, err := TargetRef(in.Target, in.Remote)
	if err != nil {
		return Record{}, err
	}
	target, err := cleanCheckout(in.Target)
	if err != nil {
		return Record{}, err
	}
	if target.ref != targetRef {
		return Record{}, fail(ClassState, "%s has %s checked out, not the remote's default branch %s", in.Target, target.ref, targetRef)
	}
	epic, err := cleanCheckout(in.EpicWorktree)
	if err != nil {
		return Record{}, err
	}
	if epic.ref != in.EpicRef {
		return Record{}, fail(ClassState, "Epic worktree %s has %s checked out, not %s", in.EpicWorktree, epic.ref, in.EpicRef)
	}
	if target.ref == epic.ref {
		return Record{}, fail(ClassState, "target %s is the Epic branch itself", target.ref)
	}
	if in.Mandate && epic.oid != startedWith {
		return Record{}, fail(ClassState, "the Epic moved from %s to %s while accept waited for its turn; --mandate covers the commit accept started with, so run accept again", startedWith, epic.oid)
	}
	rec = Record{ID: id, ProjectID: in.ProjectID, RepoID: in.RepoID, EpicID: in.EpicID, TargetRef: targetRef, BacklogItems: append([]string{}, in.BacklogItems...)}
	if in.Title != "" {
		rec.Title = ptr(in.Title)
	}
	squash, resumed, err := integratedBefore(in, p, target, epic.oid)
	if err != nil {
		return Record{}, err
	}
	rec.ApprovedOID, rec.CheckedOID = epic.oid, epic.oid
	mergedUnderHead := func() ([]string, error) { return mergedUnder(in.Target, epic.oid, target.oid) }
	if _, err := authorize(&rec, in, p, epic.oid, mergedUnderHead); err != nil {
		return Record{}, err
	}
	base, checked := target.oid, false
	if resumed {
		// The Epic was integrated before: by an accept that stopped before
		// its record, or by an integration that ran no check.
		if base, err = parent(in.Target, squash); err != nil {
			return Record{}, err
		}
		if checked, err = checkedBefore(in.Dir, in.RepoID, in.EpicID, base, epic.oid); err != nil {
			return Record{}, err
		}
	}
	if err := remoteAt(in.Target, in.Remote, targetRef, base, squash); err != nil {
		return Record{}, err
	}
	run.BaseOID, run.CandidateOID = base, epic.oid
	if !resumed {
		if rec.CheckedOID, err = mergeTarget(in, p, target, epic, run); err != nil {
			return Record{}, err
		}
		run.CandidateOID = rec.CheckedOID
	}
	if !checked {
		if err := checkCandidate(in, p, rec, run); err != nil {
			return Record{}, err
		}
	}
	if !resumed {
		if squash, err = p.Integrate(target.ref, target.oid, rec.CheckedOID, in.Message); squash == "" || err != nil {
			return Record{}, err
		}
	}
	rec.IntegratedOID, rec.IntegratedAt = squash, stamp(p.Now())
	if err := p.Journal(targetRef, base, rec.CheckedOID, squash); err != nil {
		return Record{}, err
	}
	return complete(in.Dir, in.Target, &rec, base, StatusInstalled, false, p)
}

func checkRecordedEpic(in AcceptInput, rec Record) error {
	head, err := branchHead(in.Target, in.EpicRef)
	if err != nil || head == rec.CheckedOID {
		return err
	}
	if rec.Status == StatusInstallFailed {
		if head == "" {
			head = "(missing)"
		}
		return fail(ClassState, "Installation of %s for Epic %s failed. %s is now at %s. To retry, restore the Epic branch to the checked commit %s. To deliver new changes, create a new Epic from %s.", rec.IntegratedOID, rec.EpicID, in.EpicRef, head, rec.CheckedOID, rec.TargetRef)
	}
	if head == "" || head == rec.IntegratedOID {
		return nil
	}
	tree, err := git(in.Target, "rev-parse", "--verify", head+"^{tree}")
	if err != nil {
		return err
	}
	trees, err := git(in.Target, "rev-parse", rec.IntegratedOID+"^{tree}", rec.TargetRef+"^{tree}")
	if err != nil || slices.Contains(strings.Fields(trees), tree) {
		return err
	}
	return fail(ClassState, "Epic %s was delivered at %s and now points to %s. Create a new Epic from %s and bring the new commits into it.", rec.EpicID, rec.IntegratedOID, head, rec.TargetRef)
}

// authorize checks the approval against head and, only when its review
// package does not hold head, against the older commits; the one it holds
// becomes the approved commit. A mandate covers head. A new card after an
// install that stopped is a reapproval.
func authorize(rec *Record, in AcceptInput, p Ports, head string, older func() ([]string, error)) (bool, error) {
	if in.Mandate {
		rec.Basis, rec.QuestionID, rec.PublicationKey, rec.ApprovedOID = BasisMandate, nil, nil, head
		return false, nil
	}
	q, err := readApproval(p, in.Approval, rec.ProjectID, *rec)
	if err != nil || q == nil {
		return false, err
	}
	approved, err := checkApprovalChange(p, *q, rec.RepoID, head, older)
	if err != nil {
		return false, err
	}
	rec.ApprovedOID = approved
	reapproved := rec.Status == StatusInstallFailed && (rec.QuestionID == nil || *rec.QuestionID != in.Approval)
	rec.Basis, rec.QuestionID, rec.PublicationKey = BasisApproval, ptr(in.Approval), ptr(q.PublicationKey)
	return reapproved, nil
}

// integratedBefore finds a squash of exactly this Epic commit that the target
// already contains.
func integratedBefore(in AcceptInput, p Ports, target checkout, epicOID string) (string, bool, error) {
	squashes, err := p.Squashes()
	if err != nil {
		return "", false, err
	}
	for _, s := range squashes {
		if s.TargetRef != target.ref || s.EpicOID != epicOID {
			continue
		}
		contained, err := isAncestor(in.Target, s.SquashOID, target.oid)
		if err != nil || contained {
			return s.SquashOID, contained, err
		}
	}
	return "", false, nil
}

// remoteAt accepts the starting commit and, on resume, this delivery's squash
// in case the push succeeded before the backlog updates and final record.
func remoteAt(dir, remote, ref, base, squash string) error {
	tip, err := remoteTip(dir, remote, ref)
	if err != nil {
		return err
	}
	if base, err = git(dir, "rev-parse", "--verify", base); err != nil {
		return err
	}
	if tip != base && tip != squash {
		return fail(ClassTargetMoved, "target moved: the remote %s is at %s, not at %s; bring the checkout and the remote to the same commit and accept again", ref, tip, base)
	}
	return nil
}

func readApproval(p Ports, approval, project string, rec Record) (*humaninput.Question, error) {
	q, err := p.Question(approval)
	if err != nil {
		failure, typed := errors.AsType[*humaninput.Error](err)
		sameApproval := rec.Basis == BasisApproval && rec.QuestionID != nil && *rec.QuestionID == approval
		if rec.Status == StatusInstallFailed && sameApproval && typed && failure.Code == humaninput.CodeNotFound {
			return nil, nil
		}
		return nil, workspace.WorkError(workspace.ErrorApprovalMissing, fmt.Sprintf("cannot read approval %q: %v", approval, err), err)
	}
	if q.Answer == nil {
		return nil, workspace.WorkError(workspace.ErrorApprovalMissing, "question "+q.QuestionID+" has no recorded answer", nil)
	}
	if q.Answer.OptionID == nil || *q.Answer.OptionID != ApprovalOptionID {
		return nil, workspace.WorkError(workspace.ErrorApprovalNotGodta, "the recorded answer to "+q.QuestionID+" is not godta", nil)
	}
	if !q.Answer.WithinApprovalWindow(p.Now()) {
		return nil, workspace.WorkError(workspace.ErrorApprovalMissing, "question "+q.QuestionID+" needs a new approval after 48 hours", nil)
	}
	if q.Scope.ProjectID != project {
		return nil, workspace.WorkError(workspace.ErrorApprovalPackageMissing, "question "+q.QuestionID+" belongs to another Project", nil)
	}
	return &q, nil
}

func checkApprovalChange(p Ports, q humaninput.Question, repo, head string, older func() ([]string, error)) (string, error) {
	holds := func(oid string) (bool, error) {
		match, err := p.ReviewHasChange(q.PublicationKey, repo, oid)
		if err != nil {
			return false, workspace.WorkError(workspace.ErrorApprovalPackageMissing, err.Error(), err)
		}
		return match, nil
	}
	if match, err := holds(head); err != nil || match {
		return head, err
	}
	mismatch := fmt.Sprintf("review %s contains no change for %s at %s", q.PublicationKey, repo, head)
	candidates, err := older()
	if err != nil {
		return "", workspace.WorkError(workspace.ErrorApprovalChangeMismatch, fmt.Sprintf("%s, and the merges under it could not be read: %v", mismatch, err), err)
	}
	for _, oid := range candidates {
		if match, err := holds(oid); err != nil || match {
			return oid, err
		}
	}
	return "", workspace.WorkError(workspace.ErrorApprovalChangeMismatch, mismatch, nil)
}

// complete installs the delivered commit (the revert commit for a revert)
// with the recipe in the target checkout, requires installed_commit to report
// it and pushes the target branch over expected, the remote tip this
// operation started from. It then updates the backlog and saves the record
// with the done status. A failed install is saved as install_failed, and a
// failed push leaves the backlog untouched.
func complete(dir, targetDir string, rec *Record, expected string, done Status, reapproved bool, p Ports) (Record, error) {
	commit := rec.IntegratedOID
	if done == StatusReverted {
		commit = *rec.RevertOID
	}
	installed, err := install(targetDir, rec, commit, done, reapproved, p)
	if err != nil {
		failure := err.Error()
		rec.Status, rec.Failure = StatusInstallFailed, &failure
		return *rec, joinSave(err, save(dir, rec, p.Now()))
	}
	if expected, err = git(targetDir, "rev-parse", "--verify", expected); err != nil {
		return *rec, err
	}
	if _, err := p.Push(rec.TargetRef, expected, commit); err != nil {
		return *rec, err
	}
	rec.PushedOID, rec.Failure = &commit, nil
	switch {
	case done == StatusReverted:
		rec.Status, rec.RevertedAt = StatusReverted, ptr(stamp(p.Now()))
	case installed:
		rec.Status = StatusInstalled
	default:
		rec.Status = StatusIntegrated
	}
	err = recordCompletion(dir, rec, p)
	return *rec, err
}

func recordCompletion(dir string, rec *Record, p Ports) error {
	unlock, err := lock(dir, ".finalization")
	if err != nil {
		return err
	}
	defer unlock()
	if err := updateBacklog(p, rec); err != nil {
		return err
	}
	return save(dir, rec, p.Now())
}

// deliveryAuthor is the author of the notes a delivery writes.
const deliveryAuthor = "ply:delivery"

func updateBacklog(p Ports, rec *Record) error {
	if len(rec.BacklogItems) == 0 {
		return nil
	}
	note := fmt.Sprintf("Delivered in Epic %s at commit %s.", rec.EpicID, rec.IntegratedOID)
	status, previousNote := backlog.StatusDone, ""
	var pendingItems map[string]bool
	var late lateNotes
	if rec.Status == StatusReverted {
		status, previousNote = backlog.StatusOpen, note
		note = fmt.Sprintf("Reverted delivery of Epic %s at commit %s.", rec.EpicID, *rec.RevertOID)
	} else {
		rec.HeldOpen = nil
		var err error
		if p.PendingBacklogItems != nil {
			if pendingItems, err = p.PendingBacklogItems(); err != nil {
				return fmt.Errorf("read pending Epics for delivery %s: %w", rec.ID, err)
			}
		}
		if late.started, err = p.BacklogWorkStarted(); err != nil {
			return fmt.Errorf("read when Epics first named the backlog items of delivery %s: %w", rec.ID, err)
		}
		late.startedBy = p.StartedAgents
	}
	store, err := p.Backlog()
	if err != nil {
		return backlogUpdateError(p, *rec, fmt.Errorf("update backlog items %s for delivery %s: %w", strings.Join(rec.BacklogItems, ", "), rec.ID, err))
	}
	for _, id := range rec.BacklogItems {
		var err error
		var held *HeldOpen
		if rec.Status != StatusReverted {
			held, err = late.find(store, id)
		}
		delivered := note
		if pendingItems[id] {
			delivered = fmt.Sprintf("Delivered part of this item in Epic %s at commit %s.", rec.EpicID, rec.IntegratedOID)
		}
		switch {
		case err != nil:
		case held != nil:
			rec.HeldOpen = append(rec.HeldOpen, *held)
			_, err = store.NoteOpenItemOnce(id, fmt.Sprintf("Held open: note %d by %s came after the work started in Epic %s. %s", held.Note, held.AuthorName(), rec.EpicID, delivered), deliveryAuthor)
		case pendingItems[id]:
			_, err = store.NoteOpenItemOnce(id, delivered, deliveryAuthor)
		default:
			_, err = store.SetStatusWithNote(id, status, note, previousNote, deliveryAuthor)
		}
		if e, ok := errors.AsType[*backlog.Error](err); ok && e.Class == backlog.ClassItemNotFound {
			archived, archiveErr := p.ArchivedBacklogItem(id)
			err = archiveErr
			if err == nil && rec.Status == StatusReverted && archivedWithClosure(archived, previousNote) {
				err = errors.New("item is archived and was not reopened")
			}
		}
		if err != nil {
			err = backlogUpdateError(p, *rec, fmt.Errorf("update backlog item %s for delivery %s: %w", id, rec.ID, err))
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// lateNotes finds a note from outside the work that came after an Epic first
// named an open item and after its agent last assessed it.
type lateNotes struct {
	started   map[string]time.Time
	startedBy func(agent string) (map[string]bool, error)
}

func (l lateNotes) find(store backlog.Store, id string) (*HeldOpen, error) {
	item, err := store.Read(id)
	if err != nil || item.Status != backlog.StatusOpen {
		return nil, err
	}
	workStarted := l.started[id].Truncate(time.Second)
	if seen, found := lastAssessedBy(item); found && !seen.Before(workStarted) {
		workStarted = seen.Add(time.Second)
	}
	var delegates map[string]bool
	inside := func(author string) (bool, error) {
		switch {
		case strings.HasPrefix(author, "ply:"), strings.HasPrefix(author, "loop:"), author != "" && author == item.Agent:
			return true, nil
		case author == "", item.Agent == "":
			return false, nil
		case delegates == nil:
			if delegates, err = l.startedBy(item.Agent); err != nil {
				return false, fmt.Errorf("read the agents %s started: %w", item.Agent, err)
			}
		}
		return delegates[author], nil
	}
	for i, n := range item.Notes {
		if at, err := time.Parse(time.RFC3339Nano, n.At); err == nil && at.Before(workStarted) {
			continue
		}
		in, err := inside(n.Author)
		if err != nil {
			return nil, err
		}
		if !in {
			return &HeldOpen{Item: id, Note: i + 1, Author: n.Author}, nil
		}
	}
	return nil, nil
}

// lastAssessedBy is the time of the item agent's latest assessment.
func lastAssessedBy(item backlog.Item) (time.Time, bool) {
	for i := len(item.Assessments) - 1; i >= 0; i-- {
		if a := item.Assessments[i]; a.Agent == item.Agent && item.Agent != "" {
			at, err := time.Parse(time.RFC3339, a.At)
			return at, err == nil
		}
	}
	return time.Time{}, false
}

func backlogUpdateError(p Ports, rec Record, err error) error {
	if rec.Status != StatusReverted {
		return err
	}
	if p.Log != nil {
		fmt.Fprintln(p.Log, "Warning:", err)
	}
	return nil
}

func archivedWithClosure(item backlog.ArchivedItem, closure string) bool {
	changes := item.StatusChanges
	return len(changes) > 0 && slices.ContainsFunc(item.Notes, func(note backlog.ArchivedNote) bool {
		return note.Text == closure && note.At == changes[len(changes)-1].At
	})
}

// install reports whether the recipe has an install. The installation is
// done only when the install command exits 0 and installed_commit then
// reports commit; it records what runs.
func install(targetDir string, rec *Record, commit string, done Status, reapproved bool, p Ports) (bool, error) {
	target, err := cleanCheckout(targetDir)
	if err != nil {
		return false, err
	}
	if target.ref != rec.TargetRef || target.oid != commit {
		return false, fail(ClassState, "%s is at %s %s, not %s %s; install would not build the delivered commit", targetDir, target.ref, target.oid, rec.TargetRef, commit)
	}
	recipe, err := readRecipe(targetDir)
	if err != nil {
		return false, err
	}
	if len(recipe.Install) == 0 {
		if rec.InstalledCommit != nil {
			return false, fail(ClassRecipe, "%s at %s has no install, but %s was installed; Ply cannot install %s", RecipeFile, commit, *rec.InstalledCommit, commit)
		}
		return false, nil
	}
	operation := "accept"
	if done == StatusReverted {
		operation = "revert"
	}
	s := step{dir: targetDir, env: recipeEnv(*rec, operation, commit, reapproved), log: p.Log}
	if err := s.run(recipe.Install); err != nil {
		rec.InstalledCommit = nil // what runs is unknown now
		return false, fail(ClassInstallFailed, "the recipe install failed for %s: %v", commit, err)
	}
	running, err := s.output(recipe.InstalledCommit)
	if err != nil {
		return false, fail(ClassInstallFailed, "the recipe installed_commit failed after installing %s: %v", commit, err)
	}
	rec.InstalledCommit = &running
	if running != commit {
		return false, fail(ClassInstallFailed, "installed_commit reports %q, not the delivered %s", running, commit)
	}
	rec.InstalledAt = ptr(stamp(p.Now()))
	return true, nil
}

// recipeEnv is the delivery's part of a recipe command's environment. Every
// name is always set, so it overrides the same name inherited from the caller.
func recipeEnv(rec Record, operation, commit string, reapproved bool) []string {
	reapproval := ""
	if reapproved {
		reapproval = "1"
	}
	return []string{"PLY_DELIVERY_ID=" + rec.ID, "PLY_DELIVERY_BASIS=" + string(rec.Basis), "PLY_DELIVERY_OPERATION=" + operation, "PLY_DELIVERY_COMMIT=" + commit, "PLY_DELIVERY_REAPPROVED=" + reapproval}
}

func joinSave(err, saveErr error) error {
	if saveErr != nil {
		return fmt.Errorf("%w; recording it failed: %v", err, saveErr)
	}
	return err
}
