package calls

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCallerTakesTheFirstRuleThatHolds(t *testing.T) {
	for _, c := range []struct {
		name, env, loopRun, actor, want string
	}{
		{"env token", "plyapp-server", "abc", "claude:s1", "env:plyapp-server"},
		{"env too long", strings.Repeat("a", 41), "", "claude:s1", "claude:s1"},
		{"env with upper case", "PlyApp", "", "", "owner"},
		{"env with space", "ply app", "run1", "", "loop-run:run1"},
		{"loop run", "", "run1", "claude:s1", "loop-run:run1"},
		{"actor", "", "", "codex:t1", "codex:t1"},
		{"nobody", "", "", "", "owner"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Caller(c.env, c.loopRun, c.actor); got != c.want {
				t.Fatalf("Caller = %q, want %q", got, c.want)
			}
		})
	}
}

func TestErrorCodeIsTheTokenBeforeTheFirstColon(t *testing.T) {
	for _, c := range []struct {
		err  error
		want *string
	}{
		{nil, nil},
		{errors.New("assignment_conflict: revision 2"), ptr("assignment_conflict")},
		{fmt.Errorf("wrapped: %w", errors.New("inner")), ptr("wrapped")},
		{errors.New("no code here"), nil},
		{errors.New("Upper: case"), nil},
		{errors.New(": empty"), nil},
	} {
		got := ErrorCode(c.err)
		if (got == nil) != (c.want == nil) || got != nil && *got != *c.want {
			t.Fatalf("ErrorCode(%v) = %v, want %v", c.err, deref(got), deref(c.want))
		}
	}
}

func TestAppendWritesOneJSONLinePerCallInTheFileOfItsUTCDay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "calls")
	at := time.Date(2026, 12, 31, 23, 30, 0, 0, time.FixedZone("x", 2*3600))
	first := Line{At: at, Command: "backlog queue list", Caller: "owner", DurationMS: 12, Exit: 0, StdoutBytes: 40}
	second := Line{At: at.Add(time.Second), Command: "version", Caller: "env:x", DurationMS: 3, Exit: 1, Error: ptr("invalid_arguments")}
	for _, line := range []Line{first, second} {
		if _, err := Append(dir, line); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, "2026-12-31.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	want := []string{
		`{"at":"2026-12-31T21:30:00Z","command":"backlog queue list","caller":"owner","duration_ms":12,"exit":0,"error":null,"stdout_bytes":40}`,
		`{"at":"2026-12-31T21:30:01Z","command":"version","caller":"env:x","duration_ms":3,"exit":1,"error":"invalid_arguments","stdout_bytes":0}`,
	}
	if !slices.Equal(rows, want) {
		t.Fatalf("rows\n%s\nwant\n%s", strings.Join(rows, "\n"), strings.Join(want, "\n"))
	}
}

func TestCreatingTheDaysFileConvertsRecentLinesAndDeletesExpiredFiles(t *testing.T) {
	dir := t.TempDir()
	today := time.Date(2027, 1, 2, 0, 10, 0, 0, time.UTC)
	for _, name := range []string{"2026-12-28.jsonl", "2026-12-29.counts.jsonl", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("not json\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for days := 1; days <= 3; days++ {
		at := today.AddDate(0, 0, -days)
		write(t, dir, at.Format("2006-01-02")+".jsonl",
			Line{At: at, Command: "version", Caller: "codex:session", DurationMS: 1001, StdoutBytes: 4},
			Line{At: at.Add(time.Minute), Command: "version", Caller: "env:plyapp", DurationMS: 50, StdoutBytes: 7},
			Line{At: at.Add(time.Hour), Command: "backlog list", Caller: "owner", DurationMS: 200})
	}
	from, to := today.AddDate(0, 0, -3).Truncate(24*time.Hour), today.AddDate(0, 0, -1)
	callerNames := Names{Agent: lookup(map[string]string{"codex:session": "plyapp"})}
	before := Read(dir, from, to, time.Hour, callerNames)
	if _, err := Append(dir, Line{At: today, Caller: "owner"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"2026-12-30.counts.jsonl", "2026-12-31.counts.jsonl", "2027-01-01.jsonl", "2027-01-02.jsonl", "notes.txt"}
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files %v, want %v", got, want)
	}
	after := Read(dir, from, to, time.Hour, callerNames)
	if !slices.Equal(before.Buckets, after.Buckets) || !slices.Equal(before.Commands, after.Commands) || len(after.Unreadable) != 0 {
		t.Fatalf("before %+v, after %+v", before, after)
	}
	at := today.AddDate(0, 0, -2)
	write(t, dir, "2026-12-31.jsonl", Line{At: at, Command: "ignored", Caller: "owner"})
	after = Read(dir, from, to, time.Hour, callerNames)
	if !slices.Equal(before.Buckets, after.Buckets) || !slices.Equal(before.Commands, after.Commands) {
		t.Fatalf("read both versions of the same day: %+v", after)
	}
}

func TestReadUsesTheSameCallerNamesForLinesAndCounts(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 31, 10, 30, 0, 0, time.UTC)
	write(t, dir, "2026-12-31.jsonl", Line{At: at, Command: "loop run", Caller: "loop-run:nightly-run"})
	names := Names{LoopJob: lookup(map[string]string{"nightly-run": "nightly"})}
	from, to := at, at.Add(time.Hour)
	before := Read(dir, from, to, HalfHour, names)
	if len(before.Buckets) != 1 || before.Buckets[0].Caller != "loop:nightly" {
		t.Fatalf("caller not resolved from the line: %+v", before.Buckets)
	}
	if _, err := Append(dir, Line{At: at.AddDate(0, 0, 2), Caller: Owner}); err != nil {
		t.Fatal(err)
	}
	after := Read(dir, from, to, HalfHour, names)
	if after.Disk.CountsBytes == 0 {
		t.Fatalf("conversion did not publish counts: %+v", after.Disk)
	}
	if !slices.Equal(before.Buckets, after.Buckets) || !slices.Equal(before.Commands, after.Commands) {
		t.Fatalf("lines gave %+v; counts gave %+v", before.Buckets, after.Buckets)
	}
}

func TestCreatingTheDaysFilePreservesAlreadyPublishedCounts(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 31, 10, 30, 0, 0, time.UTC)
	original := Line{At: at, Command: "version", Caller: Owner}
	late := Line{At: at, Command: "backlog list", Caller: Owner}
	today := at.AddDate(0, 0, 2)
	for _, line := range []Line{original, {At: today, Caller: Owner}, late, {At: today.AddDate(0, 0, 1), Caller: Owner}} {
		if _, err := Append(dir, line); err != nil {
			t.Fatal(err)
		}
	}
	report := Read(dir, at, at.Add(time.Hour), HalfHour, Names{})
	if len(report.Commands) != 1 || report.Commands[0].Command != original.Command || report.Commands[0].Calls != 1 {
		t.Fatalf("published count changed: %+v", report.Commands)
	}
	if _, err := os.Stat(filepath.Join(dir, "2026-12-31.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("line file was not removed: %v", err)
	}
}

func TestReadIncludesTheWholeOverlappingCountButFiltersLinesByTime(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 31, 10, 30, 0, 0, time.UTC)
	write(t, dir, "2026-12-31.jsonl",
		Line{At: at.Add(-time.Minute), Command: "previous", Caller: Owner},
		Line{At: at, Command: "version", Caller: Owner},
		Line{At: at.Add(10 * time.Minute), Command: "version", Caller: Owner},
	)
	from := at.Add(5 * time.Minute)
	today := at.AddDate(0, 0, 2)
	lines := Read(dir, from, today, HalfHour, Names{})
	if len(lines.Buckets) != 1 || lines.Buckets[0].Calls != 1 {
		t.Fatalf("line buckets %+v", lines.Buckets)
	}
	if _, err := Append(dir, Line{At: today, Command: "today", Caller: Owner}); err != nil {
		t.Fatal(err)
	}
	report := Read(dir, from, today.Add(-time.Second), HalfHour, Names{})
	want := Bucket{Start: "2026-12-31T10:30:00Z", Caller: Owner, Calls: 2, Durations: Durations{Under50MS: 2}}
	if len(report.Buckets) != 1 || report.Buckets[0] != want || report.From != from.Format(time.RFC3339) {
		t.Fatalf("count report %+v, want bucket %+v", report, want)
	}
	disk := DiskUsage{
		LinesBytes:  fileBytes(t, filepath.Join(dir, "2027-01-02.jsonl")),
		CountsBytes: fileBytes(t, filepath.Join(dir, "2026-12-31.counts.jsonl")),
	}
	if report.Disk != disk {
		t.Fatalf("disk %+v, want %+v", report.Disk, disk)
	}
}

func TestFailedConversionKeepsTheLines(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 31, 10, 30, 0, 0, time.UTC)
	write(t, dir, "2026-12-31.jsonl", Line{At: at, Command: "version", Caller: Owner})
	target := filepath.Join(dir, "2026-12-31.counts.jsonl")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if logged, err := Append(dir, Line{At: at.AddDate(0, 0, 2), Command: "today", Caller: Owner}); !logged || err == nil {
		t.Fatalf("expected a logged call and conversion error, got logged %t, error %v", logged, err)
	}
	want := []string{"2026-12-31.counts.jsonl", "2026-12-31.jsonl", "2027-01-02.jsonl"}
	if got := names(t, dir); !slices.Equal(got, want) {
		t.Fatalf("files %v, want %v", got, want)
	}
}

func fileBytes(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func TestAppendingToAnExistingDaysFileDeletesNothing(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"2026-12-01.jsonl", "2026-12-31.jsonl"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Append(dir, Line{At: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC), Caller: "owner"}); err != nil {
		t.Fatal(err)
	}
	if got, want := names(t, dir), []string{"2026-12-01.jsonl", "2026-12-31.jsonl"}; !slices.Equal(got, want) {
		t.Fatalf("files %v, want %v", got, want)
	}
}

func TestAppendFailsWhenTheDirectoryCannotBeMade(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if logged, err := Append(filepath.Join(blocker, "calls"), Line{At: time.Date(2027, 1, 2, 0, 0, 0, 0, time.UTC), Caller: "owner"}); logged || err == nil {
		t.Fatalf("expected a failed write, got logged %t, error %v", logged, err)
	}
}

func TestReadCountsCallsPerBucketAndCallerName(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	write(t, dir, "2026-12-31.jsonl",
		Line{At: base.Add(5 * time.Minute), Command: "version", Caller: "env:plyapp", DurationMS: 10},
		Line{At: base.Add(29 * time.Minute), Command: "version", Caller: "env:plyapp", DurationMS: 30},
		Line{At: base.Add(31 * time.Minute), Command: "version", Caller: "env:plyapp", DurationMS: 20},
		Line{At: base.Add(10 * time.Minute), Command: "backlog list", Caller: "claude:s1", DurationMS: 100},
		Line{At: base.Add(11 * time.Minute), Command: "backlog list", Caller: "claude:gone", DurationMS: 100},
		Line{At: base.Add(12 * time.Minute), Command: "loop run", Caller: "loop-run:r1", DurationMS: 7},
		Line{At: base.Add(13 * time.Minute), Command: "loop run", Caller: "loop-run:unknown", DurationMS: 7},
		Line{At: base.Add(14 * time.Minute), Command: "inbox list", Caller: "owner", DurationMS: 1},
		Line{At: base.Add(-time.Minute), Command: "version", Caller: "owner", DurationMS: 1},
		Line{At: base.Add(2 * time.Hour), Command: "version", Caller: "owner", DurationMS: 1},
	)
	names := Names{
		Agent:   lookup(map[string]string{"claude:s1": "kall-logg-bygg"}),
		LoopJob: lookup(map[string]string{"r1": "nightly"}),
	}
	report := Read(dir, base, base.Add(time.Hour), 30*time.Minute, names)
	if report.Kind != Kind || report.SchemaVersion != 1 || report.From != "2026-12-31T10:00:00Z" || report.To != "2026-12-31T11:00:00Z" || report.BucketMinutes != 30 {
		t.Fatalf("header %+v", report)
	}
	wantBuckets := []Bucket{
		{Start: "2026-12-31T10:00:00Z", Caller: "claude:gone", Calls: 1, Durations: Durations{MS50To200: 1}},
		{Start: "2026-12-31T10:00:00Z", Caller: "kall-logg-bygg", Calls: 1, Durations: Durations{MS50To200: 1}},
		{Start: "2026-12-31T10:00:00Z", Caller: "loop", Calls: 1, Durations: Durations{Under50MS: 1}},
		{Start: "2026-12-31T10:00:00Z", Caller: "loop:nightly", Calls: 1, Durations: Durations{Under50MS: 1}},
		{Start: "2026-12-31T10:00:00Z", Caller: "owner", Calls: 1, Durations: Durations{Under50MS: 1}},
		{Start: "2026-12-31T10:00:00Z", Caller: "plyapp", Calls: 2, Durations: Durations{Under50MS: 2}},
		{Start: "2026-12-31T10:30:00Z", Caller: "plyapp", Calls: 1, Durations: Durations{Under50MS: 1}},
	}
	if !slices.Equal(report.Buckets, wantBuckets) {
		t.Fatalf("buckets\n%+v\nwant\n%+v", report.Buckets, wantBuckets)
	}
	if len(report.Unreadable) != 0 {
		t.Fatalf("unreadable %+v", report.Unreadable)
	}
}

func TestReadGivesRoundedMeanAndDurationCategoriesPerCommandAndCaller(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	var lines []Line
	for _, d := range []int64{49, 50, 199, 200, 999, 1000, 4999, 5000} {
		lines = append(lines, Line{At: base, Command: "version", Caller: "owner", DurationMS: d, StdoutBytes: 5})
	}
	lines = append(lines,
		Line{At: base, Command: "version", Caller: "env:x", DurationMS: 3, StdoutBytes: 1},
		Line{At: base, Command: "version", Caller: "env:x", DurationMS: 4, StdoutBytes: 1},
		Line{At: base, Command: "inbox list", Caller: "owner", DurationMS: 9},
	)
	write(t, dir, "2026-12-31.jsonl", lines...)
	report := Read(dir, base, base.Add(time.Hour), HalfHour, Names{})
	want := []Command{
		{Command: "version", Caller: "owner", Calls: 8, MeanMS: 1562, StdoutBytes: 40,
			Durations: Durations{Under50MS: 1, MS50To200: 2, MS200To1S: 2, S1To5: 2, S5AndOver: 1}},
		{Command: "version", Caller: "x", Calls: 2, MeanMS: 4, StdoutBytes: 2, Durations: Durations{Under50MS: 2}},
		{Command: "inbox list", Caller: "owner", Calls: 1, MeanMS: 9, Durations: Durations{Under50MS: 1}},
	}
	if !slices.Equal(report.Commands, want) {
		t.Fatalf("commands\n%+v\nwant\n%+v", report.Commands, want)
	}
	wantBucket := Bucket{Start: "2026-12-31T10:00:00Z", Caller: "owner", Calls: 9,
		Durations: Durations{Under50MS: 2, MS50To200: 2, MS200To1S: 2, S1To5: 2, S5AndOver: 1}}
	if len(report.Buckets) != 2 || report.Buckets[0] != wantBucket {
		t.Fatalf("buckets %+v, want owner bucket %+v", report.Buckets, wantBucket)
	}
}

func TestReadSpansTheDayFilesOfThePeriod(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "2026-12-30.jsonl", Line{At: time.Date(2026, 12, 30, 23, 50, 0, 0, time.UTC), Command: "version", Caller: "owner"})
	write(t, dir, "2026-12-31.jsonl", Line{At: time.Date(2026, 12, 31, 0, 10, 0, 0, time.UTC), Command: "version", Caller: "owner"})
	report := Read(dir, time.Date(2026, 12, 30, 23, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC), time.Hour, Names{})
	want := []Bucket{
		{Start: "2026-12-30T23:00:00Z", Caller: "owner", Calls: 1, Durations: Durations{Under50MS: 1}},
		{Start: "2026-12-31T00:00:00Z", Caller: "owner", Calls: 1, Durations: Durations{Under50MS: 1}},
	}
	if !slices.Equal(report.Buckets, want) {
		t.Fatalf("buckets %+v", report.Buckets)
	}
}

func TestReadListsLinesAndFilesItCannotRead(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	good, err := json.Marshal(Line{At: at, Command: "version", Caller: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "2026-12-31.jsonl")
	if err := os.WriteFile(path, []byte(string(good)+"\nnot json\n"+string(good)+"\n{\"at\":\"later\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "2026-12-30.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	report := Read(dir, at.Add(-12*time.Hour), at.Add(time.Hour), time.Hour, Names{})
	want := []Unreadable{
		{File: filepath.Join(dir, "2026-12-30.jsonl")},
		{File: path, Line: ptr(2)},
		{File: path, Line: ptr(4)},
	}
	if !slices.EqualFunc(report.Unreadable, want, func(a, b Unreadable) bool {
		return a.File == b.File && (a.Line == nil) == (b.Line == nil) && (a.Line == nil || *a.Line == *b.Line)
	}) {
		t.Fatalf("unreadable %s", show(report.Unreadable))
	}
	if len(report.Buckets) != 1 || report.Buckets[0].Calls != 2 {
		t.Fatalf("buckets %+v", report.Buckets)
	}
}

func TestReadWithoutFilesGivesEmptyLists(t *testing.T) {
	report := Read(filepath.Join(t.TempDir(), "missing"), time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC), 30*time.Minute, Names{})
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"kind":"PlyMachineCalls@1","schema_version":1,"from":"2026-12-30T00:00:00Z","to":"2026-12-31T00:00:00Z","bucket_minutes":30,"buckets":[],"commands":[],"unreadable":[],"disk":{"lines_bytes":0,"counts_bytes":0}}`; string(data) != want {
		t.Fatalf("got %s", data)
	}
}

func TestTextShowsBucketsCommandsAndUnreadable(t *testing.T) {
	report := Report{From: "2026-12-31T10:00:00Z", To: "2026-12-31T11:00:00Z", BucketMinutes: 30,
		Buckets:    []Bucket{{Start: "2026-12-31T10:00:00Z", Caller: "plyapp", Calls: 2, Durations: Durations{Under50MS: 2}}},
		Commands:   []Command{{Command: "version", Caller: "plyapp", Calls: 2, MeanMS: 4, StdoutBytes: 30}},
		Unreadable: []Unreadable{{File: "/s/2026-12-31.jsonl", Line: ptr(3)}, {File: "/s/2026-12-30.jsonl"}},
	}
	text := report.Text()
	for _, want := range []string{"2026-12-31T10:00:00Z", "30m", "plyapp", "version", "<50ms", "50–200ms", "200ms–1s", "1–5s", "≥5s", "/s/2026-12-31.jsonl:3", "/s/2026-12-30.jsonl"} {
		if !strings.Contains(text, want) {
			t.Fatalf("text lacks %q:\n%s", want, text)
		}
	}
}

func write(t *testing.T, dir, name string, lines ...Line) {
	t.Helper()
	var b strings.Builder
	for _, line := range lines {
		data, err := json.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(append(data, '\n'))
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func lookup(m map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) { v, ok := m[key]; return v, ok }
}

func show(list []Unreadable) string {
	data, _ := json.Marshal(list)
	return string(data)
}

func ptr[T any](v T) *T { return &v }

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}
