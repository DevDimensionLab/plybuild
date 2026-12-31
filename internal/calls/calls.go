// Package calls is the machine's log of ply runs: one JSON line per run in
// one file per UTC day, and the read of it that ply machine calls gives.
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
	Kind      = "PlyMachineCalls@1"
	CallerEnv = "PLY_CALLER"
	Dir       = "ply/calls"
	Retention = 7 * 24 * time.Hour
	Owner     = "owner"
	dayForm   = "2006-01-02"
	extension = ".jsonl"
)

const (
	envPrefix     = "env:"
	loopRunPrefix = "loop-run:"
	loopPrefix    = "loop"
)

var (
	callerToken = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)
	errorToken  = regexp.MustCompile(`^[a-z_]+$`)
	dayFile     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.jsonl$`)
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

func Append(dir string, line Line) error {
	line.At = line.At.UTC().Truncate(time.Second)
	data, err := json.Marshal(line)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, line.At.Format(dayForm)+extension)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
	created := err == nil
	if errors.Is(err, fs.ErrExist) {
		file, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	}
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	if err = errors.Join(err, file.Close()); err != nil || !created {
		return err
	}
	return prune(dir, line.At)
}

func prune(dir string, now time.Time) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	oldest := now.Add(-Retention).Format(dayForm) + extension
	var errs []error
	for _, entry := range entries {
		if dayFile.MatchString(entry.Name()) && entry.Name() < oldest {
			errs = append(errs, os.Remove(filepath.Join(dir, entry.Name())))
		}
	}
	return errors.Join(errs...)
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
}

type Bucket struct {
	Start  string `json:"start"`
	Caller string `json:"caller"`
	Calls  int    `json:"calls"`
}

type Command struct {
	Command     string `json:"command"`
	Caller      string `json:"caller"`
	Calls       int    `json:"calls"`
	MeanMS      int64  `json:"mean_ms"`
	P95MS       int64  `json:"p95_ms"`
	StdoutBytes int64  `json:"stdout_bytes"`
}

type Unreadable struct {
	File string `json:"file"`
	Line *int   `json:"line"`
}

func Read(dir string, from, to time.Time, bucket time.Duration, names Names) Report {
	from, to = from.UTC(), to.UTC()
	report := Report{Kind: Kind, SchemaVersion: 1, From: from.Format(time.RFC3339), To: to.Format(time.RFC3339),
		BucketMinutes: int(bucket / time.Minute), Buckets: []Bucket{}, Commands: []Command{}, Unreadable: []Unreadable{}}
	type bucketKey struct{ start, caller string }
	type commandKey struct{ command, caller string }
	buckets := map[bucketKey]int{}
	commands := map[commandKey]*Command{}
	durations := map[commandKey][]int64{}
	resolved := map[string]string{}
	for day := from.Truncate(24 * time.Hour); !day.After(to); day = day.Add(24 * time.Hour) {
		path := filepath.Join(dir, day.Format(dayForm)+extension)
		lines, unreadable := readDay(path)
		report.Unreadable = append(report.Unreadable, unreadable...)
		for _, line := range lines {
			if line.At.Before(from) || line.At.After(to) {
				continue
			}
			caller, ok := resolved[line.Caller]
			if !ok {
				caller = names.Of(line.Caller)
				resolved[line.Caller] = caller
			}
			buckets[bucketKey{line.At.UTC().Truncate(bucket).Format(time.RFC3339), caller}]++
			key := commandKey{line.Command, caller}
			c := commands[key]
			if c == nil {
				c = &Command{Command: line.Command, Caller: caller}
				commands[key] = c
			}
			c.Calls++
			c.StdoutBytes += line.StdoutBytes
			durations[key] = append(durations[key], line.DurationMS)
		}
	}
	for key, calls := range buckets {
		report.Buckets = append(report.Buckets, Bucket{Start: key.start, Caller: key.caller, Calls: calls})
	}
	slices.SortFunc(report.Buckets, func(a, b Bucket) int {
		return cmp.Or(cmp.Compare(a.Start, b.Start), cmp.Compare(a.Caller, b.Caller))
	})
	for key, c := range commands {
		c.MeanMS, c.P95MS = meanAndP95(durations[key])
		report.Commands = append(report.Commands, *c)
	}
	slices.SortFunc(report.Commands, func(a, b Command) int {
		return cmp.Or(cmp.Compare(b.Calls, a.Calls), cmp.Compare(a.Command, b.Command), cmp.Compare(a.Caller, b.Caller))
	})
	return report
}

func readDay(path string) ([]Line, []Unreadable) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []Unreadable{{File: path}}
	}
	defer file.Close()
	var lines []Line
	var unreadable []Unreadable
	scanner := bufio.NewScanner(file)
	number := 0
	for scanner.Scan() {
		number++
		var line Line
		if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
			at := number
			unreadable = append(unreadable, Unreadable{File: path, Line: &at})
			continue
		}
		lines = append(lines, line)
	}
	if scanner.Err() != nil {
		unreadable = append(unreadable, Unreadable{File: path})
	}
	return lines, unreadable
}

func meanAndP95(durations []int64) (int64, int64) {
	slices.Sort(durations)
	var sum int64
	for _, d := range durations {
		sum += d
	}
	mean := int64(math.Round(float64(sum) / float64(len(durations))))
	rank := int(math.Ceil(0.95*float64(len(durations)))) - 1
	return mean, durations[rank]
}

func (r Report) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "calls %s to %s, %dm buckets\n", r.From, r.To, r.BucketMinutes)
	for _, bucket := range r.Buckets {
		fmt.Fprintf(&b, "%s  %-30s %6d\n", bucket.Start, bucket.Caller, bucket.Calls)
	}
	b.WriteString("\ncommand                          caller                          calls  mean_ms   p95_ms  stdout_bytes\n")
	for _, c := range r.Commands {
		fmt.Fprintf(&b, "%-32s %-30s %6d %8d %8d %13d\n", c.Command, c.Caller, c.Calls, c.MeanMS, c.P95MS, c.StdoutBytes)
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
