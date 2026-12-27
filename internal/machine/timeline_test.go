package machine

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

type timelineSystem struct {
	ps     string
	load   float64
	err    error
	cpu    CPUTime
	cpuErr error
}

func (s *timelineSystem) CPUTime(io.Writer) (CPUTime, error) { return s.cpu, s.cpuErr }

func (s *timelineSystem) Cores() int { return 10 }
func (s *timelineSystem) LoadAverage() ([3]float64, error) {
	return [3]float64{s.load, 0, 0}, nil
}
func (s *timelineSystem) ProcessHistory() ([]byte, int, error) {
	return []byte(s.ps), 99, s.err
}

// psLine is one row of ps -o pid=,time=,lstart=,comm= with lstart in UTC.
func psLine(pid int, cpuSeconds int, started time.Time, comm string) string {
	return fmt.Sprintf("%d %d:%02d.00 %s %s\n", pid, cpuSeconds/60, cpuSeconds%60, started.Format(time.ANSIC), comm)
}

func TestRecordStoresCPUSecondsPerProgramSinceThePreviousRecord(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	early := start.Add(-time.Hour)
	sys := &timelineSystem{load: 3, ps: psLine(10, 100, early, "/usr/bin/java") +
		psLine(11, 50, early, "/Library/wdavdaemon") +
		psLine(12, 20, early, "/bin/exits") +
		psLine(13, 70, early, "/bin/reused")}

	first, err := Record(io.Discard, dir, sys, start)
	if err != nil {
		t.Fatal(err)
	}
	if first.Written || first.BaselineReason == nil || *first.BaselineReason != BaselineFirst {
		t.Fatalf("first record is a baseline: %+v", first)
	}

	later := start.Add(time.Minute)
	sys.load = 7.5
	sys.ps = psLine(10, 130, early, "/usr/bin/java") + // 30 s more
		psLine(11, 95, early, "/Library/wdavdaemon") + // 45 s more
		psLine(14, 12, start.Add(20*time.Second), "/opt/jdk/bin/java") + // new: all of it
		psLine(13, 4, start.Add(30*time.Second), "/bin/reused") + // same pid, new process
		psLine(15, 0, early, "/bin/idle")
	second, err := Record(io.Discard, dir, sys, later)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Written || second.BaselineReason != nil || second.Record == nil {
		t.Fatalf("second record is written: %+v", second)
	}
	got := second.Record
	if got.IntervalSeconds != 60 || got.Cores != 10 || got.Load1m == nil || *got.Load1m != 7.5 || got.OtherCPUSeconds != 0 {
		t.Fatalf("record: %+v", got)
	}
	want := []ProgramCPU{{"wdavdaemon", 45}, {"java", 42}, {"reused", 4}}
	if fmt.Sprint(got.Programs) != fmt.Sprint(want) {
		t.Fatalf("programs: got %v, want %v", got.Programs, want)
	}

	timeline, err := ReadTimeline(dir, start, later.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if timeline.Kind != TimelineKind || len(timeline.Invalid) != 0 || len(timeline.Records) != 1 {
		t.Fatalf("timeline: %+v", timeline)
	}
	r := timeline.Records[0]
	if !r.At.Equal(later) || len(r.Programs) != 3 || r.Programs[0].Name != "wdavdaemon" || r.Programs[0].CoresUsed != 0.75 ||
		r.Programs[1].CoresUsed != 0.7 {
		t.Fatalf("timeline record: %+v", r)
	}
}

func TestRecordKeepsTheTopProgramsAndSumsTheRest(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	early := start.Add(-time.Hour)
	var before, after strings.Builder
	for i := 1; i <= maxTimelinePrograms+2; i++ {
		before.WriteString(psLine(i, 0, early, fmt.Sprintf("/bin/p%02d", i)))
		after.WriteString(psLine(i, i, early, fmt.Sprintf("/bin/p%02d", i)))
	}
	sys := &timelineSystem{ps: before.String()}
	if _, err := Record(io.Discard, dir, sys, start); err != nil {
		t.Fatal(err)
	}
	sys.ps = after.String()
	result, err := Record(io.Discard, dir, sys, start.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	programs := result.Record.Programs
	if len(programs) != maxTimelinePrograms || programs[0].Name != "p22" || programs[len(programs)-1].Name != "p03" ||
		result.Record.OtherCPUSeconds != 3 {
		t.Fatalf("top programs: %v, other %v", programs, result.Record.OtherCPUSeconds)
	}
}

func TestRecordStartsAgainAfterAGapOrClockStep(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	sys := &timelineSystem{ps: psLine(10, 100, start.Add(-time.Hour), "/usr/bin/java")}
	for _, step := range []struct {
		at     time.Time
		reason string
	}{
		{start, BaselineFirst},
		{start.Add(maxRecordGap + time.Second), BaselineGap},
		{start, BaselineClock},
	} {
		result, err := Record(io.Discard, dir, sys, step.at)
		if err != nil {
			t.Fatal(err)
		}
		if result.Written || result.BaselineReason == nil || *result.BaselineReason != step.reason {
			t.Fatalf("at %s: got %+v, want baseline %s", step.at, result, step.reason)
		}
	}
	timeline, err := ReadTimeline(dir, start.Add(-time.Hour), start.Add(time.Hour))
	if err != nil || len(timeline.Records) != 0 {
		t.Fatalf("baselines store no record: %+v, %v", timeline, err)
	}
}

func TestRecordStoresNothingWhenPsFails(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	sys := &timelineSystem{ps: psLine(10, 100, start.Add(-time.Hour), "/usr/bin/java")}
	if _, err := Record(io.Discard, dir, sys, start); err != nil {
		t.Fatal(err)
	}
	sys.err = errors.New("ps failed")
	if _, err := Record(io.Discard, dir, sys, start.Add(time.Minute)); err == nil {
		t.Fatal("record with a failing ps succeeded")
	}
	sys.err = nil
	sys.ps = psLine(10, 160, start.Add(-time.Hour), "/usr/bin/java")
	result, err := Record(io.Discard, dir, sys, start.Add(2*time.Minute))
	if err != nil || !result.Written || result.Record.IntervalSeconds != 120 || result.Record.Programs[0].CPUSeconds != 60 {
		t.Fatalf("record after a failed ps spans both minutes: %+v, %v", result, err)
	}
}

func TestRecordRefusesWhileAnotherRecordRuns(t *testing.T) {
	dir := t.TempDir()
	lock, err := filelock.Acquire(filepath.Join(dir, timelineLock), filelock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	_, err = Record(io.Discard, dir, &timelineSystem{}, time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC))
	if !errors.Is(err, filelock.ErrBusy) {
		t.Fatalf("record during another record: %v", err)
	}
}

func TestReadTimelineReportsInvalidLinesAndReadsOnlyThePeriod(t *testing.T) {
	dir := t.TempDir()
	write := func(day, text string) {
		if err := os.WriteFile(filepath.Join(dir, day+".jsonl"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("2026-12-22", `{"at":"2026-12-22T23:59:00Z","interval_seconds":60,"cores":10,"load_1m":1,"programs":[{"name":"java","cpu_seconds":30}],"other_cpu_seconds":6}`+"\n")
	write("2026-12-23", `{"at":"2026-12-23T00:01:00Z","interval_seconds":60,"cores":10,"load_1m":1,"programs":[],"other_cpu_seconds":0}`+"\n"+
		"not json\n"+
		`{"at":"2026-12-23T05:00:00Z","interval_seconds":60,"cores":10,"load_1m":1,"programs":[],"other_cpu_seconds":0}`+"\n")
	write("2026-12-24", `{"at":"2026-12-24T00:00:00Z","interval_seconds":60,"cores":10,"load_1m":1,"programs":[],"other_cpu_seconds":0}`+"\n")

	timeline, err := ReadTimeline(dir, time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC), time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if len(timeline.Records) != 2 || timeline.Records[0].OtherCoresUsed != 0.1 || timeline.Records[0].Programs[0].CoresUsed != 0.5 {
		t.Fatalf("records in period: %+v", timeline.Records)
	}
	if len(timeline.Invalid) != 1 || timeline.Invalid[0].File != "2026-12-23.jsonl" || timeline.Invalid[0].Line != 2 {
		t.Fatalf("invalid lines: %+v", timeline.Invalid)
	}
}

func TestReadTimelineWithoutRecordsIsEmpty(t *testing.T) {
	timeline, err := ReadTimeline(filepath.Join(t.TempDir(), "none"), time.Now().Add(-time.Hour), time.Now())
	if err != nil || timeline.Records == nil || timeline.Invalid == nil || len(timeline.Records) != 0 {
		t.Fatalf("empty timeline: %+v, %v", timeline, err)
	}
}

func TestRecordThatCannotStoreItsLineLeavesAGapNotADoubleCount(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	early := start.Add(-time.Hour)
	sys := &timelineSystem{ps: psLine(10, 0, early, "/usr/bin/java")}
	if _, err := Record(io.Discard, dir, sys, start); err != nil {
		t.Fatal(err)
	}
	blocked := filepath.Join(dir, "2026-12-23.jsonl")
	if err := os.Mkdir(blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	sys.ps = psLine(10, 30, early, "/usr/bin/java")
	if _, err := Record(io.Discard, dir, sys, start.Add(time.Minute)); err == nil {
		t.Fatal("record into a directory succeeded")
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	sys.ps = psLine(10, 40, early, "/usr/bin/java")
	result, err := Record(io.Discard, dir, sys, start.Add(2*time.Minute))
	if err != nil || result.Record.IntervalSeconds != 60 || result.Record.Programs[0].CPUSeconds != 10 {
		t.Fatalf("record after a failed append: %+v, %v", result.Record, err)
	}
}

func TestRecordTimeIsWholeSecondsSoItCanBeReadBack(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 23, 9, 0, 0, 400_000_000, time.UTC)
	sys := &timelineSystem{ps: psLine(10, 0, start.Add(-time.Hour), "/usr/bin/java")}
	if _, err := Record(io.Discard, dir, sys, start); err != nil {
		t.Fatal(err)
	}
	if _, err := Record(io.Discard, dir, sys, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 23, 9, 1, 0, 0, time.UTC)
	timeline, err := ReadTimeline(dir, at, at)
	if err != nil || len(timeline.Records) != 1 || !timeline.Records[0].At.Equal(at) {
		t.Fatalf("record at its shown second: %+v, %v", timeline.Records, err)
	}
}

func TestRecordStoresTheCPUTheWholeMachineUsedFromItsCounters(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	// A short process that ran and exited between the records is in the
	// counters, not in ps.
	sys := &timelineSystem{ps: psLine(10, 100, start.Add(-time.Hour), "/usr/bin/java"), cpu: CPUTime{BusySeconds: 4000}}
	if _, err := Record(io.Discard, dir, sys, start); err != nil {
		t.Fatal(err)
	}
	// 360 CPU seconds in 60 seconds of wall time: 6 cores.
	sys.cpu = CPUTime{BusySeconds: 4360}
	later := start.Add(time.Minute)
	second, err := Record(io.Discard, dir, sys, later)
	if err != nil {
		t.Fatal(err)
	}
	if got := second.Record.CPUBusyCores; got == nil || *got != 6 {
		t.Fatalf("cpu busy cores %v; want 6 of 10", got)
	}
	timeline, err := ReadTimeline(dir, start, later.Add(time.Second))
	if err != nil || len(timeline.Records) != 1 || timeline.Records[0].CPUBusyCores == nil || *timeline.Records[0].CPUBusyCores != 6 {
		t.Fatalf("timeline %+v %v", timeline, err)
	}

	// Counters that cannot be read leave the value unknown; the record is kept.
	sys.cpuErr = errors.New("no counters")
	third, err := Record(io.Discard, dir, sys, later.Add(time.Minute))
	if err != nil || !third.Written || third.Record.CPUBusyCores != nil {
		t.Fatalf("without counters %+v %v", third, err)
	}
	// The next record has no counters to compare with.
	sys.cpuErr, sys.cpu = nil, CPUTime{BusySeconds: 5000}
	fourth, err := Record(io.Discard, dir, sys, later.Add(2*time.Minute))
	if err != nil || !fourth.Written || fourth.Record.CPUBusyCores != nil {
		t.Fatalf("after a record without counters %+v %v", fourth, err)
	}
	// Counters that went back, as after a restart, give no value.
	sys.cpu = CPUTime{BusySeconds: 10}
	fifth, err := Record(io.Discard, dir, sys, later.Add(3*time.Minute))
	if err != nil || !fifth.Written || fifth.Record.CPUBusyCores != nil {
		t.Fatalf("after counters went back %+v %v", fifth, err)
	}
}
