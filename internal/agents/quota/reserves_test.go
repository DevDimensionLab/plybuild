package quota

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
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
