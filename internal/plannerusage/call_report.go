package plannerusage

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

type CallsReport struct {
	Kind        string             `json:"kind"`
	ObservedAt  time.Time          `json:"observed_at"`
	TimeZone    string             `json:"time_zone"`
	Project     string             `json:"project"`
	Agent       string             `json:"agent"`
	Date        string             `json:"date"`
	PriceList   priceListSummary   `json:"price_list"`
	Calls       []reportedCall     `json:"calls"`
	Compactions []reportedBoundary `json:"compactions"`
}

type priceListSummary struct {
	ValidFrom *string `json:"valid_from"`
	Estimate  bool    `json:"estimate"`
}

type reportedCall struct {
	At                       time.Time `json:"at"`
	Session                  string    `json:"session"`
	Binding                  Binding   `json:"binding"`
	Provider                 string    `json:"provider"`
	Model                    *string   `json:"model"`
	Helper                   bool      `json:"helper"`
	BacklogItem              *string   `json:"backlog_item"`
	Input                    *int64    `json:"input_tokens"`
	CacheWrite               *int64    `json:"cache_write_tokens"`
	CacheWrite5m             *int64    `json:"cache_write_5m_tokens"`
	CacheWrite1h             *int64    `json:"cache_write_1h_tokens"`
	CacheRead                *int64    `json:"cache_read_tokens"`
	Output                   *int64    `json:"output_tokens"`
	Thinking                 *int64    `json:"thinking_tokens"`
	Context                  *int64    `json:"context_tokens"`
	SecondsSincePreviousCall *float64  `json:"seconds_since_previous_call"`
	ColdStart                *bool     `json:"cold_start"`
	Cost                     *float64  `json:"cost_usd"`
	file                     string
	id                       string
}

type reportedBoundary struct {
	At                       time.Time `json:"at"`
	Session                  string    `json:"session"`
	Trigger                  *string   `json:"trigger"`
	Before                   *int64    `json:"context_before_tokens"`
	After                    *int64    `json:"context_after_tokens"`
	SecondsSincePreviousCall *float64  `json:"seconds_since_previous_call"`
	CacheTTL                 *int64    `json:"cache_ttl_seconds"`
	CacheWarm                *bool     `json:"cache_warm"`
	file                     string
}

func (s Store) Calls(project, agent string, start, now time.Time, backlogFor func(string, time.Time) *string) (CallsReport, error) {
	date := start.Format(time.DateOnly)
	report := CallsReport{Kind: "PlyPlannerCalls@1", ObservedAt: now.UTC(), TimeZone: TimeZone,
		Project: project, Agent: agent, Date: date, PriceList: priceListSummary{Estimate: true},
		Calls: []reportedCall{}, Compactions: []reportedBoundary{}}
	measured, err := s.Read()
	if err != nil {
		return CallsReport{}, err
	}
	prices, err := workmeasure.DefaultPrices()
	if err != nil {
		return CallsReport{}, err
	}
	from := FirstDate(now, start.Location())
	for _, session := range measured.Sessions {
		if session.Name != agent || (session.Binding != BindingDirect && session.Binding != BindingInferred) ||
			!slices.ContainsFunc(session.Held, func(held Held) bool {
				return slices.ContainsFunc(held.Days, func(day Day) bool { return day.Date == date })
			}) {
			continue
		}
		ref := workmeasure.SessionRef(session.Actor)
		events, err := s.readCalls(ref, date)
		if err != nil {
			return CallsReport{}, err
		}
		if len(events) == 0 {
			continue
		}
		chains := map[string][]Event{}
		for _, event := range events {
			if !event.At.After(now) {
				chains[event.File] = append(chains[event.File], event)
			}
		}
		for day := from; day.Before(start); day = day.AddDate(0, 0, 1) {
			earlier, err := s.readCalls(ref, day.Format(time.DateOnly))
			if err != nil {
				return CallsReport{}, err
			}
			for _, event := range earlier {
				if _, active := chains[event.File]; active {
					chains[event.File] = append(chains[event.File], event)
				}
			}
		}
		for _, chain := range chains {
			for i := range chain {
				if call := chain[i].Call; call != nil {
					if write := sumOf(call.CacheWrite5m, call.CacheWrite1h); write != nil {
						call.CacheWrite = write
					} else {
						call.CacheWrite5m, call.CacheWrite1h = nil, nil
					}
				}
			}
			for _, m := range AnalyzeChain(chain) {
				if m.At.In(start.Location()).Format(time.DateOnly) != date {
					continue
				}
				if b := m.Compaction; b != nil {
					report.Compactions = append(report.Compactions, reportedBoundary{At: m.At.UTC(), Session: ref, Trigger: presentString(b.Trigger),
						Before: b.PreTokens, After: b.PostTokens, SecondsSincePreviousCall: m.SecondsSincePreviousCall,
						CacheTTL: m.CacheTTLSeconds, CacheWarm: m.CacheWarm, file: m.File})
					continue
				}
				call := m.Call
				cost, valid := prices.QuoteUSD(session.provider(), date, workmeasure.PriceUsage{
					Model: call.Model, Input: call.Input, CacheWrite: call.CacheWrite, CacheWrite5m: call.CacheWrite5m,
					CacheWrite1h: call.CacheWrite1h, CacheRead: call.CacheRead, Output: call.Output,
					Speed: call.Speed, InferenceGeo: call.InferenceGeo,
				})
				if valid != nil && (report.PriceList.ValidFrom == nil || *valid > *report.PriceList.ValidFrom) {
					report.PriceList.ValidFrom = valid
				}
				report.Calls = append(report.Calls, reportedCall{At: m.At.UTC(), Session: ref, Binding: session.Binding,
					Provider: session.provider(), Model: presentString(call.Model), Helper: session.provider() == providerClaude && strings.Contains(m.File, string(filepath.Separator)+"subagents"+string(filepath.Separator)),
					BacklogItem: backlogFor(session.Actor, m.At), Input: call.Input, CacheWrite: call.CacheWrite,
					CacheWrite5m: call.CacheWrite5m, CacheWrite1h: call.CacheWrite1h, CacheRead: call.CacheRead,
					Output: call.Output, Thinking: call.Thinking, Context: m.Context, SecondsSincePreviousCall: m.SecondsSincePreviousCall,
					ColdStart: m.ColdStart, Cost: cost, file: m.File, id: call.ID})
			}
		}
	}
	slices.SortFunc(report.Calls, func(a, b reportedCall) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Session, b.Session), cmp.Compare(a.file, b.file), cmp.Compare(a.id, b.id))
	})
	slices.SortFunc(report.Compactions, func(a, b reportedBoundary) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Session, b.Session), cmp.Compare(a.file, b.file))
	})
	return report, nil
}

func presentString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
