package loop

import (
	"errors"
	"slices"
	"time"
)

// WakeThreshold applies to both escalation and an unclaimed delivery.
const WakeThreshold = time.Hour

const (
	skippedForHour  = "skipped_for_hour"
	messageNotTaken = "message_not_taken"
	deliveryFailed  = "delivery_failed"
)

// Wake checks the owner and attempts at most one delivery.
type Wake func(job Job, runID string, escalate bool) (WakeResult, error)

type WakeResult struct {
	Skip     string
	Delivery *Delivery
	Messages *WakeMessages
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
	LastEscalatedAt  *time.Time `json:"last_escalated_at"`
	FlagReasons      []string   `json:"flag_reasons"`
}

// wakeState derives the streak from completed runs of this job. The latest
// snapshot retains observations that a read of job history cannot make.
func wakeState(job Job, history []Run, now time.Time) *WakeState {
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
		if run.Status == Running {
			continue
		}
		streak = streak && run.Status == Skipped && (run.Error == nil || run.Error.Code != "pending_review")
		if streak {
			state.ConsecutiveSkips++
			state.FirstSkippedAt = &run.StartedAt
		}
		if !observed {
			switch {
			case run.Wake != nil:
				state.LastEscalatedAt = run.Wake.LastEscalatedAt
				state.FlagReasons = run.Wake.FlagReasons
				observed = true
			case run.Delivery != nil:
				state.updateFlags(now, false, failedOutcome(run.Delivery.Outcome))
				observed = true
			}
		}
		if !streak && observed {
			break
		}
	}
	state.updateFlags(now, slices.Contains(state.FlagReasons, messageNotTaken), slices.Contains(state.FlagReasons, deliveryFailed))
	return state
}

func (s WakeState) due(now time.Time) bool {
	return s.FirstSkippedAt != nil && now.Sub(*s.FirstSkippedAt) >= WakeThreshold
}

func failedOutcome(outcome string) bool { return outcome == "not_delivered" || outcome == "unknown" }

func (s *WakeState) updateFlags(now time.Time, unclaimed, failed bool) {
	s.FlagReasons = []string{}
	if s.due(now) {
		s.FlagReasons = append(s.FlagReasons, skippedForHour)
	}
	if unclaimed {
		s.FlagReasons = append(s.FlagReasons, messageNotTaken)
	}
	if failed {
		s.FlagReasons = append(s.FlagReasons, deliveryFailed)
	}
}

func (s Store) WithWake(w Wake) Store { s.wake = w; return s }

func (s Store) runWake(run *Run, job Job) Status {
	state := run.Wake
	escalate := state.due(run.StartedAt)
	var result WakeResult
	var err error
	if s.wake == nil {
		err = errors.New("wake job needs the message adapter")
	} else {
		result, err = s.wake(job, run.ID, escalate)
	}
	run.Delivery = result.Delivery
	status, failure := wakeOutcome(result, err)
	run.Error = failure

	unclaimed, failed := slices.Contains(state.FlagReasons, messageNotTaken), slices.Contains(state.FlagReasons, deliveryFailed)
	if m := result.Messages; m != nil {
		unclaimed = m.NotTaken
		if m.LastOutcome != "" {
			failed = failedOutcome(m.LastOutcome)
		}
	}
	if run.Delivery != nil {
		if escalate {
			state.LastEscalatedAt = &run.StartedAt
		}
		failed = failedOutcome(run.Delivery.Outcome)
	}
	state.record(status, run.StartedAt, unclaimed, failed)
	return status
}

func wakeOutcome(result WakeResult, err error) (Status, *Error) {
	switch {
	case err != nil:
		return Failed, fail("wake_failed", err.Error())
	case result.Skip != "":
		return Skipped, fail(result.Skip, "job owner is unavailable")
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

func (s *WakeState) record(status Status, started time.Time, unclaimed, failed bool) {
	if status == Skipped {
		s.ConsecutiveSkips++
		if s.FirstSkippedAt == nil {
			s.FirstSkippedAt = &started
		}
	} else {
		s.ConsecutiveSkips, s.FirstSkippedAt = 0, nil
	}
	s.updateFlags(started, unclaimed, failed)
}
