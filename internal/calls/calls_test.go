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
		if err := Append(dir, line); err != nil {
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

func TestCreatingTheDaysFileDeletesDayFilesOlderThanSevenDays(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"2026-12-23.jsonl", "2026-12-24.jsonl", "2026-12-30.jsonl", "notes.txt", "2026-01-01.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Append(dir, Line{At: time.Date(2026, 12, 31, 0, 10, 0, 0, time.UTC), Caller: "owner"}); err != nil {
		t.Fatal(err)
	}
	if got, want := names(t, dir), []string{"2026-01-01.json", "2026-12-24.jsonl", "2026-12-30.jsonl", "2026-12-31.jsonl", "notes.txt"}; !slices.Equal(got, want) {
		t.Fatalf("files %v, want %v", got, want)
	}
}

func TestAppendingToAnExistingDaysFileDeletesNothing(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"2026-12-01.jsonl", "2026-12-31.jsonl"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := Append(dir, Line{At: time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC), Caller: "owner"}); err != nil {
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
	if err := Append(filepath.Join(blocker, "calls"), Line{At: time.Now(), Caller: "owner"}); err == nil {
		t.Fatal("Append into a file succeeded")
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
		{Start: "2026-12-31T10:00:00Z", Caller: "claude:gone", Calls: 1},
		{Start: "2026-12-31T10:00:00Z", Caller: "kall-logg-bygg", Calls: 1},
		{Start: "2026-12-31T10:00:00Z", Caller: "loop", Calls: 1},
		{Start: "2026-12-31T10:00:00Z", Caller: "loop:nightly", Calls: 1},
		{Start: "2026-12-31T10:00:00Z", Caller: "owner", Calls: 1},
		{Start: "2026-12-31T10:00:00Z", Caller: "plyapp", Calls: 2},
		{Start: "2026-12-31T10:30:00Z", Caller: "plyapp", Calls: 1},
	}
	if !slices.Equal(report.Buckets, wantBuckets) {
		t.Fatalf("buckets\n%+v\nwant\n%+v", report.Buckets, wantBuckets)
	}
	if len(report.Unreadable) != 0 {
		t.Fatalf("unreadable %+v", report.Unreadable)
	}
}

func TestReadGivesMeanAndNearestRankP95PerCommandAndCaller(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 12, 31, 10, 0, 0, 0, time.UTC)
	var lines []Line
	for i := 1; i <= 20; i++ {
		lines = append(lines, Line{At: base.Add(time.Duration(i) * time.Second), Command: "version", Caller: "owner", DurationMS: int64(i * 10), StdoutBytes: 5})
	}
	lines = append(lines,
		Line{At: base, Command: "version", Caller: "env:x", DurationMS: 3, StdoutBytes: 1},
		Line{At: base, Command: "version", Caller: "env:x", DurationMS: 4, StdoutBytes: 1},
		Line{At: base, Command: "inbox list", Caller: "owner", DurationMS: 9},
	)
	write(t, dir, "2026-12-31.jsonl", lines...)
	report := Read(dir, base, base.Add(time.Hour), 30*time.Minute, Names{})
	want := []Command{
		{Command: "version", Caller: "owner", Calls: 20, MeanMS: 105, P95MS: 190, StdoutBytes: 100},
		{Command: "version", Caller: "x", Calls: 2, MeanMS: 4, P95MS: 4, StdoutBytes: 2},
		{Command: "inbox list", Caller: "owner", Calls: 1, MeanMS: 9, P95MS: 9, StdoutBytes: 0},
	}
	if !slices.Equal(report.Commands, want) {
		t.Fatalf("commands\n%+v\nwant\n%+v", report.Commands, want)
	}
}

func TestReadSpansTheDayFilesOfThePeriod(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "2026-12-30.jsonl", Line{At: time.Date(2026, 12, 30, 23, 50, 0, 0, time.UTC), Command: "version", Caller: "owner"})
	write(t, dir, "2026-12-31.jsonl", Line{At: time.Date(2026, 12, 31, 0, 10, 0, 0, time.UTC), Command: "version", Caller: "owner"})
	report := Read(dir, time.Date(2026, 12, 30, 23, 0, 0, 0, time.UTC), time.Date(2026, 12, 31, 1, 0, 0, 0, time.UTC), time.Hour, Names{})
	want := []Bucket{
		{Start: "2026-12-30T23:00:00Z", Caller: "owner", Calls: 1},
		{Start: "2026-12-31T00:00:00Z", Caller: "owner", Calls: 1},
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
	if want := `{"kind":"PlyMachineCalls@1","schema_version":1,"from":"2026-12-30T00:00:00Z","to":"2026-12-31T00:00:00Z","bucket_minutes":30,"buckets":[],"commands":[],"unreadable":[]}`; string(data) != want {
		t.Fatalf("got %s", data)
	}
}

func TestTextShowsBucketsCommandsAndUnreadable(t *testing.T) {
	report := Report{From: "2026-12-31T10:00:00Z", To: "2026-12-31T11:00:00Z", BucketMinutes: 30,
		Buckets:    []Bucket{{Start: "2026-12-31T10:00:00Z", Caller: "plyapp", Calls: 2}},
		Commands:   []Command{{Command: "version", Caller: "plyapp", Calls: 2, MeanMS: 4, P95MS: 5, StdoutBytes: 30}},
		Unreadable: []Unreadable{{File: "/s/2026-12-31.jsonl", Line: ptr(3)}, {File: "/s/2026-12-30.jsonl"}},
	}
	text := report.Text()
	for _, want := range []string{"2026-12-31T10:00:00Z", "30m", "plyapp", "version", "/s/2026-12-31.jsonl:3", "/s/2026-12-30.jsonl"} {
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
