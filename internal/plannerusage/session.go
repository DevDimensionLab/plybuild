package plannerusage

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

const (
	providerClaude = "claude"
	providerCodex  = "codex"
)

func Files(sessions workmeasure.Sessions, actor string) ([]string, error) {
	located, err := sessions.Locate(actor)
	if err != nil {
		return nil, err
	}
	return workmeasure.Files(actor, located)
}

type Day struct {
	Date      string  `json:"date"`
	Model     *string `json:"model"`
	New       *int64  `json:"new_tokens"`
	CacheRead *int64  `json:"cache_read_tokens"`
	Total     *int64  `json:"total_tokens"`
}

type HeldDays struct {
	Paths []string
	Days  []Day
}

type Mark struct {
	Count int    `json:"count"`
	Hash  string `json:"hash"`
}

type FileMarks struct {
	Path     string
	Mark     Mark
	prefixes []Mark
}

func (f FileMarks) BeginsWith(mark Mark) bool {
	return mark.Count > 0 && (f.Mark == mark || slices.Contains(f.prefixes, mark))
}

type marker struct {
	hash   hash.Hash
	wanted []int
	marks  FileMarks
}

func (m *marker) add(identity string) {
	m.hash.Write([]byte(identity))
	m.hash.Write([]byte{0})
	m.marks.Mark = Mark{Count: m.marks.Mark.Count + 1, Hash: hex.EncodeToString(m.hash.Sum(nil)[:8])}
	if slices.Contains(m.wanted, m.marks.Mark.Count) {
		m.marks.prefixes = append(m.marks.prefixes, m.marks.Mark)
	}
}

type Reading struct {
	FirstEventAt time.Time
	StartModel   string
	Files        []FileMarks
	Held         []HeldDays
	Events       []Event
}

type holders struct {
	files []int
	sums  tally
}

type holdings []*holders

func (h *holdings) of(files []int) tally {
	i := slices.IndexFunc(*h, func(held *holders) bool { return slices.Equal(held.files, files) })
	if i < 0 {
		*h = append(*h, &holders{files: files, sums: tally{}})
		i = len(*h) - 1
	}
	return (*h)[i].sums
}

func FirstEvent(files []string) (time.Time, error) {
	var first time.Time
	if len(files) == 0 {
		return first, workmeasure.UsageSessionFileMissing
	}
	err := eachCompleteLine(files[0], nil, func(line []byte) error {
		first = eventTime(line)
		if first.IsZero() {
			return nil
		}
		return io.EOF
	})
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return first, err
}

func Read(actor string, files []string, zone *time.Location, prefixes []int) (Reading, error) {
	first, err := FirstEvent(files)
	if err != nil {
		return Reading{}, err
	}
	sums := holdings{}
	markers := make([]*marker, len(files))
	for i, file := range files {
		markers[i] = &marker{hash: sha256.New(), wanted: prefixes, marks: FileMarks{Path: file}}
	}
	var events []Event
	switch provider, _, _ := strings.Cut(actor, ":"); provider {
	case providerClaude:
		err = readClaude(files, &sums, markers, zone, &events)
	case providerCodex:
		err = readCodex(files, &sums, markers, zone, &events)
	default:
		err = workmeasure.UsageUnsupportedProvider
	}
	if err != nil {
		return Reading{}, err
	}
	model, err := StartModel(actor, files)
	if err != nil {
		return Reading{}, err
	}
	slices.SortFunc(sums, func(a, b *holders) int { return slices.Compare(a.files, b.files) })
	slices.SortStableFunc(events, compareEvents)
	reading := Reading{FirstEventAt: first, StartModel: model, Events: events}
	for _, marker := range markers {
		reading.Files = append(reading.Files, marker.marks)
	}
	for _, held := range sums {
		paths := make([]string, len(held.files))
		for i, file := range held.files {
			paths[i] = files[file]
		}
		reading.Held = append(reading.Held, HeldDays{Paths: paths, Days: held.sums.days()})
	}
	return reading, nil
}

func StartModel(actor string, files []string) (string, error) {
	if len(files) == 0 {
		return "", workmeasure.UsageSessionFileMissing
	}
	var model string
	var err error
	switch provider, _, _ := strings.Cut(actor, ":"); provider {
	case providerClaude:
		err = eachClaudeMessage(files[0], nil, func(_ string, message claudeMessage) error {
			if message.model == workmeasure.ClaudeNoModel {
				return nil
			}
			model = message.model
			return io.EOF
		})
	case providerCodex:
		err = eachCodexEvent(files[0], func(event codexEvent) error {
			if event.turnModel != nil {
				model = *event.turnModel
				return nil
			}
			return io.EOF
		})
	default:
		err = workmeasure.UsageUnsupportedProvider
	}
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return model, err
}

func eventTime(line []byte) time.Time {
	var entry struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, entry.Timestamp)
	return at
}

func eachCompleteLine(file string, markers [][]byte, visit func(line []byte) error) error {
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return workmeasure.UsageSessionFileMissing
	}
	if err != nil {
		return workmeasure.UsageUnreadable
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return workmeasure.UsageUnreadable
		}
		if markers == nil || slices.ContainsFunc(markers, func(marker []byte) bool { return bytes.Contains(line, marker) }) {
			if err := visit(line); err != nil {
				return err
			}
		}
	}
}

type amount struct {
	n       int64
	unknown bool
}

func (a *amount) add(n *int64) {
	if n == nil {
		a.unknown = true
		return
	}
	a.n += *n
}

func (a amount) value() *int64 {
	if a.unknown {
		return nil
	}
	return &a.n
}

type parts struct{ fresh, cacheRead, total amount }

type dayModel struct{ date, model string }

type tally map[dayModel]*parts

func (t tally) add(at time.Time, zone *time.Location, model string, fresh, cacheRead, total *int64) {
	key := dayModel{at.In(zone).Format(time.DateOnly), model}
	sum := t[key]
	if sum == nil {
		sum = &parts{}
		t[key] = sum
	}
	sum.fresh.add(fresh)
	sum.cacheRead.add(cacheRead)
	sum.total.add(total)
}

func (t tally) days() []Day {
	days := make([]Day, 0, len(t))
	for key, sum := range t {
		day := Day{Date: key.date, New: sum.fresh.value(), CacheRead: sum.cacheRead.value(), Total: sum.total.value()}
		if key.model != "" {
			day.Model = &key.model
		}
		days = append(days, day)
	}
	slices.SortFunc(days, func(a, b Day) int {
		return cmp.Or(cmp.Compare(a.Date, b.Date), cmp.Compare(modelName(a.Model), modelName(b.Model)))
	})
	return days
}

func modelName(model *string) string {
	if model == nil {
		return ""
	}
	return *model
}

func sumOf(values ...*int64) *int64 {
	var sum int64
	for _, value := range values {
		if value == nil {
			return nil
		}
		sum += *value
	}
	return &sum
}

func negative(values ...*int64) bool {
	return slices.ContainsFunc(values, func(value *int64) bool { return value != nil && *value < 0 })
}

type claudeUsage struct {
	Input         *int64  `json:"input_tokens"`
	CacheCreation *int64  `json:"cache_creation_input_tokens"`
	CacheRead     *int64  `json:"cache_read_input_tokens"`
	Output        *int64  `json:"output_tokens"`
	Speed         *string `json:"speed"`
	InferenceGeo  *string `json:"inference_geo"`
	CacheDetails  struct {
		FiveMinutes *int64 `json:"ephemeral_5m_input_tokens"`
		OneHour     *int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
	OutputDetails struct {
		Thinking *int64 `json:"thinking_tokens"`
	} `json:"output_tokens_details"`
}

type claudeMessage struct {
	at    time.Time
	model string
	usage claudeUsage
	files []int
}

func eachClaudeMessage(file string, compact func(time.Time, Compaction), visit func(id string, message claudeMessage) error) error {
	markers := [][]byte{[]byte(`"assistant"`)}
	if compact != nil {
		markers = append(markers, []byte(`"compact_boundary"`))
	}
	return eachCompleteLine(file, markers, func(line []byte) error {
		var entry struct {
			Type      string `json:"type"`
			Timestamp string `json:"timestamp"`
			Subtype   string `json:"subtype"`
			Metadata  struct {
				Trigger    string `json:"trigger"`
				PreTokens  *int64 `json:"preTokens"`
				PostTokens *int64 `json:"postTokens"`
				DurationMS *int64 `json:"durationMs"`
			} `json:"compactMetadata"`
			Message *struct {
				ID    string       `json:"id"`
				Model string       `json:"model"`
				Usage *claudeUsage `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			return workmeasure.UsageUnknownFormat
		}
		if compact != nil && entry.Type == "system" && entry.Subtype == "compact_boundary" {
			at, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
			meta := entry.Metadata
			if err != nil || negative(meta.PreTokens, meta.PostTokens, meta.DurationMS) {
				return workmeasure.UsageUnknownFormat
			}
			compact(at, Compaction{Trigger: meta.Trigger, PreTokens: meta.PreTokens, PostTokens: meta.PostTokens, DurationMS: meta.DurationMS})
		}
		if entry.Type != "assistant" {
			return nil
		}
		at, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
		message := entry.Message
		if err != nil || message == nil || message.ID == "" || message.Usage == nil ||
			negative(message.Usage.Input, message.Usage.CacheCreation, message.Usage.CacheRead, message.Usage.Output) {
			return workmeasure.UsageUnknownFormat
		}
		return visit(message.ID, claudeMessage{at: at, model: message.Model, usage: *message.Usage})
	})
}

func readClaude(files []string, sums *holdings, markers []*marker, zone *time.Location, events *[]Event) error {
	messages := map[string]claudeMessage{}
	for i, file := range files {
		compact := func(at time.Time, compaction Compaction) {
			*events = append(*events, Event{At: at, File: file, Compaction: &compaction})
		}
		err := eachClaudeMessage(file, compact, func(id string, message claudeMessage) error {
			message.files = messages[id].files
			if !slices.Contains(message.files, i) {
				message.files = append(slices.Clone(message.files), i)
				markers[i].add(id)
			}
			messages[id] = message
			return nil
		})
		if err != nil {
			return err
		}
	}
	for id, message := range messages {
		usage := message.usage
		fresh := sumOf(usage.Input, usage.CacheCreation, usage.Output)
		total := sumOf(fresh, usage.CacheRead)
		if workmeasure.IsClaudeZeroTokenSynthetic(message.model, total) {
			continue
		}
		sums.of(message.files).add(message.at, zone, message.model, fresh, usage.CacheRead, total)
		call := Call{ID: id, Model: message.model, Input: usage.Input, CacheWrite: usage.CacheCreation,
			CacheWrite5m: usage.CacheDetails.FiveMinutes, CacheWrite1h: usage.CacheDetails.OneHour,
			CacheRead: usage.CacheRead, Output: usage.Output, Thinking: usage.OutputDetails.Thinking,
			Speed: usage.Speed, InferenceGeo: usage.InferenceGeo}
		if negative(call.CacheWrite5m, call.CacheWrite1h, call.Thinking) {
			return workmeasure.UsageUnknownFormat
		}
		*events = append(*events, Event{At: message.at, File: files[message.files[0]], Call: &call})
	}
	return nil
}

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

type codexCounter struct {
	last *int64
}

func newCodexCounter() codexCounter { return codexCounter{last: new(int64(0))} }

func (c *codexCounter) growth(now *int64) *int64 {
	var grown *int64
	if now != nil && c.last != nil {
		grown = new(*now - *c.last)
	}
	c.last = now
	return grown
}

type codexEvent struct {
	at        time.Time
	turnModel *string
	totals    *codexUsage
	identity  string
}

func eachCodexEvent(file string, visit func(codexEvent) error) error {
	return eachCompleteLine(file, [][]byte{[]byte(`"token_count"`), []byte(`"turn_context"`), []byte(`"compacted"`)}, func(line []byte) error {
		var entry struct {
			Timestamp string `json:"timestamp"`
			Type      string `json:"type"`
			Payload   struct {
				Type  string `json:"type"`
				Model string `json:"model"`
				Info  *struct {
					Total *codexUsage `json:"total_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			return workmeasure.UsageUnknownFormat
		}
		if entry.Type == "compacted" {
			at, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
			if err != nil {
				return workmeasure.UsageUnknownFormat
			}
			return visit(codexEvent{at: at})
		}
		if entry.Type == "turn_context" {
			return visit(codexEvent{turnModel: &entry.Payload.Model})
		}
		if entry.Type != "event_msg" || entry.Payload.Type != "token_count" || entry.Payload.Info == nil {
			return nil
		}
		at, err := time.Parse(time.RFC3339Nano, entry.Timestamp)
		if err != nil || entry.Payload.Info.Total == nil {
			return workmeasure.UsageUnknownFormat
		}
		identity, err := json.Marshal(entry.Payload.Info.Total.codexTotals)
		if err != nil {
			return workmeasure.UsageUnknownFormat
		}
		return visit(codexEvent{at: at, totals: entry.Payload.Info.Total, identity: entry.Timestamp + " " + string(identity)})
	})
}

func readCodex(files []string, sums *holdings, markers []*marker, zone *time.Location, events *[]Event) error {
	var model string
	input, cached, output, total := newCodexCounter(), newCodexCounter(), newCodexCounter(), newCodexCounter()
	cacheWrite, thinking := newCodexCounter(), newCodexCounter()
	for i, file := range files {
		err := eachCodexEvent(file, func(event codexEvent) error {
			if event.turnModel != nil {
				model = *event.turnModel
				return nil
			}
			now := event.totals
			if now == nil {
				*events = append(*events, Event{At: event.at, File: file, Compaction: &Compaction{}})
				return nil
			}
			write, thought := cacheWrite.growth(now.CacheWrite), thinking.growth(now.Thinking)
			markers[i].add(event.identity)
			in, cache, out, sum := input.growth(now.Input), cached.growth(now.Cached), output.growth(now.Output), total.growth(now.Total)
			if sum == nil {
				sum = sumOf(in, out)
			}
			var fresh *int64
			if uncached := sumOf(in, out); uncached != nil && cache != nil {
				fresh = new(*uncached - *cache)
			}
			if negative(in, cache, out, sum, fresh) {
				return workmeasure.UsageUnknownFormat
			}
			if sum == nil || *sum == 0 {
				return nil
			}
			dailyCache := cache
			if fresh == nil {
				dailyCache = nil
			}
			sums.of([]int{i}).add(event.at, zone, model, fresh, dailyCache, sum)
			var uncached *int64
			if in != nil && cache != nil {
				uncached = new(*in - *cache)
				if write != nil {
					*uncached -= *write
				}
			}
			if negative(uncached, write, thought) {
				return workmeasure.UsageUnknownFormat
			}
			call := Call{ID: event.identity, Model: model, Input: uncached, CacheRead: cache,
				CacheWrite: write, Output: out, Thinking: thought}
			*events = append(*events, Event{At: event.at, File: file, Call: &call})
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
