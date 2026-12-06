package quota

import (
	"errors"
	"time"
)

// Guard statuses and refusal codes of CheckStart.
const (
	GuardOK      = "ok"
	GuardRefused = "refused"
	GuardUnknown = "unknown"

	CodeModelExhausted = "quota_model_exhausted"
	CodeSkewed         = "quota_skewed"
)

// minOtherRemaining is the percent the other provider must have left in every
// shared window before a skew refuses the chosen one.
const minOtherRemaining = 10

// Reading is what one provider's quota reader returned.
type Reading struct {
	Snapshot *Snapshot
	Err      error
}

// GuardProvider is one provider as the guard saw it. Unknown says why its
// quota could not be compared; otherwise RatePerDay is its lowest shared
// window rate, percent left per day until the reset, and RemainingPercent and
// ResetsAt are that window's.
type GuardProvider struct {
	Source           Source
	Unknown          string
	RatePerDay       float64
	RemainingPercent float64
	ResetsAt         string
	ObservedAt       string
}

// Guard is the outcome of CheckStart. Providers lists Codex, then Claude.
type Guard struct {
	Status    string
	Code      string
	Report    *Report
	Providers []GuardProvider
}

// CheckStart decides whether an agent of provider and model should start. It
// refuses a model reported used up, from the reports alone, and a provider
// whose rate is under a third of the other's while the other has at least
// 10 % left in every shared window. When either provider is unknown the
// providers are not compared.
func CheckStart(provider Source, model string, codex, claude Reading, reports []Report, now time.Time) Guard {
	guard := Guard{Status: GuardOK, Providers: []GuardProvider{guardProvider(SourceCodex, codex, now), guardProvider(SourceClaude, claude, now)}}
	for _, r := range reports {
		if r.Provider == provider && r.Model == model && r.ResetsAt.After(now) {
			guard.Status, guard.Code, guard.Report = GuardRefused, CodeModelExhausted, &r
			return guard
		}
	}
	chosen, other, otherReading := guard.Providers[0], guard.Providers[1], claude
	if provider == SourceClaude {
		chosen, other, otherReading = other, chosen, codex
	}
	if chosen.Unknown != "" || other.Unknown != "" {
		guard.Status = GuardUnknown
		return guard
	}
	for _, w := range otherReading.Snapshot.Windows {
		if w.Pool == "" && w.Remaining() < minOtherRemaining {
			return guard
		}
	}
	if 3*chosen.RatePerDay < other.RatePerDay {
		guard.Status, guard.Code = GuardRefused, CodeSkewed
	}
	return guard
}

func guardProvider(source Source, reading Reading, now time.Time) GuardProvider {
	p := GuardProvider{Source: source}
	switch {
	case errors.Is(reading.Err, ErrTimeout):
		p.Unknown = "timeout"
	case reading.Err != nil:
		p.Unknown = "failed"
	case reading.Snapshot == nil:
		p.Unknown = "missing"
	}
	if p.Unknown != "" {
		return p
	}
	p.ObservedAt = reading.Snapshot.ObservedAt.UTC().Format(time.RFC3339)
	if reading.Snapshot.Stale(now) {
		p.Unknown = "stale"
		return p
	}
	found := false
	for _, w := range reading.Snapshot.Windows {
		if w.Pool != "" {
			continue
		}
		if w.ResetsAt == nil {
			return GuardProvider{Source: source, Unknown: "resets_at_missing", ObservedAt: p.ObservedAt}
		}
		if w.ResetPending(now) {
			return GuardProvider{Source: source, Unknown: "reset_pending", ObservedAt: p.ObservedAt}
		}
		// A reset under an hour ahead counts as one hour.
		hours := max(w.ResetsAt.Sub(now).Hours(), 1)
		if rate := w.Remaining() * 24 / hours; !found || rate < p.RatePerDay {
			p.RatePerDay, p.RemainingPercent, p.ResetsAt = rate, w.Remaining(), w.ResetsAt.UTC().Format(time.RFC3339)
		}
		found = true
	}
	if !found {
		p.Unknown = "not_reported"
	}
	return p
}
