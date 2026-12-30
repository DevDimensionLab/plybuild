// Package agentchoice is the log of agent choices and starts: who asked,
// the level and the agent's reason, what Ply chose and the quota it chose
// from, the outcome recorded on a choice or start afterwards, how the
// close of an agent that reported done ended, and each start of a closed
// agent's session again. It lives
// in a Project's data category agent-choice, one file per UTC day with one
// JSON line per entry, appended. The log never decides anything; a caller
// warns when it cannot write a choice or start.
package agentchoice

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

// Kind is the kind of the log as ply agent choose log shows it.
const Kind = "PlyAgentChoiceLog@1"

// Events of the log. Readers must accept events they do not know.
const (
	EventChoose          = "choose"
	EventAgentStart      = "agent_start"
	EventGoalStart       = "goal_start"
	EventAssignmentStart = "assignment_start"
	EventAgentClose      = "agent_close"
	EventAgentResume     = "agent_resume"
	EventOutcome         = "outcome"
)

// Fits of an outcome: the level or model was too low, right or too high.
const (
	FitLow  = "low"
	FitOK   = "ok"
	FitHigh = "high"
)

// Fits lists the fits an outcome accepts.
var Fits = []string{FitLow, FitOK, FitHigh}

// Unknown is the summary key of an entry without a level or model.
const Unknown = "unknown"

var idPattern = regexp.MustCompile(`^ch_[0-9a-f]{12}$`)

// NewID is a random id for a new entry.
func NewID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "ch_" + hex.EncodeToString(b)
}

// ValidID tells whether id has the form NewID gives.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Quota is one provider as Ply assessed it for the choice: percent left in
// its lowest shared window and capacity per day, both left out when the
// provider is unknown, whether it could be chosen and the code when not, and
// the reserve its capacity counted, null when none (and in entries written
// before it was logged).
type Quota struct {
	Provider         string         `json:"provider"`
	RemainingPercent *float64       `json:"remaining_percent,omitempty"`
	CapacityPerDay   *float64       `json:"capacity_per_day,omitempty"`
	Selectable       bool           `json:"selectable"`
	Code             string         `json:"code,omitempty"`
	Unknown          string         `json:"unknown,omitempty"`
	CountedReserve   *quota.Reserve `json:"counted_reserve"`
}

// Entry is one choice, start or outcome. Reason is the agent's reason for
// the level, or for an outcome; ChoiceReason is Ply's reason for the
// provider and model. Review marks a choose entry for a review. Code is
// set, and provider and model are left out, when a choice found no model
// (no_provider, no_reviewer); an entry without code has a model. An agent_close has the agent as Target, how the close ended
// as Code and why as Reason. An agent_resume has the agent as Target and the
// message that started its session again as Message. Entries written before
// ids have none and get no outcome.
// Choice is the choose entry a start was made from. An outcome has Ref, the
// entry it judges, and LevelFit, ModelFit or both. Outcome is never stored:
// Read sets it to the latest outcome of the entry.
type Entry struct {
	ID           string  `json:"id,omitempty"`
	At           string  `json:"at"`
	Event        string  `json:"event"`
	By           string  `json:"by"`
	Target       string  `json:"target,omitempty"`
	Level        string  `json:"level,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	ReasonCode   string  `json:"reason_code,omitempty"`
	Provider     string  `json:"provider,omitempty"`
	Model        string  `json:"model,omitempty"`
	Effort       string  `json:"effort,omitempty"`
	ChoiceReason string  `json:"choice_reason,omitempty"`
	Review       bool    `json:"review,omitempty"`
	Code         string  `json:"code,omitempty"`
	Quota        []Quota `json:"quota,omitempty"`
	Choice       string  `json:"choice,omitempty"`
	Ref          string  `json:"ref,omitempty"`
	LevelFit     string  `json:"level_fit,omitempty"`
	ModelFit     string  `json:"model_fit,omitempty"`
	Evidence     string  `json:"evidence,omitempty"`
	Message      string  `json:"message,omitempty"`
	Outcome      *Entry  `json:"outcome,omitempty"`
	// Seconds is how long an agent start spent per step: quota (reading
	// quota and choosing), prepare (temp dirs, removal of those of done
	// agents, and build caches) and total (from the command's start until
	// the start is logged: with --here right before folder trust and the
	// agent, in a tab after the agent got its prompt).
	Seconds map[string]float64 `json:"seconds,omitempty"`
}

// InvalidLog is a file, or a line of one, that is not a log entry.
type InvalidLog struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

const suffix = ".jsonl"

// Append adds e to the file of its UTC day in dir. One write of one line to
// a file opened for appending keeps concurrent writers from losing entries.
func Append(dir string, e Entry) error {
	at, err := time.Parse(time.RFC3339, e.At)
	if err != nil || e.Event == "" {
		return errors.New("an agent choice needs its time and event")
	}
	e.Outcome = nil
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, at.UTC().Format(time.DateOnly)+suffix)
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("the agent choice log %s is not a regular file", filepath.Base(path))
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	return errors.Join(err, file.Close())
}

// Read returns the entries in dir ordered by time, all of them or those
// whose By or Target is name with the outcomes of those, and the files and
// lines that are not entries. A directory that does not exist holds none.
// Each entry with an outcome gets the latest one as Outcome, and a start
// without a level gets the level of the choice it names.
func Read(dir, name string) ([]Entry, []InvalidLog, error) {
	return read(dir, name, time.Time{})
}

// ReadFrom is Read for every name, of the UTC days from the day of from on.
func ReadFrom(dir string, from time.Time) ([]Entry, []InvalidLog, error) {
	return read(dir, "", from)
}

// Day is the UTC day of a log file, and whether its name is one.
func Day(file string) (time.Time, bool) {
	day, err := time.Parse(time.DateOnly, strings.TrimSuffix(file, suffix))
	return day, err == nil && strings.HasSuffix(file, suffix)
}

func read(dir, name string, from time.Time) ([]Entry, []InvalidLog, error) {
	entries, invalid := []Entry{}, []InvalidLog{}
	files, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return entries, invalid, nil
	}
	if err != nil {
		return nil, nil, errors.New("could not read the agent choice log directory")
	}
	for _, file := range files {
		if !strings.HasSuffix(file.Name(), suffix) {
			continue
		}
		if day, dated := Day(file.Name()); dated && day.Before(from.UTC().Truncate(24*time.Hour)) {
			continue
		}
		if !file.Type().IsRegular() {
			invalid = append(invalid, InvalidLog{File: file.Name(), Error: "not a regular file"})
			continue
		}
		contents, err := os.ReadFile(filepath.Join(dir, file.Name()))
		if err != nil {
			invalid = append(invalid, InvalidLog{File: file.Name(), Error: "cannot be read"})
			continue
		}
		scanner := bufio.NewScanner(bytes.NewReader(contents))
		scanner.Buffer(nil, len(contents)+1)
		for n := 1; scanner.Scan(); n++ {
			if len(bytes.TrimSpace(scanner.Bytes())) == 0 {
				continue
			}
			var e Entry
			if json.Unmarshal(scanner.Bytes(), &e) != nil || e.At == "" || e.Event == "" {
				invalid = append(invalid, InvalidLog{File: file.Name(), Error: fmt.Sprintf("line %d is not an agent choice", n)})
				continue
			}
			entries = append(entries, e)
		}
	}
	slices.SortStableFunc(entries, func(a, b Entry) int { return strings.Compare(a.At, b.At) })
	link(entries)
	if name == "" {
		return entries, invalid, nil
	}
	named := map[string]bool{}
	for _, e := range entries {
		if e.Event != EventOutcome && e.ID != "" && (e.By == name || e.Target == name) {
			named[e.ID] = true
		}
	}
	kept := []Entry{}
	for _, e := range entries {
		if e.Event == EventOutcome && named[e.Ref] || e.Event != EventOutcome && (e.By == name || e.Target == name) {
			kept = append(kept, e)
		}
	}
	return kept, invalid, nil
}

// link sets each entry's latest outcome, entries being in time order, and
// the level of a start from its choice.
func link(entries []Entry) {
	byID := map[string]int{}
	for i, e := range entries {
		if e.ID != "" && e.Event != EventOutcome {
			byID[e.ID] = i
		}
	}
	for _, e := range entries {
		if i, ok := byID[e.Ref]; ok && e.Event == EventOutcome {
			outcome := e
			entries[i].Outcome = &outcome
		}
	}
	for i, e := range entries {
		if c, ok := byID[e.Choice]; ok && e.Level == "" && entries[c].Event == EventChoose {
			entries[i].Level = entries[c].Level
		}
	}
}

// Find returns the choice or start in dir whose id is id.
func Find(dir, id string) (Entry, bool, error) {
	entries, _, err := Read(dir, "")
	if err != nil || id == "" {
		return Entry{}, false, err
	}
	for _, e := range entries {
		if e.ID == id && e.Event != EventOutcome {
			return e, true, nil
		}
	}
	return Entry{}, false, nil
}

// FitCount counts outcomes by fit.
type FitCount struct {
	Low  int `json:"low"`
	OK   int `json:"ok"`
	High int `json:"high"`
}

func (c *FitCount) add(fit string) {
	switch fit {
	case FitLow:
		c.Low++
	case FitOK:
		c.OK++
	case FitHigh:
		c.High++
	}
}

// Summary counts the latest outcome of each entry: its level fit per level
// and its model fit per model, Unknown where the entry has none.
type Summary struct {
	Levels map[string]FitCount `json:"levels"`
	Models map[string]FitCount `json:"models"`
}

// Summarize counts the outcomes of entries as Read returns them.
func Summarize(entries []Entry) Summary {
	s := Summary{Levels: map[string]FitCount{}, Models: map[string]FitCount{}}
	count := func(m map[string]FitCount, key, fit string) {
		if fit == "" {
			return
		}
		if key == "" {
			key = Unknown
		}
		c := m[key]
		c.add(fit)
		m[key] = c
	}
	for _, e := range entries {
		if e.Outcome != nil {
			count(s.Levels, e.Level, e.Outcome.LevelFit)
			count(s.Models, e.Model, e.Outcome.ModelFit)
		}
	}
	return s
}
