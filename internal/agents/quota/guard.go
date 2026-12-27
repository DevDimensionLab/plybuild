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
	CodeFloor          = "quota_floor"
	// CodeProviderNotInstalled refuses to choose a provider whose CLI is not
	// found; an explicit start of it is not refused.
	CodeProviderNotInstalled = "provider_not_installed"

	// UnknownNotInstalled is the Unknown of a provider whose CLI is not found.
	UnknownNotInstalled = "not_installed"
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
// ResetsAt are that window's. CapacityRemainingPercent and CapacityResetsAt
// describe the limiting capacity window, which can differ after a refill.
type GuardProvider struct {
	CapacityRemainingPercent float64  `json:"capacity_remaining_percent"`
	CapacityResetsAt         string   `json:"capacity_resets_at,omitempty"`
	CapacityPerDay           float64  `json:"capacity_per_day"`
	RefillPercent            float64  `json:"refill_percent"`
	CountedReserve           *Reserve `json:"counted_reserve,omitempty"`
	Source                   Source   `json:"source"`
	Unknown                  string   `json:"unknown,omitempty"`
	RatePerDay               float64  `json:"rate_per_day"`
	RemainingPercent         float64  `json:"remaining_percent"`
	ResetsAt                 string   `json:"resets_at,omitempty"`
	ObservedAt               string   `json:"observed_at,omitempty"`
}

// Guard is the outcome of CheckStart. Providers lists Codex, then Claude.
type Guard struct {
	Status      string
	Code        string
	Report      *Report
	FloorWindow *Window
	Providers   []GuardProvider
}

// CheckStart uses the same assessed eligibility as Choose, including models
// outside the policy lists (Goals retain their explicit executor). A review
// start passes skew, which saves quota for reviews.
func CheckStart(a Assessment, provider Source, model string, review bool) Guard {
	if review {
		a = a.forReview(provider)
	}
	g := Guard{Status: GuardOK}
	for _, p := range a.Providers {
		g.Providers = append(g.Providers, p.GuardProvider)
	}
	code, report := a.refusal(provider, model)
	if code != "" && code != CodeProviderNotInstalled {
		g.Status, g.Code, g.Report = GuardRefused, code, report
		if code == CodeFloor {
			for _, p := range a.Providers {
				if p.Source == provider {
					g.FloorWindow = p.floorWindow
					break
				}
			}
		}
		return g
	}
	for _, p := range a.Providers {
		if (p.Source == SourceCodex || p.Source == SourceClaude || p.Source == provider) && p.Unknown != "" && p.Unknown != UnknownNotInstalled {
			g.Status = GuardUnknown
		}
	}
	return g
}

func guardProvider(source Source, reading Reading, now time.Time) GuardProvider {
	p := GuardProvider{Source: source}
	switch {
	case errors.Is(reading.Err, ErrTimeout):
		p.Unknown = "timeout"
	case errors.Is(reading.Err, ErrCLINotFound):
		p.Unknown = UnknownNotInstalled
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
