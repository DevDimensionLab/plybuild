package loop

import (
	"errors"
	"slices"
	"time"
)

// RequestWake requests each wake job for owner in this store's Project.
func (s Store) RequestWake(owner string) error {
	if owner == "" {
		return nil
	}
	jobs, err := s.readJobs()
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.Type == WakeJob && job.Owner == owner {
			_, requestErr := s.RequestRun(job.ID)
			err = errors.Join(err, requestErr)
		}
	}
	return err
}

// WithWakeRequestWarning reports errors requesting a wake after a loop run.
func (s Store) WithWakeRequestWarning(report func(Job, error)) Store {
	s.wakeWarning = report
	return s
}

// MessageNotTakenThreshold is how long a delivered message can remain unclaimed before it is flagged.
const MessageNotTakenThreshold = time.Hour

const (
	messageNotTaken = "message_not_taken"
	deliveryFailed  = "delivery_failed"
)

// NoBacklogItem skips a wake whose owner has no item in the owner's queue. Like
// pending_review it waits on nothing the wake can fix, so it ends a skip streak.
const NoBacklogItem = "no_backlog_item"

// BacklogWaitingOnOwner skips a wake whose owner's items in the queue all wait
// on the owner's answer or on another item. It ends a skip streak like NoBacklogItem.
const BacklogWaitingOnOwner = "backlog_waiting_on_owner"

// BacklogInWork skips a wake whose owner has a queued item in an active Epic
// that waits on no question to the owner,
// also when the queue has a next item. It ends a skip streak like NoBacklogItem.
const BacklogInWork = "backlog_in_work"

// BacklogNotActionable is the skip of runs before the owner's queue, when a
// wake took only items in phase new or ready. It ends a skip streak like NoBacklogItem.
const BacklogNotActionable = "backlog_not_actionable"

const (
	CompactPreparationPending = "compact_preparation_pending"
	CompactNotCompleted       = "compact_not_completed"
	CompactPrepared           = "compact_prepared"
	Compacted                 = "compacted"
)

// MachineBusy skips a wake while the machine is busy. It ends a skip streak
// like NoBacklogItem.
const MachineBusy = "machine_busy"

// MachineBusyOverride flags a wake sent on a busy machine because every run
// of the job for MachineBusyLimit was skipped as MachineBusy.
const MachineBusyOverride = "machine_busy_override"

// MachineBusyLimit is how long a busy machine holds a wake back.
const MachineBusyLimit = time.Hour

const OwnerNotIdle = "owner_not_idle"

const WakeRenewed = "wake_renewed"

const WakeRenewLimit = 15 * time.Minute

const (
	WakeOff    = "wake_off"
	BacklogOff = "backlog_off"
	CompactOff = "compact_off"
)

// streakSkip reports whether a run continues a wake job's skip streak.
func streakSkip(status Status, failure *Error) bool {
	if status != Skipped {
		return false
	}
	if failure == nil {
		return true
	}
	switch failure.Code {
	case "pending_review", NoBacklogItem, BacklogWaitingOnOwner, BacklogInWork, BacklogNotActionable, MachineBusy, WakeOff, BacklogOff:
		return false
	default:
		return true
	}
}

// Wake checks the owner and attempts at most one delivery. busySince is the
// start of the job's latest unbroken series of MachineBusy runs, or nil.
type Wake func(job Job, runID string, busySince *time.Time) (WakeResult, error)

type WakeResult struct {
	Skip     string
	Outcome  string
	Detail   string
	Delivery *Delivery
	// BacklogItems is the owner's next item in the queue that the backlog
	// message is about, or nil for any other message.
	BacklogItems []string
	Messages     *WakeMessages
	// MachineBusyOverride: the machine was busy, but busySince is at least
	// MachineBusyLimit ago, so the wake was sent.
	MachineBusyOverride bool
	Renew               bool
}

// WakeMessages is observed in the recipient's Project at run time.
type WakeMessages struct {
	NotTaken    bool
	LastOutcome string
}

type Delivery struct {
	Outcome      string `json:"outcome"`
	Reason       string `json:"reason,omitempty"`
	AssignmentID string `json:"assignment_id"`
}

type WakeState struct {
	ConsecutiveSkips int        `json:"consecutive_skips"`
	FirstSkippedAt   *time.Time `json:"first_skipped_at"`
	FlagReasons      []string   `json:"flag_reasons"`
}

// wakeState derives the streak from completed runs of this job. The latest
// snapshot retains observations that a read of job history cannot make.
func wakeState(job Job, history []Run) *WakeState {
	if job.Type != WakeJob {
		return nil
	}
	state := &WakeState{}
	streak, observed := true, false
	for i := range history {
		run := &history[i]
		if run.StartedAt.Before(job.CreatedAt) {
			break
		}
		if run.Status == Running || renewedSkip(*run, history[i+1:]) {
			continue
		}
		streak = streak && streakSkip(run.Status, run.Error)
		if streak {
			state.ConsecutiveSkips++
			state.FirstSkippedAt = &run.StartedAt
		}
		if !observed {
			switch {
			case run.Wake != nil:
				state.FlagReasons = run.Wake.FlagReasons
				observed = true
			case run.Delivery != nil:
				state.updateFlags(false, failedOutcome(run.Delivery.Outcome))
				observed = true
			}
		}
		if !streak && observed {
			break
		}
	}
	state.updateFlags(slices.Contains(state.FlagReasons, messageNotTaken), slices.Contains(state.FlagReasons, deliveryFailed))
	return state
}

// machineBusySince is the start of the first MachineBusy run after the job's
// latest completed run that was not MachineBusy.
func machineBusySince(job Job, history []Run) *time.Time {
	var since *time.Time
	for i := range history {
		run := &history[i]
		if run.StartedAt.Before(job.CreatedAt) {
			break
		}
		if run.Status == Running {
			continue
		}
		if run.Status != Skipped || run.Error == nil || run.Error.Code != MachineBusy {
			break
		}
		since = &run.StartedAt
	}
	return since
}

func renewedSkip(run Run, older []Run) bool {
	if run.Status != Skipped || run.Trigger != "manual" {
		return false
	}
	for _, previous := range older {
		if previous.Status != Running {
			return previous.Outcome == WakeRenewed
		}
	}
	return false
}

func failedOutcome(outcome string) bool { return outcome == "not_delivered" || outcome == "unknown" }

func (s *WakeState) updateFlags(unclaimed, failed bool) {
	s.FlagReasons = []string{}
	if unclaimed {
		s.FlagReasons = append(s.FlagReasons, messageNotTaken)
	}
	if failed {
		s.FlagReasons = append(s.FlagReasons, deliveryFailed)
	}
}

func (s Store) WithWake(w Wake) Store { s.wake = w; return s }

func (s Store) runWake(run *Run, job Job, history []Run) Status {
	state := run.Wake
	var result WakeResult
	var err error
	if s.wake == nil {
		err = errors.New("wake job needs the message adapter")
	} else {
		result, err = s.wake(job, run.ID, machineBusySince(job, history))
	}
	run.Delivery = result.Delivery
	if run.Delivery != nil && result.BacklogItems != nil {
		run.Result = &Result{Kind: ResultKind, SchemaVersion: 1, BacklogItems: result.BacklogItems}
	}
	run.Outcome = result.Outcome
	status, failure := wakeOutcome(result, err)
	run.Error = failure
	if result.Renew && status == Skipped && failure.Code == OwnerNotIdle {
		if _, err := s.RequestRun(job.ID); err != nil {
			if s.wakeWarning != nil {
				s.wakeWarning(job, err)
			}
		} else {
			run.Outcome = WakeRenewed
		}
	}

	unclaimed, failed := slices.Contains(state.FlagReasons, messageNotTaken), slices.Contains(state.FlagReasons, deliveryFailed)
	if m := result.Messages; m != nil {
		unclaimed = m.NotTaken
		if m.LastOutcome != "" {
			failed = failedOutcome(m.LastOutcome)
		}
	}
	if run.Delivery != nil {
		failed = failedOutcome(run.Delivery.Outcome)
	}
	if renewedSkip(Run{Status: status, Trigger: run.Trigger}, history) {
		state.updateFlags(unclaimed, failed)
	} else {
		state.record(streakSkip(status, run.Error), run.StartedAt, unclaimed, failed)
	}
	if result.MachineBusyOverride {
		state.FlagReasons = append(state.FlagReasons, MachineBusyOverride)
	}
	return status
}

func wakeOutcome(result WakeResult, err error) (Status, *Error) {
	switch {
	case err != nil:
		return Failed, fail("wake_failed", err.Error())
	case result.Skip == WakeOff:
		return Skipped, fail(result.Skip, "waking is off for the job owner")
	case result.Skip == BacklogOff:
		return Skipped, fail(result.Skip, "backlog messages are off for the job owner")
	case result.Skip == NoBacklogItem:
		return Skipped, fail(result.Skip, "job owner has no backlog item in the queue")
	case result.Skip == BacklogWaitingOnOwner:
		return Skipped, fail(result.Skip, "every backlog item of the job owner in the queue waits on the owner or on another item")
	case result.Skip == BacklogInWork:
		return Skipped, fail(result.Skip, "job owner has a queued backlog item in an active Epic")
	case result.Skip == MachineBusy:
		return Skipped, fail(result.Skip, "the machine is busy")
	case result.Skip == CompactPreparationPending:
		return Skipped, fail(result.Skip, "the owner's compaction preparation is unfinished")
	case result.Skip != "" && result.Detail != "":
		return Skipped, fail(result.Skip, result.Detail)
	case result.Skip != "":
		return Skipped, fail(result.Skip, "job owner is unavailable")
	case result.Outcome == CompactPrepared:
		return OK, nil
	case result.Delivery == nil:
		return Failed, fail("wake_failed", "missing delivery outcome")
	case result.Delivery.Outcome == "delivered":
		return OK, nil
	default:
		code := result.Delivery.Reason
		if code == "" {
			code = "message_not_delivered"
		}
		return Failed, fail(code, "wake message was not delivered")
	}
}

func (s *WakeState) record(skipped bool, started time.Time, unclaimed, failed bool) {
	if skipped {
		s.ConsecutiveSkips++
		if s.FirstSkippedAt == nil {
			s.FirstSkippedAt = &started
		}
	} else {
		s.ConsecutiveSkips, s.FirstSkippedAt = 0, nil
	}
	s.updateFlags(unclaimed, failed)
}
