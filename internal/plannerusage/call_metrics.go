package plannerusage

import (
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

type EventMetrics struct {
	workmeasure.Event
	Context                  *int64
	SecondsSincePreviousCall *float64
	ColdStart                *bool
	CacheTTLSeconds          *int64
	CacheWarm                *bool
}

func AnalyzeChain(events []workmeasure.Event) []EventMetrics {
	ordered := slices.Clone(events)
	slices.SortStableFunc(ordered, workmeasure.CompareEvents)
	metrics := make([]EventMetrics, 0, len(ordered))
	var previous time.Time
	var previousContext, ttl *int64
	var compacted bool
	for _, event := range ordered {
		m := EventMetrics{Event: event}
		switch {
		case event.Compaction != nil:
			m.CacheTTLSeconds = ttl
			if duration := event.Compaction.DurationMS; !previous.IsZero() && duration != nil {
				seconds := event.At.Sub(previous).Seconds() - float64(*duration)/1000
				m.SecondsSincePreviousCall = &seconds
				if ttl != nil {
					m.CacheWarm = new(seconds < float64(*ttl))
				}
			}
			compacted = true
		case event.Call != nil:
			call := *event.Call
			m.Context = workmeasure.SumKnown(call.Input, call.CacheRead, call.CacheWrite)
			if !previous.IsZero() {
				m.SecondsSincePreviousCall = new(event.At.Sub(previous).Seconds())
			}
			switch {
			case previous.IsZero() || compacted:
				m.ColdStart = new(false)
			case previousContext != nil && call.CacheRead != nil:
				drop := *previousContext - *call.CacheRead
				m.ColdStart = new(drop >= 2000 && drop > *previousContext/20)
			}
			if call.CacheWrite != nil && *call.CacheWrite > 0 {
				ttl = call.CacheTTLSeconds()
			}
			previous, previousContext, compacted = event.At, m.Context, false
		}
		metrics = append(metrics, m)
	}
	return metrics
}
