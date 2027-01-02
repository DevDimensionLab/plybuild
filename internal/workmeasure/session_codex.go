package workmeasure

import (
	"encoding/json"
	"slices"
	"time"
)

type codexTotals struct {
	Input  *int64 `json:"input_tokens"`
	Cached *int64 `json:"cached_input_tokens"`
	Output *int64 `json:"output_tokens"`
	Total  *int64 `json:"total_tokens"`
}

type codexUsage struct {
	codexTotals
	CacheWrite *int64 `json:"cache_write_input_tokens"`
	Thinking   *int64 `json:"reasoning_output_tokens"`
}

type codexEntry struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		Type  string `json:"type"`
		Cwd   string `json:"cwd"`
		Model string `json:"model"`
		Info  *struct {
			Total *codexUsage `json:"total_token_usage"`
		} `json:"info"`
	} `json:"payload"`
}

var codexStartEvents = [][]byte{[]byte(`"token_count"`), []byte(`"turn_context"`), []byte(`"compacted"`)}

var codexSessionEvents = slices.Concat(codexStartEvents, [][]byte{
	[]byte(`"session_meta"`), []byte(`"task_started"`), []byte(`"task_complete"`),
})

func decodeCodex(line []byte, events [][]byte) (codexEntry, error) {
	var entry codexEntry
	if containsEvent(line, events...) {
		if json.Unmarshal(line, &entry) != nil {
			return entry, UsageUnknownFormat
		}
	}
	return entry, nil
}

func (e codexEntry) hasUsage() bool {
	return e.Type == "event_msg" && e.Payload.Type == "token_count" && e.Payload.Info != nil
}

func (e codexEntry) updateStartModel(start *SessionStart) bool {
	if e.Type == "turn_context" {
		start.Model = e.Payload.Model
	}
	return e.hasUsage() || e.Type == "compacted"
}

func (e codexEntry) measurementTime() (time.Time, error) {
	if e.hasUsage() && e.Payload.Info.Total == nil {
		return time.Time{}, UsageUnknownFormat
	}
	return timestamp(e.Timestamp)
}

func counterGrowth(previous, next *int64) *int64 {
	if previous == nil || next == nil {
		return nil
	}
	return new(*next - *previous)
}

func (u codexUsage) growth(previous codexUsage) codexUsage {
	return codexUsage{
		codexTotals: codexTotals{
			Input: counterGrowth(previous.Input, u.Input), Cached: counterGrowth(previous.Cached, u.Cached),
			Output: counterGrowth(previous.Output, u.Output), Total: counterGrowth(previous.Total, u.Total),
		},
		CacheWrite: counterGrowth(previous.CacheWrite, u.CacheWrite),
		Thinking:   counterGrowth(previous.Thinking, u.Thinking),
	}
}

func knownNonnegative(value *int64) *int64 {
	if value != nil && *value < 0 {
		return nil
	}
	return value
}

func (u codexUsage) call(id, model string) *Call {
	input, read, write := knownNonnegative(u.Input), knownNonnegative(u.Cached), knownNonnegative(u.CacheWrite)
	var net *int64
	if input != nil && read != nil {
		net = new(*input - *read)
		if write != nil {
			*net -= *write
		}
	}
	return &Call{ID: id, Model: model, Input: net, CacheWrite: write, CacheRead: read,
		Output: knownNonnegative(u.Output), Thinking: knownNonnegative(u.Thinking)}
}

func (r *SessionReading) readCodex(files []string, markers []marker) error {
	zero := new(int64)
	previous := codexUsage{codexTotals: codexTotals{Input: zero, Cached: zero, Output: zero, Total: zero}, CacheWrite: zero, Thinking: zero}
	var model string
	startModelSettled := false
	for i, file := range files {
		turnEnded := false
		complete, err := eachCompleteLine(file, func(line []byte) error {
			if i == 0 && r.FirstEventAt.IsZero() {
				r.FirstEventAt = firstEventTime(line)
			}
			entry, err := decodeCodex(line, codexSessionEvents)
			if err != nil {
				return err
			}
			if i == 0 && !startModelSettled {
				startModelSettled = entry.updateStartModel(&r.SessionStart)
			}
			switch entry.Type {
			case "turn_context":
				model = entry.Payload.Model
			case "session_meta":
				if r.StartDir == "" {
					r.StartDir = entry.Payload.Cwd
				}
			case "compacted":
				at, err := entry.measurementTime()
				if err != nil {
					r.CompactionError = err
				} else {
					r.Compactions = append(r.Compactions, Event{At: at, File: file, Compaction: &Compaction{}})
				}
			case "event_msg":
				switch entry.Payload.Type {
				case "task_started", "task_complete":
					turnEnded = entry.Payload.Type == "task_complete"
				}
			}
			if !entry.hasUsage() {
				return nil
			}
			at, err := entry.measurementTime()
			now := entry.Payload.Info.Total
			if err != nil {
				return err
			}
			r.usedAt(at, "")
			encoded, err := json.Marshal(now.codexTotals)
			if err != nil {
				return UsageUnknownFormat
			}
			id := entry.Timestamp + " " + string(encoded)
			markers[i].add(id)
			growth := now.growth(previous)
			sum := growth.Total
			if sum == nil {
				sum = SumKnown(growth.Input, growth.Output)
			}
			var fresh *int64
			if uncached := SumKnown(growth.Input, growth.Output); uncached != nil && growth.Cached != nil {
				fresh = new(*uncached - *growth.Cached)
			}
			call := growth.call(id, model)
			r.Calls = append(r.Calls, SessionCall{
				Event: Event{At: at, File: file, Call: call},
				Files: []int{i}, NewTokens: fresh, Total: sum, ReportedTotal: now.Total,
				InvalidCounts: negative(growth.Input, growth.Cached, growth.Output, sum, fresh) ||
					(sum != nil && *sum > 0 && negative(growth.CacheWrite, growth.Thinking, call.Input)),
			})
			if negative(now.Input, now.Cached, now.Output, now.Total, now.CacheWrite) {
				r.negativeCodexCounter = true
			}
			r.codexLatest, previous = now, *now
			return nil
		})
		if err != nil {
			return err
		}
		r.AtRest = r.AtRest && complete && turnEnded
	}
	return nil
}
