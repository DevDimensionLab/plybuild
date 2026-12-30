package workmeasure

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	FirstUsageAt time.Time
	StartDir     string
	AtRest       bool
}

func ReadUsage(actor string, files []string) (SessionUsage, error) {
	provider, _, _ := strings.Cut(actor, ":")
	usage := SessionUsage{AtRest: true}
	var found bool
	var err error
	switch provider {
	case providerClaude:
		found, err = usage.readClaude(files)
	case providerCodex:
		found, err = usage.readCodex(files)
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

func (u *SessionUsage) usedAt(stamp, dir string) error {
	at, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return UsageUnknownFormat
	}
	if u.FirstUsageAt.IsZero() || at.Before(u.FirstUsageAt) {
		u.FirstUsageAt = at
		if dir != "" {
			u.StartDir = dir
		}
	}
	return nil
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

var claudeTurnEnds = []string{"end_turn", "stop_sequence", "max_tokens", "refusal"}

func (u *SessionUsage) readClaude(files []string) (bool, error) {
	messages := map[string]int64{}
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
				StopReason string `json:"stop_reason"`
				Usage      *struct {
					Input         *tokens `json:"input_tokens"`
					CacheCreation tokens  `json:"cache_creation_input_tokens"`
					CacheRead     tokens  `json:"cache_read_input_tokens"`
					Output        *tokens `json:"output_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(entry.Message, &message); err != nil || message.ID == "" || message.Usage == nil || message.Usage.Input == nil || message.Usage.Output == nil {
				return UsageUnknownFormat
			}
			usage := message.Usage
			messages[message.ID] = int64(*usage.Input + usage.CacheCreation + usage.CacheRead + *usage.Output)
			turnEnded = slices.Contains(claudeTurnEnds, message.StopReason)
			return u.usedAt(entry.Timestamp, entry.Cwd)
		})
		if err != nil {
			return false, err
		}
		u.AtRest = u.AtRest && (turnEnded || !ownTurns)
	}
	for _, n := range messages {
		u.Total += n
	}
	return len(messages) > 0, nil
}

func (u *SessionUsage) readCodex(files []string) (bool, error) {
	found := false
	for _, file := range files {
		turnEnded := false
		err := u.eachCompleteLine(file, [][]byte{[]byte(`"token_count"`), []byte(`"session_meta"`), []byte(`"task_started"`), []byte(`"task_complete"`)}, func(line []byte) error {
			var entry struct {
				Type      string `json:"type"`
				Timestamp string `json:"timestamp"`
				Payload   struct {
					Type string `json:"type"`
					Cwd  string `json:"cwd"`
					Info *struct {
						Total *struct {
							Total *tokens `json:"total_tokens"`
						} `json:"total_token_usage"`
					} `json:"info"`
				} `json:"payload"`
			}
			if err := json.Unmarshal(line, &entry); err != nil {
				return UsageUnknownFormat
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
			u.Total, found = int64(*total.Total), true
			return u.usedAt(entry.Timestamp, "")
		})
		if err != nil {
			return false, err
		}
		u.AtRest = u.AtRest && turnEnded
	}
	return found, nil
}
