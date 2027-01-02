// Package calls is the machine's log of ply runs: one JSON line per run in
// one file per UTC day, followed by half-hour counts for older days.
package calls

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	Kind        = "PlyMachineCalls@1"
	CallerEnv   = "PLY_CALLER"
	Dir         = "ply/calls"
	Owner       = "owner"
	dayForm     = "2006-01-02"
	lineSuffix  = ".jsonl"
	countSuffix = ".counts.jsonl"
	HalfHour    = 30 * time.Minute
	dayLength   = 24 * time.Hour
)

const (
	envPrefix     = "env:"
	loopRunPrefix = "loop-run:"
	loopPrefix    = "loop"
)

var (
	callerToken = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	errorToken  = regexp.MustCompile(`^[a-z_]+$`)
	dayFile     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

type Line struct {
	At          time.Time `json:"at"`
	Command     string    `json:"command"`
	Caller      string    `json:"caller"`
	DurationMS  int64     `json:"duration_ms"`
	Exit        int       `json:"exit"`
	Error       *string   `json:"error"`
	StdoutBytes int64     `json:"stdout_bytes"`
}

func Caller(env, loopRun, actor string) string {
	switch {
	case callerToken.MatchString(env):
		return envPrefix + env
	case loopRun != "":
		return loopRunPrefix + loopRun
	case actor != "":
		return actor
	}
	return Owner
}

func ErrorCode(err error) *string {
	if err == nil {
		return nil
	}
	code, _, found := strings.Cut(err.Error(), ":")
	if !found || !errorToken.MatchString(code) {
		return nil
	}
	return &code
}

func Append(dir string, line Line) (logged bool, err error) {
	line.At = line.At.UTC().Truncate(time.Second)
	data, err := json.Marshal(line)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	path := filepath.Join(dir, line.At.Format(dayForm)+lineSuffix)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
	created := err == nil
	if errors.Is(err, fs.ErrExist) {
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if err != nil {
		return false, err
	}
	_, err = file.Write(append(data, '\n'))
	if err = errors.Join(err, file.Close()); err != nil {
		return false, err
	}
	if !created {
		return true, nil
	}
	return true, rollup(dir, line.At)
}

type Names struct {
	Agent   func(actor string) (string, bool)
	LoopJob func(run string) (string, bool)
}

func (n Names) Of(raw string) string {
	if env, ok := strings.CutPrefix(raw, envPrefix); ok {
		return env
	}
	if run, ok := strings.CutPrefix(raw, loopRunPrefix); ok {
		if job, found := find(n.LoopJob, run); found {
			return loopPrefix + ":" + job
		}
		return loopPrefix
	}
	if raw == Owner {
		return raw
	}
	if name, found := find(n.Agent, raw); found {
		return name
	}
	return raw
}

func find(lookup func(string) (string, bool), key string) (string, bool) {
	if lookup == nil {
		return "", false
	}
	return lookup(key)
}

type Report struct {
	Kind          string       `json:"kind"`
	SchemaVersion int          `json:"schema_version"`
	From          string       `json:"from"`
	To            string       `json:"to"`
	BucketMinutes int          `json:"bucket_minutes"`
	Buckets       []Bucket     `json:"buckets"`
	Commands      []Command    `json:"commands"`
	Unreadable    []Unreadable `json:"unreadable"`
	Disk          DiskUsage    `json:"disk"`
}

type DiskUsage struct {
	LinesBytes  int64 `json:"lines_bytes"`
	CountsBytes int64 `json:"counts_bytes"`
}

type Bucket struct {
	Start     string    `json:"start"`
	Caller    string    `json:"caller"`
	Calls     int       `json:"calls"`
	Durations Durations `json:"durations"`
}

type Command struct {
	Command     string    `json:"command"`
	Caller      string    `json:"caller"`
	Calls       int       `json:"calls"`
	MeanMS      int64     `json:"mean_ms"`
	StdoutBytes int64     `json:"stdout_bytes"`
	Durations   Durations `json:"durations"`
}

type Unreadable struct {
	File string `json:"file"`
	Line *int   `json:"line"`
}

func Read(dir string, from, to time.Time, bucket time.Duration, names Names) Report {
	from, to = from.UTC(), to.UTC()
	report := Report{Kind: Kind, SchemaVersion: 1, From: from.Format(time.RFC3339), To: to.Format(time.RFC3339),
		BucketMinutes: int(bucket / time.Minute), Buckets: []Bucket{}, Commands: []Command{}, Unreadable: []Unreadable{}}
	report.readDisk(dir)
	type bucketKey struct {
		start  time.Time
		caller string
	}
	type commandKey struct{ command, caller string }
	buckets := map[bucketKey]*totals{}
	commands := map[commandKey]*totals{}
	add := func(at time.Time, command, caller string, counts totals) {
		b := bucketKey{at.Truncate(bucket), caller}
		if buckets[b] == nil {
			buckets[b] = &totals{}
		}
		buckets[b].add(counts)
		c := commandKey{command, caller}
		if commands[c] == nil {
			commands[c] = &totals{}
		}
		commands[c].add(counts)
	}
	callerName := resolveCallers(names)
	for day := from.Truncate(dayLength); !day.After(to); day = day.Add(dayLength) {
		unreadable := readDay(dir, day.Format(dayForm), func(line Line) {
			if !line.At.Before(from) && !line.At.After(to) {
				add(line.At.UTC(), line.Command, callerName(line.Caller), countLine(line))
			}
		}, func(row countRow) {
			if row.Start.Add(HalfHour).After(from) && !row.Start.After(to) {
				add(row.Start, row.Command, callerName(row.Caller), row.totals)
			}
		})
		report.Unreadable = append(report.Unreadable, unreadable...)
	}
	for key, t := range buckets {
		report.Buckets = append(report.Buckets, Bucket{
			Start: key.start.Format(time.RFC3339), Caller: key.caller, Calls: t.Calls, Durations: t.Durations,
		})
	}
	slices.SortFunc(report.Buckets, func(a, b Bucket) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.Caller, b.Caller))
	})
	for key, t := range commands {
		report.Commands = append(report.Commands, Command{
			Command: key.command, Caller: key.caller, Calls: t.Calls, StdoutBytes: t.StdoutBytes,
			MeanMS: int64(math.Round(float64(t.DurationMSSum) / float64(t.Calls))), Durations: t.Durations,
		})
	}
	slices.SortFunc(report.Commands, func(a, b Command) int {
		return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Command, b.Command), cmp.Compare(a.Caller, b.Caller))
	})
	return report
}

func (r *Report) readDisk(dir string) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		r.Unreadable = append(r.Unreadable, Unreadable{File: dir})
		return
	}
	for _, entry := range entries {
		_, suffix := callFile(entry)
		if suffix == "" {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			r.Unreadable = append(r.Unreadable, Unreadable{File: filepath.Join(dir, entry.Name())})
			continue
		}
		if suffix == countSuffix {
			r.Disk.CountsBytes += info.Size()
		} else {
			r.Disk.LinesBytes += info.Size()
		}
	}
}

func readDay(dir, day string, line func(Line), count func(countRow)) []Unreadable {
	countPath := filepath.Join(dir, day+countSuffix)
	file, err := os.Open(countPath)
	if errors.Is(err, fs.ErrNotExist) {
		linePath := filepath.Join(dir, day+lineSuffix)
		file, err = os.Open(linePath)
		if !errors.Is(err, fs.ErrNotExist) {
			return readRows(file, err, linePath, line)
		}
		file, err = os.Open(countPath)
	}
	return readRows(file, err, countPath, count)
}

func readRows[T any](file *os.File, err error, path string, use func(T)) []Unreadable {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return []Unreadable{{File: path}}
	}
	defer file.Close()
	var unreadable []Unreadable
	scanner := bufio.NewScanner(file)
	number := 0
	for scanner.Scan() {
		number++
		var row T
		if err := json.Unmarshal(scanner.Bytes(), &row); err != nil {
			at := number
			unreadable = append(unreadable, Unreadable{File: path, Line: &at})
			continue
		}
		use(row)
	}
	if scanner.Err() != nil {
		unreadable = append(unreadable, Unreadable{File: path})
	}
	return unreadable
}

func resolveCallers(names Names) func(string) string {
	resolved := map[string]string{}
	return func(raw string) string {
		if name, ok := resolved[raw]; ok {
			return name
		}
		name := names.Of(raw)
		resolved[raw] = name
		return name
	}
}

func (r Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "calls %s to %s, %dm buckets\n", r.From, r.To, r.BucketMinutes)
	b.WriteString("start                 caller                          calls    <50ms  50–200ms  200ms–1s     1–5s     ≥5s\n")
	for _, bucket := range r.Buckets {
		fmt.Fprintf(&b, "%s  %-30s %6d %s\n", bucket.Start, bucket.Caller, bucket.Calls, bucket.Durations.text())
	}
	b.WriteString("\ncommand                          caller                          calls  mean_ms  stdout_bytes    <50ms  50–200ms  200ms–1s     1–5s     ≥5s\n")
	for _, c := range r.Commands {
		fmt.Fprintf(&b, "%-32s %-30s %6d %8d %13d %s\n", c.Command, c.Caller, c.Calls, c.MeanMS, c.StdoutBytes, c.Durations.text())
	}
	for _, u := range r.Unreadable {
		if u.Line == nil {
			fmt.Fprintf(&b, "unreadable: %s\n", u.File)
		} else {
			fmt.Fprintf(&b, "unreadable: %s:%d\n", u.File, *u.Line)
		}
	}
	return strings.TrimSuffix(b.String(), "\n")
}
