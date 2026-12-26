package quota

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestCapacityCountsOnlyOneSoonExpiringWeeklyRefill(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expires time.Duration
		want    float64
		counted bool
	}{
		{"expired", 0, 10, false},
		{"too far away", 12*day + time.Second, 10, false},
		{"next window boundary", 12 * day, 30, true},
		{"at reset", 5 * day, 30, true},
		{"before reset capped", day, 25, true},
		{"before reset uncapped", 4 * day, 30, true},
		{"never below raw", time.Second, 20.000046296403466, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reserves := []Reserve{{ID: "first", Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: guardNow.Add(tc.expires)}, {ID: "saved", Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: guardNow.Add(30 * day)}}
			a := Assess(map[Source]Reading{SourceCodex: shared(SourceCodex, window(50, 5*day))}, nil, nil, reserves, DefaultPolicy(), guardNow)
			p := a.Providers[0]
			if math.Abs(p.CapacityPerDay-tc.want) > 0.000001 || p.RatePerDay != 10 || (p.CountedReserve != nil) != tc.counted {
				t.Fatalf("provider %+v", p)
			}
			if tc.counted && (p.RefillPercent != 100 || p.CountedReserve.ID != "first") {
				t.Fatalf("refill %+v", p)
			}
		})
	}
}

func TestCapacityOwnerExampleChoosesCodexAndClaudeReview(t *testing.T) {
	now := time.Date(2026, 12, 6, 21, 0, 0, 0, time.UTC)
	at := func(s string) time.Time {
		v, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	reading := func(source Source, rem float64, reset time.Time) Reading {
		return Reading{Snapshot: &Snapshot{Source: source, ObservedAt: now, Windows: []Window{{ID: Weekly, UsedPercent: 100 - rem, ResetsAt: &reset}}}}
	}
	reserves := []Reserve{
		{ID: "claude-week", Provider: SourceClaude, Kind: ReserveWeekly, ExpiresAt: at("2026-12-10T22:00:00Z")},
		{ID: "codex-later", Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: at("2026-12-26T06:08:00Z")},
		{ID: "codex-first", Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: at("2026-12-12T22:36:00Z")},
		{ID: "fable", Provider: SourceClaude, Kind: ReserveModel, Model: "claude-fable-5-2", ExpiresAt: at("2027-03-09T07:59:00Z")},
	}
	readings := map[Source]Reading{SourceCodex: reading(SourceCodex, 10, now.Add(82*time.Hour)), SourceClaude: reading(SourceClaude, 90, at("2026-12-13T16:00:00Z"))}
	a := Assess(readings, nil, nil, reserves, DefaultPolicy(), now)
	for i, want := range []string{"32.2", "28.0"} {
		if got := fmt.Sprintf("%.1f", a.Providers[i].CapacityPerDay); got != want {
			t.Fatalf("capacity %s want %s", got, want)
		}
	}
	for _, work := range append([]string{"review"}, Levels...) {
		level, author, authorModel, want := work, Source(""), "", SourceCodex
		if work == "review" {
			level, author, authorModel, want = LevelExpert, SourceCodex, "gpt-6.2-astra", SourceClaude
		}
		c, err := Choose(a, level, author, authorModel)
		if err != nil || c.Provider != want {
			t.Fatalf("%s: %+v %v", work, c, err)
		}
		if g := CheckStart(a, c.Provider, c.Model, false); g.Status != GuardOK {
			t.Fatalf("choice refused %+v", g)
		}
	}
}

func TestCapacityPreservesActualFloorAndModelExhaustion(t *testing.T) {
	reserves := []Reserve{{ID: "full", Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: guardNow.Add(2 * day)}, {ID: "model", Provider: SourceClaude, Kind: ReserveModel, Model: "claude-fable-5-2", ExpiresAt: guardNow.Add(2 * day)}}
	for _, remaining := range []float64{0, 1, 2, 10} {
		reports := []Report{{ReportedAt: guardNow, Provider: SourceClaude, Model: "claude-fable-5-2", ResetsAt: guardNow.Add(day)}}
		a := Assess(map[Source]Reading{SourceCodex: shared(SourceCodex, window(remaining, day)), SourceClaude: shared(SourceClaude, window(50, day))}, reports, nil, reserves, DefaultPolicy(), guardNow)
		if g := CheckStart(a, SourceCodex, "gpt-6.2-astra", false); (g.Code == CodeFloor) != (remaining <= 1) {
			t.Fatalf("floor %+v", g)
		}
		if g := CheckStart(a, SourceClaude, "claude-fable-5-2", false); g.Code != CodeModelExhausted {
			t.Fatalf("model %+v", g)
		}
		if a.Providers[1].CapacityPerDay != 50 || a.Providers[1].RefillPercent != 0 {
			t.Fatalf("model refill counted %+v", a.Providers[1])
		}
		if c, err := Choose(a, LevelExpert, "", ""); err != nil || CheckStart(a, c.Provider, c.Model, false).Status == GuardRefused {
			t.Fatalf("choice %+v %v", c, err)
		}
	}
}

func TestCapacityKeepsFiveHourRawAndUnknownQuotaUnknown(t *testing.T) {
	r := []Reserve{{ID: "full", Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: guardNow.Add(day)}}
	short := window(2, 5*time.Hour)
	short.ID = FiveHour
	a := Assess(map[Source]Reading{SourceCodex: shared(SourceCodex, window(10, day), short)}, nil, nil, r, DefaultPolicy(), guardNow)
	if p := a.Providers[0]; p.CapacityPerDay != 9.6 || p.RatePerDay != 9.6 {
		t.Fatalf("five hour %+v", p)
	}
	short = window(50, 30*time.Minute)
	a = Assess(map[Source]Reading{SourceCodex: shared(SourceCodex, short)}, nil, nil, r, DefaultPolicy(), guardNow)
	if p := a.Providers[0]; p.CapacityPerDay != 3600 {
		t.Fatalf("hour floor %+v", p)
	}
	for _, reading := range []Reading{{}, {Err: ErrTimeout}, shared(SourceCodex, window(10, -time.Second))} {
		a = Assess(map[Source]Reading{SourceCodex: reading}, nil, nil, r, DefaultPolicy(), guardNow)
		if p := a.Providers[0]; p.Unknown == "" || p.CapacityPerDay != 0 || p.CountedReserve != nil {
			t.Fatalf("unknown %+v", p)
		}
	}
}

func TestCapacityPerModelIsTheLowerOfProviderAndReport(t *testing.T) {
	fable := "claude-fable-5-2"
	for _, tc := range []struct {
		name    string
		claude  Reading
		reports []Report
		want    map[string]float64 // models without an entry have no number
	}{
		{"provider only", shared(SourceClaude, window(50, 2*day)), nil, map[string]float64{fable: 25, "claude-opus-5-5": 25}},
		{"report lower", shared(SourceClaude, window(50, 2*day)), []Report{reported(SourceClaude, fable, 10, 4*day)}, map[string]float64{fable: 2.5, "claude-opus-5-5": 25}},
		{"report higher", shared(SourceClaude, window(50, 2*day)), []Report{reported(SourceClaude, fable, 90, 2*day)}, map[string]float64{fable: 25, "claude-opus-5-5": 25}},
		{"report hour floor", shared(SourceClaude, window(90, 2*day)), []Report{reported(SourceClaude, fable, 1.5, 30*time.Minute)}, map[string]float64{fable: 1.5 * 24, "claude-opus-5-5": 45}},
		{"report without remaining", shared(SourceClaude, window(50, 2*day)), []Report{{ReportedAt: guardNow, Provider: SourceClaude, Model: fable, ResetsAt: guardNow.Add(day)}}, map[string]float64{fable: 0, "claude-opus-5-5": 25}},
		{"unknown provider", Reading{}, []Report{reported(SourceClaude, fable, 10, 4*day)}, map[string]float64{fable: 2.5}},
		{"passed reset", Reading{}, []Report{reported(SourceClaude, fable, 10, 0)}, map[string]float64{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Assess(map[Source]Reading{SourceClaude: tc.claude}, tc.reports, nil, nil, DefaultPolicy(), guardNow)
			models := a.Providers[1].Models
			if len(models) != 3 {
				t.Fatalf("models %+v", models)
			}
			for _, m := range models {
				want, ok := tc.want[m.Model]
				if m.Model == "claude-sonnet-5-5" {
					// Without a report of its own, Sonnet has the provider's capacity like Opus.
					want, ok = tc.want["claude-opus-5-5"]
				}
				if (m.CapacityPerDay != nil) != ok || (ok && math.Abs(*m.CapacityPerDay-want) > 0.000001) {
					t.Fatalf("model %s capacity %v want %v (%v)", m.Model, m.CapacityPerDay, want, ok)
				}
			}
		})
	}
}

func TestCapacityPerModelIsOmittedFromJSONWithoutANumber(t *testing.T) {
	a := Assess(nil, []Report{reported(SourceClaude, "claude-fable-5-2", 10, 4*day)}, nil, nil, DefaultPolicy(), guardNow)
	c, err := Choose(a, LevelExpert, "", "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Kind          string `json:"kind"`
		SchemaVersion int    `json:"schema_version"`
		Providers     []struct {
			Source Source                       `json:"source"`
			Models []map[string]json.RawMessage `json:"models"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Kind != "PlyAgentChoice@2" || out.SchemaVersion != 2 {
		t.Fatalf("choice %s %v", data, err)
	}
	for _, p := range out.Providers {
		for _, m := range p.Models {
			_, has := m["capacity_per_day"]
			if want := string(m["model"]) == `"claude-fable-5-2"`; has != want || (has && string(m["capacity_per_day"]) != "2.5") {
				t.Fatalf("%s model %v in %s", p.Source, m, data)
			}
		}
	}
	if !strings.Contains(string(data), `"capacity_per_day":2.5`) {
		t.Fatalf("missing model capacity %s", data)
	}
}
