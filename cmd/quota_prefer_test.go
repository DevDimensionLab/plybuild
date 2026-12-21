package cmd

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

func runQuotaPrefer(t *testing.T, state quota.State, args ...string) (string, error) {
	t.Helper()
	c := newQuotaCommand(quotaEnv{state: func() quota.State { return state }, now: func() time.Time { return reportNow }})
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(append([]string{"prefer"}, args...))
	err := c.Execute()
	return out.String(), err
}

func TestQuotaPreferRequiresExpiryStoresAndClears(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	for _, until := range []string{"2026-12-12", "2026-12-12T12:00:00+01:00"} {
		if _, err := runQuotaPrefer(t, state, "codex", "--until", until, "--reason", "use reserve"); err != nil {
			t.Fatal(err)
		}
		p, err := state.ReadPreference(reportNow)
		if err != nil || p == nil || p.Provider != quota.SourceCodex || p.Reason != "use reserve" {
			t.Fatalf("stored %v %v", p, err)
		}
	}
	if _, err := runQuotaPrefer(t, state, "--clear"); err != nil {
		t.Fatal(err)
	}
	if p, err := state.ReadPreference(reportNow); err != nil || p != nil {
		t.Fatalf("cleared %v %v", p, err)
	}
	for _, args := range [][]string{{"codex"}, {"codex", "--until", "bad", "--reason", "r"}, {"other", "--until", "2026-12-12", "--reason", "r"}, {"--clear", "codex"}, {"--clear", "--until", "2026-12-12"}} {
		if _, err := runQuotaPrefer(t, state, args...); err == nil || !strings.Contains(err.Error(), "quota_invalid_arguments") {
			t.Fatalf("accepted %v: %v", args, err)
		}
	}
}

func TestQuotaPreferRejectsExpiredExpiryWithoutReplacingPreference(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	if _, err := runQuotaPrefer(t, state, "claude", "--until", "2026-12-12", "--reason", "keep this"); err != nil {
		t.Fatal(err)
	}
	before, err := state.ReadPreference(reportNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, until := range []string{"2026-12-05", "2026-12-06T14:01:59Z", "2026-12-06T14:02:00Z", "2026-12-06T15:02:00+01:00"} {
		if _, err := runQuotaPrefer(t, state, "codex", "--until", until, "--reason", "expired"); err == nil || !strings.Contains(err.Error(), "quota_invalid_arguments") {
			t.Errorf("expired time accepted: %s %v", until, err)
		}
		got, err := state.ReadPreference(reportNow)
		if err != nil || got == nil || *got != *before {
			t.Errorf("expired request replaced preference: %+v %v", got, err)
		}
	}
	if _, err := runQuotaPrefer(t, state, "codex", "--until", "2026-12-06T14:02:01Z", "--reason", "one second ahead"); err != nil {
		t.Fatalf("future time rejected: %v", err)
	}
}
