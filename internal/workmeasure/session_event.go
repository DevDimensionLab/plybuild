package workmeasure

import (
	"cmp"
	"time"
)

type Event struct {
	At         time.Time   `json:"at"`
	File       string      `json:"file"`
	Call       *Call       `json:"call,omitempty"`
	Compaction *Compaction `json:"compaction,omitempty"`
}

type Call struct {
	ID           string  `json:"id"`
	Model        string  `json:"model"`
	Input        *int64  `json:"input"`
	CacheWrite   *int64  `json:"cache_write"`
	CacheWrite5m *int64  `json:"cache_write_5m"`
	CacheWrite1h *int64  `json:"cache_write_1h"`
	CacheRead    *int64  `json:"cache_read"`
	Output       *int64  `json:"output"`
	Thinking     *int64  `json:"thinking"`
	Speed        *string `json:"speed,omitempty"`
	InferenceGeo *string `json:"inference_geo,omitempty"`
}

type Compaction struct {
	Trigger    string `json:"trigger,omitempty"`
	PreTokens  *int64 `json:"pre_tokens"`
	PostTokens *int64 `json:"post_tokens"`
	DurationMS *int64 `json:"duration_ms"`
}

func (e Event) CallID() string {
	if e.Call == nil {
		return ""
	}
	return e.Call.ID
}

func (e Event) IsClaudeSubagent() bool {
	return isClaudeSubagentFile(e.File)
}

func CompareEvents(a, b Event) int {
	return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.File, b.File), cmp.Compare(a.CallID(), b.CallID()))
}

func (c Call) hasCacheWriteSplit() bool {
	return c.CacheWrite != nil && c.CacheWrite5m != nil && c.CacheWrite1h != nil &&
		*c.CacheWrite5m+*c.CacheWrite1h == *c.CacheWrite
}

func (c Call) CacheTTLSeconds() *int64 {
	if !c.hasCacheWriteSplit() || *c.CacheWrite <= 0 {
		return nil
	}
	switch {
	case *c.CacheWrite5m == 0:
		return new(int64(time.Hour / time.Second))
	case *c.CacheWrite1h == 0:
		return new(int64(5 * time.Minute / time.Second))
	default:
		return nil
	}
}
