package quota

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

var guardNow = time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC)

// shared is a snapshot of one provider, observed now, with one shared window
// per pair of remaining percent and time to its reset.
func shared(source Source, windows ...Window) Reading {
	return Reading{Snapshot: &Snapshot{Source: source, ObservedAt: guardNow, Windows: windows}}
}

func window(remaining float64, resets time.Duration) Window {
	at := guardNow.Add(resets)
	return Window{ID: Weekly, UsedPercent: 100 - remaining, ResetsAt: &at}
}

const day = 24 * time.Hour

func guard(t *testing.T, provider Source, codex, claude Reading, reports ...Report) Guard {
	t.Helper()
	return CheckStart(Assess(map[Source]Reading{SourceCodex: codex, SourceClaude: claude}, reports, nil, nil, DefaultPolicy(), guardNow), provider, "the-model", false)
}

func TestGuardRefusesAModelReportedUsedUp(t *testing.T) {
	report := Report{Provider: SourceClaude, Model: "the-model", ReportedAt: guardNow, ResetsAt: guardNow.Add(time.Hour)}
	failed := Reading{Err: errors.New("no read")}
	// The rule needs only the report, also when both reads fail.
	for _, readings := range [][2]Reading{{failed, failed}, {shared(SourceCodex, window(50, day)), shared(SourceClaude, window(50, day))}} {
		g := guard(t, SourceClaude, readings[0], readings[1], report)
		if g.Status != GuardRefused || g.Code != CodeModelExhausted || g.Report == nil || *g.Report != report {
			t.Fatalf("reported model admitted: %+v", g)
		}
	}
	for name, other := range map[string]Report{
		"other provider": {Provider: SourceCodex, Model: "the-model", ResetsAt: guardNow.Add(time.Hour)},
		"other model":    {Provider: SourceClaude, Model: "the-model-2", ResetsAt: guardNow.Add(time.Hour)},
		"other case":     {Provider: SourceClaude, Model: "The-Model", ResetsAt: guardNow.Add(time.Hour)},
		"expired":        {Provider: SourceClaude, Model: "the-model", ResetsAt: guardNow},
	} {
		if g := guard(t, SourceClaude, shared(SourceCodex, window(50, day)), shared(SourceClaude, window(50, day)), other); g.Status != GuardOK || g.Code != "" || g.Report != nil {
			t.Fatalf("%s refused: %+v", name, g)
		}
	}
}

func TestGuardRefusesAProviderWithLessThanAThirdOfTheOthersRate(t *testing.T) {
	cases := []struct {
		name          string
		chosen, other []Window
		refused       bool
	}{
		// 10 %/day against 30 %/day is exactly a third.
		{"exactly a third", []Window{window(10, day)}, []Window{window(30, day)}, false},
		{"under a third", []Window{window(9, day)}, []Window{window(30, day)}, true},
		{"same rate", []Window{window(30, day)}, []Window{window(30, day)}, false},
		{"chosen is the better one", []Window{window(90, day)}, []Window{window(10, day)}, false},
		// The other's 5-hour window has exactly 10 % left: it counts.
		{"other at 10 percent", []Window{window(10, day)}, []Window{window(10, time.Hour), window(80, day)}, true},
		{"other under 10 percent", []Window{window(10, day)}, []Window{window(9, time.Hour), window(80, day)}, false},
		// The provider's rate is its lowest window rate, not the window with
		// the lowest percent: 40 % over 8 days is 5 %/day.
		{"lowest rate decides", []Window{window(20, day), window(40, 8*day)}, []Window{window(30, day)}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := guard(t, SourceClaude, shared(SourceCodex, c.other...), shared(SourceClaude, c.chosen...))
			if c.refused != (g.Status == GuardRefused) || c.refused != (g.Code == CodeSkewed) || !c.refused && g.Status != GuardOK {
				t.Fatalf("guard %+v, want refused %v", g, c.refused)
			}
			// The same readings the other way round never refuse Codex here.
			if g := guard(t, SourceCodex, shared(SourceCodex, c.other...), shared(SourceClaude, c.chosen...)); g.Code == CodeSkewed && c.refused {
				t.Fatalf("the better provider refused: %+v", g)
			}
		})
	}
}

func TestGuardReportsRateRemainingResetAndObservationOfEachProvider(t *testing.T) {
	codex := shared(SourceCodex, window(30, day))
	claude := shared(SourceClaude, window(20, day), window(40, 8*day))
	claude.Snapshot.ObservedAt = guardNow.Add(-50 * time.Minute)
	g := guard(t, SourceClaude, codex, claude)
	if len(g.Providers) != 2 {
		t.Fatalf("providers %+v", g.Providers)
	}
	want := []GuardProvider{
		{Source: SourceCodex, RatePerDay: 30, CapacityPerDay: 30, CapacityRemainingPercent: 30, CapacityResetsAt: "2026-12-07T14:00:00Z", RemainingPercent: 30, ResetsAt: "2026-12-07T14:00:00Z", ObservedAt: "2026-12-06T14:00:00Z"},
		{Source: SourceClaude, RatePerDay: 5, CapacityPerDay: 5, CapacityRemainingPercent: 40, CapacityResetsAt: "2026-12-14T14:00:00Z", RemainingPercent: 40, ResetsAt: "2026-12-14T14:00:00Z", ObservedAt: "2026-12-06T13:10:00Z"},
	}
	for i := range want {
		if g.Providers[i] != want[i] {
			t.Fatalf("provider %d: %+v, want %+v", i, g.Providers[i], want[i])
		}
	}
}

func TestGuardCountsAResetWithinTheHourAsOneHour(t *testing.T) {
	g := guard(t, SourceClaude, shared(SourceCodex, window(50, day)), shared(SourceClaude, window(50, 30*time.Minute)))
	if got := g.Providers[1].RatePerDay; got != 1200 {
		t.Fatalf("rate of 50 %% with 30 minutes left = %v, want 1200 (one hour)", got)
	}
	g = guard(t, SourceClaude, shared(SourceCodex, window(50, day)), shared(SourceClaude, window(50, time.Hour)))
	if got := g.Providers[1].RatePerDay; got != 1200 {
		t.Fatalf("rate of 50 %% with one hour left = %v, want 1200", got)
	}
}

func TestGuardIgnoresModelPools(t *testing.T) {
	pool := func(remaining float64, resets time.Duration) Window {
		w := window(remaining, resets)
		w.Pool = "spark"
		return w
	}
	// A used-up pool of the chosen provider does not lower its rate.
	if g := guard(t, SourceClaude, shared(SourceCodex, window(30, day)), shared(SourceClaude, window(30, day), pool(0, day))); g.Status != GuardOK {
		t.Fatalf("pool counted for the chosen provider: %+v", g)
	}
	// A pool of the other provider below 10 % does not excuse the skew, and
	// a pool without reset does not make it unknown.
	other := shared(SourceCodex, window(30, day), pool(1, day), Window{ID: Weekly, Pool: "spark"})
	if g := guard(t, SourceClaude, other, shared(SourceClaude, window(9, day))); g.Code != CodeSkewed {
		t.Fatalf("pool counted for the other provider: %+v", g)
	}
}

func TestGuardRegardsAProviderItCannotReadAsUnknownNotAsSkewed(t *testing.T) {
	stale := shared(SourceCodex, window(30, day))
	stale.Snapshot.ObservedAt = guardNow.Add(-StaleAfterCodex - time.Second)
	pending := guardNow.Add(-time.Minute)
	unknown := map[string]Reading{
		"missing":           {},
		"failed":            {Err: errors.New("no read")},
		"timeout":           {Err: ErrTimeout},
		"stale":             stale,
		"reset_pending":     shared(SourceCodex, window(30, day), Window{ID: FiveHour, UsedPercent: 100, ResetsAt: &pending}),
		"resets_at_missing": shared(SourceCodex, window(30, day), Window{ID: FiveHour, UsedPercent: 10}),
		"not_reported":      shared(SourceCodex, Window{ID: Weekly, Pool: "spark", UsedPercent: 10}),
	}
	low := shared(SourceClaude, window(2, day))
	for reason, codex := range unknown {
		t.Run(reason, func(t *testing.T) {
			// Without the unknown reading Claude would be refused.
			g := guard(t, SourceClaude, codex, low)
			if g.Status != GuardUnknown || g.Code != "" || g.Providers[0].Unknown != reason || g.Providers[1].Unknown != "" {
				t.Fatalf("other provider unknown: %+v", g)
			}
			// The chosen provider unknown gives the same.
			low := low
			low.Snapshot = &Snapshot{Source: SourceCodex, ObservedAt: guardNow, Windows: low.Snapshot.Windows}
			if g := guard(t, SourceClaude, low, Reading{Snapshot: codexAsClaude(codex.Snapshot), Err: codex.Err}); g.Status != GuardUnknown || g.Code != "" {
				t.Fatalf("chosen provider unknown: %+v", g)
			}
		})
	}
}

// codexAsClaude keeps a Codex snapshot as stale for Claude: the Claude limit
// is an hour, so the observation is moved back by that hour.
func codexAsClaude(s *Snapshot) *Snapshot {
	if s == nil {
		return nil
	}
	moved := *s
	moved.Source = SourceClaude
	if !s.ObservedAt.Equal(guardNow) {
		moved.ObservedAt = guardNow.Add(-StaleAfterClaude - time.Second)
	}
	return &moved
}

func TestGuardRefusesTheFloorEvenWhenTheOtherProviderIsUnknown(t *testing.T) {
	g := guard(t, SourceCodex, shared(SourceCodex, window(1, day)), Reading{})
	if g.Status != GuardRefused || g.Code != "quota_floor" {
		t.Fatalf("floor admitted: %+v", g)
	}
}

func TestAssessFloorUsesEverySharedWindowAndCustomPolicyThreshold(t *testing.T) {
	policy := DefaultPolicy()
	policy.MinRemainingPercent = 4
	for _, remaining := range []float64{0, 4, 5} {
		// The low-percent window has a higher rate than the weekly window.
		readings := map[Source]Reading{SourceCodex: shared(SourceCodex, window(remaining, time.Hour), window(90, 7*day))}
		a := Assess(readings, nil, preference(SourceCodex), nil, policy, guardNow)
		g := CheckStart(a, SourceCodex, "gpt-6.2-astra", false)
		if (g.Code == CodeFloor) != (remaining <= 4) {
			t.Fatalf("remaining %g: %+v", remaining, g)
		}
		report := Report{ReportedAt: guardNow, Provider: SourceCodex, Model: "gpt-6.2-astra", RemainingPercent: &remaining, ResetsAt: guardNow.Add(day)}
		g = CheckStart(Assess(nil, []Report{report}, nil, nil, policy, guardNow), SourceCodex, report.Model, false)
		if (g.Code == CodeModelExhausted) != (remaining <= 4) {
			t.Fatalf("reported %g: %+v", remaining, g)
		}
	}
}

func TestAssessSkewRequiresAnAvailableAlternativeProvider(t *testing.T) {
	for _, chosen := range []Source{SourceCodex, SourceClaude} {
		other := SourceClaude
		if chosen == SourceClaude {
			other = SourceCodex
		}
		for _, unavailable := range []string{"all models exhausted", "below custom floor", "no models", "provider omitted"} {
			t.Run(string(chosen)+"/"+unavailable, func(t *testing.T) {
				policy := DefaultPolicy()
				readings := map[Source]Reading{chosen: shared(chosen, window(5, day)), other: shared(other, window(90, day))}
				var reports []Report
				switch unavailable {
				case "all models exhausted":
					for _, models := range policy.Providers[other] {
						for _, m := range models {
							reports = append(reports, Report{ReportedAt: guardNow, Provider: other, Model: m.Model, ResetsAt: guardNow.Add(day)})
						}
					}
				case "below custom floor":
					policy.MinRemainingPercent = 20
					readings[chosen] = shared(chosen, window(40, 20*day))
					readings[other] = shared(other, window(15, day))
				case "no models":
					policy.Providers[other] = map[string][]ModelChoice{}
				case "provider omitted":
					delete(policy.Providers, other)
				}
				a := Assess(readings, reports, nil, nil, policy, guardNow)
				model := policy.Providers[chosen][LevelStandard][0].Model
				if g := CheckStart(a, chosen, model, false); g.Status == GuardRefused {
					t.Fatalf("no available alternative, but guard refused: %+v", g)
				}
				c, err := Choose(a, LevelStandard, "", "")
				if err != nil || c.Provider != chosen {
					t.Fatalf("only available provider not chosen: %+v %v", c, err)
				}
			})
		}
	}
}

func TestAssessSkewStillCountsOneAvailableAlternativeModel(t *testing.T) {
	policy := DefaultPolicy()
	readings := map[Source]Reading{SourceCodex: shared(SourceCodex, window(5, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	for _, expires := range []time.Time{guardNow, guardNow.Add(day)} {
		reports := []Report{{ReportedAt: guardNow, Provider: SourceClaude, Model: "claude-fable-5-2", ResetsAt: expires}}
		a := Assess(readings, reports, nil, nil, policy, guardNow)
		if g := CheckStart(a, SourceCodex, "gpt-6.2-astra", false); g.Code != CodeSkewed {
			t.Fatalf("available alternative ignored: %+v", g)
		}
	}
}

func TestAProviderWithoutItsCLIIsNotInstalledAndCannotBeChosen(t *testing.T) {
	claude := shared(SourceClaude, window(50, day))
	for _, missing := range []error{ErrCLINotFound, fmt.Errorf("lookup: %w", ErrCLINotFound)} {
		a := Assess(map[Source]Reading{SourceCodex: {Err: missing}, SourceClaude: claude}, nil, nil, nil, DefaultPolicy(), guardNow)
		codex := a.Providers[0]
		if codex.Source != SourceCodex || codex.Unknown != UnknownNotInstalled || codex.Selectable || codex.Code != CodeProviderNotInstalled || len(codex.Models) == 0 {
			t.Fatalf("codex %+v", codex)
		}
		for _, m := range codex.Models {
			if m.Selectable || m.Code != CodeProviderNotInstalled {
				t.Fatalf("model %+v", m)
			}
		}
		// Its quota is not unknown to a start: Claude starts without a warning.
		if g := CheckStart(a, SourceClaude, "claude-opus-5-5", false); g.Status != GuardOK || g.Code != "" {
			t.Fatalf("claude start %+v", g)
		}
		// An explicit Codex start is not stopped.
		if g := CheckStart(a, SourceCodex, "gpt-6.2-sol", false); g.Status != GuardOK || g.Code != "" {
			t.Fatalf("codex start %+v", g)
		}
	}
	// An installed Codex whose read fails stays unknown and selectable.
	a := Assess(map[Source]Reading{SourceCodex: {Err: errors.New("no read")}, SourceClaude: claude}, nil, nil, nil, DefaultPolicy(), guardNow)
	if codex := a.Providers[0]; codex.Unknown != "failed" || !codex.Selectable || codex.Code != "" {
		t.Fatalf("failed codex %+v", codex)
	}
	if g := CheckStart(a, SourceClaude, "claude-opus-5-5", false); g.Status != GuardUnknown {
		t.Fatalf("failed codex start %+v", g)
	}
}

func TestAssessDropsAgentReportsFromBeforeARenewedWeeklyWindow(t *testing.T) {
	// A weekly window that resets in six days started a day ago.
	renewed := window(90, 6*day)
	started := guardNow.Add(-day)
	stale := shared(SourceCodex, renewed)
	stale.Snapshot.ObservedAt = guardNow.Add(-StaleAfterCodex - time.Second)
	fiveHour := renewed
	fiveHour.ID = FiveHour
	pool := renewed
	pool.Pool = "spark"
	cases := []struct {
		name     string
		reading  Reading
		reported time.Time
		measured bool
		holds    bool
	}{
		{name: "reported before the window started", reading: shared(SourceCodex, renewed), reported: started.Add(-time.Minute)},
		{name: "reported when the window started", reading: shared(SourceCodex, renewed), reported: started, holds: true},
		{name: "reported after the window started", reading: shared(SourceCodex, renewed), reported: started.Add(time.Minute), holds: true},
		{name: "measured before the window started", reading: shared(SourceCodex, renewed), reported: started.Add(-time.Minute), measured: true, holds: true},
		{name: "stale snapshot", reading: stale, reported: started.Add(-time.Minute), holds: true},
		{name: "reading failed", reading: Reading{Err: ErrTimeout}, reported: started.Add(-time.Minute), holds: true},
		{name: "weekly reset unknown", reading: shared(SourceCodex, Window{ID: Weekly, UsedPercent: 10}), reported: started.Add(-time.Minute), holds: true},
		{name: "only a renewed five-hour window", reading: shared(SourceCodex, fiveHour), reported: started.Add(-time.Minute), holds: true},
		{name: "only a renewed model pool", reading: shared(SourceCodex, window(90, 3*day), pool), reported: started.Add(-time.Minute), holds: true},
		{name: "weekly window not started yet", reading: shared(SourceCodex, window(90, 7*day+time.Minute)), reported: guardNow.Add(-time.Minute), holds: true},
		{name: "reported before the reached start of two weekly windows", reading: shared(SourceCodex, window(90, 7*day+time.Minute), renewed), reported: started.Add(-time.Minute)},
		{name: "reported after the reached start of two weekly windows", reading: shared(SourceCodex, window(90, 7*day+time.Minute), renewed), reported: started.Add(time.Minute), holds: true},
		{name: "stored without reported_at", reading: shared(SourceCodex, renewed), holds: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, source := range []Source{SourceCodex, SourceClaude} {
				reading := c.reading
				if reading.Snapshot != nil {
					s := *reading.Snapshot
					s.Source = source
					if source == SourceClaude && c.name == "stale snapshot" {
						s.ObservedAt = guardNow.Add(-StaleAfterClaude - time.Second)
					}
					reading.Snapshot = &s
				}
				report := Report{Provider: source, Model: "the-model", ReportedAt: c.reported, ResetsAt: guardNow.Add(time.Hour), Measured: c.measured}
				readings := map[Source]Reading{SourceCodex: shared(SourceCodex, window(90, 3*day)), SourceClaude: shared(SourceClaude, window(90, 3*day))}
				readings[source] = reading
				a := Assess(readings, []Report{report}, nil, nil, DefaultPolicy(), guardNow)
				var held []Report
				for _, p := range a.Providers {
					if p.Source == source {
						held = p.Reports
					}
				}
				g := CheckStart(a, source, "the-model", false)
				if c.holds != (len(held) == 1) || c.holds != (g.Code == CodeModelExhausted) {
					t.Fatalf("%s: reports %+v, guard %+v", source, held, g)
				}
			}
		})
	}
}
