package quota

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/quotahistory"
)

func TestReservesReadPerElementAndRefuseToOverwriteUnreadableFile(t *testing.T) {
	reportState(t)
	path := filepath.Join(filepath.Dir(reportsPath()), "quota-reserves.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	data := `{"kind":"PlyQuotaReserves@1","reserves":[
 {"id":"good","provider":"codex","kind":"full","expires_at":"2026-12-12T22:36:00Z","future":true},
 {"id":"expired","provider":"codex","kind":"full","expires_at":"2026-12-06T14:02:00Z"},
 {"id":"unknown","provider":"codex","kind":"future","expires_at":"2026-12-12T22:36:00Z"},
 {"id":"model","provider":"claude","kind":"model","expires_at":"2026-12-12T22:36:00Z"},
 {"provider":"codex","kind":"full","expires_at":"2026-12-12T22:36:00Z"},
 {"id":"wrong","provider":"claude","kind":"full","expires_at":"2026-12-12T22:36:00Z"},
 {"id":"bad-date","provider":"codex","kind":"full","expires_at":"bad"},null,4,"text"]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadReserves(reportNow)
	if err != nil || len(got) != 1 || got[0].ID != "good" {
		t.Fatalf("read %+v %v", got, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := AddReserve(Reserve{Provider: SourceClaude, Kind: ReserveWeekly, ExpiresAt: reportNow.Add(time.Hour)}, reportNow); err == nil {
		t.Fatal("overwrote unreadable file")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{" {
		t.Fatalf("changed file %s %v", data, err)
	}
}

func TestReserveUseSelectsExactModelAndID(t *testing.T) {
	reportState(t)
	add := func(model string) Reserve {
		t.Helper()
		r, err := AddReserve(Reserve{Provider: SourceClaude, Kind: ReserveModel, Model: model, ExpiresAt: reportNow.Add(time.Hour)}, reportNow)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, second := add("fable"), add("opus")
	if _, err := UseReserve(SourceClaude, ReserveModel, "fable", second.ID, reportNow); err == nil {
		t.Fatal("used another model")
	}
	used, err := UseReserve(SourceClaude, ReserveModel, "fable", "", reportNow)
	if err != nil || used.ID != first.ID {
		t.Fatalf("use %+v %v", used, err)
	}
	if _, err := UseReserve(SourceClaude, ReserveModel, "fable", "", reportNow); err == nil {
		t.Fatal("used absent reserve")
	}
	if got, err := ReadReserves(reportNow); err != nil || len(got) != 1 || got[0].ID != second.ID {
		t.Fatalf("remaining %+v %v", got, err)
	}
	if info, err := os.Stat(reservesPath()); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("permissions %v %v", info, err)
	}
}

// Backlog 20261210-041dfdef: a used reset makes the reports it resets void.
func TestReserveUseClearsTheReportsItResets(t *testing.T) {
	remaining := func(p float64) *float64 { return &p }
	for _, tc := range []struct {
		provider Source
		kind     string
		model    string
		left     []string
	}{
		{SourceClaude, ReserveWeekly, "", []string{"codex/gpt-6-astra"}},
		{SourceClaude, ReserveModel, "claude-fable-5-2", []string{"claude/claude-opus-5-5", "codex/gpt-6-astra"}},
		{SourceCodex, ReserveFull, "", []string{"claude/claude-fable-5-2", "claude/claude-opus-5-5"}},
	} {
		t.Run(tc.kind+tc.model, func(t *testing.T) {
			reportState(t)
			for _, r := range []Report{
				{Provider: SourceClaude, Model: "claude-fable-5-2"},
				{Provider: SourceClaude, Model: "claude-opus-5-5", RemainingPercent: remaining(20)},
				{Provider: SourceCodex, Model: "gpt-6-astra", RemainingPercent: remaining(5)},
			} {
				r.ReportedAt, r.ResetsAt, r.Reporter = reportNow, reportNow.Add(72*time.Hour), "test"
				if err := WriteReport(r, reportNow); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := AddReserve(Reserve{Provider: tc.provider, Kind: tc.kind, Model: tc.model, ExpiresAt: reportNow.Add(time.Hour)}, reportNow); err != nil {
				t.Fatal(err)
			}
			if _, err := UseReserve(tc.provider, tc.kind, tc.model, "", reportNow); err != nil {
				t.Fatal(err)
			}
			got, err := ReadReports(reportNow)
			if err != nil {
				t.Fatal(err)
			}
			var left []string
			for _, r := range got {
				left = append(left, string(r.Provider)+"/"+r.Model)
			}
			if len(left) != len(tc.left) {
				t.Fatalf("reports left %v, want %v", left, tc.left)
			}
			for i := range left {
				if left[i] != tc.left[i] {
					t.Fatalf("reports left %v, want %v", left, tc.left)
				}
			}
		})
	}
}

// A reserve that does not match removes no report.
func TestReserveUseWithoutAMatchKeepsTheReports(t *testing.T) {
	reportState(t)
	if err := WriteReport(Report{Provider: SourceClaude, Model: "claude-fable-5-2", ReportedAt: reportNow, ResetsAt: reportNow.Add(time.Hour), Reporter: "test"}, reportNow); err != nil {
		t.Fatal(err)
	}
	if _, err := UseReserve(SourceClaude, ReserveWeekly, "", "", reportNow); err == nil {
		t.Fatal("used absent reserve")
	}
	if got, err := ReadReports(reportNow); err != nil || len(got) != 1 {
		t.Fatalf("reports %+v %v", got, err)
	}
}

func TestReserveAddRejectsExpiredWithoutWriting(t *testing.T) {
	for _, expires := range []time.Time{reportNow.Add(-time.Second), reportNow, {}} {
		t.Run(expires.String(), func(t *testing.T) {
			reportState(t)
			if r, err := AddReserve(Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: expires}, reportNow); err == nil || r.ID != "" {
				t.Fatalf("accepted expired reserve %+v: %v", r, err)
			}
			if _, err := os.Stat(reservesPath()); !os.IsNotExist(err) {
				t.Fatalf("expired add touched store: %v", err)
			}
		})
	}
}

func TestReserveMutationsPreserveUnknownEntriesAndFields(t *testing.T) {
	for _, action := range []string{"add", "use earliest", "use ID"} {
		t.Run(action, func(t *testing.T) {
			reportState(t)
			path := reservesPath()
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			original := `{"kind":"PlyQuotaReserves@1","future_root":{"version":9007199254740993},"reserves":[
    {"id":"later","provider":"codex","kind":"full","expires_at":"2026-12-12T22:36:00Z","future":{"n":9007199254740993}},
    {"id":"new-kind","provider":"codex","kind":"future","expires_at":"2026-12-12T22:36:00Z","payload":[1,2]},
    {"id":"first","provider":"codex","kind":"full","expires_at":"2026-12-10T22:00:00Z","future_field":true},
    {"id":"wrong-type","provider":"claude","kind":"model","model":{"next":"format"},"expires_at":"2027-01-01T00:00:00Z"},
    7,null,"future entry"]}`
			if err := os.WriteFile(path, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			var addedID, removedID string
			if action == "add" {
				r, err := AddReserve(Reserve{Provider: SourceClaude, Kind: ReserveWeekly, ExpiresAt: reportNow.Add(time.Hour)}, reportNow)
				if err != nil {
					t.Fatal(err)
				}
				addedID = r.ID
			} else {
				id := ""
				removedID = "first"
				if action == "use ID" {
					id = "later"
					removedID = id
				}
				r, err := UseReserve(SourceCodex, ReserveFull, "", id, reportNow)
				if err != nil || r.ID != removedID {
					t.Fatalf("use %+v %v", r, err)
				}
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var before, after map[string]json.RawMessage
			if err := json.Unmarshal([]byte(original), &before); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(data, &after); err != nil {
				t.Fatal(err)
			}
			if string(after["future_root"]) != string(before["future_root"]) {
				t.Errorf("lost root extension: %s", data)
			}
			var oldEntries, newEntries []json.RawMessage
			if err := json.Unmarshal(before["reserves"], &oldEntries); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(after["reserves"], &newEntries); err != nil {
				t.Fatal(err)
			}
			expected := 0
			for _, raw := range oldEntries {
				var identity struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(raw, &identity)
				if identity.ID == removedID && removedID != "" {
					continue
				}
				expected++
				var compact bytes.Buffer
				if err := json.Compact(&compact, raw); err != nil {
					t.Fatal(err)
				}
				found := false
				for _, got := range newEntries {
					if string(got) == compact.String() {
						found = true
					}
				}
				if !found {
					t.Errorf("lost unchanged entry %s; store %s", raw, data)
				}
			}
			if addedID != "" {
				expected++
			}
			if len(newEntries) != expected {
				t.Errorf("entries %d want %d: %s", len(newEntries), expected, data)
			}
		})
	}
}

func TestReserveMutationsRequireTheStoredFileKind(t *testing.T) {
	reportState(t)
	path := reservesPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{`{"reserves":[]}`, `null`, `{"kind":"PlyQuotaReserves@2","reserves":[]}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := AddReserve(Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: reportNow.Add(time.Hour)}, reportNow); err == nil {
			t.Errorf("accepted file %s", data)
		}
		got, err := os.ReadFile(path)
		if err != nil || string(got) != data {
			t.Errorf("changed unsupported file %s: %s %v", data, got, err)
		}
	}
}

func historyPoint(t *testing.T, at string, used float64, resets string) quotahistory.Point {
	t.Helper()
	parse := func(s string) time.Time {
		parsed, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	p := quotahistory.Point{At: parse(at), Used: used}
	if resets != "" {
		reset := parse(resets)
		p.ResetsAt = &reset
	}
	return p
}

// reserveIDs lists the stored and the used reserves by ID.
func reserveIDs(t *testing.T, now time.Time) (stored, used []string) {
	t.Helper()
	reserves, err := ReadReserves(now)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reserves {
		stored = append(stored, r.ID)
	}
	log, err := ReadUsedReserves()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range log {
		used = append(used, r.ID)
	}
	return stored, used
}

func addReserve(t *testing.T, r Reserve, now time.Time) Reserve {
	t.Helper()
	added, err := AddReserve(r, now)
	if err != nil {
		t.Fatal(err)
	}
	return added
}

// The points are the ones this machine recorded: Claude was reset on
// 2026-12-10 with an unchanged reset time (backlog 20261214-ef44878a).
func TestEarlyResetUsesTheEarliestReserveOfItsType(t *testing.T) {
	claudePrevious := historyPoint(t, "2026-12-10T04:57:41Z", 84, "2026-12-13T16:00:00Z")
	claudeNext := historyPoint(t, "2026-12-10T04:59:48Z", 0, "2026-12-13T16:00:00Z")
	for _, tc := range []struct {
		series         string
		previous, next quotahistory.Point
		provider       Source
		kind           string
		reportsLeft    string
	}{
		{"claude.weekly", claudePrevious, claudeNext, SourceClaude, ReserveWeekly, "codex/gpt-6-astra"},
	} {
		t.Run(tc.series, func(t *testing.T) {
			reportState(t)
			now := tc.next.At.Add(12 * time.Second)
			week := 7 * 24 * time.Hour
			later := addReserve(t, Reserve{Provider: tc.provider, Kind: tc.kind, ExpiresAt: now.Add(2 * week)}, now)
			first := addReserve(t, Reserve{Provider: tc.provider, Kind: tc.kind, ExpiresAt: now.Add(week)}, now)
			other := Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: now.Add(3 * week)}
			other = addReserve(t, other, now)
			model := addReserve(t, Reserve{Provider: SourceClaude, Kind: ReserveModel, Model: "claude-fable-5-2", ExpiresAt: now.Add(time.Hour)}, now)
			for _, r := range []Report{{Provider: SourceClaude, Model: "claude-fable-5-2"}, {Provider: SourceCodex, Model: "gpt-6-astra"}} {
				r.ReportedAt, r.ResetsAt, r.Reporter = now, now.Add(72*time.Hour), "test"
				if err := WriteReport(r, now); err != nil {
					t.Fatal(err)
				}
			}
			used, ok, err := UseObservedReset(tc.series, tc.previous, tc.next, now)
			if err != nil || !ok || used.ID != first.ID {
				t.Fatalf("used %+v %v %v, want %s", used, ok, err, first.ID)
			}
			stored, log := reserveIDs(t, now)
			if !slices.Equal(stored, []string{model.ID, later.ID, other.ID}) || !slices.Equal(log, []string{first.ID}) {
				t.Fatalf("stored %v, used %v", stored, log)
			}
			entries, err := ReadUsedReserves()
			if err != nil {
				t.Fatal(err)
			}
			if e := entries[0]; e.Provider != tc.provider || e.Kind != tc.kind || !e.ExpiresAt.Equal(first.ExpiresAt) || !e.UsedAt.Equal(now) ||
				e.Reason != UsedObservedReset || e.Series != tc.series || e.ObservedAt == nil || !e.ObservedAt.Equal(tc.next.At) {
				t.Fatalf("used entry %+v", e)
			}
			reports, err := ReadReports(now)
			if err != nil || len(reports) != 1 || string(reports[0].Provider)+"/"+reports[0].Model != tc.reportsLeft {
				t.Fatalf("reports %+v %v, want only %s", reports, err, tc.reportsLeft)
			}
		})
	}
}

// Codex resets early without using a stored reset: on 2026-12-12 and
// 2026-12-14 its weekly quota fell to 0 while the reset stayed available in
// ChatGPT (agents:ASSIGNMENT-2613). A codex full reserve is used only by hand.
func TestPointsThatShowNoEarlyResetUseNoReserve(t *testing.T) {
	previous := historyPoint(t, "2026-12-12T03:57:55Z", 76, "2026-12-14T15:39:31Z")
	for _, tc := range []struct {
		name           string
		series         string
		previous, next quotahistory.Point
	}{
		{"reset at its time, seen after it", "claude.weekly", previous, historyPoint(t, "2026-12-14T15:39:40Z", 0, "2026-12-21T15:39:31Z")},
		{"reset seen seconds before the previous reset time", "claude.weekly", previous, historyPoint(t, "2026-12-14T15:39:02Z", 0, "2026-12-21T15:39:02Z")},
		{"reset an hour before the previous reset time", "claude.weekly", previous, historyPoint(t, "2026-12-14T14:39:31Z", 0, "2026-12-21T14:39:31Z")},
		{"reset time moved by seconds", "claude.weekly", previous, historyPoint(t, "2026-12-12T03:58:55Z", 76, "2026-12-14T15:40:34Z")},
		{"fall of 17 points", "claude.weekly", historyPoint(t, "2026-12-12T03:57:55Z", 17, "2026-12-14T15:39:31Z"), historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z")},
		{"fall to 40 percent", "claude.weekly", previous, historyPoint(t, "2026-12-12T04:01:58Z", 40, "2026-12-14T15:39:31Z")},
		{"fall to 6 percent", "claude.weekly", previous, historyPoint(t, "2026-12-12T04:01:58Z", 6, "2026-12-19T04:01:57Z")},
		{"previous point without a reset time", "claude.weekly", historyPoint(t, "2026-12-12T03:57:55Z", 76, ""), historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z")},
		{"codex early reset", "codex.weekly", previous, historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z")},
		{"five-hour window", "codex.five_hour", previous, historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reportState(t)
			now := tc.next.At.Add(12 * time.Second)
			codex := addReserve(t, Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: now.Add(7 * 24 * time.Hour)}, now)
			claude := addReserve(t, Reserve{Provider: SourceClaude, Kind: ReserveWeekly, ExpiresAt: now.Add(8 * 24 * time.Hour)}, now)
			for _, r := range []Report{{Provider: SourceClaude, Model: "claude-fable-5-2"}, {Provider: SourceCodex, Model: "gpt-6-astra"}} {
				r.ReportedAt, r.ResetsAt, r.Reporter = now, now.Add(72*time.Hour), "test"
				if err := WriteReport(r, now); err != nil {
					t.Fatal(err)
				}
			}
			used, ok, err := UseObservedReset(tc.series, tc.previous, tc.next, now)
			if err != nil || ok {
				t.Fatalf("used %+v %v %v", used, ok, err)
			}
			if stored, log := reserveIDs(t, now); !slices.Equal(stored, []string{codex.ID, claude.ID}) || len(log) != 0 {
				t.Fatalf("stored %v, used %v", stored, log)
			}
			if reports, err := ReadReports(now); err != nil || len(reports) != 2 {
				t.Fatalf("reports %+v %v", reports, err)
			}
		})
	}
}

// The limits of the rule: the lead is more than an hour, the used percent at
// most 5 and the fall at least 20 points.
func TestEarlyResetLimits(t *testing.T) {
	previous := historyPoint(t, "2026-12-12T03:57:55Z", 25, "2026-12-14T15:39:31Z")
	if !earlyReset(previous, historyPoint(t, "2026-12-14T14:39:30Z", 5, "")) {
		t.Fatal("a fall of 20 points to 5 percent, an hour and a second early, is an early reset")
	}
}

// The pairs are this machine's points: the early resets of codex on
// 2026-12-12 and claude on 2026-12-10, and claude's ordinary weekly reset on
// 2026-12-13 (PLAN-394).
func TestClassifyJumpNamesResetsAndEarlyResets(t *testing.T) {
	for _, tc := range []struct {
		name           string
		previous, next quotahistory.Point
		want           string
	}{
		{"codex early reset", historyPoint(t, "2026-12-12T03:57:55Z", 76, "2026-12-14T15:39:31Z"), historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z"), JumpEarlyReset},
		{"claude early reset", historyPoint(t, "2026-12-10T04:57:41Z", 84, "2026-12-13T16:00:00Z"), historyPoint(t, "2026-12-10T04:59:48Z", 0, "2026-12-13T16:00:00Z"), JumpEarlyReset},
		{"claude reset", historyPoint(t, "2026-12-13T15:59:00Z", 94, "2026-12-13T16:00:00Z"), historyPoint(t, "2026-12-13T16:00:59Z", 0, "2026-12-20T16:00:00Z"), JumpReset},
		{"observed exactly at the reset time", historyPoint(t, "2026-12-13T15:59:00Z", 94, "2026-12-13T16:00:00Z"), historyPoint(t, "2026-12-13T16:00:00Z", 0, "2026-12-20T16:00:00Z"), JumpReset},
		{"seconds before the reset time", historyPoint(t, "2026-12-13T15:59:00Z", 94, "2026-12-13T16:00:00Z"), historyPoint(t, "2026-12-13T15:59:59Z", 0, "2026-12-20T16:00:00Z"), ""},
		{"no fall after the reset time", historyPoint(t, "2026-12-13T15:59:00Z", 0, "2026-12-13T16:00:00Z"), historyPoint(t, "2026-12-13T16:00:59Z", 0, "2026-12-20T16:00:00Z"), ""},
		{"rise", historyPoint(t, "2026-12-13T10:00:00Z", 50, "2026-12-13T16:00:00Z"), historyPoint(t, "2026-12-13T10:10:00Z", 52, "2026-12-13T16:00:00Z"), ""},
		{"previous point without a reset time", historyPoint(t, "2026-12-13T15:59:00Z", 94, ""), historyPoint(t, "2026-12-13T16:00:59Z", 0, "2026-12-20T16:00:00Z"), ""},
	} {
		if got := ClassifyJump(tc.previous, tc.next); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestEarlyResetWithoutAMatchingReserveIsNoError(t *testing.T) {
	previous := historyPoint(t, "2026-12-10T04:57:41Z", 84, "2026-12-13T16:00:00Z")
	next := historyPoint(t, "2026-12-10T04:59:48Z", 0, "2026-12-13T16:00:00Z")
	now := next.At.Add(12 * time.Second)
	reportState(t)
	if used, ok, err := UseObservedReset("claude.weekly", previous, next, now); err != nil || ok {
		t.Fatalf("without a reserve file: %+v %v %v", used, ok, err)
	}
	if _, err := os.Stat(reservesPath()); !os.IsNotExist(err) {
		t.Fatalf("the reserve file was written: %v", err)
	}
	model := addReserve(t, Reserve{Provider: SourceClaude, Kind: ReserveModel, Model: "claude-fable-5-2", ExpiresAt: now.Add(time.Hour)}, now)
	codex := addReserve(t, Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: now.Add(2 * time.Hour)}, now)
	expired := addReserve(t, Reserve{Provider: SourceClaude, Kind: ReserveWeekly, ExpiresAt: now.Add(time.Minute)}, now)
	after := now.Add(time.Minute)
	if used, ok, err := UseObservedReset("claude.weekly", previous, next, after); err != nil || ok {
		t.Fatalf("with other reserves: %+v %v %v", used, ok, err)
	}
	if stored, log := reserveIDs(t, now); !slices.Equal(stored, []string{expired.ID, model.ID, codex.ID}) || len(log) != 0 {
		t.Fatalf("stored %v, used %v", stored, log)
	}
}

func TestEarlyResetWithAnUnreadableReserveFileFails(t *testing.T) {
	reportState(t)
	if err := os.MkdirAll(filepath.Dir(reservesPath()), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reservesPath(), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	next := historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z")
	if _, ok, err := UseObservedReset("claude.weekly", historyPoint(t, "2026-12-12T03:57:55Z", 76, "2026-12-14T15:39:31Z"), next, next.At); err == nil || ok {
		t.Fatalf("used from an unreadable file: %v %v", ok, err)
	}
	if data, err := os.ReadFile(reservesPath()); err != nil || string(data) != "{" {
		t.Fatalf("changed file %s %v", data, err)
	}
}

func TestReserveUseIsLoggedAsManualWithTheStoredEntry(t *testing.T) {
	reportState(t)
	path := reservesPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	stored := `{"kind":"PlyQuotaReserves@1","reserves":[
 {"id":"first","provider":"codex","kind":"full","expires_at":"2026-12-10T22:00:00Z","future":{"n":9007199254740993}},
 {"id":"second","provider":"codex","kind":"full","expires_at":"2026-12-12T22:36:00Z"}]}`
	if err := os.WriteFile(path, []byte(stored), 0600); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		if used, err := UseReserve(SourceCodex, ReserveFull, "", "", reportNow); err != nil || used.ID != id {
			t.Fatalf("use %+v %v, want %s", used, err, id)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Reserves []json.RawMessage `json:"reserves"`
		Used     []json.RawMessage `json:"used"`
	}
	if err := json.Unmarshal(data, &file); err != nil || len(file.Reserves) != 0 || len(file.Used) != 2 {
		t.Fatalf("store %s %v", data, err)
	}
	want := `{"expires_at":"2026-12-10T22:00:00Z","future":{"n":9007199254740993},"id":"first","kind":"full","provider":"codex","reason":"manual","used_at":"2026-12-06T14:02:00Z"}`
	if string(file.Used[0]) != want {
		t.Fatalf("used entry %s, want %s", file.Used[0], want)
	}
	log, err := ReadUsedReserves()
	if err != nil || len(log) != 2 || log[1].ID != "second" || log[1].Reason != UsedManual || !log[1].UsedAt.Equal(reportNow) || log[1].Series != "" || log[1].ObservedAt != nil {
		t.Fatalf("used %+v %v", log, err)
	}
}

func TestReserveRemoveTakesOnlyTheEntryWithTheID(t *testing.T) {
	reportState(t)
	path := reservesPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	stored := `{"kind":"PlyQuotaReserves@1","reserves":[
 {"id":"live","provider":"codex","kind":"full","expires_at":"2026-12-12T22:36:00Z"},
 {"id":"expired","provider":"codex","kind":"full","expires_at":"2026-12-06T14:02:00Z"},
 {"id":"new-kind","provider":"codex","kind":"future","model":{"next":"format"},"expires_at":"2026-12-12T22:36:00Z"},
 {"id":"kept","provider":"codex","kind":"full","expires_at":"2026-12-12T22:36:00Z"},
 7,null,"future entry"]}`
	if err := os.WriteFile(path, []byte(stored), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteReport(Report{Provider: SourceCodex, Model: "gpt-6-astra", ReportedAt: reportNow, ResetsAt: reportNow.Add(72 * time.Hour), Reporter: "test"}, reportNow); err != nil {
		t.Fatal(err)
	}
	reports, err := os.ReadFile(reportsPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"live", "expired", "new-kind"} {
		removed, err := RemoveReserve(id, reportNow)
		var entry struct {
			ID string `json:"id"`
		}
		if err != nil || json.Unmarshal(removed, &entry) != nil || entry.ID != id {
			t.Fatalf("remove %s: %s %v", id, removed, err)
		}
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"live", "absent", ""} {
		if removed, err := RemoveReserve(id, reportNow); err == nil {
			t.Fatalf("removed %q: %s", id, removed)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("a failed remove changed the store: %s %v", after, err)
	}
	if want := `{"kind":"PlyQuotaReserves@1","removed":[` +
		`{"expires_at":"2026-12-12T22:36:00Z","id":"live","kind":"full","provider":"codex","removed_at":"2026-12-06T14:02:00Z"},` +
		`{"expires_at":"2026-12-06T14:02:00Z","id":"expired","kind":"full","provider":"codex","removed_at":"2026-12-06T14:02:00Z"},` +
		`{"expires_at":"2026-12-12T22:36:00Z","id":"new-kind","kind":"future","model":{"next":"format"},"provider":"codex","removed_at":"2026-12-06T14:02:00Z"}],` +
		`"reserves":[{"id":"kept","provider":"codex","kind":"full","expires_at":"2026-12-12T22:36:00Z"},7,null,"future entry"]}` + "\n"; string(after) != want {
		t.Fatalf("store %s, want %s", after, want)
	}
	if got, err := os.ReadFile(reportsPath()); err != nil || string(got) != string(reports) {
		t.Fatalf("reports changed: %s %v", got, err)
	}
}

func TestReserveRemoveKeepsTheUsedListAndListsTheRemovedEntry(t *testing.T) {
	reportState(t)
	week := 7 * 24 * time.Hour
	used := addReserve(t, Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: reportNow.Add(week)}, reportNow)
	removed := addReserve(t, Reserve{Provider: SourceClaude, Kind: ReserveModel, Model: "claude-fable-5-2", ExpiresAt: reportNow.Add(week)}, reportNow)
	if _, err := UseReserve(SourceCodex, ReserveFull, "", used.ID, reportNow); err != nil {
		t.Fatal(err)
	}
	before, err := ReadUsedReserves()
	if err != nil {
		t.Fatal(err)
	}
	at := reportNow.Add(90*time.Minute + 500*time.Millisecond)
	if _, err := RemoveReserve(removed.ID, at); err != nil {
		t.Fatal(err)
	}
	if after, err := ReadUsedReserves(); err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("used %+v %v, want %+v", after, err, before)
	}
	want := []RemovedReserve{{Reserve: removed, RemovedAt: at.Truncate(time.Second)}}
	if got, err := ReadRemovedReserves(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("removed %+v %v, want %+v", got, err, want)
	}
	if stored, _ := reserveIDs(t, reportNow); len(stored) != 0 {
		t.Fatalf("stored %v", stored)
	}
}
