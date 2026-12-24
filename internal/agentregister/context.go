package agentregister

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

// ClaudeContextMaxAge covers idle agents too: Claude refreshes its status
// line on events such as new messages, with no periodic refresh by default.
const ClaudeContextMaxAge = time.Hour

type contextReading struct {
	Percent    *int      `json:"percent"`
	ObservedAt time.Time `json:"observed_at"`
}

// RecordClaudeContext replaces the last observation for a Claude session.
// A nil percentage marks it unknown. The observation can precede registration.
func (s Store) RecordClaudeContext(session string, percent *int, observedAt time.Time) error {
	path := s.claudeContextPath(session)
	if path == "" {
		return invalidArguments(actorRule)
	}
	if percent != nil && (*percent < 0 || *percent > 100) {
		percent = nil
	}
	_, err := s.writeLocked(func() (Record, error) {
		if previous := readContext(path); previous.ObservedAt.After(observedAt) {
			return Record{}, nil
		}
		data, err := json.Marshal(contextReading{Percent: percent, ObservedAt: observedAt})
		if err != nil {
			return Record{}, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return Record{}, err
		}
		return Record{}, atomicfile.Replace(path, append(data, '\n'), 0o600)
	})
	return err
}

// ClaudeContext reads a fresh observation, preserving a measured zero.
func (s Store) ClaudeContext(session string, now time.Time) (*int, time.Time) {
	path := s.claudeContextPath(session)
	if path == "" {
		return nil, time.Time{}
	}
	reading := readContext(path)
	if age := now.Sub(reading.ObservedAt); age < 0 || age > ClaudeContextMaxAge {
		return nil, time.Time{}
	}
	return reading.Percent, reading.ObservedAt
}

func (s Store) claudeContextPath(session string) string {
	actor := Providers[0] + ":" + session
	if !filepath.IsAbs(s.dir) || !actorPattern.MatchString(actor) {
		return ""
	}
	return filepath.Join(s.dir, "claude-context", fileName(actor))
}

func readContext(path string) contextReading {
	data, err := os.ReadFile(path)
	var reading contextReading
	if err != nil || json.Unmarshal(data, &reading) != nil || reading.ObservedAt.IsZero() ||
		(reading.Percent != nil && (*reading.Percent < 0 || *reading.Percent > 100)) {
		return contextReading{}
	}
	return reading
}
