package quota

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Assessment contains one decision for each provider and model. It is computed
// without IO; Choose and CheckStart only consume this result.
type Assessment struct {
	Providers  []AssessedProvider `json:"providers"`
	Preference *Preference        `json:"preference"`
	policy     Policy
	exhausted  []Report
}

type AssessedProvider struct {
	GuardProvider
	Selectable bool            `json:"selectable"`
	Code       string          `json:"code,omitempty"`
	Reports    []Report        `json:"reports"`
	Models     []AssessedModel `json:"models"`
	Preferred  bool            `json:"preferred"`
	// Conserving says which shared window is under the policy's
	// conserve_below_percent; empty when none is.
	Conserving string `json:"conserving,omitempty"`
}

// AssessedModel's CapacityPerDay is the lower of its provider's capacity and
// its report's remaining percent per day until the report's reset. A part
// that is unknown is left out; without both it is omitted.
type AssessedModel struct {
	Model          string   `json:"model"`
	Selectable     bool     `json:"selectable"`
	Code           string   `json:"code,omitempty"`
	CapacityPerDay *float64 `json:"capacity_per_day,omitempty"`
}

func Assess(readings map[Source]Reading, reports []Report, preference *Preference, reserves []Reserve, policy Policy, now time.Time) Assessment {
	a := Assessment{policy: policy}
	if preference != nil && preference.Until.After(now) {
		p := *preference
		a.Preference = &p
	}
	sources := []Source{SourceCodex, SourceClaude}
	for _, source := range policy.ProviderOrder {
		if source != SourceCodex && source != SourceClaude {
			sources = append(sources, source)
		}
	}
	for _, source := range sources {
		p := AssessedProvider{GuardProvider: guardProvider(source, readings[source], now), Selectable: true, Reports: []Report{}, Models: []AssessedModel{}}
		applyCapacity(&p.GuardProvider, readings[source], reserves, now)
		p.Preferred = a.Preference != nil && a.Preference.Provider == source
		for _, r := range reports {
			if r.Provider != source || !r.ResetsAt.After(now) {
				continue
			}
			p.Reports = append(p.Reports, r)
			if r.Exhausted(policy.MinRemainingPercent) {
				a.exhausted = append(a.exhausted, r)
			}
		}
		if p.Unknown == UnknownNotInstalled {
			p.Selectable, p.Code = false, CodeProviderNotInstalled
		}
		p.Conserving = conservingWindow(source, readings[source], policy.ConserveBelowPercent, now)
		if p.Unknown == "" {
			for _, w := range readings[source].Snapshot.Windows {
				if w.Pool == "" && w.Remaining() <= policy.MinRemainingPercent {
					p.Selectable, p.Code = false, CodeFloor
					break
				}
			}
		}
		a.Providers = append(a.Providers, p)
	}
	// The shared Codex/Claude guard compares their least generous capacities. A
	// preference bypasses only skew, never the floor or an exhausted model.
	for i := 0; i < 2; i++ {
		p, other := &a.Providers[i], a.Providers[1-i]
		if !p.Selectable || p.Preferred || p.Unknown != "" || other.Unknown != "" || !a.hasSelectableModel(other.Source) {
			continue
		}
		enough := true
		for _, w := range readings[other.Source].Snapshot.Windows {
			if w.Pool == "" && w.Remaining() < minOtherRemaining {
				enough = false
			}
		}
		if enough && 3*p.CapacityPerDay < other.CapacityPerDay {
			p.Selectable, p.Code = false, CodeSkewed
		}
	}
	for i := range a.Providers {
		p := &a.Providers[i]
		// Level lists are ordered at selection time; this is the union for display.
		seen := map[string]bool{}
		levels := make([]string, 0, len(policy.Providers[p.Source]))
		for level := range policy.Providers[p.Source] {
			levels = append(levels, level)
		}
		sort.Strings(levels)
		for _, level := range levels {
			for _, m := range policy.Providers[p.Source][level] {
				if seen[m.Model] {
					continue
				}
				seen[m.Model] = true
				code, _ := a.refusal(p.Source, m.Model)
				p.Models = append(p.Models, AssessedModel{Model: m.Model, Selectable: code == "", Code: code, CapacityPerDay: calculateModelCapacity(*p, m.Model, now)})
			}
		}
	}
	return a
}

func (a Assessment) refusal(source Source, model string) (string, *Report) {
	for _, r := range a.exhausted {
		if r.Provider == source && r.Model == model {
			return CodeModelExhausted, &r
		}
	}
	for _, p := range a.Providers {
		if p.Source == source {
			return p.Code, nil
		}
	}
	return "", nil
}

// forReview is the assessment as a review by source sees it: skew does not
// refuse it.
func (a Assessment) forReview(source Source) Assessment {
	a.Providers = slices.Clone(a.Providers)
	for i := range a.Providers {
		if p := &a.Providers[i]; p.Source == source && p.Code == CodeSkewed {
			p.Selectable, p.Code = true, ""
		}
	}
	return a
}

// conservingWindow names the tightest shared window of a fresh snapshot with a
// reset ahead when it has less than percent left. Another shared window with
// a missing or passed reset does not hide it, though it makes the provider
// unknown to the guard.
func conservingWindow(source Source, reading Reading, percent float64, now time.Time) string {
	if reading.Err != nil || reading.Snapshot == nil || reading.Snapshot.Stale(now) {
		return ""
	}
	var tightest *Window
	for _, w := range reading.Snapshot.Windows {
		if w.Pool != "" || w.ResetsAt == nil || w.ResetPending(now) {
			continue
		}
		if tightest == nil || w.Remaining() < tightest.Remaining() {
			tightest = &w
		}
	}
	if tightest == nil || tightest.Remaining() >= percent {
		return ""
	}
	return fmt.Sprintf("%s %s %g%% left, below %g%%", source, strings.ToLower(tightest.ID.Label()), tightest.Remaining(), percent)
}

// conserving is the Conserving of source.
func (a Assessment) conserving(source Source) string {
	for _, p := range a.Providers {
		if p.Source == source {
			return p.Conserving
		}
	}
	return ""
}

// modelCapacity returns the assessed capacity of a policy model, or nil when
// it has no number.
func (a Assessment) modelCapacity(source Source, model string) *float64 {
	for _, p := range a.Providers {
		if p.Source != source {
			continue
		}
		for _, m := range p.Models {
			if m.Model == model {
				return m.CapacityPerDay
			}
		}
	}
	return nil
}

// hasSelectableModel includes all level lists: skew must have an alternative
// that is above the floor and has at least one model not reported exhausted.
func (a Assessment) hasSelectableModel(source Source) bool {
	for _, models := range a.policy.Providers[source] {
		for _, model := range models {
			if code, _ := a.refusal(source, model.Model); code == "" {
				return true
			}
		}
	}
	return false
}
