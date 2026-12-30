package workmeasure

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

type Store struct {
	dir string
}

func Open(dir string) Store { return Store{dir: dir} }

type Observation struct {
	At    time.Time
	Items []ItemObservation
}

type ItemObservation struct {
	ID    string
	Phase backlog.PipelinePhase
}

type ItemMeasurement struct {
	Runs []PhaseRun `json:"runs"`
}

type roundState struct {
	FailedAt  time.Time            `json:"failed_at"`
	Items     []string             `json:"items"`
	Unwritten map[string]time.Time `json:"unwritten,omitempty"`
}

const roundFile = "round.json"

var itemFilePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func itemPath(id string) string { return filepath.Join("items", id+".json") }

func (s Store) locked(run func() error) (err error) {
	lock, err := filelock.Acquire(filepath.Join(s.dir, "write.lock"), filelock.Options{})
	if err != nil {
		return err
	}
	defer func() {
		if e := lock.Release(); e != nil {
			err = errors.Join(err, e)
		}
	}()
	return run()
}

func (s Store) Record(o Observation) error {
	if len(o.Items) == 0 {
		if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Join(s.dir, "items"), 0o700); err != nil {
		return err
	}
	return s.locked(func() error {
		at := o.At.UTC().Truncate(time.Second)
		var state roundState
		rawState, err := s.read(roundFile, &state)
		if err != nil {
			return err
		}
		var failures []error
		store := func(id string, change func([]PhaseRun) []PhaseRun) bool {
			var m ItemMeasurement
			raw, err := s.read(itemPath(id), &m)
			if err == nil {
				m.Runs = change(m.Runs)
				err = s.write(itemPath(id), raw, m)
			}
			if err != nil {
				failures = append(failures, err)
				if _, kept := state.Unwritten[id]; !kept {
					if state.Unwritten == nil {
						state.Unwritten = map[string]time.Time{}
					}
					state.Unwritten[id] = at
				}
				return false
			}
			delete(state.Unwritten, id)
			return true
		}
		observed := []string{}
		for _, item := range o.Items {
			if !itemFilePattern.MatchString(item.ID) {
				failures = append(failures, fmt.Errorf("measurement of item %q: invalid ID", item.ID))
				continue
			}
			failedAt := state.FailedAt
			if unwritten, found := state.Unwritten[item.ID]; found {
				failedAt = unwritten
			}
			if store(item.ID, func(runs []PhaseRun) []PhaseRun { return ObservePhase(runs, item.Phase, at, failedAt) }) {
				observed = append(observed, item.ID)
			}
		}
		for id, failedAt := range maps.Clone(state.Unwritten) {
			if !slices.Contains(observed, id) && failedAt.Before(at) {
				store(id, func(runs []PhaseRun) []PhaseRun { return InterruptPhase(runs, failedAt) })
			}
		}
		slices.Sort(observed)
		state.Items = observed
		return errors.Join(append(failures, s.write(roundFile, rawState, state))...)
	})
}

func (s Store) RecordFailedRound(at time.Time) error {
	if _, err := os.Stat(filepath.Join(s.dir, roundFile)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return s.locked(func() error {
		at = at.UTC().Truncate(time.Second)
		var state roundState
		rawState, err := s.read(roundFile, &state)
		if err != nil || !at.After(state.FailedAt) {
			return err
		}
		var failures []error
		for _, id := range state.Items {
			var item ItemMeasurement
			raw, err := s.read(itemPath(id), &item)
			if err == nil {
				item.Runs = InterruptPhase(item.Runs, at)
				err = s.write(itemPath(id), raw, item)
			}
			failures = append(failures, err)
		}
		state.FailedAt, state.Items = at, []string{}
		return errors.Join(append(failures, s.write(roundFile, rawState, state))...)
	})
}

func (s Store) read(path string, value any) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, value); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return raw, nil
}

func (s Store) write(path string, previous []byte, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if bytes.Equal(raw, previous) {
		return nil
	}
	return atomicfile.Replace(filepath.Join(s.dir, path), raw, 0o600)
}

func (s Store) Read() (map[string]ItemMeasurement, error) {
	items := map[string]ItemMeasurement{}
	entries, err := os.ReadDir(filepath.Join(s.dir, "items"))
	if errors.Is(err, fs.ErrNotExist) {
		return items, nil
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		id, isItem := strings.CutSuffix(entry.Name(), ".json")
		if !isItem || !itemFilePattern.MatchString(id) {
			continue
		}
		var item ItemMeasurement
		raw, err := s.read(itemPath(id), &item)
		if err != nil {
			return nil, err
		}
		if raw != nil {
			items[id] = item
		}
	}
	return items, nil
}
