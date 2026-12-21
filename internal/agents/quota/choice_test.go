package quota

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func preference(provider Source) *Preference {
	return &Preference{Kind: PreferenceKind, Provider: provider, Until: guardNow.Add(day), Reason: "owner", SetAt: guardNow}
}

func TestChooseSourcesAndReview(t *testing.T) {
	report := Report{Provider: SourceClaude, Model: "claude-fable-5-2", ResetsAt: guardNow.Add(day)}
	expired := preference(SourceCodex)
	expired.Until = guardNow
	cases := []struct {
		name, level         string
		codex, claude       Reading
		pref                *Preference
		reports             []Report
		author              Source
		authorModel         string
		provider            Source
		model, effort, code string
	}{
		{name: "highest rate", level: LevelStandard, codex: shared(SourceCodex, window(40, day)), claude: shared(SourceClaude, window(60, day)), provider: SourceClaude, model: "claude-opus-5-5", effort: "medium"},
		{name: "expert", level: LevelExpert, provider: SourceClaude, model: "claude-fable-5-2", effort: "high"},
		{name: "light", level: LevelLight, provider: SourceClaude, model: "claude-sonnet-5-5", effort: "low"},
		{name: "light codex", level: LevelLight, claude: shared(SourceClaude, window(0, day)), provider: SourceCodex, model: "gpt-6.2-sol", effort: "low"},
		{name: "expert codex", level: LevelExpert, claude: shared(SourceClaude, window(0, day)), provider: SourceCodex, model: "gpt-6.2-astra", effort: "high"},
		{name: "preference beats skew", level: LevelStandard, codex: shared(SourceCodex, window(5, day)), claude: shared(SourceClaude, window(90, day)), pref: preference(SourceCodex), provider: SourceCodex, model: "gpt-6.2-sol", effort: "medium"},
		{name: "preference cannot beat floor", level: LevelStandard, codex: shared(SourceCodex, window(1, day)), claude: shared(SourceClaude, window(90, day)), pref: preference(SourceCodex), provider: SourceClaude, model: "claude-opus-5-5", effort: "medium"},
		{name: "expired preference", level: LevelStandard, pref: expired, provider: SourceClaude, model: "claude-opus-5-5", effort: "medium"},
		{name: "unknown with preference", level: LevelStandard, pref: preference(SourceCodex), provider: SourceCodex, model: "gpt-6.2-sol", effort: "medium"},
		{name: "first available model", level: LevelExpert, reports: []Report{report}, provider: SourceClaude, model: "claude-opus-5-5", effort: "high"},
		{name: "review other provider despite preference", level: LevelExpert, pref: preference(SourceClaude), author: SourceClaude, authorModel: "claude-fable-5-2", provider: SourceCodex, model: "gpt-6.2-astra", effort: "high"},
		{name: "review at light level", level: LevelLight, author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceCodex, model: "gpt-6.2-sol", effort: "low"},
		{name: "review same provider fallback", level: LevelExpert, codex: shared(SourceCodex, window(0, day)), author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceClaude, model: "claude-fable-5-2", effort: "high"},
		{name: "no reviewer", level: LevelExpert, claude: shared(SourceClaude, window(0, day)), author: SourceCodex, authorModel: "gpt-6.2-astra", code: "no_reviewer"},
		{name: "no provider", level: LevelStandard, codex: shared(SourceCodex, window(0, day)), claude: shared(SourceClaude, window(0, day)), code: "no_provider"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(map[Source]Reading{SourceCodex: c.codex, SourceClaude: c.claude}, c.reports, c.pref, nil, DefaultPolicy(), guardNow)
			choice, err := Choose(a, c.level, c.author, c.authorModel)
			if c.code != "" {
				if err == nil || !strings.Contains(err.Error(), c.code) {
					t.Fatalf("choice %+v, error %v", choice, err)
				}
				return
			}
			if err != nil || choice.Provider != c.provider || choice.Model != c.model || choice.Effort != c.effort || choice.Reason == "" || choice.Level != c.level {
				t.Fatalf("choice %+v, error %v", choice, err)
			}
			if c.name == "preference cannot beat floor" && !strings.Contains(choice.Reason, "codex") {
				t.Fatalf("missing fallback reason: %s", choice.Reason)
			}
			if (c.name == "expert" || c.name == "unknown with preference") && !strings.Contains(choice.Reason, "unknown") {
				t.Fatalf("missing unknown reason: %s", choice.Reason)
			}
		})
	}
}

func TestEveryChoicePassesTheSameAssessmentGuard(t *testing.T) {
	policy := DefaultPolicy()
	for _, work := range []string{LevelLight, LevelStandard, LevelExpert, "review"} {
		level := work
		if work == "review" {
			level = LevelExpert
		}
		successful := map[Source]int{}
		for _, preferred := range []Source{"", SourceCodex, SourceClaude} {
			for _, state := range []string{"known", "unknown", "model exhausted", "model low", "floor", "skewed"} {
				for _, affected := range []Source{SourceCodex, SourceClaude} {
					models := []string{""}
					if state == "model exhausted" {
						models = nil
						for _, model := range policy.Providers[affected][level] {
							models = append(models, model.Model)
						}
					}
					for _, exhausted := range models {
						t.Run(fmt.Sprintf("%s/%s/%s/%s/%s", work, preferred, state, affected, exhausted), func(t *testing.T) {
							readings := map[Source]Reading{SourceCodex: shared(SourceCodex, window(40, day)), SourceClaude: shared(SourceClaude, window(50, day))}
							var reports []Report
							var pref *Preference
							if preferred != "" {
								pref = preference(preferred)
							}
							switch state {
							case "unknown":
								readings[affected] = Reading{}
							case "model exhausted":
								reports = []Report{{Provider: affected, Model: exhausted, ResetsAt: guardNow.Add(day)}}
							case "model low":
								for _, model := range policy.Providers[affected][level][:1] {
									reports = append(reports, reported(affected, model.Model, 5, day))
								}
							case "floor":
								readings[affected] = shared(affected, window(1, day))
							case "skewed":
								readings[affected] = shared(affected, window(5, day))
							}
							a := Assess(readings, reports, pref, nil, policy, guardNow)
							for _, author := range []Source{SourceCodex, SourceClaude} {
								model := policy.Providers[author][level][0].Model
								reviewer, reviewModel := Source(""), ""
								if work == "review" {
									reviewer, reviewModel = author, model
								}
								c, err := Choose(a, level, reviewer, reviewModel)
								if err != nil {
									if work != "review" || c.Code != "no_reviewer" {
										t.Fatalf("unexpected choice failure: %v", err)
									}
									continue
								}
								successful[c.Provider]++
								// Only a review of another provider's work may pass skew.
								if g := CheckStart(a, c.Provider, c.Model, false); g.Status == GuardRefused && !(g.Code == CodeSkewed && work == "review" && c.Provider != author) {
									t.Fatalf("choice %+v refused: %+v", c, g)
								}
								if work == "review" && c.Provider == author && c.Model == model {
									t.Fatalf("author reviews its own model: %+v", c)
								}
							}
						})
					}
				}
			}
		}
		for _, provider := range []Source{SourceCodex, SourceClaude} {
			if successful[provider] == 0 {
				t.Errorf("%s: no successful choice tested for %s", work, provider)
			}
		}
	}
}

func TestChoosePrefersKnownQuotaWhenAvailableWithoutPreference(t *testing.T) {
	for _, known := range []Source{SourceCodex, SourceClaude} {
		unknown := SourceClaude
		if known == SourceClaude {
			unknown = SourceCodex
		}
		for _, remaining := range []float64{0, 40} {
			for _, preferUnknown := range []bool{false, true} {
				var pref *Preference
				if preferUnknown {
					pref = preference(unknown)
				}
				readings := map[Source]Reading{known: shared(known, window(remaining, day))}
				choice, err := Choose(Assess(readings, nil, pref, nil, DefaultPolicy(), guardNow), LevelStandard, "", "")
				want := known
				if remaining == 0 || preferUnknown {
					want = unknown
				}
				if err != nil || choice.Provider != want {
					t.Fatalf("known %s remaining %g prefer unknown %v: %+v %v", known, remaining, preferUnknown, choice, err)
				}
			}
		}
	}
}

func TestAssessRemainingReportThresholdAndPreferenceExpiry(t *testing.T) {
	for _, remaining := range []float64{0, 1, 2, 40, 100} {
		report := Report{Provider: SourceCodex, Model: "gpt-6-astra", RemainingPercent: &remaining, ResetsAt: guardNow.Add(day)}
		a := Assess(nil, []Report{report}, preference(SourceCodex), nil, DefaultPolicy(), guardNow)
		g := CheckStart(a, SourceCodex, report.Model, false)
		if (g.Status == GuardRefused) != (remaining <= 1) {
			t.Fatalf("remaining %v: %+v", remaining, g)
		}
	}
	p := preference(SourceCodex)
	readings := map[Source]Reading{SourceCodex: shared(SourceCodex, window(5, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	for _, until := range []time.Time{guardNow.Add(time.Second), guardNow, {}} {
		p.Until = until
		a := Assess(readings, nil, p, nil, DefaultPolicy(), guardNow)
		g := CheckStart(a, SourceCodex, "unlisted-model", false)
		if (g.Code == CodeSkewed) != !until.After(guardNow) {
			t.Fatalf("until %v: %+v", until, g)
		}
	}
}

// reported is a model report of remaining percent until resets from now.
func reported(source Source, model string, remaining float64, resets time.Duration) Report {
	return Report{Provider: source, Model: model, RemainingPercent: &remaining, ResetsAt: guardNow.Add(resets)}
}

func TestChooseRanksModelsByTheirOwnCapacity(t *testing.T) {
	fable, opus := "claude-fable-5-2", "claude-opus-5-5"
	claude := shared(SourceClaude, window(50, 2*day)) // 25 per day
	cases := []struct {
		name, level          string
		codex, claude        Reading
		pref                 *Preference
		reports              []Report
		author               Source
		authorModel          string
		provider             Source
		model                string
		reason, absentReason string
	}{
		{name: "lower fable gives opus", level: "expert", claude: claude, reports: []Report{reported(SourceClaude, fable, 10, 2*day)}, provider: SourceClaude, model: opus, reason: "highest eligible quota capacity; claude-fable-5-2 has less quota per day (5.0) than claude-opus-5-5 (25.0)", absentReason: "limited by"},
		{name: "equal fable keeps policy order", level: "expert", claude: claude, reports: []Report{reported(SourceClaude, fable, 50, 2*day)}, provider: SourceClaude, model: fable, absentReason: "less quota"},
		{name: "higher fable keeps policy order", level: "expert", claude: claude, reports: []Report{reported(SourceClaude, fable, 90, 2*day)}, provider: SourceClaude, model: fable, absentReason: "limited by"},
		{name: "codex beats low claude models", level: "expert", codex: shared(SourceCodex, window(30, 2*day)), claude: claude, reports: []Report{reported(SourceClaude, fable, 10, 2*day), reported(SourceClaude, opus, 20, 2*day)}, provider: SourceCodex, model: "gpt-6.2-astra", reason: "highest eligible quota capacity"},
		{name: "low claude model beats lower codex", level: "expert", codex: shared(SourceCodex, window(10, 2*day)), claude: claude, reports: []Report{reported(SourceClaude, fable, 10, 2*day), reported(SourceClaude, opus, 20, 2*day)}, provider: SourceClaude, model: opus, reason: "less quota per day (5.0) than claude-opus-5-5 (10.0); limited by claude-opus-5-5 report"},
		{name: "passed reset does not count", level: "expert", claude: claude, reports: []Report{reported(SourceClaude, fable, 10, 0)}, provider: SourceClaude, model: fable},
		{name: "report without remaining is exhausted", level: "expert", claude: claude, reports: []Report{{Provider: SourceClaude, Model: fable, ResetsAt: guardNow.Add(day)}}, provider: SourceClaude, model: opus, absentReason: "less quota"},
		{name: "unknown claude with preference", level: "expert", codex: shared(SourceCodex, window(40, day)), pref: preference(SourceClaude), reports: []Report{reported(SourceClaude, fable, 10, 2*day)}, provider: SourceClaude, model: opus, reason: "owner preference for claude; claude-fable-5-2 reports 5.0 per day; claude-opus-5-5 capacity unknown; quota unknown"},
		{name: "both unknown", level: "expert", reports: []Report{reported(SourceClaude, fable, 10, 2*day)}, provider: SourceClaude, model: opus, reason: "first provider in policy; quota unknown"},
		{name: "review falls back to low fable", level: "expert", codex: shared(SourceCodex, window(0, day)), claude: claude, reports: []Report{reported(SourceClaude, fable, 10, 2*day)}, author: SourceClaude, authorModel: opus, provider: SourceClaude, model: fable, reason: "review fallback to another model of the author provider; highest eligible quota capacity; limited by claude-fable-5-2 report"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(map[Source]Reading{SourceCodex: c.codex, SourceClaude: c.claude}, c.reports, c.pref, nil, DefaultPolicy(), guardNow)
			choice, err := Choose(a, c.level, c.author, c.authorModel)
			if err != nil || choice.Provider != c.provider || choice.Model != c.model {
				t.Fatalf("choice %+v, error %v", choice, err)
			}
			if !strings.Contains(choice.Reason, c.reason) || (c.absentReason != "" && strings.Contains(choice.Reason, c.absentReason)) {
				t.Fatalf("reason %q", choice.Reason)
			}
			if g := CheckStart(a, choice.Provider, choice.Model, false); g.Status == GuardRefused {
				t.Fatalf("choice refused %+v", g)
			}
		})
	}
}

func TestChooseModelRanksOnlyWithinTheProvider(t *testing.T) {
	a := Assess(map[Source]Reading{SourceCodex: shared(SourceCodex, window(50, day)), SourceClaude: shared(SourceClaude, window(50, 2*day))}, []Report{reported(SourceClaude, "claude-fable-5-2", 10, 2*day)}, nil, nil, DefaultPolicy(), guardNow)
	m, reason, ok := ChooseModel(a, SourceClaude, LevelExpert, false)
	if !ok || m.Model != "claude-opus-5-5" || m.Effort != "high" || reason != "claude-fable-5-2 has less quota per day (5.0) than claude-opus-5-5 (25.0)" {
		t.Fatalf("model %+v %q %v", m, reason, ok)
	}
	a = Assess(map[Source]Reading{SourceClaude: shared(SourceClaude, window(1, day))}, nil, nil, nil, DefaultPolicy(), guardNow)
	if m, reason, ok := ChooseModel(a, SourceClaude, LevelExpert, false); ok {
		t.Fatalf("refused provider gave %+v %q", m, reason)
	}
}

func TestChooseReasonNamesReportedCapacityExactly(t *testing.T) {
	fable, opus := "claude-fable-5-2", "claude-opus-5-5"
	cases := []struct {
		name          string
		codex, claude Reading
		reports       []Report
		provider      Source
		model         string
		reason        string
		modelReason   string // of ChooseModel for Claude
	}{
		{name: "unknown provider, both reported", reports: []Report{reported(SourceClaude, fable, 10, 2*day), reported(SourceClaude, opus, 20, 2*day)}, provider: SourceClaude, model: opus,
			reason:      "first provider in policy; quota unknown; claude-fable-5-2 has less quota per day (5.0) than claude-opus-5-5 (10.0); claude-opus-5-5 capacity is its reported 10.0 per day",
			modelReason: "claude-fable-5-2 has less quota per day (5.0) than claude-opus-5-5 (10.0); claude-opus-5-5 capacity is its reported 10.0 per day"},
		{name: "unknown provider, only fable reported", reports: []Report{reported(SourceClaude, fable, 10, 2*day)}, provider: SourceClaude, model: opus,
			reason:      "first provider in policy; quota unknown; claude-fable-5-2 reports 5.0 per day; claude-opus-5-5 capacity unknown",
			modelReason: "claude-fable-5-2 reports 5.0 per day; claude-opus-5-5 capacity unknown"},
		{name: "nearly equal", claude: shared(SourceClaude, window(50, 2*day)), reports: []Report{reported(SourceClaude, fable, 49.96, 2*day)}, provider: SourceClaude, model: opus,
			reason:      "highest eligible quota capacity; claude-fable-5-2 has less quota per day than claude-opus-5-5",
			modelReason: "claude-fable-5-2 has less quota per day than claude-opus-5-5"},
		{name: "exactly equal", claude: shared(SourceClaude, window(50, 2*day)), reports: []Report{reported(SourceClaude, fable, 50, 2*day)}, provider: SourceClaude, model: fable,
			reason: "highest eligible quota capacity"},
		{name: "known codex beats reported model of unknown claude", codex: shared(SourceCodex, window(30, 2*day)), reports: []Report{reported(SourceClaude, fable, 80, 2*day), reported(SourceClaude, opus, 60, 2*day)}, provider: SourceCodex, model: "gpt-6.2-astra",
			reason:      "highest eligible quota capacity",
			modelReason: "claude-fable-5-2 capacity is its reported 40.0 per day"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(map[Source]Reading{SourceCodex: c.codex, SourceClaude: c.claude}, c.reports, nil, nil, DefaultPolicy(), guardNow)
			choice, err := Choose(a, LevelExpert, "", "")
			if err != nil || choice.Provider != c.provider || choice.Model != c.model || choice.Reason != c.reason {
				t.Fatalf("choice %s %s %q, error %v", choice.Provider, choice.Model, choice.Reason, err)
			}
			if _, reason, ok := ChooseModel(a, SourceClaude, LevelExpert, false); !ok || reason != c.modelReason {
				t.Fatalf("model reason %q", reason)
			}
		})
	}
}

func TestReviewFallsBackToAnotherModelThenToAHigherLevel(t *testing.T) {
	skewed := map[Source]Reading{SourceCodex: shared(SourceCodex, window(5, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	codexFloor := map[Source]Reading{SourceCodex: shared(SourceCodex, window(0, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	claudeFloor := map[Source]Reading{SourceCodex: shared(SourceCodex, window(90, day)), SourceClaude: shared(SourceClaude, window(0, day))}
	fableUsed := []Report{{Provider: SourceClaude, Model: "claude-fable-5-2", ResetsAt: guardNow.Add(day)}}
	cases := []struct {
		name, level   string
		readings      map[Source]Reading
		reports       []Report
		author        Source
		authorModel   string
		provider      Source
		model, effort string
		reason, code  string
	}{
		{name: "other provider at the level", level: LevelStandard, readings: claudeFloor, author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceCodex, model: "gpt-6.2-sol", effort: "medium", reason: "review by another provider"},
		{name: "skewed other provider reviews at the level", level: LevelStandard, readings: skewed, author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceCodex, model: "gpt-6.2-sol", effort: "medium", reason: "quota_skewed for development, allowed for review"},
		{name: "another model of the author provider at the next level", level: LevelLight, readings: codexFloor, author: SourceClaude, authorModel: "claude-sonnet-5-5", provider: SourceClaude, model: "claude-opus-5-5", effort: "medium", reason: "review fallback to another model of the author provider at level standard, none at light"},
		{name: "author provider at the level before a higher level", level: LevelExpert, readings: codexFloor, author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceClaude, model: "claude-fable-5-2", effort: "high", reason: "review fallback to another model of the author provider;"},
		{name: "other provider at a higher level", level: LevelStandard, readings: claudeFloor, author: SourceCodex, authorModel: "gpt-6.2-sol", provider: SourceCodex, model: "gpt-6.2-astra", effort: "high", reason: "at level expert, none at standard"},
		{name: "no reviewer at any level", level: LevelStandard, readings: codexFloor, reports: fableUsed, author: SourceClaude, authorModel: "claude-opus-5-5", code: "no_reviewer"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(c.readings, c.reports, nil, nil, DefaultPolicy(), guardNow)
			choice, err := Choose(a, c.level, c.author, c.authorModel)
			if c.code != "" {
				if err == nil || choice.Code != c.code {
					t.Fatalf("choice %+v, error %v", choice, err)
				}
				return
			}
			if err != nil || choice.Provider != c.provider || choice.Model != c.model || choice.Effort != c.effort || !strings.Contains(choice.Reason, c.reason) || choice.Level != c.level {
				t.Fatalf("choice %s %s %s %q level %s, error %v", choice.Provider, choice.Model, choice.Effort, choice.Reason, choice.Level, err)
			}
			if g := CheckStart(a, choice.Provider, choice.Model, false); g.Status == GuardRefused && g.Code != CodeSkewed {
				t.Fatalf("refused %+v", g)
			}
		})
	}
}

func TestReviewComparesTheAuthorModelWithoutItsBracketSuffix(t *testing.T) {
	codexFloor := map[Source]Reading{SourceCodex: shared(SourceCodex, window(0, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	a := Assess(codexFloor, nil, nil, nil, DefaultPolicy(), guardNow)
	for author, want := range map[string]string{
		"claude-opus-5-5[1m]": "claude-fable-5-2", // the author's own Opus is passed over at standard
		"claude-opus-5-5":     "claude-fable-5-2",
		"claude-opus-5-5[1m":  "claude-opus-5-5", // not a suffix: another model
		"claude-opus":         "claude-opus-5-5", // no other alias
	} {
		c, err := Choose(a, LevelStandard, SourceClaude, author)
		if err != nil || c.Model != want {
			t.Errorf("author %s: %+v %v", author, c.Model, err)
		}
	}
}

func TestSkewedProviderIsClosedForDevelopmentButReviewsAnotherProvidersWork(t *testing.T) {
	skewed := map[Source]Reading{SourceCodex: shared(SourceCodex, window(5, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	floor := map[Source]Reading{SourceCodex: shared(SourceCodex, window(1, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	codexUsed := []Report{
		{Provider: SourceCodex, Model: "gpt-6.2-sol", ResetsAt: guardNow.Add(day)},
		{Provider: SourceCodex, Model: "gpt-6.2-astra", ResetsAt: guardNow.Add(day)},
	}
	const allowed = "quota_skewed for development, allowed for review"
	cases := []struct {
		name        string
		readings    map[Source]Reading
		reports     []Report
		author      Source
		authorModel string
		provider    Source
		model       string
		allowed     bool
	}{
		{name: "not chosen for development", readings: skewed, provider: SourceClaude, model: "claude-opus-5-5"},
		{name: "reviews another provider", readings: skewed, author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceCodex, model: "gpt-6.2-sol", allowed: true},
		{name: "floor closes review", readings: floor, author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceClaude, model: "claude-fable-5-2"},
		{name: "exhausted model closes review", readings: skewed, reports: codexUsed, author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceClaude, model: "claude-fable-5-2"},
		{name: "same provider as author", readings: skewed, author: SourceCodex, authorModel: "gpt-6.2-astra", provider: SourceClaude, model: "claude-opus-5-5"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(c.readings, c.reports, nil, nil, DefaultPolicy(), guardNow)
			choice, err := Choose(a, LevelStandard, c.author, c.authorModel)
			if err != nil || choice.Provider != c.provider || choice.Model != c.model || strings.Contains(choice.Reason, allowed) != c.allowed {
				t.Fatalf("choice %s %s %q, error %v", choice.Provider, choice.Model, choice.Reason, err)
			}
		})
	}
}

func TestSkewedProviderIsNotAReviewerForItsOwnWork(t *testing.T) {
	skewed := map[Source]Reading{SourceCodex: shared(SourceCodex, window(5, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	reports := []Report{
		{Provider: SourceClaude, Model: "claude-opus-5-5", ResetsAt: guardNow.Add(day)},
		{Provider: SourceClaude, Model: "claude-fable-5-2", ResetsAt: guardNow.Add(day)},
	}
	// Claude keeps its light model, without which Codex would not be skewed.
	a := Assess(skewed, reports, nil, nil, DefaultPolicy(), guardNow)
	if c, err := Choose(a, LevelExpert, SourceCodex, "gpt-6-luna"); err == nil {
		t.Fatalf("skewed author provider reviewed itself: %s %s", c.Provider, c.Model)
	}
}

func TestChooseLeavesOutAProviderThatIsNotInstalled(t *testing.T) {
	missing := Reading{Err: ErrCLINotFound}
	cases := []struct {
		name, level   string
		codex, claude Reading
		author        Source
		authorModel   string
		model, code   string
		reason        string
	}{
		{name: "review falls back to another claude model", level: LevelExpert, codex: missing, claude: shared(SourceClaude, window(50, day)), author: SourceClaude, authorModel: "claude-opus-5-5", model: "claude-fable-5-2", reason: "review fallback to another model of the author provider"},
		{name: "review of the only standard model takes expert", level: LevelStandard, codex: missing, claude: shared(SourceClaude, window(50, day)), author: SourceClaude, authorModel: "claude-opus-5-5", model: "claude-fable-5-2", reason: "at level expert, none at standard"},
		{name: "development with unknown claude", level: LevelLight, codex: missing, model: "claude-sonnet-5-5"},
		{name: "claude at the floor", level: LevelStandard, codex: missing, claude: shared(SourceClaude, window(1, day)), code: "no_provider"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(map[Source]Reading{SourceCodex: c.codex, SourceClaude: c.claude}, nil, nil, nil, DefaultPolicy(), guardNow)
			choice, err := Choose(a, c.level, c.author, c.authorModel)
			if c.code != "" {
				if err == nil || choice.Code != c.code {
					t.Fatalf("choice %+v, error %v", choice, err)
				}
				return
			}
			if err != nil || choice.Provider != SourceClaude || choice.Model != c.model || !strings.Contains(choice.Reason, c.reason) {
				t.Fatalf("choice %+v, error %v", choice, err)
			}
		})
	}
	// An installed Codex that cannot be read still reviews Claude's work.
	a := Assess(map[Source]Reading{SourceCodex: {Err: ErrTimeout}, SourceClaude: shared(SourceClaude, window(50, day))}, nil, nil, nil, DefaultPolicy(), guardNow)
	if choice, err := Choose(a, LevelExpert, SourceClaude, "claude-opus-5-5"); err != nil || choice.Provider != SourceCodex {
		t.Fatalf("choice %+v, error %v", choice, err)
	}
}

func TestChooseConservesWithTheLastModelOfTheLevelBelowThePolicyShare(t *testing.T) {
	fable, opus := "claude-fable-5-2", "claude-opus-5-5"
	fiveHour := func(remaining float64) Window {
		at := guardNow.Add(3 * time.Hour)
		return Window{ID: FiveHour, UsedPercent: 100 - remaining, ResetsAt: &at}
	}
	closed := shared(SourceCodex, window(0, day))
	cases := []struct {
		name          string
		claude        Reading
		reports       []Report
		conserve      float64
		author        Source
		authorModel   string
		model, reason string
	}{
		{name: "weekly under", claude: shared(SourceClaude, fiveHour(90), window(24, 3*day)), model: opus, reason: "conserving: claude weekly 24% left, below 25%"},
		{name: "weekly over", claude: shared(SourceClaude, fiveHour(90), window(26, 3*day)), model: fable},
		{name: "weekly at the share", claude: shared(SourceClaude, fiveHour(90), window(25, 3*day)), model: fable},
		{name: "five-hour under", claude: shared(SourceClaude, fiveHour(24.5), window(90, 3*day)), model: opus, reason: "conserving: claude 5-hour 24.5% left, below 25%"},
		{name: "policy share", claude: shared(SourceClaude, window(24, 3*day)), conserve: 20, model: fable},
		{name: "reported model limit still holds", claude: shared(SourceClaude, window(24, 3*day)), reports: []Report{{Provider: SourceClaude, Model: opus, ResetsAt: guardNow.Add(day)}}, model: fable, reason: "conserving"},
		{name: "review within the provider", claude: shared(SourceClaude, window(24, 3*day)), author: SourceClaude, authorModel: "claude-sonnet-5-5", model: opus, reason: "conserving"},
		{name: "unknown claude", model: fable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			policy := DefaultPolicy()
			if c.conserve != 0 {
				policy.ConserveBelowPercent = c.conserve
			}
			a := Assess(map[Source]Reading{SourceCodex: closed, SourceClaude: c.claude}, c.reports, nil, nil, policy, guardNow)
			choice, err := Choose(a, LevelExpert, c.author, c.authorModel)
			if err != nil || choice.Provider != SourceClaude || choice.Model != c.model || choice.Effort != "high" {
				t.Fatalf("choice %+v, error %v", choice, err)
			}
			if (c.reason == "") == strings.Contains(choice.Reason, "conserving") || !strings.Contains(choice.Reason, c.reason) || strings.Contains(choice.Reason, "less quota") {
				t.Fatalf("reason %q", choice.Reason)
			}
			if m, _, ok := ChooseModel(a, SourceClaude, LevelExpert, c.author != ""); c.author == "" && (!ok || m.Model != c.model) {
				t.Fatalf("pinned %+v %v", m, ok)
			}
		})
	}
}

func TestConservingSurvivesAnotherSharedWindowWithUnknownReset(t *testing.T) {
	pending := guardNow.Add(-time.Minute)
	stale := shared(SourceClaude, window(24, 3*day))
	stale.Snapshot.ObservedAt = guardNow.Add(-StaleAfterClaude - time.Second)
	cases := []struct {
		name   string
		claude Reading
		model  string
	}{
		{"five-hour reset missing", shared(SourceClaude, Window{ID: FiveHour, UsedPercent: 10}, window(24, 3*day)), "claude-opus-5-5"},
		{"five-hour reset passed", shared(SourceClaude, Window{ID: FiveHour, UsedPercent: 10, ResetsAt: &pending}, window(24, 3*day)), "claude-opus-5-5"},
		{"the low window has the unknown reset", shared(SourceClaude, Window{ID: Weekly, UsedPercent: 76}, Window{ID: FiveHour, UsedPercent: 10, ResetsAt: &pending}), "claude-fable-5-2"},
		{"stale snapshot", stale, "claude-fable-5-2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(map[Source]Reading{SourceCodex: shared(SourceCodex, window(0, day)), SourceClaude: c.claude}, nil, nil, nil, DefaultPolicy(), guardNow)
			if a.Providers[1].Unknown == "" {
				t.Fatalf("claude known %+v", a.Providers[1])
			}
			choice, err := Choose(a, LevelExpert, "", "")
			if err != nil || choice.Model != c.model || strings.Contains(choice.Reason, "conserving") != (c.model == "claude-opus-5-5") {
				t.Fatalf("choice %+v, error %v", choice, err)
			}
			if g := CheckStart(a, SourceClaude, choice.Model, false); g.Status != GuardUnknown {
				t.Fatalf("guard %+v", g)
			}
		})
	}
}

func TestChooseModelForReviewPassesSkewAndConserves(t *testing.T) {
	a := Assess(map[Source]Reading{SourceCodex: shared(SourceCodex, window(90, day)), SourceClaude: shared(SourceClaude, window(5, day))}, nil, nil, nil, DefaultPolicy(), guardNow)
	if m, reason, ok := ChooseModel(a, SourceClaude, LevelExpert, false); ok {
		t.Fatalf("skewed provider gave %+v %q", m, reason)
	}
	m, reason, ok := ChooseModel(a, SourceClaude, LevelExpert, true)
	if !ok || m.Model != "claude-opus-5-5" || m.Effort != "high" || reason != "conserving: claude weekly 5% left, below 25%" {
		t.Fatalf("review %+v %q %v", m, reason, ok)
	}
}
