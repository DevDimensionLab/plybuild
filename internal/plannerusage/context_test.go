package plannerusage

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func contextAt(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestContextHistoryKeepsEachNewPercentageAndTheFirstOfAnOsloDate(t *testing.T) {
	history := OpenContextHistory(t.TempDir())
	for _, reading := range []struct {
		actor   string
		percent int
		at      string
	}{
		{"claude:a1", 10, "2026-12-28T09:10:00Z"},
		{"claude:a1", 10, "2026-12-28T09:20:00Z"},
		{"claude:b2", 10, "2026-12-28T09:21:00Z"},
		{"claude:a1", 14, "2026-12-28T22:59:59Z"},
		{"claude:a1", 12, "2026-12-28T22:59:58Z"},
		{"claude:a1", 14, "2026-12-28T23:00:01Z"},
		{"claude:a1", 3, "2026-12-29T08:00:00Z"},
	} {
		if err := history.Record(reading.actor, reading.percent, contextAt(t, reading.at)); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := history.Read(contextAt(t, "2026-12-28T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	want := []ContextChange{
		{"claude:a1", contextAt(t, "2026-12-28T09:10:00Z"), 10},
		{"claude:b2", contextAt(t, "2026-12-28T09:21:00Z"), 10},
		{"claude:a1", contextAt(t, "2026-12-28T22:59:59Z"), 14},
		{"claude:a1", contextAt(t, "2026-12-28T23:00:01Z"), 14},
		{"claude:a1", contextAt(t, "2026-12-29T08:00:00Z"), 3},
	}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes\n%v\nwant\n%v", changes, want)
	}
}

func TestContextHistoryDropsTheDatesBeforeTheFourteenWhenADateBegins(t *testing.T) {
	dir := t.TempDir()
	history := OpenContextHistory(dir)
	for _, at := range []string{"2026-12-01T10:00:00Z", "2026-12-02T10:00:00Z", "2026-12-15T10:00:00Z"} {
		if err := history.Record("claude:a1", 10, contextAt(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	if err := history.Record("claude:a1", 11, contextAt(t, "2026-12-15T11:00:00Z")); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(history.dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for _, entry := range entries {
		files = append(files, entry.Name())
	}
	if want := []string{"2026-12-02.jsonl", "2026-12-15.jsonl", "lock"}; !reflect.DeepEqual(files, want) {
		t.Fatalf("files %v, want %v", files, want)
	}
	if filepath.Dir(history.dir) != filepath.Join(dir, "ply") {
		t.Fatalf("history in %s, want below the state root's ply directory", history.dir)
	}
}

func TestContextHistoryIgnoresAnUnfinishedLastLineAndRefusesABrokenOne(t *testing.T) {
	history := OpenContextHistory(t.TempDir())
	if err := history.Record("claude:a1", 10, contextAt(t, "2026-12-28T09:10:00Z")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(history.dir, "2026-12-28.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"actor":"claude:a1","at":"2026-12-28T09:15:00Z","percent":10, and much more than the next line has`); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	changes, err := history.Read(contextAt(t, "2026-12-28T00:00:00Z"))
	if err != nil || len(changes) != 1 {
		t.Fatalf("with an unfinished last line: %v, %v", changes, err)
	}
	if err := history.Record("claude:a1", 11, contextAt(t, "2026-12-28T09:20:00Z")); err != nil {
		t.Fatal(err)
	}
	if changes, err := history.Read(contextAt(t, "2026-12-28T00:00:00Z")); err != nil || len(changes) != 2 || changes[1].Percent != 11 {
		t.Fatalf("a change after an unfinished last line: %v, %v", changes, err)
	}
	if err := os.WriteFile(path, []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := history.Read(contextAt(t, "2026-12-28T00:00:00Z")); err == nil {
		t.Fatal("a broken line was read")
	}
}

func TestReportGivesTheContextOfTheDirectSessionsOfEachDate(t *testing.T) {
	zone, err := time.LoadLocation(TimeZone)
	if err != nil {
		t.Fatal(err)
	}
	project := Project{ID: "alpha", Agents: []Agent{{Name: "plan", Repo: "r"}}, Measured: Measured{Sessions: []Session{
		{Actor: "claude:a1", Name: "plan", Binding: BindingDirect},
		{Actor: "claude:i1", Name: "plan", Binding: BindingInferred},
	}}}
	context := []ContextChange{
		{"claude:a1", contextAt(t, "2026-12-28T22:59:59Z"), 14},
		{"claude:i1", contextAt(t, "2026-12-28T23:10:00Z"), 40},
		{"claude:a1", contextAt(t, "2026-12-28T23:00:01Z"), 14},
		{"claude:x9", contextAt(t, "2026-12-29T08:00:00Z"), 50},
		{"claude:a1", contextAt(t, "2026-12-29T10:00:01Z"), 15},
	}
	report := NewReport(contextAt(t, "2026-12-29T10:00:00Z"), zone, []Project{project}, context)
	got := map[string][]ContextReading{}
	for _, day := range report.Agents[0].Days {
		if len(day.Context) > 0 {
			got[day.Date] = day.Context
		}
	}
	want := map[string][]ContextReading{
		"2026-12-28": {{At: "2026-12-28T22:59:59Z", ContextUsedPercent: 14}},
		"2026-12-29": {{At: "2026-12-28T23:00:01Z", ContextUsedPercent: 14}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("context %v, want %v", got, want)
	}
	for _, day := range report.Agents[0].Days {
		if day.Context == nil {
			t.Fatalf("date %s has context null, want a list", day.Date)
		}
	}
}

func TestContextHistoryReadsInTheOrderOfTheReadings(t *testing.T) {
	history := OpenContextHistory(t.TempDir())
	if err := history.Record("claude:b2", 20, contextAt(t, "2026-12-28T10:00:02Z")); err != nil {
		t.Fatal(err)
	}
	if err := history.Record("claude:a1", 10, contextAt(t, "2026-12-28T10:00:01Z")); err != nil {
		t.Fatal(err)
	}
	changes, err := history.Read(contextAt(t, "2026-12-28T00:00:00Z"))
	if err != nil || len(changes) != 2 || changes[0].Actor != "claude:a1" {
		t.Fatalf("changes %v, %v", changes, err)
	}
}
