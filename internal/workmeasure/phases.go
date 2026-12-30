package workmeasure

import (
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

const (
	SampleInterval = 30 * time.Second
	MaxGap         = 3 * SampleInterval
)

type PhaseRun struct {
	Phase             backlog.PipelinePhase `json:"phase"`
	From              time.Time             `json:"from"`
	To                time.Time             `json:"to"`
	FailedRoundBefore *time.Time            `json:"failed_round_before,omitempty"`
	FailedRoundAfter  *time.Time            `json:"failed_round_after,omitempty"`
}

func ObservePhase(runs []PhaseRun, phase backlog.PipelinePhase, at, failedRoundAt time.Time) []PhaseRun {
	at = at.UTC().Truncate(time.Second)
	failedRoundAt = failedRoundAt.UTC().Truncate(time.Second)
	failedBefore := !failedRoundAt.IsZero() && failedRoundAt.Before(at)
	if n := len(runs); n > 0 {
		last := &runs[n-1]
		failedBefore = failedBefore && failedRoundAt.After(last.To)
		switch {
		case !at.After(last.To):
			return runs
		case failedBefore:
			InterruptPhase(runs, failedRoundAt)
		case last.FailedRoundAfter != nil:
			failedBefore, failedRoundAt = true, *last.FailedRoundAfter
		case at.Sub(last.To) > MaxGap:
		case last.Phase == phase:
			last.To = at
			return runs
		default:
			last.To = at
		}
	}
	run := PhaseRun{Phase: phase, From: at, To: at}
	if failedBefore {
		run.FailedRoundBefore = &failedRoundAt
	}
	return append(runs, run)
}

func InterruptPhase(runs []PhaseRun, failedRoundAt time.Time) []PhaseRun {
	failedRoundAt = failedRoundAt.UTC().Truncate(time.Second)
	if n := len(runs); n > 0 && runs[n-1].FailedRoundAfter == nil && failedRoundAt.After(runs[n-1].To) {
		runs[n-1].FailedRoundAfter = &failedRoundAt
	}
	return runs
}

type Work struct {
	InWorkSeconds      int64 `json:"in_work_seconds"`
	DesignSeconds      int64 `json:"design_seconds"`
	DevelopmentSeconds int64 `json:"development_seconds"`
	ReviewSeconds      int64 `json:"review_seconds"`
	TestSeconds        int64 `json:"test_seconds"`
	UndividedSeconds   int64 `json:"undivided_seconds"`
}

func SplitWork(phases []backlog.PhaseChange, runs []PhaseRun, now time.Time) (work *Work, unknownStart bool) {
	now = now.UTC().Truncate(time.Second)
	for i, change := range phases {
		if change.Phase != backlog.PhaseInWork {
			continue
		}
		start, err := time.Parse(time.RFC3339Nano, change.At)
		if err != nil {
			unknownStart = true
			continue
		}
		end := now
		if i+1 < len(phases) {
			if next, err := time.Parse(time.RFC3339Nano, phases[i+1].At); err == nil {
				end = next
			}
		}
		start, end = start.UTC().Truncate(time.Second), end.UTC().Truncate(time.Second)
		if work == nil {
			work = &Work{}
		}
		if end.After(start) {
			work.addInWorkPeriod(start, end, runs)
		}
	}
	return work, unknownStart
}

func (w *Work) addInWorkPeriod(start, end time.Time, runs []PhaseRun) {
	var inside []PhaseRun
	for _, run := range runs {
		if run.To.Before(start) || run.From.After(end) {
			continue
		}
		if run.From.Before(start) {
			run.From = start
		}
		if run.To.After(end) {
			run.To = end
		}
		inside = append(inside, run)
	}
	if n := len(inside); n > 0 {
		if first := inside[0]; first.From.Sub(start) <= MaxGap && (first.FailedRoundBefore == nil || !first.FailedRoundBefore.After(start)) {
			inside[0].From = start
		}
		if last := inside[n-1]; end.Sub(last.To) <= MaxGap && (last.FailedRoundAfter == nil || !last.FailedRoundAfter.Before(end)) {
			inside[n-1].To = end
		}
	}
	undivided := int64(end.Sub(start) / time.Second)
	w.InWorkSeconds += undivided
	for _, run := range inside {
		seconds := int64(run.To.Sub(run.From) / time.Second)
		switch run.Phase {
		case backlog.PipelineDesign:
			w.DesignSeconds += seconds
		case backlog.PipelineDevelopment:
			w.DevelopmentSeconds += seconds
		case backlog.PipelineReview:
			w.ReviewSeconds += seconds
		case backlog.PipelineTest:
			w.TestSeconds += seconds
		default:
			continue
		}
		undivided -= seconds
	}
	w.UndividedSeconds += undivided
}
