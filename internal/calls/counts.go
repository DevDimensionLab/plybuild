package calls

import (
	"cmp"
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

type Durations struct {
	Under50MS int `json:"under_50ms"`
	MS50To200 int `json:"50ms_to_200ms"`
	MS200To1S int `json:"200ms_to_1s"`
	S1To5     int `json:"1s_to_5s"`
	S5AndOver int `json:"5s_and_over"`
}

func (d Durations) text() string {
	return fmt.Sprintf("%8d %9d %9d %8d %7d", d.Under50MS, d.MS50To200, d.MS200To1S, d.S1To5, d.S5AndOver)
}

type totals struct {
	Calls         int       `json:"calls"`
	DurationMSSum int64     `json:"duration_ms_sum"`
	StdoutBytes   int64     `json:"stdout_bytes"`
	Durations     Durations `json:"durations"`
}

func countLine(line Line) totals {
	t := totals{Calls: 1, DurationMSSum: line.DurationMS, StdoutBytes: line.StdoutBytes}
	switch {
	case line.DurationMS < 50:
		t.Durations.Under50MS = 1
	case line.DurationMS < 200:
		t.Durations.MS50To200 = 1
	case line.DurationMS < 1000:
		t.Durations.MS200To1S = 1
	case line.DurationMS < 5000:
		t.Durations.S1To5 = 1
	default:
		t.Durations.S5AndOver = 1
	}
	return t
}

func (t *totals) add(other totals) {
	t.Calls += other.Calls
	t.DurationMSSum += other.DurationMSSum
	t.StdoutBytes += other.StdoutBytes
	t.Durations.Under50MS += other.Durations.Under50MS
	t.Durations.MS50To200 += other.Durations.MS50To200
	t.Durations.MS200To1S += other.Durations.MS200To1S
	t.Durations.S1To5 += other.Durations.S1To5
	t.Durations.S5AndOver += other.Durations.S5AndOver
}

type countKey struct {
	Start   time.Time `json:"start"`
	Command string    `json:"command"`
	Caller  string    `json:"caller"`
}

type countRow struct {
	countKey
	totals
}

func callFile(entry fs.DirEntry) (day, suffix string) {
	if !entry.Type().IsRegular() {
		return "", ""
	}
	for _, suffix := range []string{countSuffix, lineSuffix} {
		if day, found := strings.CutSuffix(entry.Name(), suffix); found && dayFile.MatchString(day) {
			return day, suffix
		}
	}
	return "", ""
}

func rollup(dir string, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	oldest := now.Add(-3 * dayLength).Format(dayForm)
	yesterday := now.Add(-dayLength).Format(dayForm)
	var errs []error
	for _, entry := range entries {
		day, suffix := callFile(entry)
		if suffix == "" {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		switch {
		case day < oldest:
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				errs = append(errs, err)
			}
		case suffix == lineSuffix && day < yesterday:
			if err := convertDay(path, filepath.Join(dir, day+countSuffix)); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func convertDay(path, target string) error {
	info, err := os.Lstat(target)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("count file is not a regular file: %s", target)
		}
		return os.Remove(path)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	counts := map[countKey]*totals{}
	unreadable := readRows(file, err, path, func(line Line) {
		key := countKey{Start: line.At.UTC().Truncate(HalfHour), Command: line.Command, Caller: line.Caller}
		if counts[key] == nil {
			counts[key] = &totals{}
		}
		counts[key].add(countLine(line))
	})
	if len(unreadable) > 0 {
		return fmt.Errorf("cannot convert %s: %d unreadable entries", path, len(unreadable))
	}
	keys := make([]countKey, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b countKey) int {
		return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.Command, b.Command), cmp.Compare(a.Caller, b.Caller))
	})
	temporary, err := os.CreateTemp(filepath.Dir(target), ".counts-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	encoder := json.NewEncoder(temporary)
	for _, key := range keys {
		if err := encoder.Encode(countRow{countKey: key, totals: *counts[key]}); err != nil {
			return errors.Join(err, temporary.Close())
		}
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), target); err != nil {
		return err
	}
	return os.Remove(path)
}
