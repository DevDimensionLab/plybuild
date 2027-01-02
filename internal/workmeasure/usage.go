package workmeasure

import (
	"errors"
	"fmt"
	"io/fs"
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
	reading, err := ReadSession(actor, files, nil)
	if err != nil {
		return SessionUsage{}, err
	}
	if !reading.foundUsage {
		return SessionUsage{}, UsageNone
	}
	prices, err := DefaultPrices()
	if err != nil {
		return SessionUsage{}, err
	}
	zone, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		return SessionUsage{}, err
	}
	usage := SessionUsage{StartDir: reading.StartDir, FirstUsageAt: reading.FirstUsageAt, AtRest: reading.AtRest}
	if reading.codexLatest != nil {
		return usage.measureCodex(reading, prices, zone)
	}
	if reading.incompleteClaudeUsage {
		return SessionUsage{}, UsageUnknownFormat
	}
	usage.Amounts = zeroTokenAmounts()
	for _, measured := range reading.Calls {
		call := measured.Call
		for _, part := range []*int64{call.Input, call.CacheWrite, call.CacheRead, call.Output} {
			if part != nil {
				usage.Total += *part
			}
		}
		usage.Amounts.add(TokenAmounts{Input: call.Input, CacheWrite: call.CacheWrite, CacheRead: call.CacheRead,
			Output: call.Output, CostUSD: prices.CostUSD(providerClaude, measured.At.In(zone).Format(time.DateOnly), *call)})
	}
	return usage, nil
}

func (u SessionUsage) measureCodex(reading SessionReading, prices PriceList, zone *time.Location) (SessionUsage, error) {
	if reading.negativeCodexCounter {
		return SessionUsage{}, UsageUnknownFormat
	}
	cost := new(0.0)
	for i, measured := range reading.Calls {
		total := measured.ReportedTotal
		if total == nil || *total < u.Total {
			return SessionUsage{}, UsageUnknownFormat
		}
		if i == 0 || *total > u.Total {
			call := *measured.Call
			call.Input = knownNonnegative(call.Input)
			cost = SumKnown(cost, prices.CostUSD(providerCodex, measured.At.In(zone).Format(time.DateOnly), call))
		}
		u.Total = *total
	}
	last := reading.codexLatest.call("", "")
	u.Amounts = TokenAmounts{Input: knownNonnegative(last.Input), CacheWrite: last.CacheWrite, CacheRead: last.CacheRead,
		Output: last.Output, CostUSD: cost}
	if split := SumKnown(u.Amounts.Input, last.CacheWrite, last.CacheRead, last.Output); split != nil && *split != u.Total {
		u.Amounts.Input = nil
	}
	return u, nil
}
