package plannerusage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

const callsDirectory = "calls"

func (s Store) callDates() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, callsDirectory))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dates []string
	for _, entry := range entries {
		if _, err := time.Parse(time.DateOnly, entry.Name()); err == nil && entry.IsDir() {
			dates = append(dates, entry.Name())
		}
	}
	return dates, nil
}

func (s Store) dropCallsBefore(first string) error {
	dates, err := s.callDates()
	if err != nil {
		return err
	}
	for _, date := range dates {
		if date < first {
			if err := os.RemoveAll(filepath.Join(s.dir, callsDirectory, date)); err != nil {
				return err
			}
		}
	}
	return nil
}

type eventKey struct {
	id   string
	file string
	at   time.Time
}

func keyOfEvent(e workmeasure.Event) eventKey {
	if e.Call != nil {
		return eventKey{id: e.Call.ID}
	}
	return eventKey{file: e.File, at: e.At.UTC()}
}

func (s Store) keepCalls(actor string, read []workmeasure.Event, from time.Time) error {
	if len(read) == 0 {
		return nil
	}
	dates, err := s.callDates()
	if err != nil {
		return err
	}
	name := workmeasure.SessionRef(actor) + ".jsonl"
	first := from.Format(time.DateOnly)
	stored := map[string][]byte{}
	union := map[eventKey]workmeasure.Event{}
	for _, date := range dates {
		raw, err := os.ReadFile(filepath.Join(s.dir, callsDirectory, date, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		stored[date] = raw
		events, err := decodeCalls(raw, name, date)
		if err != nil {
			return err
		}
		for _, event := range events {
			union[keyOfEvent(event)] = event
		}
	}
	for _, event := range read {
		union[keyOfEvent(event)] = event
	}
	perDate := map[string][]workmeasure.Event{}
	for _, event := range union {
		date := event.At.In(from.Location()).Format(time.DateOnly)
		if date >= first {
			perDate[date] = append(perDate[date], event)
		}
	}
	for date, events := range perDate {
		slices.SortStableFunc(events, workmeasure.CompareEvents)
		var contents bytes.Buffer
		encoder := json.NewEncoder(&contents)
		for _, event := range events {
			if err := encoder.Encode(event); err != nil {
				return err
			}
		}
		if bytes.Equal(contents.Bytes(), stored[date]) {
			continue
		}
		dir := filepath.Join(s.dir, callsDirectory, date)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		if err := atomicfile.Replace(filepath.Join(dir, name), contents.Bytes(), 0o600); err != nil {
			return err
		}
	}
	for date := range stored {
		if len(perDate[date]) == 0 {
			if err := os.Remove(filepath.Join(s.dir, callsDirectory, date, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

func decodeCalls(raw []byte, name, date string) ([]workmeasure.Event, error) {
	var events []workmeasure.Event
	for line := range bytes.SplitSeq(bytes.TrimSuffix(raw, []byte{'\n'}), []byte{'\n'}) {
		var event workmeasure.Event
		if json.Unmarshal(line, &event) != nil || event.At.IsZero() || event.File == "" ||
			(event.Call == nil) == (event.Compaction == nil) || (event.Call != nil && event.Call.ID == "") {
			return nil, fmt.Errorf("planner usage calls for %s on %s are invalid", name, date)
		}
		events = append(events, event)
	}
	return events, nil
}

func (s Store) readCalls(ref, date string) ([]workmeasure.Event, error) {
	name := ref + ".jsonl"
	raw, err := os.ReadFile(filepath.Join(s.dir, callsDirectory, date, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeCalls(raw, name, date)
}
