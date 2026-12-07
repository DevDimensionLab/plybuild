package cmd

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func runQuotaReserve(t *testing.T, now time.Time, args ...string) (string, error) {
	t.Helper()
	c := newQuotaCommand(quotaEnv{now: func() time.Time { return now }})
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
