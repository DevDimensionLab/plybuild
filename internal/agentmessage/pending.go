package agentmessage

import (
	"cmp"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
)

// Outcomes of a Status that no attempt has: nothing is logged for the message,
// or its log cannot be read.
const (
	OutcomeNone          = "none"
	OutcomeLogUnreadable = "log_unreadable"
)

// transient are the reasons nothing was sent for that pass without the
// sender: the recipient gets free or starts again, its session registers, or
// Herdr answers.
var transient = map[string]bool{
	ReasonDeliveryInProgress: true, ReasonHerdrUnavailable: true, ReasonRecipientNotRunning: true, ReasonRecipientAmbiguous: true,
	ReasonRecipientBlocked: true, ReasonRecipientStateUnknown: true, ReasonRecipientWorking: true, ReasonInputHasText: true,
	ReasonInputUnreadable: true, ReasonSessionNotBound: true,
}

// uncertain are the reasons of an unknown attempt: the line may have reached
// the recipient or not.
var uncertain = map[string]bool{
	ReasonSending: true, ReasonWorkingNotObserved: true, ReasonPromptFailed: true, ReasonNotInQueue: true, ReasonAlreadyOnScreen: true,
	ReasonInputMessageNotObserved: true, ReasonTabFailed: true, ReasonInputStillHasMessage: true, ReasonInputUnreadable: true,
}

// Retries reports whether DeliverPending tries a message again after its
// logged attempts: when there is none, when nothing was sent for a reason
// that passes, and once after unknown, which may give the recipient the line
// twice. An outcome or reason this version does not know is never sent by
// itself.
func Retries(attempts []Attempt) bool {
	if len(attempts) == 0 {
		return true
	}
	switch last := attempts[len(attempts)-1]; last.Outcome {
	case "":
		return true
	case OutcomeNotDelivered:
		return transient[last.Reason]
	case OutcomeUnknown:
		return uncertain[last.Reason] && !slices.ContainsFunc(attempts, func(a Attempt) bool { return a.Repeat })
	}
	return false
}

// Status is the delivery of one message as a list shows it: its last attempt,
// when it was last checked, how many attempts are logged and whether Ply
// tries again by itself. Readers must accept outcomes and reasons they do not
// know.
type Status struct {
	Outcome       string `json:"outcome"`
	Reason        string `json:"reason,omitempty"`
	At            string `json:"at,omitempty"`
	LastCheckedAt string `json:"last_checked_at,omitempty"`
	Attempts      int    `json:"attempts"`
	Retry         bool   `json:"retry"`
}

// Undelivered reports whether the message with this status still waits to
// reach its recipient's terminal.
func (s Status) Undelivered(state assignment.State) bool {
	return state == assignment.StateAvailable && s.Outcome != OutcomeDelivered && s.Outcome != OutcomeStoredForOwner && s.Outcome != OutcomeStoredForPly
}

// StatusOf returns the delivery status of the message item in the assignments
// directory dir. A message to owner is stored for the owner when it is created.
// A message removed with its log is assignment_not_found.
func StatusOf(dir string, item assignment.ViewItem) (Status, error) {
	if item.To == agentregister.OwnerName {
		return Status{Outcome: OutcomeStoredForOwner, At: item.CreatedAt}, nil
	}
	if PlySender(item.To) {
		return Status{Outcome: OutcomeStoredForPly, At: item.CreatedAt}, nil
	}
	attempts, lastCheckedAt, err := readLog(dir, item.ID)
	if err != nil {
		return Status{}, err
	}
	if len(attempts) == 0 {
		if !assignment.Open(dir).Stored(item.ID) {
			return Status{}, &assignment.Error{Class: assignment.ClassNotFound, Detail: item.ID}
		}
		return Status{Outcome: OutcomeNone, Retry: item.State == assignment.StateAvailable}, nil
	}
	last := attempts[len(attempts)-1]
	return Status{Outcome: last.Outcome, Reason: last.Reason, At: last.At, LastCheckedAt: cmp.Or(lastCheckedAt, last.At),
		Attempts: len(attempts), Retry: item.State == assignment.StateAvailable && Retries(attempts)}, nil
}

// Pending is one message DeliverPending looked at: the attempt it made, or
// the last logged outcome when the message waits behind an older one to the
// same recipient.
type Pending struct {
	ID        string `json:"id"`
	To        string `json:"to"`
	From      string `json:"from"`
	Attempted bool   `json:"attempted"`
	Outcome   string `json:"outcome"`
	Reason    string `json:"reason,omitempty"`
	Retry     bool   `json:"retry"`
	// Session and Pane are the recipient's, as far as the attempt found them.
	Session string `json:"session,omitempty"`
	Pane    string `json:"pane,omitempty"`
}

// DeliverPending makes one automatic attempt (see DeliverWaiting) for every
// available message of the directory that Retries, oldest first. When a
// message to a recipient is not delivered, the later ones to it with the same
// bound session, or none, wait for the next run. delivered, when set, is called for each message as soon as it is
// delivered, before the next one is tried. A message that cannot be read or
// tried fails the run after the others were tried.
func (d Delivery) DeliverPending(delivered func(Pending)) ([]Pending, error) {
	list, err := assignment.Open(d.Dir).ListOpen(assignment.Filter{View: assignment.ViewAvailable})
	if err != nil {
		return nil, err
	}
	var failed error
	if len(list.Invalid) > 0 {
		failed = &assignment.Error{Class: assignment.ClassInvalid, Detail: list.Invalid[0].File + ": " + list.Invalid[0].Error}
	}
	pending, waits := []Pending{}, map[string]bool{}
	for _, item := range list.Items {
		if item.To == "" || item.To == agentregister.OwnerName || PlySender(item.To) {
			continue
		}
		// The log is read here only to leave out what does not wait; whether
		// an attempt is made is decided under the recipient's lock.
		attempts, _, err := readLog(d.Dir, item.ID)
		if err != nil {
			failed = cmp.Or(failed, err)
			continue
		}
		if !Retries(attempts) {
			continue
		}
		var last Attempt
		if len(attempts) > 0 {
			last = attempts[len(attempts)-1]
		}
		looked := Pending{ID: item.ID, To: item.To, From: item.From, Outcome: cmp.Or(last.Outcome, OutcomeNone), Reason: last.Reason, Retry: true}
		waitKey := item.To + "\x00" + BoundSession(item.Refs)
		if !waits[waitKey] {
			result, err := d.deliver(item.ID, true, last.Outcome == OutcomeUnknown)
			failed = cmp.Or(failed, err)
			if !result.Attempted {
				// Taken, delivered or tried by someone else since the log was read.
				continue
			}
			looked.Attempted, looked.Outcome, looked.Reason, looked.Retry = true, result.Outcome, result.Reason, result.Retry
			looked.Session, looked.Pane = result.Session, result.Pane
			waits[waitKey] = result.Outcome != OutcomeDelivered
			if result.Outcome == OutcomeDelivered && delivered != nil {
				delivered(looked)
			}
		}
		pending = append(pending, looked)
	}
	return pending, failed
}
