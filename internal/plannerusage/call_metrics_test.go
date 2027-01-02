package plannerusage

import (
	"reflect"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

func TestAnalyzeChainMeasuresCallsAndCompactionsInTimeOrder(t *testing.T) {
	at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	write := workmeasure.Call{Input: new(int64(900)), CacheRead: new(int64(8000)), CacheWrite: new(int64(1100)), CacheWrite5m: new(int64(0)), CacheWrite1h: new(int64(1100))}
	read := workmeasure.Call{Input: new(int64(1000)), CacheRead: new(int64(6000)), CacheWrite: new(int64(0))}
	first := workmeasure.Event{At: at, File: "main", Call: &write}
	second := workmeasure.Event{At: at.Add(10 * time.Second), File: "main", Call: &read}
	compact := workmeasure.Event{At: at.Add(36 * time.Second), File: "main", Compaction: &workmeasure.Compaction{DurationMS: new(int64(500))}}
	after := workmeasure.Event{At: at.Add(40 * time.Second), File: "main", Call: &workmeasure.Call{CacheRead: new(int64(1000))}}
	unknown := workmeasure.Event{At: at.Add(45 * time.Second), File: "main", Call: &read}
	got := AnalyzeChain([]workmeasure.Event{after, second, unknown, first, compact})
	want := []EventMetrics{
		{Event: first, Context: new(int64(10000)), ColdStart: new(false)},
		{Event: second, Context: new(int64(7000)), SecondsSincePreviousCall: new(10.0), ColdStart: new(true)},
		{Event: compact, SecondsSincePreviousCall: new(25.5), CacheTTLSeconds: new(int64(3600)), CacheWarm: new(true)},
		{Event: after, SecondsSincePreviousCall: new(30.0), ColdStart: new(false)},
		{Event: unknown, Context: new(int64(7000)), SecondsSincePreviousCall: new(5.0)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("metrics = %+v, want %+v", got, want)
	}
}

func TestColdStartRequiresBothThresholds(t *testing.T) {
	for _, tc := range []struct {
		name     string
		previous int64
		read     int64
		want     bool
	}{
		{"exactly 5 percent", 40000, 38000, false},
		{"below 2000 tokens", 3000, 1001, false},
		{"exactly 2000 tokens and over 5 percent", 39999, 37999, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
			got := AnalyzeChain([]workmeasure.Event{
				{At: at, Call: &workmeasure.Call{Input: new(tc.previous), CacheRead: new(int64(0)), CacheWrite: new(int64(0))}},
				{At: at.Add(time.Second), Call: &workmeasure.Call{CacheRead: new(tc.read)}},
			})
			if len(got) != 2 || got[1].ColdStart == nil || *got[1].ColdStart != tc.want {
				t.Fatalf("cold-start metrics = %+v, want %t for the second call", got, tc.want)
			}
		})
	}
}

func TestCompactionUsesTheLastCacheWriteAndNeedsDuration(t *testing.T) {
	for _, tc := range []struct {
		name     string
		write    workmeasure.Call
		duration *int64
		ttl      *int64
		seconds  *float64
		warm     *bool
	}{
		{"5 minute cache at expiry", workmeasure.Call{CacheWrite: new(int64(100)), CacheWrite5m: new(int64(100)), CacheWrite1h: new(int64(0))}, new(int64(1000)), new(int64(300)), new(300.0), new(false)},
		{"split across lifetimes", workmeasure.Call{CacheWrite: new(int64(100)), CacheWrite5m: new(int64(30)), CacheWrite1h: new(int64(70))}, new(int64(1000)), nil, new(300.0), nil},
		{"unknown lifetime", workmeasure.Call{CacheWrite: new(int64(100))}, new(int64(1000)), nil, new(300.0), nil},
		{"unknown duration", workmeasure.Call{CacheWrite: new(int64(100)), CacheWrite5m: new(int64(100)), CacheWrite1h: new(int64(0))}, nil, new(int64(300)), nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
			boundary := workmeasure.Event{At: at.Add(302 * time.Second), Compaction: &workmeasure.Compaction{DurationMS: tc.duration}}
			got := AnalyzeChain([]workmeasure.Event{
				{At: at, Call: &workmeasure.Call{CacheWrite: new(int64(100)), CacheWrite5m: new(int64(0)), CacheWrite1h: new(int64(100))}},
				{At: at.Add(time.Second), Call: &tc.write},
				boundary,
			})
			want := EventMetrics{Event: boundary, CacheTTLSeconds: tc.ttl, SecondsSincePreviousCall: tc.seconds, CacheWarm: tc.warm}
			if len(got) != 3 || !reflect.DeepEqual(got[2], want) {
				t.Fatalf("compaction metrics = %+v, want %+v for third event", got, want)
			}
		})
	}
}
