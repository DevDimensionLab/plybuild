package backlog

import (
	"strings"
	"time"
)

// Phase is where an item stands on its way to done. It is computed from the
// item and never stored. Besides the phases below it is the outcome of
// the item's latest assessment: ready, owner_choice, unknown_cause,
// other_owner or close.
type Phase string

const (
	PhaseDone           Phase = "done"
	PhaseWaitingOnOwner Phase = "waiting_on_owner"
	PhaseInWork         Phase = "in_work"
	PhaseWaitingOnItem  Phase = "waiting_on_item"
	PhaseNew            Phase = "new"
)

// PhaseValues lists the phases this version computes, in the order they are decided.
const PhaseValues = "done, waiting_on_owner, in_work, waiting_on_item, new, " + OutcomeValues

// ValidPhase reports whether phase is one this version computes.
func ValidPhase(phase Phase) bool {
	switch phase {
	case PhaseDone, PhaseWaitingOnOwner, PhaseInWork, PhaseWaitingOnItem, PhaseNew:
		return true
	}
	return Outcome(phase).Validate() == nil
}

// Phase is the item's phase. waitingOnOwner says whether a question to the
// owner that names the item waits for an answer, inWork whether an active Epic
// of the item's Project names it. The first rule that holds decides:
//
//  1. done: the item's status is done.
//  2. waiting_on_owner: waitingOnOwner is set.
//  3. in_work: inWork is set.
//  4. waiting_on_item: the dependency is open.
//  5. new: the item has no assessment, someone other than the author of
//     the latest assessment wrote a note after it, or the latest assessment
//     is other_owner by another agent than the item's (when it has one),
//     as after ply backlog agent moved it.
//  6. the outcome of the latest assessment.
//
// The author of an assessment is its agent and, when it has a job, loop:<job>.
// A note by a loop job (author loop:<job>) never counts: jobs such as the
// backlog sort add no new fact about the item. A note by any other author,
// also one without an author, counts. A note is
// after the assessment when its time is later; a note in the same second is
// taken as seen by the assessment, and a note whose time cannot be read does
// not count.
func (i Item) Phase(waitingOnOwner, inWork bool) Phase {
	return i.PhaseWithDependency(waitingOnOwner, inWork, false)
}

// PhaseWithDependency includes whether the item it waits on is open.
func (i Item) PhaseWithDependency(waitingOnOwner, inWork, dependencyOpen bool) Phase {
	return phase(i.Status, i.Agent, noteTimes(i.Notes), i.Assessments, waitingOnOwner, inWork, dependencyOpen)
}

// SetPhases computes the phase of every item again, with waiting as the IDs
// of the items that a question to the owner waits on and inWork as the IDs of
// the items an active Epic names. An item in another Project that an item
// waits on is open as the List that made r read it.
func (r ListResult) SetPhases(waiting, inWork map[string]bool) {
	open := make(map[string]bool, len(r.Items))
	for _, item := range r.Items {
		open[item.ID] = item.Status == StatusOpen
	}
	for i := range r.Items {
		item := &r.Items[i]
		item.Phase = phase(item.Status, item.Agent, item.NoteTimes, item.Assessments, waiting[item.ID], inWork[item.ID], item.WaitsOn.Open(open, r.elsewhere))
	}
}

func phase(status Status, agent string, notes []NoteTime, assessments []Assessment, waitingOnOwner, inWork, dependencyOpen bool) Phase {
	switch {
	case status == StatusDone:
		return PhaseDone
	case isInWork(inWork, waitingOnOwner):
		return PhaseInWork
	case waitingOnOwner:
		return PhaseWaitingOnOwner
	case dependencyOpen:
		return PhaseWaitingOnItem
	case len(assessments) == 0:
		return PhaseNew
	}
	latest := assessments[len(assessments)-1]
	if latest.Outcome == OutcomeOtherOwner && agent != "" && latest.Agent != agent {
		return PhaseNew
	}
	if assessed, err := time.Parse(timestampStyle, latest.At); err == nil {
		for _, note := range notes {
			if note.Author == latest.Agent || strings.HasPrefix(note.Author, "loop:") {
				continue
			}
			if noted, err := time.Parse(timestampStyle, note.At); err == nil && noted.After(assessed) {
				return PhaseNew
			}
		}
	}
	return Phase(latest.Outcome)
}

func isInWork(namedByActiveEpic, waitingOnOwner bool) bool {
	return namedByActiveEpic && !waitingOnOwner
}

func noteTimes(notes []Note) []NoteTime {
	var times []NoteTime
	for _, note := range notes {
		times = append(times, NoteTime{At: note.At, Author: note.Author})
	}
	return times
}
