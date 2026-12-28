package loop

import (
	"fmt"
	"os"
	"time"
	"unicode/utf8"
)

// Worktrees is the Epic code a job with a worktree needs. cmd implements it
// with internal/taskwork, so loop does not look up workspace or registry.
type Worktrees interface {
	// Pending reports whether the Epic is registered and not archived, or
	// archived while its branch or worktree remains.
	Pending(epic string) (bool, error)
	// Create makes an Epic from base_ref under the first free ID from
	// Prefix. The worktree it returns names the chosen ID also on failure.
	Create(WorktreeRequest) (RunWorktree, error)
	// Inspect reads base_ref, the head in the worktree and whether the
	// worktree is clean.
	Inspect(RunWorktree) (Inspection, error)
	// Discard removes the Epic's worktree and branch at HeadOID and archives it.
	Discard(worktree RunWorktree, actor string) error
	// Knowledge gives the knowledge posts that differ between BaseOID and
	// HeadOID as material.
	Knowledge(RunWorktree) ([]Material, error)
}

type WorktreeRequest struct {
	Project, Repo, BaseRef, Parent, Prefix, Title, Actor string
}

// Inspection is what Ply checks after the agent. OnBase means that HeadOID
// is the recorded base OID or a descendant of it.
type Inspection struct {
	BaseOID, HeadOID string
	OnBase, Clean    bool
}

// RunWorktree is the run's receipt of repo, branch, base and head. Ply fills
// it in, not the agent. HeadOID is nil when the Epic was never made.
type RunWorktree struct {
	Epic      string  `json:"epic"`
	Repo      string  `json:"repo"`
	Branch    string  `json:"branch"`
	Path      string  `json:"path"`
	BaseRef   string  `json:"base_ref"`
	BaseOID   string  `json:"base_oid"`
	HeadOID   *string `json:"head_oid"`
	Discarded bool    `json:"discarded"`
}

// WithWorktrees gives the store the Epic code that jobs with a worktree use.
func (s Store) WithWorktrees(w Worktrees) Store {
	s.worktrees = w
	return s
}

func loopActor(job Job) string { return "ply-loop/" + job.ID }

type PendingEpic struct {
	Job string
	RunWorktree
}

// PendingEpics lists the Epics awaiting review for the owner's jobs in this Project.
func (s Store) PendingEpics(owner string) ([]PendingEpic, error) {
	jobs, err := s.readJobs()
	if err != nil {
		return nil, err
	}
	var pending []PendingEpic
	for _, job := range jobs {
		if job.Owner != owner || !job.worktree() {
			continue
		}
		runs, err := s.jobRuns(job.ID)
		if err != nil {
			return nil, err
		}
		epic, err := s.pendingReview(runs)
		if err != nil {
			return nil, err
		}
		if epic != nil {
			pending = append(pending, PendingEpic{Job: job.ID, RunWorktree: *epic})
		}
	}
	return pending, nil
}

// pendingReview reports the Epic of the newest run with a worktree when it is
// neither integrated nor discarded.
func (s Store) pendingReview(history []Run) (*RunWorktree, error) {
	for _, run := range history {
		if run.Worktree == nil {
			continue
		}
		if run.Status == Running || run.Worktree.Epic == "" {
			return nil, nil
		}
		pending, err := s.worktrees.Pending(run.Worktree.Epic)
		if err != nil || !pending {
			return nil, err
		}
		return run.Worktree, nil
	}
	return nil, nil
}

// prepareWorktree creates the Epic and records it in the running run before
// the agent starts. A failure is left in run.Error; err is a storage error.
func (s Store) prepareWorktree(run *Run, job *Job, started time.Time) (prompt *os.File, err error) {
	created, err := s.worktrees.Create(WorktreeRequest{
		Project: s.project, Repo: job.Repo, BaseRef: job.BaseRef, Parent: job.WorktreeParent,
		Prefix: job.ID + "-" + started.Format("20060102"), Title: job.Title, Actor: loopActor(*job),
	})
	created.Repo, created.BaseRef = job.Repo, job.BaseRef
	run.Worktree = &created
	if err != nil {
		run.Error = fail("worktree_failed", "the Epic for this run could not be created")
		run.LastMessage = shortMessage(err.Error())
		return nil, nil
	}
	if err := s.writeRun(*run); err != nil {
		return nil, err
	}
	job.CWD = created.Path
	prompt, err = openPrompt(*job)
	if err != nil {
		run.Error = fail("prompt_unreadable", "cannot read a regular prompt file inside the worktree")
		s.discard(run, *job)
		return nil, nil
	}
	return prompt, nil
}

// checkWorktree runs after the agent, whatever its outcome. The first breach
// fails the run; an agent error stands and gets the breach in last_message.
// Without a commit, and otherwise clean, the Epic is discarded.
func (s Store) checkWorktree(run *Run, job Job) {
	w := run.Worktree
	inspection, err := s.worktrees.Inspect(*w)
	var breach *Error
	switch {
	case err != nil:
		breach = fail("worktree_failed", "cannot inspect the worktree: "+err.Error())
	case inspection.BaseOID != w.BaseOID:
		breach = fail("base_changed", fmt.Sprintf("%s moved from %s to %s during the run", w.BaseRef, w.BaseOID, inspection.BaseOID))
	case !inspection.OnBase:
		breach = fail("head_not_on_base", fmt.Sprintf("head %s is not %s or a descendant of it", inspection.HeadOID, w.BaseOID))
	case !inspection.Clean:
		breach = fail("worktree_dirty", "the worktree has changed or untracked files")
	}
	if err == nil {
		w.HeadOID = &inspection.HeadOID
	}
	if breach != nil {
		s.report(run, breach)
		return
	}
	if inspection.HeadOID == w.BaseOID {
		s.discard(run, job)
		return
	}
	knowledge, err := s.worktrees.Knowledge(*w)
	if err == nil {
		err = s.RecordMaterial(run.Job, run.ID, knowledge...)
	}
	if err != nil {
		s.note(run, "material_failed: the knowledge the run committed could not be read: "+err.Error())
	}
}

func (s Store) discard(run *Run, job Job) {
	if err := s.worktrees.Discard(*run.Worktree, loopActor(job)); err != nil {
		s.report(run, fail("worktree_failed", "automatic discard failed: "+err.Error()))
		return
	}
	run.Worktree.Discarded = true
}

// report makes failure the run's error, or appends it to last_message when
// the run already failed.
func (s Store) report(run *Run, failure *Error) {
	if run.Error == nil {
		run.Error = failure
		return
	}
	s.note(run, failure.Code+": "+failure.Description)
}

// note appends a line to last_message, shortening what was there.
func (s Store) note(run *Run, note string) {
	if run.LastMessage == "" {
		run.LastMessage = shortMessage(note)
		return
	}
	note = "\n" + note
	room := max(0, messageLimit-utf8.RuneCountInString(note))
	run.LastMessage = shortMessage(truncateRunes(run.LastMessage, room) + note)
}
