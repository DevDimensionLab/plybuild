package plannerusage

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

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// ContextChange is a session's context use, in percent, when its status line
// showed a new percentage or the first one of a date in TimeZone.
type ContextChange struct {
	Actor   string    `json:"actor"`
	At      time.Time `json:"at"`
	Percent int       `json:"percent"`
}

// ContextHistory keeps the context changes of the dates of the report, one
// file per date, on the machine that observed them.
type ContextHistory struct {
	dir string
}

func OpenContextHistory(stateRoot string) ContextHistory {
	return ContextHistory{dir: filepath.Join(stateRoot, "ply", "planner-context")}
}

const contextFileSuffix = ".jsonl"

func (h ContextHistory) Record(actor string, percent int, at time.Time) error {
	zone, err := time.LoadLocation(TimeZone)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(filepath.Join(h.dir, "lock"), filelock.Options{})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	path := filepath.Join(h.dir, at.In(zone).Format(time.DateOnly)+contextFileSuffix)
	changes, finished, err := readContextFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		err = h.dropBefore(FirstDate(at, zone))
	}
	if err != nil {
		return err
	}
	for _, change := range slices.Backward(changes) {
		if change.Actor == actor {
			if change.Percent == percent || change.At.After(at) {
				return nil
			}
			break
		}
	}
	line, err := json.Marshal(ContextChange{Actor: actor, At: at.UTC(), Percent: percent})
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err = file.Truncate(finished); err == nil {
		_, err = file.WriteAt(append(line, '\n'), finished)
	}
	return errors.Join(err, file.Close())
}

func (h ContextHistory) dropBefore(first time.Time) error {
	entries, err := os.ReadDir(h.dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		date, found := strings.CutSuffix(entry.Name(), contextFileSuffix)
		if found && date < first.Format(time.DateOnly) {
			if err := os.Remove(filepath.Join(h.dir, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// Read gives the changes of the dates from the date of from on, ordered by
// the time they were read.
func (h ContextHistory) Read(from time.Time) ([]ContextChange, error) {
	zone, err := time.LoadLocation(TimeZone)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(h.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []ContextChange{}, nil
	}
	if err != nil {
		return nil, err
	}
	changes := []ContextChange{}
	for _, entry := range entries {
		date, found := strings.CutSuffix(entry.Name(), contextFileSuffix)
		if !found || date < from.In(zone).Format(time.DateOnly) {
			continue
		}
		read, _, err := readContextFile(filepath.Join(h.dir, entry.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		changes = append(changes, read...)
	}
	slices.SortStableFunc(changes, func(a, b ContextChange) int { return a.At.Compare(b.At) })
	return changes, nil
}

// readContextFile leaves out a last line without its newline, a write that
// did not finish, and gives where the finished lines end: the next write
// goes there.
func readContextFile(path string) ([]ContextChange, int64, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, err
	}
	finished := bytes.LastIndexByte(contents, '\n') + 1
	var changes []ContextChange
	lines := bufio.NewScanner(bytes.NewReader(contents[:finished]))
	for lines.Scan() {
		var change ContextChange
		if err := json.Unmarshal(lines.Bytes(), &change); err != nil || change.Actor == "" || change.At.IsZero() {
			return nil, 0, fmt.Errorf("the context history %s has a line that is not a context change", filepath.Base(path))
		}
		changes = append(changes, change)
	}
	return changes, int64(finished), lines.Err()
}
