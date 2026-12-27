package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

func runQuotaReserve(t *testing.T, now time.Time, args ...string) (string, error) {
	t.Helper()
	c := newQuotaCommand(quotaEnv{state: quota.SystemState, now: func() time.Time { return now }})
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage, c.SilenceErrors = true, true
	c.SetArgs(append([]string{"reserve"}, args...))
	err := c.Execute()
	return out.String(), err
}

func TestQuotaReserveAddListUseAndExpiry(t *testing.T) {
	quotaReportState(t)
	add := func(provider, kind, expires string, extra ...string) string {
		t.Helper()
		args := append([]string{"add", "--provider", provider, "--kind", kind, "--expires", expires, "--format", "json"}, extra...)
		out, err := runQuotaReserve(t, reportNow, args...)
		var r struct {
			ID string `json:"id"`
		}
		if err != nil || json.Unmarshal([]byte(out), &r) != nil || r.ID == "" {
			t.Fatalf("add: %s %v", out, err)
		}
		return r.ID
	}
	later := add("codex", "full", "2026-12-12T22:36:00Z")
	first := add("codex", "full", "2026-12-10T22:00:00Z")
	model := add("claude", "model", "2027-03-09T07:59:00Z", "--model", "claude-fable-5-2")
	if first == later {
		t.Fatal("reserves must have distinct IDs")
	}
	out, err := runQuotaReserve(t, reportNow, "list", "--format", "json")
	if err != nil || !strings.Contains(out, first) || !strings.Contains(out, model) {
		t.Fatalf("list: %s %v", out, err)
	}
	out, err = runQuotaReserve(t, reportNow, "use", "--provider", "codex", "--kind", "full", "--format", "json")
	if err != nil || !strings.Contains(out, first) || strings.Contains(out, later) {
		t.Fatalf("use earliest: %s %v", out, err)
	}
	if _, err := runQuotaReserve(t, reportNow, "use", "--provider", "claude", "--kind", "weekly", "--id", later); err == nil {
		t.Fatal("used mismatched provider/kind")
	}
	out, err = runQuotaReserve(t, reportNow, "use", "--provider", "codex", "--kind", "full", "--id", later)
	if err != nil || !strings.Contains(out, later) {
		t.Fatalf("use ID: %s %v", out, err)
	}
	out, err = runQuotaReserve(t, time.Date(2027, 3, 9, 7, 59, 0, 0, time.UTC), "list", "--format", "json")
	if err != nil || strings.Contains(out, model) {
		t.Fatalf("expired: %s %v", out, err)
	}
}

func TestQuotaReserveRejectsInvalidKindsAndArguments(t *testing.T) {
	quotaReportState(t)
	for _, args := range [][]string{
		{"add", "--provider", "claude", "--kind", "full", "--expires", "2027-01-01T00:00:00Z"},
		{"add", "--provider", "codex", "--kind", "weekly", "--expires", "2027-01-01T00:00:00Z"},
		{"add", "--provider", "claude", "--kind", "model", "--expires", "2027-01-01T00:00:00Z"},
		{"add", "--provider", "claude", "--kind", "weekly", "--expires", "bad"},
		{"list", "--format", "bad"},
	} {
		if out, err := runQuotaReserve(t, reportNow, args...); err == nil {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
}

func TestQuotaReserveAddExpiredIsUsageError(t *testing.T) {
	quotaReportState(t)
	for _, expires := range []string{"2026-12-06T14:01:59Z", "2026-12-06T14:02:00Z"} {
		out, err := runQuotaReserve(t, reportNow, "add", "--provider", "codex", "--kind", "full", "--expires", expires, "--format", "json")
		if err == nil || !strings.HasPrefix(err.Error(), "quota_invalid_arguments:") || !strings.Contains(err.Error(), "--expires") || out != "" {
			t.Fatalf("expired add: %s %v", out, err)
		}
	}
}

// quotaReserveList is the JSON answer of ply quota reserve list.
type quotaReserveList struct {
	Kind     string                 `json:"kind"`
	Reserves []quota.Reserve        `json:"reserves"`
	Used     []quota.UsedReserve    `json:"used"`
	Removed  []quota.RemovedReserve `json:"removed"`
}

func listQuotaReserves(t *testing.T, now time.Time) quotaReserveList {
	t.Helper()
	out, err := runQuotaReserve(t, now, "list", "--format", "json")
	var list quotaReserveList
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Kind != quota.ReservesKind || list.Reserves == nil || list.Used == nil || list.Removed == nil {
		t.Fatalf("list: %s %v", out, err)
	}
	return list
}

// Backlog 20261214-f0abf252: an entry that should not be there is removed
// without the effects of a use.
func TestQuotaReserveRemoveTakesTheEntryWithTheIDAndIsNoUse(t *testing.T) {
	quotaReportState(t)
	add := func(expires time.Time) quota.Reserve {
		t.Helper()
		r, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: expires}, reportNow)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	wrong, kept := add(reportNow.Add(time.Hour)), add(reportNow.Add(2*time.Hour))
	if err := quota.SystemState().WriteReport(quota.Report{Provider: quota.SourceCodex, Model: "gpt-6-astra", ReportedAt: reportNow, ResetsAt: reportNow.Add(72 * time.Hour), Reporter: "test"}, reportNow); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"remove"},
		{"remove", "--id", "absent"},
		{"remove", "--id", wrong.ID, "--provider", "codex"},
		{"remove", "--id", wrong.ID, "--kind", "full"},
		{"remove", "--id", wrong.ID, "--format", "yaml"},
	} {
		if out, err := runQuotaReserve(t, reportNow, args...); err == nil {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
	if _, err := runQuotaReserve(t, reportNow, "remove", "--id", "absent"); err == nil || !strings.Contains(err.Error(), "absent") {
		t.Fatalf("unknown ID: %v", err)
	}
	if list := listQuotaReserves(t, reportNow); len(list.Reserves) != 2 {
		t.Fatalf("a refused remove changed the reserves: %+v", list)
	}
	// The clock is after the entry's expiry: remove finds it all the same.
	out, err := runQuotaReserve(t, reportNow.Add(90*time.Minute), "remove", "--id", wrong.ID, "--format", "json")
	var removed quota.Reserve
	if err != nil || json.Unmarshal([]byte(out), &removed) != nil || removed.ID != wrong.ID || !removed.ExpiresAt.Equal(wrong.ExpiresAt) {
		t.Fatalf("remove: %s %v", out, err)
	}
	if out, err := runQuotaReserve(t, reportNow, "remove", "--id", kept.ID); err != nil || out != kept.ID+" removed\n" {
		t.Fatalf("remove text: %q %v", out, err)
	}
	list := listQuotaReserves(t, reportNow)
	if len(list.Reserves) != 0 || len(list.Used) != 0 || len(list.Removed) != 2 {
		t.Fatalf("after remove: %+v", list)
	}
	if r := list.Removed[0]; r.Reserve != wrong || !r.RemovedAt.Equal(reportNow.Add(90*time.Minute)) || list.Removed[1].Reserve != kept || !list.Removed[1].RemovedAt.Equal(reportNow) {
		t.Fatalf("removed: %+v", list.Removed)
	}
	want := wrong.ID + " codex full expires 2026-12-06T15:02:00Z removed 2026-12-06T15:32:00Z\n" +
		kept.ID + " codex full expires 2026-12-06T16:02:00Z removed 2026-12-06T14:02:00Z\n"
	if out, err := runQuotaReserve(t, reportNow, "list"); err != nil || out != want {
		t.Fatalf("text %q %v, want %q", out, err, want)
	}
	if reports, err := quota.SystemState().ReadReports(reportNow); err != nil || len(reports) != 1 {
		t.Fatalf("remove touched the model reports: %+v %v", reports, err)
	}
}

// observedResetUse is a claude weekly reserve that an older Ply used, with
// the reason observed_reset, for the early reset of series observed at
// observed (RFC 3339).
func observedResetUse(series, observed string) quota.UsedReserve {
	at, err := time.Parse(time.RFC3339, observed)
	if err != nil {
		panic(err)
	}
	return quota.UsedReserve{
		Reserve:    quota.Reserve{ID: "observed-" + observed, Provider: quota.SourceClaude, Kind: quota.ReserveWeekly, ExpiresAt: at.Add(time.Hour)},
		ReserveUse: quota.ReserveUse{UsedAt: at.Add(5 * time.Second), Reason: quota.UsedObservedReset, Series: series, ObservedAt: &at},
	}
}

// writeObservedResetUses writes a reserve file with no stored reserves and
// uses as the used list.
func writeObservedResetUses(t *testing.T, uses ...quota.UsedReserve) {
	t.Helper()
	data, err := json.Marshal(struct {
		Kind     string              `json:"kind"`
		Reserves []quota.Reserve     `json:"reserves"`
		Used     []quota.UsedReserve `json:"used"`
	}{quota.ReservesKind, []quota.Reserve{}, uses})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ply", "quota-reserves.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaReserveListShowsTheUsedResets(t *testing.T) {
	quotaReportState(t)
	seen := observedResetUse("claude.weekly", "2026-12-06T14:03:00Z")
	writeObservedResetUses(t, seen)
	var ids []string
	for range 3 {
		r, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: reportNow.Add(time.Duration(len(ids)+1) * time.Hour)}, reportNow)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	if out, err := runQuotaReserve(t, reportNow, "use", "--provider", "codex", "--kind", "full"); err != nil || !strings.Contains(out, ids[0]) {
		t.Fatalf("use: %s %v", out, err)
	}
	list := listQuotaReserves(t, reportNow)
	if len(list.Reserves) != 2 || list.Reserves[0].ID != ids[1] || list.Reserves[1].ID != ids[2] || len(list.Used) != 2 {
		t.Fatalf("list: %+v", list)
	}
	observed, manual := list.Used[0], list.Used[1]
	if manual.ID != ids[0] || manual.Reason != quota.UsedManual || !manual.UsedAt.Equal(reportNow) || manual.Provider != quota.SourceCodex || manual.Kind != quota.ReserveFull || manual.ObservedAt != nil {
		t.Fatalf("manual use: %+v", manual)
	}
	if observed.ID != seen.ID || observed.Reason != quota.UsedObservedReset || observed.Series != "claude.weekly" || observed.ObservedAt == nil || !observed.ObservedAt.Equal(*seen.ObservedAt) {
		t.Fatalf("observed use: %+v", observed)
	}
	want := ids[1] + " codex full expires 2026-12-06T16:02:00Z\n" +
		ids[2] + " codex full expires 2026-12-06T17:02:00Z\n" +
		seen.ID + " claude weekly expires 2026-12-06T15:03:00Z used 2026-12-06T14:03:05Z observed_reset claude.weekly 2026-12-06T14:03:00Z\n" +
		ids[0] + " codex full expires 2026-12-06T15:02:00Z used 2026-12-06T14:02:00Z manual\n"
	if out, err := runQuotaReserve(t, reportNow, "list"); err != nil || out != want {
		t.Fatalf("text %q %v, want %q", out, err, want)
	}
}

func TestQuotaReserveAlertDryRunSelectsTightestReachedThreshold(t *testing.T) {
	quotaReportState(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	add := func(until time.Duration) string {
		t.Helper()
		r, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{
			Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: now.Add(until),
		}, now.Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return r.ID
	}
	expired := add(0)
	six := add(6 * time.Hour)
	fortyEight := add(48 * time.Hour)
	later := add(48*time.Hour + time.Second)
	c := newQuotaCommand(quotaEnv{state: quota.SystemState,
		now:    func() time.Time { return now.Add(-72 * time.Hour) },
		codex:  func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured },
		claude: func() (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured },
	})
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceUsage, c.SilenceErrors = true, true
	c.SetArgs([]string{"reserve", "alert", "--dry-run", "--now", now.Format(time.RFC3339), "--route", filepath.Join(t.TempDir(), "absent.json"), "--format", "json"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	var got struct {
		Reserves int `json:"reserves"`
		Alerts   []struct {
			ReserveID  string `json:"reserve_id"`
			EventID    string `json:"event_id"`
			Status     string `json:"status"`
			Title      string `json:"title"`
			Summary    string `json:"summary"`
			NextAction string `json:"next_action"`
		} `json:"alerts"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Reserves != 3 || len(got.Alerts) != 3 {
		t.Fatalf("expired %s should be absent: %s", expired, &out)
	}
	first, second, skipped := got.Alerts[0], got.Alerts[1], got.Alerts[2]
	if first.EventID != six+"-6h" || second.EventID != fortyEight+"-48h" ||
		first.Status != "would_send" || second.Status != "would_send" ||
		skipped.ReserveID != later || skipped.EventID != "" || skipped.Status != "skipped" {
		t.Fatalf("thresholds: %s", &out)
	}
	if first.Title != "Kvote går ut innen 6h: codex full" ||
		first.Summary != "codex full går ut 19.12 kl. 17:00. Nå: ukjent" ||
		first.NextAction != "Bruk kvoten før den går ut, hvis det lønner seg." {
		t.Fatalf("notification text: %+v", first)
	}
}

// In a run of a ply loop job the alert writes a receipt of the notices it
// sent to the file Ply names.
func TestQuotaReserveAlertWritesAReceiptInALoopRun(t *testing.T) {
	quotaReportState(t)
	result := loopResultFile(t)
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	c := newQuotaCommand(quotaEnv{state: quota.SystemState, now: func() time.Time { return now }})
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SilenceUsage, c.SilenceErrors = true, true
	c.SetArgs([]string{"reserve", "alert", "--route", filepath.Join(t.TempDir(), "absent.json")})
	if err := c.Execute(); err != nil || out.String() != "Reserves: 0\n" {
		t.Fatalf("alert %q, %v", out.String(), err)
	}
	want := `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Sendte varsler","value":0,"effect":"created"}]}` + "\n"
	if got := readLoopResult(t, result); got != want {
		t.Fatalf("receipt %q", got)
	}
}
