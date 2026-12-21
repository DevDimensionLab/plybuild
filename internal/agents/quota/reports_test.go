package quota

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

var reportNow = time.Date(2026, 12, 6, 14, 2, 0, 0, time.UTC)

func fable(resets time.Duration) Report {
	return Report{Provider: SourceClaude, Model: "claude-fable-5-2", ReportedAt: reportNow, ResetsAt: reportNow.Add(resets), Reporter: "claude:task"}
}

func TestReportsAreStoredPerProviderAndModelAndReplaced(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	path := state.reportsPath()
	if got, err := state.ReadReports(reportNow); err != nil || len(got) != 0 {
		t.Fatalf("without a file: %+v %v", got, err)
	}
	other := Report{Provider: SourceCodex, Model: "gpt-6-astra", ReportedAt: reportNow, ResetsAt: reportNow.Add(time.Hour)}
	for _, r := range []Report{fable(time.Hour), other, fable(3 * time.Hour)} {
		if err := state.WriteReport(r, reportNow); err != nil {
			t.Fatal(err)
		}
	}
	got, err := state.ReadReports(reportNow)
	if err != nil || len(got) != 2 {
		t.Fatalf("reports %+v %v", got, err)
	}
	for _, r := range got {
		if r.Provider == SourceClaude && (r != fable(3*time.Hour)) {
			t.Fatalf("the later report did not replace the first: %+v", r)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("report file: %v %v", info, err)
	}
}

func TestExpiredReportsAreNotReturnedAndLeaveAtTheNextWrite(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	path := state.reportsPath()
	if err := state.WriteReport(fable(time.Hour), reportNow); err != nil {
		t.Fatal(err)
	}
	if got, _ := state.ReadReports(reportNow.Add(time.Hour - time.Second)); len(got) != 1 {
		t.Fatalf("report gone before its reset: %+v", got)
	}
	later := reportNow.Add(time.Hour)
	if got, err := state.ReadReports(later); err != nil || len(got) != 0 {
		t.Fatalf("report at its reset: %+v %v", got, err)
	}
	next := Report{Provider: SourceCodex, Model: "gpt-6-astra", ReportedAt: later, ResetsAt: later.Add(time.Hour)}
	if err := state.WriteReport(next, later); err != nil {
		t.Fatal(err)
	}
	if got, _ := state.ReadReports(reportNow); len(got) != 1 || got[0] != next {
		t.Fatalf("expired report kept in %s: %+v", path, got)
	}
}

func TestClearReportRemovesOnlyThatModel(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	other := fable(time.Hour)
	other.Model = "claude-opus-5-5"
	for _, r := range []Report{fable(time.Hour), other} {
		if err := state.WriteReport(r, reportNow); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := state.ClearReport(SourceClaude, "claude-fable-5-2", reportNow); err != nil || !removed {
		t.Fatalf("clear: %v %v", removed, err)
	}
	if removed, err := state.ClearReport(SourceClaude, "claude-fable-5-2", reportNow); err != nil || removed {
		t.Fatalf("second clear: %v %v", removed, err)
	}
	if got, _ := state.ReadReports(reportNow); len(got) != 1 || got[0] != other {
		t.Fatalf("reports after clear: %+v", got)
	}
}

func TestReportFileIsReadTolerantly(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	path := state.reportsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file := `{"later":1,"reports":[
		{"provider":"claude","model":"claude-fable-5-2","reported_at":"2026-12-06T14:02:00Z","resets_at":"2026-12-06T17:00:00Z","reporter":"a","later":true},
		{"provider":"claude","model":"","reported_at":"2026-12-06T14:02:00Z","resets_at":"2026-12-06T17:00:00Z"},
		{"provider":"claude","model":"no-reset"},
		{"provider":"gemini","model":"m","resets_at":"2026-12-06T17:00:00Z"},
		{"provider":"codex","model":"m","resets_at":"soon"},
		"text", 7]}`
	if err := os.WriteFile(path, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := state.ReadReports(reportNow)
	if err != nil || len(got) != 1 || got[0].Model != "claude-fable-5-2" || got[0].Reporter != "a" || !got[0].ResetsAt.Equal(time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)) {
		t.Fatalf("tolerant read: %+v %v", got, err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := state.ReadReports(reportNow); err == nil || len(got) != 0 {
		t.Fatalf("unreadable file: %+v %v", got, err)
	}
	// A report can still be written over an unreadable file.
	if err := state.WriteReport(fable(time.Hour), reportNow); err != nil {
		t.Fatal(err)
	}
	if got, err := state.ReadReports(reportNow); err != nil || len(got) != 1 {
		t.Fatalf("after writing over an unreadable file: %+v %v", got, err)
	}
}

func TestDefaultResetIsTheFutureSharedWeeklyReset(t *testing.T) {
	at := func(d time.Duration) *time.Time { t := reportNow.Add(d); return &t }
	s := &Snapshot{Source: SourceClaude, Windows: []Window{
		{ID: Weekly, ResetsAt: at(48 * time.Hour)},
		{ID: FiveHour, ResetsAt: at(3 * time.Hour)},
		{ID: WindowID{Minutes: 60}, ResetsAt: at(-time.Minute)},
		{ID: Weekly, Pool: "fable", ResetsAt: at(time.Hour)},
		{ID: WindowID{Minutes: 120}},
	}}
	if got, ok := DefaultResetsAt(s, reportNow); !ok || !got.Equal(reportNow.Add(48*time.Hour)) {
		t.Fatalf("default reset %v %v", got, ok)
	}
	for _, none := range []*Snapshot{nil, {}, {Windows: []Window{{ID: Weekly, Pool: "fable", ResetsAt: at(time.Hour)}, {ID: FiveHour, ResetsAt: at(0)}}}} {
		if got, ok := DefaultResetsAt(none, reportNow); ok {
			t.Fatalf("default reset without a future shared reset: %v", got)
		}
	}
}

func TestReportRemainingRoundTripsIncludingZeroAndSkipsInvalidValues(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	path := state.reportsPath()
	for _, value := range []float64{0, 40, 100} {
		r := fable(time.Hour)
		r.RemainingPercent = &value
		if err := state.WriteReport(r, reportNow); err != nil {
			t.Fatal(err)
		}
		got, err := state.ReadReports(reportNow)
		if err != nil || len(got) != 1 || got[0].RemainingPercent == nil || *got[0].RemainingPercent != value {
			t.Fatalf("roundtrip %g: %+v %v", value, got, err)
		}
	}
	data := `{"reports":[{"provider":"claude","model":"bad","remaining_percent":101,"resets_at":"2026-12-07T00:00:00Z"},{"provider":"codex","model":"legacy","resets_at":"2026-12-07T00:00:00Z"}]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := state.ReadReports(reportNow)
	if err != nil || len(got) != 1 || got[0].Model != "legacy" || got[0].RemainingPercent != nil {
		t.Fatalf("legacy/invalid: %+v %v", got, err)
	}
}
