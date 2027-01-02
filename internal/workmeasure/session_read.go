package workmeasure

import (
	"bufio"
	"bytes"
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
)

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

type SessionStart struct {
	FirstEventAt time.Time
	Model        string
}

type SessionCall struct {
	Event
	Files         []int
	NewTokens     *int64
	Total         *int64
	ReportedTotal *int64
	InvalidCounts bool
}

type SessionReading struct {
	SessionStart
	FirstUsageAt          time.Time
	StartDir              string
	AtRest                bool
	Files                 []FileMarks
	Calls                 []SessionCall
	Compactions           []Event
	CompactionError       error
	foundUsage            bool
	incompleteClaudeUsage bool
	negativeCodexCounter  bool
	codexLatest           *codexUsage
}

func (r *SessionReading) usedAt(at time.Time, dir string) {
	r.foundUsage = true
	if r.FirstUsageAt.IsZero() || at.Before(r.FirstUsageAt) {
		r.FirstUsageAt = at
		if dir != "" {
			r.StartDir = dir
		}
	}
}

func firstEventTime(line []byte) time.Time {
	var entry struct {
		Timestamp string `json:"timestamp"`
	}
	if json.Unmarshal(line, &entry) != nil {
		return time.Time{}
	}
	at, _ := time.Parse(time.RFC3339Nano, entry.Timestamp)
	return at
}

func eachCompleteLine(file string, visit func(line []byte) error) (bool, error) {
	f, err := os.Open(file)
	if errors.Is(err, fs.ErrNotExist) {
		return false, UsageSessionFileMissing
	}
	if err != nil {
		return false, UsageUnreadable
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			return len(line) == 0, nil
		}
		if err != nil {
			return false, UsageUnreadable
		}
		if err := visit(line); err != nil {
			return false, err
		}
	}
}

func containsEvent(line []byte, names ...[]byte) bool {
	return slices.ContainsFunc(names, func(name []byte) bool { return bytes.Contains(line, name) })
}

func timestamp(raw string) (time.Time, error) {
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, UsageUnknownFormat
	}
	return at, nil
}

func negative(values ...*int64) bool {
	return slices.ContainsFunc(values, func(value *int64) bool { return value != nil && *value < 0 })
}

func ReadSession(actor string, files []string, prefixes []int) (SessionReading, error) {
	reading := SessionReading{AtRest: true}
	markers := make([]marker, len(files))
	for i, file := range files {
		markers[i] = marker{hash: sha256.New(), wanted: prefixes, marks: FileMarks{Path: file}}
	}
	var err error
	switch provider, _, _ := strings.Cut(actor, ":"); provider {
	case providerClaude:
		err = reading.readClaude(files, markers)
	case providerCodex:
		err = reading.readCodex(files, markers)
	default:
		err = UsageUnsupportedProvider
	}
	if err != nil {
		return SessionReading{}, err
	}
	for _, marker := range markers {
		reading.Files = append(reading.Files, marker.marks)
	}
	return reading, nil
}

func ReadSessionStart(actor, file string) (SessionStart, error) {
	var start SessionStart
	var startModelSettled bool
	provider, _, _ := strings.Cut(actor, ":")
	_, err := eachCompleteLine(file, func(line []byte) error {
		if start.FirstEventAt.IsZero() {
			start.FirstEventAt = firstEventTime(line)
		}
		if !startModelSettled {
			switch provider {
			case providerClaude:
				if containsEvent(line, []byte(`"assistant"`)) {
					entry, err := decodeClaude(line)
					if err != nil {
						return err
					}
					if entry.Type == "assistant" {
						_, call, _, err := entry.call()
						if err != nil {
							return err
						}
						if call.Model != claudeNoModel {
							start.Model, startModelSettled = call.Model, true
						}
					}
				}
			case providerCodex:
				entry, err := decodeCodex(line, codexStartEvents)
				if err != nil {
					return err
				}
				startModelSettled = entry.updateStartModel(&start)
				if startModelSettled {
					if _, err := entry.measurementTime(); err != nil {
						return err
					}
				}
			default:
				return UsageUnsupportedProvider
			}
		}
		if startModelSettled && !start.FirstEventAt.IsZero() {
			return io.EOF
		}
		return nil
	})
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return start, err
}
