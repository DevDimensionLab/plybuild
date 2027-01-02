package workmeasure

import (
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

const ReportKind = "PlyBacklogMeasurements@1"

const (
	TokensMeasured = "measured"
	TokensPartial  = "partial"
	TokensUnknown  = "unknown"
)

type Report struct {
	Kind          string                `json:"kind"`
	SchemaVersion int                   `json:"schema_version"`
	Project       string                `json:"project"`
	ObservedAt    string                `json:"observed_at"`
	From          string                `json:"from"`
	SampleSeconds int                   `json:"sample_seconds"`
	MaxGapSeconds int                   `json:"max_gap_seconds"`
	Items         []ReportItem          `json:"items"`
	Invalid       []backlog.InvalidFile `json:"invalid"`
}

type ReportItem struct {
	ID            string                  `json:"id"`
	Agent         string                  `json:"agent"`
	Archived      bool                    `json:"archived"`
	FirstInWorkAt *string                 `json:"first_in_work_at"`
	PhaseSeconds  map[backlog.Phase]int64 `json:"phase_seconds"`
	Work          *Work                   `json:"work"`
	Tokens        *Tokens                 `json:"tokens"`
}

type Tokens struct {
	Status string `json:"status"`
	Total  *int64 `json:"total"`
	TokenAmounts
}

func NewReport(project string, history backlog.HistoryResult, measurements map[string]ItemMeasurement, tokens TokenReading, now time.Time) Report {
	now = now.UTC().Truncate(time.Second)
	report := Report{
		Kind: ReportKind, SchemaVersion: 1, Project: project, ObservedAt: now.Format(time.RFC3339), From: history.From,
		SampleSeconds: int(SampleInterval / time.Second), MaxGapSeconds: int(MaxGap / time.Second),
		Items: make([]ReportItem, 0, len(history.Items)), Invalid: history.Invalid,
	}
	for _, item := range history.Items {
		measured := measurements[item.ID]
		seconds := phaseSeconds(item.Phases, now)
		work, _ := SplitWork(item.Phases, measured.Runs, now)
		if seconds == nil {
			work = nil
		}
		report.Items = append(report.Items, ReportItem{
			ID: item.ID, Agent: item.Agent, Archived: item.Archived, FirstInWorkAt: firstTransitionToInWork(item.Phases), PhaseSeconds: seconds, Work: work,
			Tokens: newTokens(item.Phases, tokens.Items[item.ID], tokens),
		})
	}
	return report
}

func firstInWork(phases []backlog.PhaseChange) (int, bool) {
	for i, change := range phases {
		if change.Phase == backlog.PhaseInWork {
			return i, true
		}
	}
	return 0, false
}

func firstTransitionToInWork(phases []backlog.PhaseChange) *string {
	i, found := firstInWork(phases)
	if !found || i == 0 || phases[i].At == "" {
		return nil
	}
	return &phases[i].At
}

func phaseSeconds(phases []backlog.PhaseChange, now time.Time) map[backlog.Phase]int64 {
	seconds := map[backlog.Phase]int64{}
	end := now
	for i := len(phases) - 1; i >= 0; i-- {
		start, err := time.Parse(time.RFC3339Nano, phases[i].At)
		if err != nil {
			return nil
		}
		start = start.UTC().Truncate(time.Second)
		seconds[phases[i].Phase] += max(0, int64(end.Sub(start)/time.Second))
		end = start
	}
	return seconds
}

func newTokens(phases []backlog.PhaseChange, item ItemTokens, reading TokenReading) *Tokens {
	if _, inWork := firstInWork(phases); !inWork && len(item.Sessions) == 0 {
		return nil
	}
	var total int64
	amounts := zeroTokenAmounts()
	read := false
	complete := len(item.Sessions) > 0 && !item.NamedBefore && !inWorkBefore(phases, reading.Since) &&
		!slices.ContainsFunc(reading.MissingStarts, func(start time.Time) bool { return workOpenAt(phases, start) }) &&
		(reading.UnlistedSince.IsZero() || !inWorkSince(phases, reading.UnlistedSince))
	unassigned := false
	for _, session := range item.Sessions {
		unassigned = unassigned || session.UsageError == UsageNoAssignment
		if len(session.Items) != 1 || session.Tokens == nil || session.UsageError != "" {
			complete = false
			continue
		}
		total += *session.Tokens
		amounts.add(session.Amounts)
		read = true
		complete = complete && session.AtRest
	}
	switch {
	case !read || unassigned:
		return &Tokens{Status: TokensUnknown}
	case !complete:
		return &Tokens{Status: TokensPartial}
	}
	return &Tokens{Status: TokensMeasured, Total: &total, TokenAmounts: amounts}
}

func workOpenAt(phases []backlog.PhaseChange, at time.Time) bool {
	worked, done := false, false
	for _, change := range phases {
		changed, err := time.Parse(time.RFC3339Nano, change.At)
		if err != nil {
			if change.Phase == backlog.PhaseInWork {
				return true
			}
			continue
		}
		if changed.After(at) {
			break
		}
		worked = worked || change.Phase == backlog.PhaseInWork
		done = change.Phase == backlog.PhaseDone
	}
	return worked && !done
}

func inWorkSince(phases []backlog.PhaseChange, since time.Time) bool {
	return workOpenAt(phases, since) || slices.ContainsFunc(phases, func(change backlog.PhaseChange) bool {
		at, err := time.Parse(time.RFC3339Nano, change.At)
		return change.Phase == backlog.PhaseInWork && (err != nil || !at.Before(since))
	})
}

func inWorkBefore(phases []backlog.PhaseChange, measuredSince time.Time) bool {
	for i, change := range phases {
		if change.Phase != backlog.PhaseInWork {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, change.At)
		if i == 0 || err != nil || at.Before(measuredSince) {
			return true
		}
	}
	return false
}
