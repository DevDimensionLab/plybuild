// Package agentchoice is the log of agent choices and starts: who asked,
// the level and the agent's reason, what Ply chose and the quota it chose
// from. It lives in a Project's data category agent-choice, one file per UTC
// day with one JSON line per entry, appended. The log never decides
// anything; a caller warns when it cannot write.
package agentchoice

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Kind is the kind of the log as ply agent choose log shows it.
const Kind = "PlyAgentChoiceLog@1"

// Events of the log. Readers must accept events they do not know.
const (
	EventChoose          = "choose"
	EventAgentStart      = "agent_start"
	EventGoalStart       = "goal_start"
	EventAssignmentStart = "assignment_start"
)

// Quota is one provider as Ply assessed it for the choice: percent left in
// its lowest shared window and capacity per day, both left out when the
// provider is unknown, whether it could be chosen and the code when not.
type Quota struct {
	Provider         string   `json:"provider"`
	RemainingPercent *float64 `json:"remaining_percent,omitempty"`
	CapacityPerDay   *float64 `json:"capacity_per_day,omitempty"`
	Selectable       bool     `json:"selectable"`
	Code             string   `json:"code,omitempty"`
	Unknown          string   `json:"unknown,omitempty"`
}

// Entry is one choice or start. Reason is the agent's reason for the level;
// ChoiceReason is Ply's reason for the provider and model. Code is set, and
// provider and model are left out, when a choice found no model
// (no_provider, no_reviewer); an entry without code has a model.
type Entry struct {
	At           string  `json:"at"`
	Event        string  `json:"event"`
	By           string  `json:"by"`
	Target       string  `json:"target,omitempty"`
	Level        string  `json:"level,omitempty"`
	Reason       string  `json:"reason,omitempty"`
	Provider     string  `json:"provider,omitempty"`
	Model        string  `json:"model,omitempty"`
	Effort       string  `json:"effort,omitempty"`
	ChoiceReason string  `json:"choice_reason,omitempty"`
	Code         string  `json:"code,omitempty"`
	Quota        []Quota `json:"quota,omitempty"`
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
// whose By or Target is name, and the files and lines that are not entries.
// A directory that does not exist holds none.
func Read(dir, name string) ([]Entry, []InvalidLog, error) {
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
			if name == "" || e.By == name || e.Target == name {
				entries = append(entries, e)
			}
		}
	}
	slices.SortStableFunc(entries, func(a, b Entry) int { return strings.Compare(a.At, b.At) })
	return entries, invalid, nil
}
