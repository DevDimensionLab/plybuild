package workmeasure

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type UsageError string

const (
	UsageSessionFileMissing  UsageError = "session_file_missing"
	UsageUnreadable          UsageError = "unreadable"
	UsageUnknownFormat       UsageError = "unknown_format"
	UsageNone                UsageError = "no_usage"
	UsageUnsupportedProvider UsageError = "unsupported_provider"
	UsageOutsideBinding      UsageError = "use_outside_binding"
	UsageFilesGone           UsageError = "files_gone"
	UsageNoAssignment        UsageError = "no_assignment"
)

func (e UsageError) Error() string { return string(e) }

const (
	providerClaude = "claude"
	providerCodex  = "codex"
)

var sessionPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

type Sessions struct {
	Claude string
	Codex  string
}

func SystemSessions(getenv func(string) string) Sessions {
	s := Sessions{Claude: getenv("CLAUDE_CONFIG_DIR"), Codex: getenv("CODEX_HOME")}
	if s.Claude == "" {
		s.Claude = filepath.Join(getenv("HOME"), ".claude")
	}
	if s.Codex == "" {
		s.Codex = filepath.Join(getenv("HOME"), ".codex")
	}
	return s
}

func (s Sessions) Locate(actor string) ([]string, error) {
	provider, session, _ := strings.Cut(actor, ":")
	var root, pattern string
	switch provider {
	case providerClaude:
		root, pattern = s.Claude, filepath.Join("projects", "*", session+".jsonl")
	case providerCodex:
		root, pattern = s.Codex, filepath.Join("sessions", "*", "*", "*", "rollout-????-??-??T??-??-??-"+session+".jsonl")
	default:
		return nil, UsageUnsupportedProvider
	}
	if root == "" || !sessionPattern.MatchString(session) {
		return nil, UsageSessionFileMissing
	}
	files, err := filepath.Glob(filepath.Join(root, pattern))
	if err != nil || len(files) == 0 {
		return nil, UsageSessionFileMissing
	}
	if provider == providerCodex && len(files) > 1 {
		return nil, UsageUnknownFormat
	}
	return files, nil
}

func Files(actor string, located []string) ([]string, error) {
	files := slices.Clone(located)
	if provider, _, _ := strings.Cut(actor, ":"); provider != providerClaude {
		return files, nil
	}
	for _, main := range located {
		err := filepath.WalkDir(filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents"), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && strings.HasSuffix(path, ".jsonl") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, UsageUnreadable
		}
	}
	return files, nil
}

func Signature(files []string) (string, error) {
	var size, modified int64
	for _, file := range files {
		info, err := os.Stat(file)
		if errors.Is(err, fs.ErrNotExist) {
			return "", UsageSessionFileMissing
		}
		if err != nil {
			return "", UsageUnreadable
		}
		size += info.Size()
		modified = max(modified, info.ModTime().UnixNano())
	}
	return fmt.Sprintf("%d:%d:%d", len(files), size, modified), nil
}

type SessionUsage struct {
	Total        int64
	Amounts      TokenAmounts
	FirstUsageAt time.Time
	StartDir     string
	AtRest       bool
}

func ReadUsage(actor string, files []string) (SessionUsage, error) {
	provider, _, _ := strings.Cut(actor, ":")
	usage := SessionUsage{AtRest: true}
	var found bool
	prices, err := DefaultPrices()
	if err != nil {
		return SessionUsage{}, err
	}
	zone, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		return SessionUsage{}, err
	}
	switch provider {
	case providerClaude:
		found, err = usage.readClaude(files, prices, zone)
	case providerCodex:
		found, err = usage.readCodex(files, prices, zone)
	default:
		return SessionUsage{}, UsageUnsupportedProvider
	}
	if err != nil {
		return SessionUsage{}, err
	}
	if !found {
		return SessionUsage{}, UsageNone
	}
	return usage, nil
}

func (u *SessionUsage) eachCompleteLine(file string, markers [][]byte, visit func(line []byte) error) error {
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return UsageSessionFileMissing
	}
	if err != nil {
		return UsageUnreadable
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			u.AtRest = u.AtRest && len(line) == 0
			return nil
		}
		if err != nil {
			return UsageUnreadable
		}
		if slices.ContainsFunc(markers, func(marker []byte) bool { return bytes.Contains(line, marker) }) {
			if err := visit(line); err != nil {
				return err
			}
		}
	}
}

func (u *SessionUsage) usedAt(stamp, dir string) (time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return time.Time{}, UsageUnknownFormat
	}
	if u.FirstUsageAt.IsZero() || at.Before(u.FirstUsageAt) {
		u.FirstUsageAt = at
		if dir != "" {
			u.StartDir = dir
		}
	}
	return at, nil
}

type tokens int64

func (t *tokens) UnmarshalJSON(raw []byte) error {
	var n int64
	if err := json.Unmarshal(raw, &n); err != nil || n < 0 {
		return UsageUnknownFormat
	}
	*t = tokens(n)
	return nil
}

const ClaudeNoModel = "<synthetic>"

func IsClaudeZeroTokenSynthetic(model string, total *int64) bool {
	return model == ClaudeNoModel && total != nil && *total == 0
}

var claudeTurnEnds = []string{"end_turn", "stop_sequence", "max_tokens", "refusal"}

type measuredMessage struct {
	total int64
	date  string
	usage PriceUsage
}

func (u *SessionUsage) readClaude(files []string, prices PriceList, zone *time.Location) (bool, error) {
	messages := map[string]measuredMessage{}
	for _, file := range files {
		ownTurns := !strings.Contains(file, string(filepath.Separator)+"subagents"+string(filepath.Separator))
		turnEnded := false
		err := u.eachCompleteLine(file, [][]byte{[]byte(`"assistant"`), []byte(`"type":"user"`)}, func(line []byte) error {
			var entry struct {
				Type      string          `json:"type"`
				Timestamp string          `json:"timestamp"`
				Cwd       string          `json:"cwd"`
				Message   json.RawMessage `json:"message"`
			}
			if err := json.Unmarshal(line, &entry); err != nil {
				return UsageUnknownFormat
			}
			if entry.Type == "user" {
				turnEnded = false
			}
			if entry.Type != "assistant" {
				return nil
			}
			var message struct {
				ID         string `json:"id"`
				Model      string `json:"model"`
				StopReason string `json:"stop_reason"`
				Usage      *struct {
					Input         *tokens `json:"input_tokens"`
					CacheCreation *tokens `json:"cache_creation_input_tokens"`
					CacheRead     *tokens `json:"cache_read_input_tokens"`
					Output        *tokens `json:"output_tokens"`
					CacheDetails  struct {
						FiveMinutes *tokens `json:"ephemeral_5m_input_tokens"`
						OneHour     *tokens `json:"ephemeral_1h_input_tokens"`
					} `json:"cache_creation"`
					Speed *string `json:"speed"`
					Geo   *string `json:"inference_geo"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(entry.Message, &message); err != nil || message.ID == "" || message.Usage == nil || message.Usage.Input == nil || message.Usage.Output == nil {
				return UsageUnknownFormat
			}
			usage := message.Usage
			at, err := u.usedAt(entry.Timestamp, entry.Cwd)
			if err != nil {
				return err
			}
			billed := PriceUsage{Model: message.Model, Input: (*int64)(usage.Input), CacheWrite: (*int64)(usage.CacheCreation),
				CacheRead: (*int64)(usage.CacheRead), Output: (*int64)(usage.Output),
				CacheWrite5m: (*int64)(usage.CacheDetails.FiveMinutes), CacheWrite1h: (*int64)(usage.CacheDetails.OneHour),
				Speed: usage.Speed, InferenceGeo: usage.Geo}
			total := int64(*usage.Input + *usage.Output)
			for _, part := range []*int64{billed.CacheWrite, billed.CacheRead} {
				if part != nil {
					total += *part
				}
			}
			messages[message.ID] = measuredMessage{total: total, date: at.In(zone).Format(time.DateOnly), usage: billed}
			turnEnded = slices.Contains(claudeTurnEnds, message.StopReason)
			return nil
		})
		if err != nil {
			return false, err
		}
		u.AtRest = u.AtRest && (turnEnded || !ownTurns)
	}
	u.Amounts = zeroTokenAmounts()
	for _, id := range slices.Sorted(maps.Keys(messages)) {
		message := messages[id]
		billed := message.usage
		u.Total += message.total
		measuredTotal := addKnown(addKnown(billed.Input, billed.Output), addKnown(billed.CacheWrite, billed.CacheRead))
		if IsClaudeZeroTokenSynthetic(billed.Model, measuredTotal) {
			continue
		}
		u.Amounts.add(TokenAmounts{Input: billed.Input, CacheWrite: billed.CacheWrite, CacheRead: billed.CacheRead,
			Output: billed.Output, CostUSD: prices.CostUSD(providerClaude, message.date, billed)})
	}
	return len(messages) > 0, nil
}

type codexUsage struct {
	Input      *tokens `json:"input_tokens"`
	CacheWrite *tokens `json:"cache_write_input_tokens"`
	CacheRead  *tokens `json:"cached_input_tokens"`
	Output     *tokens `json:"output_tokens"`
	Total      *tokens `json:"total_tokens"`
}

func (u *SessionUsage) readCodex(files []string, prices PriceList, zone *time.Location) (bool, error) {
	found := false
	last := codexUsage{Input: new(tokens(0)), CacheWrite: new(tokens(0)), CacheRead: new(tokens(0)), Output: new(tokens(0))}
	var model string
	cost := new(0.0)
	for _, file := range files {
		turnEnded := false
		err := u.eachCompleteLine(file, [][]byte{[]byte(`"token_count"`), []byte(`"session_meta"`), []byte(`"task_started"`), []byte(`"task_complete"`), []byte(`"turn_context"`)}, func(line []byte) error {
			var entry struct {
				Type      string `json:"type"`
				Timestamp string `json:"timestamp"`
				Payload   struct {
					Type  string `json:"type"`
					Cwd   string `json:"cwd"`
					Model string `json:"model"`
					Info  *struct {
						Total *codexUsage `json:"total_token_usage"`
					} `json:"info"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(line, &entry); err != nil {
				return UsageUnknownFormat
			}
			if entry.Type == "turn_context" {
				model = entry.Payload.Model
			}
			if entry.Type == "session_meta" && u.StartDir == "" {
				u.StartDir = entry.Payload.Cwd
			}
			if entry.Type == "event_msg" && (entry.Payload.Type == "task_started" || entry.Payload.Type == "task_complete") {
				turnEnded = entry.Payload.Type == "task_complete"
			}
			if entry.Type != "event_msg" || entry.Payload.Type != "token_count" || entry.Payload.Info == nil {
				return nil
			}
			total := entry.Payload.Info.Total
			if total == nil || total.Total == nil || int64(*total.Total) < u.Total {
				return UsageUnknownFormat
			}
			at, err := u.usedAt(entry.Timestamp, "")
			if err != nil {
				return err
			}
			if !found || int64(*total.Total) > u.Total {
				write := codexGrowth(last.CacheWrite, total.CacheWrite)
				read := codexGrowth(last.CacheRead, total.CacheRead)
				input := uncachedInput(codexGrowth(last.Input, total.Input), read, write)
				out := codexGrowth(last.Output, total.Output)
				cost = addKnown(cost, prices.CostUSD(providerCodex, at.In(zone).Format(time.DateOnly),
					PriceUsage{Model: model, Input: input, CacheWrite: write, CacheRead: read, Output: out}))
			}
			last = *total
			u.Total, found = int64(*total.Total), true
			return nil
		})
		if err != nil {
			return false, err
		}
		u.AtRest = u.AtRest && turnEnded
	}
	if found {
		u.Amounts = TokenAmounts{CacheWrite: (*int64)(last.CacheWrite), CacheRead: (*int64)(last.CacheRead),
			Output: (*int64)(last.Output), CostUSD: cost}
		u.Amounts.Input = uncachedInput((*int64)(last.Input), u.Amounts.CacheRead, u.Amounts.CacheWrite)
		if write, read, output := u.Amounts.CacheWrite, u.Amounts.CacheRead, u.Amounts.Output; u.Amounts.Input != nil &&
			write != nil && read != nil && output != nil && *u.Amounts.Input+*write+*read+*output != u.Total {
			u.Amounts.Input = nil
		}
	}
	return found, nil
}

func codexGrowth(previous, next *tokens) *int64 {
	if previous == nil || next == nil || *next < *previous {
		return nil
	}
	return new(int64(*next - *previous))
}

func uncachedInput(input, read, write *int64) *int64 {
	if input == nil || read == nil {
		return nil
	}
	net := *input - *read
	if write != nil {
		net -= *write
	}
	if net < 0 {
		return nil
	}
	return &net
}
