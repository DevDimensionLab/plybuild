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
		name, work          string
		codex, claude       Reading
		pref                *Preference
		reports             []Report
		author              Source
		authorModel         string
		provider            Source
		model, effort, code string
	}{
		{name: "highest rate", work: "develop", codex: shared(SourceCodex, window(40, day)), claude: shared(SourceClaude, window(60, day)), provider: SourceClaude, model: "claude-fable-5-2", effort: "medium"},
		{name: "expert", work: "expert", provider: SourceClaude, model: "claude-fable-5-2", effort: "high"},
		{name: "preference beats skew", work: "develop", codex: shared(SourceCodex, window(5, day)), claude: shared(SourceClaude, window(90, day)), pref: preference(SourceCodex), provider: SourceCodex, model: "gpt-6-astra", effort: "medium"},
		{name: "preference cannot beat floor", work: "develop", codex: shared(SourceCodex, window(1, day)), claude: shared(SourceClaude, window(90, day)), pref: preference(SourceCodex), provider: SourceClaude, model: "claude-fable-5-2", effort: "medium"},
		{name: "expired preference", work: "develop", pref: expired, provider: SourceClaude, model: "claude-fable-5-2", effort: "medium"},
		{name: "unknown with preference", work: "develop", pref: preference(SourceCodex), provider: SourceCodex, model: "gpt-6-astra", effort: "medium"},
		{name: "first available model", work: "develop", reports: []Report{report}, provider: SourceClaude, model: "claude-opus-5-5", effort: "high"},
		{name: "review other provider despite preference", work: "review", pref: preference(SourceClaude), author: SourceClaude, authorModel: "claude-fable-5-2", provider: SourceCodex, model: "gpt-6-astra", effort: "high"},
		{name: "review same provider fallback", work: "review", codex: shared(SourceCodex, window(0, day)), author: SourceClaude, authorModel: "claude-opus-5-5", provider: SourceClaude, model: "claude-fable-5-2", effort: "high"},
		{name: "no reviewer", work: "review", claude: shared(SourceClaude, window(0, day)), author: SourceCodex, authorModel: "gpt-6-astra", code: "no_reviewer"},
		{name: "no provider", work: "develop", codex: shared(SourceCodex, window(0, day)), claude: shared(SourceClaude, window(0, day)), code: "no_provider"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := Assess(map[Source]Reading{SourceCodex: c.codex, SourceClaude: c.claude}, c.reports, c.pref, nil, DefaultPolicy(), guardNow)
			choice, err := Choose(a, c.work, c.author, c.authorModel)
			if c.code != "" {
				if err == nil || !strings.Contains(err.Error(), c.code) {
					t.Fatalf("choice %+v, error %v", choice, err)
				}
				return
			}
			if err != nil || choice.Provider != c.provider || choice.Model != c.model || choice.Effort != c.effort || choice.Reason == "" {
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
	for _, work := range []string{"develop", "expert", "review"} {
		successful := map[Source]int{}
		for _, preferred := range []Source{"", SourceCodex, SourceClaude} {
			for _, state := range []string{"known", "unknown", "model exhausted", "floor", "skewed"} {
				for _, affected := range []Source{SourceCodex, SourceClaude} {
					models := []string{""}
					if state == "model exhausted" {
						models = nil
						for _, model := range policy.Providers[affected][work] {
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
							case "floor":
								readings[affected] = shared(affected, window(1, day))
							case "skewed":
								readings[affected] = shared(affected, window(5, day))
							}
							a := Assess(readings, reports, pref, nil, policy, guardNow)
							for _, author := range []Source{SourceCodex, SourceClaude} {
								model := policy.Providers[author]["develop"][0].Model
								c, err := Choose(a, work, author, model)
								if err != nil {
									if work != "review" || c.Code != "no_reviewer" {
										t.Fatalf("unexpected choice failure: %v", err)
									}
									continue
								}
								successful[c.Provider]++
								if g := CheckStart(a, c.Provider, c.Model); g.Status == GuardRefused {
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
				choice, err := Choose(Assess(readings, nil, pref, nil, DefaultPolicy(), guardNow), "develop", "", "")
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
		g := CheckStart(a, SourceCodex, report.Model)
		if (g.Status == GuardRefused) != (remaining <= 1) {
			t.Fatalf("remaining %v: %+v", remaining, g)
		}
	}
	p := preference(SourceCodex)
	readings := map[Source]Reading{SourceCodex: shared(SourceCodex, window(5, day)), SourceClaude: shared(SourceClaude, window(90, day))}
	for _, until := range []time.Time{guardNow.Add(time.Second), guardNow, {}} {
		p.Until = until
		a := Assess(readings, nil, p, nil, DefaultPolicy(), guardNow)
		g := CheckStart(a, SourceCodex, "unlisted-model")
		if (g.Code == CodeSkewed) != !until.After(guardNow) {
			t.Fatalf("until %v: %+v", until, g)
		}
	}
}
