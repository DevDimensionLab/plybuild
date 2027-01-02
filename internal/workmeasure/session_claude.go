package workmeasure

import (
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const claudeNoModel = "<synthetic>"

var claudeTurnEnds = []string{"end_turn", "stop_sequence", "max_tokens", "refusal"}

type claudeEntry struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Cwd       string          `json:"cwd"`
	Subtype   string          `json:"subtype"`
	Metadata  json.RawMessage `json:"compactMetadata"`
	Message   json.RawMessage `json:"message"`
}

type claudeUsage struct {
	Input        *int64  `json:"input_tokens"`
	CacheWrite   *int64  `json:"cache_creation_input_tokens"`
	CacheRead    *int64  `json:"cache_read_input_tokens"`
	Output       *int64  `json:"output_tokens"`
	Speed        *string `json:"speed"`
	InferenceGeo *string `json:"inference_geo"`
	CacheDetails struct {
		FiveMinutes *int64 `json:"ephemeral_5m_input_tokens"`
		OneHour     *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	OutputDetails struct {
		Thinking *int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

func (e claudeEntry) call() (time.Time, *Call, bool, error) {
	var message struct {
		ID         string       `json:"id"`
		Model      string       `json:"model"`
		StopReason string       `json:"stop_reason"`
		Usage      *claudeUsage `json:"usage"`
	}
	at, err := timestamp(e.Timestamp)
	if err != nil || json.Unmarshal(e.Message, &message) != nil || message.ID == "" || message.Usage == nil {
		return time.Time{}, nil, false, UsageUnknownFormat
	}
	u := message.Usage
	if negative(u.Input, u.CacheWrite, u.CacheRead, u.Output) {
		return time.Time{}, nil, false, UsageUnknownFormat
	}
	return at, &Call{
		ID: message.ID, Model: message.Model, Input: u.Input, CacheWrite: u.CacheWrite,
		CacheWrite5m: u.CacheDetails.FiveMinutes, CacheWrite1h: u.CacheDetails.OneHour,
		CacheRead: u.CacheRead, Output: u.Output, Thinking: u.OutputDetails.Thinking,
		Speed: u.Speed, InferenceGeo: u.InferenceGeo,
	}, slices.Contains(claudeTurnEnds, message.StopReason), nil
}

func (e claudeEntry) compaction() (time.Time, *Compaction, error) {
	var meta struct {
		Trigger    string `json:"trigger"`
		PreTokens  *int64 `json:"preTokens"`
		PostTokens *int64 `json:"postTokens"`
		DurationMS *int64 `json:"durationMs"`
	}
	at, err := timestamp(e.Timestamp)
	if err != nil || (len(e.Metadata) > 0 && json.Unmarshal(e.Metadata, &meta) != nil) || negative(meta.PreTokens, meta.PostTokens, meta.DurationMS) {
		return time.Time{}, nil, UsageUnknownFormat
	}
	return at, &Compaction{Trigger: meta.Trigger, PreTokens: meta.PreTokens, PostTokens: meta.PostTokens, DurationMS: meta.DurationMS}, nil
}

func decodeClaude(line []byte) (claudeEntry, error) {
	var entry claudeEntry
	if containsEvent(line, []byte(`"assistant"`), []byte(`"type":"user"`), []byte(`"compact_boundary"`)) {
		if json.Unmarshal(line, &entry) != nil {
			return entry, UsageUnknownFormat
		}
	}
	return entry, nil
}

func (r *SessionReading) readClaude(files []string, markers []marker) error {
	messages := map[string]SessionCall{}
	hasStartModel := false
	for i, file := range files {
		turnEnded := false
		complete, err := eachCompleteLine(file, func(line []byte) error {
			if i == 0 && r.FirstEventAt.IsZero() {
				r.FirstEventAt = firstEventTime(line)
			}
			entry, err := decodeClaude(line)
			if err != nil {
				return err
			}
			switch {
			case entry.Type == "user":
				turnEnded = false
			case entry.Type == "system" && entry.Subtype == "compact_boundary":
				at, compaction, err := entry.compaction()
				if err != nil {
					r.CompactionError = err
				} else {
					r.Compactions = append(r.Compactions, Event{At: at, File: file, Compaction: compaction})
				}
			case entry.Type == "assistant":
				at, call, ended, err := entry.call()
				if err != nil {
					return err
				}
				turnEnded = ended
				r.incompleteClaudeUsage = r.incompleteClaudeUsage || call.Input == nil || call.Output == nil ||
					negative(call.CacheWrite5m, call.CacheWrite1h)
				r.usedAt(at, entry.Cwd)
				if i == 0 && !hasStartModel && call.Model != claudeNoModel {
					r.Model, hasStartModel = call.Model, true
				}
				holders := messages[call.ID].Files
				if !slices.Contains(holders, i) {
					holders = append(holders, i)
					markers[i].add(call.ID)
				}
				fresh := SumKnown(call.Input, call.CacheWrite, call.Output)
				messages[call.ID] = SessionCall{
					Event: Event{At: at, File: files[holders[0]], Call: call},
					Files: holders, NewTokens: fresh, Total: SumKnown(fresh, call.CacheRead),
					InvalidCounts: negative(call.CacheWrite5m, call.CacheWrite1h, call.Thinking),
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		r.AtRest = r.AtRest && complete && (turnEnded || isClaudeSubagentFile(file))
	}
	for _, id := range slices.Sorted(maps.Keys(messages)) {
		message := messages[id]
		if message.Call.Model == claudeNoModel && message.Total != nil && *message.Total == 0 {
			continue
		}
		r.Calls = append(r.Calls, message)
	}
	return nil
}

func isClaudeSubagentFile(file string) bool {
	return strings.Contains(file, string(filepath.Separator)+"subagents"+string(filepath.Separator))
}
