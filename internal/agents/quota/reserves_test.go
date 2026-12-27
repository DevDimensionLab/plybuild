package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
)

func TestReservesReadPerElementAndRefuseToOverwriteUnreadableFile(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	path := filepath.Join(filepath.Dir(state.reportsPath()), "quota-reserves.json")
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
	got, err := state.ReadReserves(reportNow)
	if err != nil || len(got) != 1 || got[0].ID != "good" {
		t.Fatalf("read %+v %v", got, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := state.AddReserve(io.Discard, Reserve{Provider: SourceClaude, Kind: ReserveWeekly, ExpiresAt: reportNow.Add(time.Hour)}, reportNow); err == nil {
		t.Fatal("overwrote unreadable file")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "{" {
		t.Fatalf("changed file %s %v", data, err)
	}
}

func TestReserveUseSelectsExactModelAndID(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	add := func(model string) Reserve {
		t.Helper()
		r, err := state.AddReserve(io.Discard, Reserve{Provider: SourceClaude, Kind: ReserveModel, Model: model, ExpiresAt: reportNow.Add(time.Hour)}, reportNow)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first, second := add("fable"), add("opus")
	if _, err := state.UseReserve(io.Discard, SourceClaude, ReserveModel, "fable", second.ID, reportNow); err == nil {
		t.Fatal("used another model")
	}
	used, err := state.UseReserve(io.Discard, SourceClaude, ReserveModel, "fable", "", reportNow)
	if err != nil || used.ID != first.ID {
		t.Fatalf("use %+v %v", used, err)
	}
	if _, err := state.UseReserve(io.Discard, SourceClaude, ReserveModel, "fable", "", reportNow); err == nil {
		t.Fatal("used absent reserve")
	}
	if got, err := state.ReadReserves(reportNow); err != nil || len(got) != 1 || got[0].ID != second.ID {
		t.Fatalf("remaining %+v %v", got, err)
	}
	if info, err := os.Stat(state.reservesPath()); err != nil || info.Mode().Perm() != 0600 {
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
			t.Parallel()
			state := State(t.TempDir())
			for _, r := range []Report{
				{Provider: SourceClaude, Model: "claude-fable-5-2"},
				{Provider: SourceClaude, Model: "claude-opus-5-5", RemainingPercent: remaining(20)},
				{Provider: SourceCodex, Model: "gpt-6-astra", RemainingPercent: remaining(5)},
			} {
				r.ReportedAt, r.ResetsAt, r.Reporter = reportNow, reportNow.Add(72*time.Hour), "test"
				if err := state.WriteReport(r, reportNow); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := state.AddReserve(io.Discard, Reserve{Provider: tc.provider, Kind: tc.kind, Model: tc.model, ExpiresAt: reportNow.Add(time.Hour)}, reportNow); err != nil {
				t.Fatal(err)
			}
			if _, err := state.UseReserve(io.Discard, tc.provider, tc.kind, tc.model, "", reportNow); err != nil {
				t.Fatal(err)
			}
			got, err := state.ReadReports(reportNow)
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
	t.Parallel()
	state := State(t.TempDir())
	if err := state.WriteReport(Report{Provider: SourceClaude, Model: "claude-fable-5-2", ReportedAt: reportNow, ResetsAt: reportNow.Add(time.Hour), Reporter: "test"}, reportNow); err != nil {
		t.Fatal(err)
	}
	if _, err := state.UseReserve(io.Discard, SourceClaude, ReserveWeekly, "", "", reportNow); err == nil {
		t.Fatal("used absent reserve")
	}
	if got, err := state.ReadReports(reportNow); err != nil || len(got) != 1 {
		t.Fatalf("reports %+v %v", got, err)
	}
}

func TestReserveAddRejectsExpiredWithoutWriting(t *testing.T) {
	for _, expires := range []time.Time{reportNow.Add(-time.Second), reportNow, {}} {
		t.Run(expires.String(), func(t *testing.T) {
			t.Parallel()
			state := State(t.TempDir())
			if r, err := state.AddReserve(io.Discard, Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: expires}, reportNow); err == nil || r.ID != "" {
				t.Fatalf("accepted expired reserve %+v: %v", r, err)
			}
			if _, err := os.Stat(state.reservesPath()); !os.IsNotExist(err) {
				t.Fatalf("expired add touched store: %v", err)
			}
		})
	}
}

func TestReserveMutationsPreserveUnknownEntriesAndFields(t *testing.T) {
	for _, action := range []string{"add", "use earliest", "use ID"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			state := State(t.TempDir())
			path := state.reservesPath()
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
				r, err := state.AddReserve(io.Discard, Reserve{Provider: SourceClaude, Kind: ReserveWeekly, ExpiresAt: reportNow.Add(time.Hour)}, reportNow)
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
				r, err := state.UseReserve(io.Discard, SourceCodex, ReserveFull, "", id, reportNow)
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
	t.Parallel()
	state := State(t.TempDir())
	path := state.reservesPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{`{"reserves":[]}`, `null`, `{"kind":"PlyQuotaReserves@2","reserves":[]}`} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := state.AddReserve(io.Discard, Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: reportNow.Add(time.Hour)}, reportNow); err == nil {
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
func reserveIDs(t *testing.T, state State, now time.Time) (stored, used []string) {
	t.Helper()
	reserves, err := state.ReadReserves(now)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range reserves {
		stored = append(stored, r.ID)
	}
	log, err := state.ReadUsedReserves()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range log {
		used = append(used, r.ID)
	}
	return stored, used
}

func addReserve(t *testing.T, state State, r Reserve, now time.Time) Reserve {
	t.Helper()
	added, err := state.AddReserve(io.Discard, r, now)
	if err != nil {
		t.Fatal(err)
	}
	return added
}

// Pairs of points that are no early reset.
func TestPointsThatShowNoEarlyReset(t *testing.T) {
	previous := historyPoint(t, "2026-12-12T03:57:55Z", 76, "2026-12-14T15:39:31Z")
	for _, tc := range []struct {
		name           string
		previous, next quotahistory.Point
	}{
		{"reset at its time, seen after it", previous, historyPoint(t, "2026-12-14T15:39:40Z", 0, "2026-12-21T15:39:31Z")},
		{"reset seen seconds before the previous reset time", previous, historyPoint(t, "2026-12-14T15:39:02Z", 0, "2026-12-21T15:39:02Z")},
		{"reset an hour before the previous reset time", previous, historyPoint(t, "2026-12-14T14:39:31Z", 0, "2026-12-21T14:39:31Z")},
		{"reset time moved by seconds", previous, historyPoint(t, "2026-12-12T03:58:55Z", 76, "2026-12-14T15:40:34Z")},
		{"fall of 17 points", historyPoint(t, "2026-12-12T03:57:55Z", 17, "2026-12-14T15:39:31Z"), historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z")},
		{"fall to 40 percent", previous, historyPoint(t, "2026-12-12T04:01:58Z", 40, "2026-12-14T15:39:31Z")},
		{"fall to 6 percent", previous, historyPoint(t, "2026-12-12T04:01:58Z", 6, "2026-12-19T04:01:57Z")},
		{"previous point without a reset time", historyPoint(t, "2026-12-12T03:57:55Z", 76, ""), historyPoint(t, "2026-12-12T04:01:58Z", 0, "2026-12-19T04:01:57Z")},
	} {
		if ClassifyJump(tc.previous, tc.next) == JumpEarlyReset {
			t.Errorf("%s is classified as an early reset", tc.name)
		}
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

func TestReserveUseIsLoggedAsManualWithTheStoredEntry(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	path := state.reservesPath()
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
		if used, err := state.UseReserve(io.Discard, SourceCodex, ReserveFull, "", "", reportNow); err != nil || used.ID != id {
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
	log, err := state.ReadUsedReserves()
	if err != nil || len(log) != 2 || log[1].ID != "second" || log[1].Reason != UsedManual || !log[1].UsedAt.Equal(reportNow) || log[1].Series != "" || log[1].ObservedAt != nil {
		t.Fatalf("used %+v %v", log, err)
	}
}

func TestReserveRemoveTakesOnlyTheEntryWithTheID(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	path := state.reservesPath()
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
	if err := state.WriteReport(Report{Provider: SourceCodex, Model: "gpt-6-astra", ReportedAt: reportNow, ResetsAt: reportNow.Add(72 * time.Hour), Reporter: "test"}, reportNow); err != nil {
		t.Fatal(err)
	}
	reports, err := os.ReadFile(state.reportsPath())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"live", "expired", "new-kind"} {
		removed, err := state.RemoveReserve(io.Discard, id, reportNow)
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
		if removed, err := state.RemoveReserve(io.Discard, id, reportNow); err == nil {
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
	if got, err := os.ReadFile(state.reportsPath()); err != nil || string(got) != string(reports) {
		t.Fatalf("reports changed: %s %v", got, err)
	}
}

func TestReserveRemoveKeepsTheUsedListAndListsTheRemovedEntry(t *testing.T) {
	t.Parallel()
	state := State(t.TempDir())
	week := 7 * 24 * time.Hour
	used := addReserve(t, state, Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: reportNow.Add(week)}, reportNow)
	removed := addReserve(t, state, Reserve{Provider: SourceClaude, Kind: ReserveModel, Model: "claude-fable-5-2", ExpiresAt: reportNow.Add(week)}, reportNow)
	if _, err := state.UseReserve(io.Discard, SourceCodex, ReserveFull, "", used.ID, reportNow); err != nil {
		t.Fatal(err)
	}
	before, err := state.ReadUsedReserves()
	if err != nil {
		t.Fatal(err)
	}
	at := reportNow.Add(90*time.Minute + 500*time.Millisecond)
	if _, err := state.RemoveReserve(io.Discard, removed.ID, at); err != nil {
		t.Fatal(err)
	}
	if after, err := state.ReadUsedReserves(); err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("used %+v %v, want %+v", after, err, before)
	}
	want := []RemovedReserve{{Reserve: removed, RemovedAt: at.Truncate(time.Second)}}
	if got, err := state.ReadRemovedReserves(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("removed %+v %v, want %+v", got, err, want)
	}
	if stored, _ := reserveIDs(t, state, reportNow); len(stored) != 0 {
		t.Fatalf("stored %v", stored)
	}
}

func TestUseReserveClearsReportsWhenLockReleaseFails(t *testing.T) {
	state := State(t.TempDir())
	reserve := addReserve(t, state, Reserve{Provider: SourceCodex, Kind: ReserveFull, ExpiresAt: reportNow.Add(time.Hour)}, reportNow)
	report := Report{Provider: SourceCodex, Model: "gpt-6-astra", Reporter: "test", ReportedAt: reportNow, ResetsAt: reportNow.Add(time.Hour)}
	if err := state.WriteReport(report, reportNow); err != nil {
		t.Fatal(err)
	}
	acquire := acquireReservesLock
	t.Cleanup(func() { acquireReservesLock = acquire })
	acquireReservesLock = func(path string, opts filelock.Options) (*filelock.Lock, error) {
		opts.Fail = func(op string) error {
			if op == "lock-close" {
				return errors.New("injected reserve lock close failure")
			}
			return nil
		}
		return acquire(path, opts)
	}
	var warnings strings.Builder
	got, err := state.UseReserve(&warnings, SourceCodex, ReserveFull, "", reserve.ID, reportNow)
	if err != nil || got.ID != reserve.ID {
		t.Fatalf("use gave %+v, %v, want %s", got, err, reserve.ID)
	}
	if reports, err := state.ReadReports(reportNow); err != nil || len(reports) != 0 {
		t.Fatalf("reports after using reserve: %+v, %v", reports, err)
	}
	if warning := warnings.String(); strings.Count(warning, "\n") != 1 || !strings.Contains(warning, "injected reserve lock close failure") {
		t.Fatalf("warnings %q, want one release warning", warning)
	}
}
