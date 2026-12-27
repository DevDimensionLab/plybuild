package machine

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// TimelineKind names the read contract of ply machine timeline.
const TimelineKind = "MachineTimeline@1"

// RecordKind names the result of ply machine record.
const RecordKind = "MachineRecordResult@1"

// TimelineDir is the directory below $XDG_STATE_HOME. It holds one
// <YYYY-MM-DD>.jsonl per UTC day, one record per line, appended and never
// rewritten, and snapshot.json, the processes of the last record.
const TimelineDir = "ply/machine-timeline"

const (
	timelineLock     = ".lock"
	timelineSnapshot = "snapshot.json"
	dayForm          = "2006-01-02"
	// maxTimelinePrograms is how many programs a record names; the rest is other_cpu_seconds.
	maxTimelinePrograms = 20
	// maxRecordGap is the longest interval a record spans; after a longer one
	// (sleep, a stopped loop) the next record starts again from a baseline.
	maxRecordGap = 20 * time.Minute
)

// Reasons a record stores no line and only takes a new baseline.
const (
	BaselineFirst = "first"
	BaselineGap   = "gap"
	BaselineClock = "clock"
)

// TimelineSystem is the system seam for ply machine record.
type TimelineSystem interface {
	Cores() int
	LoadAverage() ([3]float64, error)
	ProcessHistory() (out []byte, self int, err error)
	CPUTime(io.Writer) (CPUTime, error)
}

// CPUTime is the CPU time all cores spent busy (user, system and nice) since
// boot, from the kernel's counters. Its change between two records is the CPU
// the whole machine used, also by processes that ran and exited between them.
type CPUTime struct {
	BusySeconds float64 `json:"busy_seconds"`
}

// ProgramCPU is the CPU time one program name used in a record's interval.
type ProgramCPU struct {
	Name       string  `json:"name"`
	CPUSeconds float64 `json:"cpu_seconds"`
}

// TimelineEntry is one stored line: the CPU time per program name used between the
// previous record and At. A process that started and ended between two
// records is not in it.
type TimelineEntry struct {
	At              time.Time `json:"at"`
	IntervalSeconds float64   `json:"interval_seconds"`
	Cores           int       `json:"cores"`
	Load1m          *float64  `json:"load_1m"`
	// CPUBusyCores is how many cores the whole machine used on average in
	// the interval, from the kernel's counters; nil when they are not known.
	CPUBusyCores    *float64     `json:"cpu_busy_cores"`
	Programs        []ProgramCPU `json:"programs"`
	OtherCPUSeconds float64      `json:"other_cpu_seconds"`
}

// RecordResult is what ply machine record reports.
type RecordResult struct {
	Kind           string         `json:"kind"`
	SchemaVersion  int            `json:"schema_version"`
	ObservedAt     string         `json:"observed_at"`
	Written        bool           `json:"written"`
	BaselineReason *string        `json:"baseline_reason"`
	Record         *TimelineEntry `json:"record"`
}

type snapshot struct {
	At        time.Time          `json:"at"`
	Processes map[string]float64 `json:"processes"`
	CPU       *CPUTime           `json:"cpu,omitempty"`
}

// DefaultTimelineDir is $XDG_STATE_HOME/ply/machine-timeline, by default below ~/.local/state.
func DefaultTimelineDir(getenv func(string) string, home func() (string, error)) (string, error) {
	return stateDir(getenv, home, TimelineDir)
}

// stateDir is name below $XDG_STATE_HOME, by default below ~/.local/state.
func stateDir(getenv func(string) string, home func() (string, error), name string) (string, error) {
	state := getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		h, err := home()
		if err != nil {
			return "", err
		}
		state = filepath.Join(h, ".local", "state")
	}
	return filepath.Join(state, filepath.FromSlash(name)), nil
}

// Record reads the processes at now and stores the CPU time each program used
// since the previous record. Without a usable previous record it stores only
// the processes as the new baseline. Another record running in dir makes it
// fail with filelock.ErrBusy.
func Record(warnings io.Writer, dir string, sys TimelineSystem, now time.Time) (RecordResult, error) {
	now = now.UTC().Truncate(time.Second)
	result := RecordResult{Kind: RecordKind, SchemaVersion: 1, ObservedAt: now.Format(time.RFC3339)}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return result, err
	}
	lock, err := filelock.Acquire(filepath.Join(dir, timelineLock), filelock.Options{Nonblocking: true})
	if err != nil {
		return result, err
	}
	result, err = record(warnings, dir, sys, now, result)
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		err = releaseErr
	}
	return result, err
}

func record(warnings io.Writer, dir string, sys TimelineSystem, now time.Time, result RecordResult) (RecordResult, error) {
	out, self, err := sys.ProcessHistory()
	if errors.Is(err, ErrUnsupportedOS) {
		return result, errors.New("unsupported_os: machine record reads macOS only")
	}
	if err != nil {
		return result, fmt.Errorf("%s: ps: %w", ReasonReadFailed, err)
	}
	processes, err := parseProcessRows(out, self)
	if err != nil {
		return result, fmt.Errorf("%s: ps: %w", ReasonReadFailed, err)
	}
	// The record's own CPU time is not the machine's work.
	processes = slices.DeleteFunc(processes, func(p processRow) bool { return p.pid == os.Getpid() })
	current := snapshot{At: now, Processes: make(map[string]float64, len(processes))}
	for _, p := range processes {
		current.Processes[processKey(p)] = p.cpu
	}
	if cpu, err := sys.CPUTime(warnings); err == nil {
		current.CPU = &cpu
	}
	previous, reason := readSnapshot(dir, now)
	// The snapshot is written first: a failed append then leaves a gap,
	// never an interval that overlaps a stored line.
	contents, err := json.Marshal(current)
	if err != nil {
		return result, err
	}
	if err := atomicfile.Replace(filepath.Join(dir, timelineSnapshot), contents, 0o644); err != nil {
		return result, err
	}
	if reason != "" {
		result.BaselineReason = &reason
		return result, nil
	}
	r := newRecord(previous, current, processes, sys)
	if err := appendRecord(dir, r); err != nil {
		return result, err
	}
	result.Written, result.Record = true, &r
	return result, nil
}

func processKey(p processRow) string {
	return strconv.Itoa(p.pid) + "@" + p.started.UTC().Format(time.RFC3339)
}

// readSnapshot returns the previous snapshot, or why the next record is a baseline.
func readSnapshot(dir string, now time.Time) (snapshot, string) {
	var s snapshot
	raw, err := os.ReadFile(filepath.Join(dir, timelineSnapshot))
	if err != nil || json.Unmarshal(raw, &s) != nil || s.At.IsZero() || s.Processes == nil {
		return s, BaselineFirst
	}
	switch {
	case !now.After(s.At):
		return s, BaselineClock
	case now.Sub(s.At) > maxRecordGap:
		return s, BaselineGap
	}
	return s, ""
}

// newRecord counts, per program name, the CPU time of each process since the
// previous snapshot; a process started after it counts all of its CPU time.
func newRecord(previous, current snapshot, processes []processRow, sys TimelineSystem) TimelineEntry {
	now := current.At
	programs := rankedPrograms(usedSince(previous, processes))
	r := TimelineEntry{At: now, IntervalSeconds: now.Sub(previous.At).Seconds(), Cores: sys.Cores(),
		Programs: programs[:min(len(programs), maxTimelinePrograms)]}
	for _, p := range programs[len(r.Programs):] {
		r.OtherCPUSeconds += p.CPUSeconds
	}
	r.OtherCPUSeconds = round(r.OtherCPUSeconds, 2)
	if load, err := sys.LoadAverage(); err == nil {
		r.Load1m = &load[0]
	}
	r.CPUBusyCores = busyCores(previous.CPU, current.CPU, r.IntervalSeconds)
	return r
}

// busyCores is how many cores the machine used on average over the
// interval's wall time, as cores_used is for a program, or nil when either
// reading is missing or the counters went back (a restart).
func busyCores(before, after *CPUTime, intervalSeconds float64) *float64 {
	if before == nil || after == nil || after.BusySeconds < before.BusySeconds || intervalSeconds <= 0 {
		return nil
	}
	used := round((after.BusySeconds-before.BusySeconds)/intervalSeconds, 2)
	return &used
}

func usedSince(previous snapshot, processes []processRow) map[string]float64 {
	since := previous.At.Truncate(time.Second)
	used := map[string]float64{}
	for _, p := range processes {
		if before, known := previous.Processes[processKey(p)]; known {
			used[p.name] += math.Max(p.cpu-before, 0)
		} else if !p.started.Before(since) {
			used[p.name] += p.cpu
		}
	}
	return used
}

// rankedPrograms returns the programs that used CPU time, most first.
func rankedPrograms(used map[string]float64) []ProgramCPU {
	programs := make([]ProgramCPU, 0, len(used))
	for name, cpu := range used {
		if cpu = round(cpu, 2); cpu > 0 {
			programs = append(programs, ProgramCPU{Name: name, CPUSeconds: cpu})
		}
	}
	sort.Slice(programs, func(i, j int) bool {
		if programs[i].CPUSeconds != programs[j].CPUSeconds {
			return programs[i].CPUSeconds > programs[j].CPUSeconds
		}
		return programs[i].Name < programs[j].Name
	})
	return programs
}

func round(x float64, decimals int) float64 {
	scale := math.Pow(10, float64(decimals))
	return math.Round(x*scale) / scale
}

func appendRecord(dir string, r TimelineEntry) error {
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(filepath.Join(dir, r.At.Format(dayForm)+".jsonl"), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(append(line, '\n'))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// TimelineProgram is a stored program with its share of the interval:
// cores_used 1 is one logical core for the whole interval.
type TimelineProgram struct {
	ProgramCPU
	CoresUsed   float64 `json:"cores_used"`
	DisplayName *string `json:"display_name"`
	Category    *string `json:"category"`
}

// TimelineRecord is a stored record as ply machine timeline reads it.
type TimelineRecord struct {
	At              time.Time         `json:"at"`
	IntervalSeconds float64           `json:"interval_seconds"`
	Cores           int               `json:"cores"`
	Load1m          *float64          `json:"load_1m"`
	CPUBusyCores    *float64          `json:"cpu_busy_cores"`
	Programs        []TimelineProgram `json:"programs"`
	OtherCPUSeconds float64           `json:"other_cpu_seconds"`
	OtherCoresUsed  float64           `json:"other_cores_used"`
}

// TimelineInvalid is a line that could not be read; File is relative to the directory.
type TimelineInvalid struct {
	File  string `json:"file"`
	Line  int    `json:"line"`
	Error string `json:"error"`
}

// Timeline is the result of ReadTimeline; the lists are never nil.
type Timeline struct {
	Kind                string            `json:"kind"`
	SchemaVersion       int               `json:"schema_version"`
	Since               string            `json:"since"`
	Until               string            `json:"until"`
	Records             []TimelineRecord  `json:"records"`
	Invalid             []TimelineInvalid `json:"invalid"`
	ProcessLabelsReason *string           `json:"process_labels_reason"`
}

// ReadTimeline returns the stored records from since to until, oldest first.
func ReadTimeline(dir string, since, until time.Time) (Timeline, error) {
	since, until = since.UTC(), until.UTC()
	t := Timeline{Kind: TimelineKind, SchemaVersion: 1, Since: since.Format(time.RFC3339), Until: until.Format(time.RFC3339),
		Records: []TimelineRecord{}, Invalid: []TimelineInvalid{}}
	days, err := timelineDays(dir)
	if err != nil {
		return t, err
	}
	first, last := since.Format(dayForm), until.Format(dayForm)
	for _, day := range days {
		if day < first || day > last {
			continue
		}
		if err := t.readDay(dir, day, since, until); err != nil {
			return t, err
		}
	}
	sort.SliceStable(t.Records, func(i, j int) bool { return t.Records[i].At.Before(t.Records[j].At) })
	return t, nil
}

func (t *Timeline) readDay(dir, day string, since, until time.Time) error {
	name := day + ".jsonl"
	file, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }() // The file was opened for reading.
	lines := bufio.NewScanner(file)
	lines.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for n := 1; lines.Scan(); n++ {
		var r TimelineEntry
		if err := json.Unmarshal(lines.Bytes(), &r); err != nil || r.At.IsZero() || r.IntervalSeconds <= 0 {
			if err == nil {
				err = errors.New("record without at or interval_seconds")
			}
			t.Invalid = append(t.Invalid, TimelineInvalid{File: name, Line: n, Error: err.Error()})
			continue
		}
		if r.At.Before(since) || r.At.After(until) {
			continue
		}
		t.Records = append(t.Records, timelineRecord(r))
	}
	return lines.Err()
}

func timelineRecord(r TimelineEntry) TimelineRecord {
	out := TimelineRecord{At: r.At, IntervalSeconds: r.IntervalSeconds, Cores: r.Cores, Load1m: r.Load1m, CPUBusyCores: r.CPUBusyCores,
		Programs: make([]TimelineProgram, len(r.Programs)), OtherCPUSeconds: r.OtherCPUSeconds,
		OtherCoresUsed: round(r.OtherCPUSeconds/r.IntervalSeconds, 3)}
	for i, p := range r.Programs {
		out.Programs[i] = TimelineProgram{ProgramCPU: p, CoresUsed: round(p.CPUSeconds/r.IntervalSeconds, 3)}
	}
	return out
}

// timelineDays returns the day names of dir, oldest first.
func timelineDays(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var days []string
	for _, entry := range entries {
		day, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if _, err := time.Parse(dayForm, day); ok && err == nil && entry.Type().IsRegular() {
			days = append(days, day)
		}
	}
	return days, nil
}

// ApplyLabels names the programs from the label table, as History.ApplyLabels does.
func (t *Timeline) ApplyLabels(labels map[string]Label, err error) {
	t.ProcessLabelsReason = processLabelsReason(err)
	if t.ProcessLabelsReason != nil {
		return
	}
	for i := range t.Records {
		for j := range t.Records[i].Programs {
			p := &t.Records[i].Programs[j]
			p.DisplayName, p.Category = processLabel(p.Name, labels)
		}
	}
}

// Text shows one line per record: time, load and the three programs that used most.
func (t Timeline) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "CPU by program from %s to %s (1.00 = one core)", t.Since, t.Until)
	if len(t.Records) == 0 {
		b.WriteString("\n  no records")
	}
	for _, r := range t.Records {
		fmt.Fprintf(&b, "\n  %s", r.At.Format(time.RFC3339))
		if r.Load1m != nil {
			fmt.Fprintf(&b, "  load %.1f/%d", *r.Load1m, r.Cores)
		}
		for _, p := range r.Programs[:min(len(r.Programs), 3)] {
			fmt.Fprintf(&b, "  %s %.2f", p.Name, p.CoresUsed)
		}
	}
	for _, i := range t.Invalid {
		fmt.Fprintf(&b, "\n  invalid %s line %d: %s", i.File, i.Line, i.Error)
	}
	if t.ProcessLabelsReason != nil {
		fmt.Fprintf(&b, "\n  process labels %s", unknown(t.ProcessLabelsReason))
	}
	return b.String()
}

// Text shows what ply machine record did.
func (r RecordResult) Text() string {
	if r.Record == nil {
		return fmt.Sprintf("Baseline at %s (%s); nothing stored", r.ObservedAt, *r.BaselineReason)
	}
	return fmt.Sprintf("Stored %d programs for %.0f s at %s", len(r.Record.Programs), r.Record.IntervalSeconds, r.ObservedAt)
}
