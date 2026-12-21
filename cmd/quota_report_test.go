package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

var reportNow = time.Date(2026, 12, 6, 14, 2, 0, 0, time.UTC)

// quotaReportState gives the test its own report file and returns its path.
func quotaReportState(t *testing.T) string {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	return filepath.Join(state, "ply", "quota-reports.json")
}

type reportDoc struct {
	Kind       string `json:"kind"`
	Provider   string `json:"provider"`
	Model      string `json:"model"`
	Exhausted  bool   `json:"exhausted"`
	ReportedAt string `json:"reported_at"`
	ResetsAt   string `json:"resets_at"`
	Reporter   string `json:"reporter"`
	Cleared    *bool  `json:"cleared"`
}

// runQuotaReport runs ply quota report at reportNow with fake quota readers
// and counts their calls.
func runQuotaReport(t *testing.T, state quota.State, fakes *agentFakes, args ...string) (string, error) {
	t.Helper()
	stdout, _, err := runQuotaReportWithStderr(t, state, fakes, args...)
	return stdout, err
}

func runQuotaReportWithStderr(t *testing.T, state quota.State, fakes *agentFakes, args ...string) (string, string, error) {
	t.Helper()
	readers := fakes.readers(t)
	command := newQuotaCommand(quotaEnv{state: func() quota.State { return state }, policy: readers.policy, now: func() time.Time { return reportNow }, codex: readers.codex, claude: readers.claude})
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SilenceErrors, command.SilenceUsage = true, true
	command.SetArgs(append([]string{"report"}, args...))
	err := command.Execute()
	return stdout.String(), stderr.String(), err
}

func reportJSON(t *testing.T, state quota.State, fakes *agentFakes, args ...string) reportDoc {
	t.Helper()
	out, err := runQuotaReport(t, state, fakes, append(args, "--format", "json")...)
	if err != nil {
		t.Fatalf("quota report %v: %v", args, err)
	}
	var doc reportDoc
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Kind != "PlyQuotaReport@1" {
		t.Fatalf("report %s: %v", out, err)
	}
	return doc
}

func storedReports(t *testing.T, state quota.State, now time.Time) []quota.Report {
	t.Helper()
	reports, err := state.ReadReports(now)
	if err != nil {
		t.Fatal(err)
	}
	return reports
}

func TestQuotaReportStoresTheGivenResetWithoutReadingQuota(t *testing.T) {
	state := quota.State(t.TempDir())
	t.Setenv("PLY_ACTOR", "claude:task-1")
	fakes := &agentFakes{}
	doc := reportJSON(t, state, fakes, "--provider", "claude", "--model", "claude-fable-5-2", "--exhausted", "--resets-at", "2026-12-06T18:00:00+01:00")
	want := reportDoc{Kind: "PlyQuotaReport@1", Provider: "claude", Model: "claude-fable-5-2", Exhausted: true, ReportedAt: "2026-12-06T14:02:00Z", ResetsAt: "2026-12-06T17:00:00Z", Reporter: "claude:task-1"}
	if doc != want {
		t.Fatalf("report %+v, want %+v", doc, want)
	}
	if fakes.codexCalls+fakes.claudeCalls != 0 {
		t.Fatal("quota read although --resets-at was given")
	}
	stored := storedReports(t, state, reportNow)
	if len(stored) != 1 || stored[0].Provider != quota.SourceClaude || stored[0].Model != "claude-fable-5-2" || stored[0].Reporter != "claude:task-1" ||
		!stored[0].ReportedAt.Equal(reportNow) || !stored[0].ResetsAt.Equal(time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)) {
		t.Fatalf("stored %+v", stored)
	}
	text, err := runQuotaReport(t, state, fakes, "--provider", "claude", "--model", "claude-fable-5-2", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z")
	if err != nil || text != "claude claude-fable-5-2 reported exhausted, resets 2026-12-06T17:00:00Z\n" {
		t.Fatalf("text %q %v", text, err)
	}
}

func TestQuotaReportWithoutResetUsesTheSharedWeeklyResetOfThatProvider(t *testing.T) {
	state := quota.State(t.TempDir())
	t.Setenv("PLY_ACTOR", "")
	claude := &quota.Snapshot{Source: quota.SourceClaude, ObservedAt: reportNow, Windows: []quota.Window{
		{ID: quota.Weekly, UsedPercent: 61, ResetsAt: agentReportAt(48 * time.Hour)},
		{ID: quota.FiveHour, UsedPercent: 14, ResetsAt: agentReportAt(3 * time.Hour)},
		{ID: quota.Weekly, Pool: "fable", UsedPercent: 100, ResetsAt: agentReportAt(time.Hour)},
	}}
	fakes := &agentFakes{claude: func() (*quota.Snapshot, error) { return claude, nil }}
	doc := reportJSON(t, state, fakes, "--provider", "claude", "--model", "claude-fable-5-2", "--exhausted")
	if doc.ResetsAt != "2026-12-08T14:02:00Z" || doc.Reporter != "" {
		t.Fatalf("report %+v", doc)
	}
	if fakes.claudeCalls != 1 || fakes.codexCalls != 0 {
		t.Fatalf("read %d Claude and %d Codex, want only the reported provider", fakes.claudeCalls, fakes.codexCalls)
	}
	codex := &quota.Snapshot{Source: quota.SourceCodex, ObservedAt: reportNow, Windows: []quota.Window{{ID: quota.Weekly, UsedPercent: 61, ResetsAt: agentReportAt(5 * time.Hour)}}}
	fakes = &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return codex, nil }}
	if doc := reportJSON(t, state, fakes, "--provider", "codex", "--model", "gpt-6-astra", "--exhausted"); doc.ResetsAt != "2026-12-06T19:02:00Z" || fakes.codexCalls != 1 {
		t.Fatalf("codex report %+v after %d reads", doc, fakes.codexCalls)
	}
}

func agentReportAt(offset time.Duration) *time.Time {
	t := reportNow.Add(offset)
	return &t
}

func TestQuotaReportWithoutAKnownResetAsksForOne(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	path := filepath.Join(string(state), "ply", "quota-reports.json")
	passed := &quota.Snapshot{Source: quota.SourceClaude, ObservedAt: reportNow, Windows: []quota.Window{
		{ID: quota.FiveHour, UsedPercent: 14, ResetsAt: agentReportAt(-time.Minute)}, {ID: quota.Weekly, UsedPercent: 61},
	}}
	for name, read := range map[string]func() (*quota.Snapshot, error){
		"no future reset": func() (*quota.Snapshot, error) { return passed, nil },
		"no snapshot":     func() (*quota.Snapshot, error) { return nil, nil },
		"failed read":     func() (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured },
	} {
		out, err := runQuotaReport(t, state, &agentFakes{claude: read}, "--provider", "claude", "--model", "claude-fable-5-2", "--exhausted")
		if err == nil || !strings.HasPrefix(err.Error(), "resets_at_unknown:") || !strings.Contains(err.Error(), "--resets-at") || out != "" {
			t.Fatalf("%s: %q %v", name, out, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("refused report wrote the file: %v", err)
	}
}

func TestQuotaReportReplacesAndClears(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	fakes := &agentFakes{}
	base := []string{"--provider", "claude", "--model", "claude-fable-5-2"}
	reportJSON(t, state, fakes, append(base, "--exhausted", "--resets-at", "2026-12-06T17:00:00Z")...)
	reportJSON(t, state, fakes, "--provider", "codex", "--model", "gpt-6-astra", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z")
	reportJSON(t, state, fakes, append(base, "--exhausted", "--resets-at", "2026-12-07T09:00:00Z")...)
	stored := storedReports(t, state, reportNow)
	if len(stored) != 2 {
		t.Fatalf("stored %+v", stored)
	}
	for _, r := range stored {
		if r.Provider == quota.SourceClaude && !r.ResetsAt.Equal(time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)) {
			t.Fatalf("report not replaced: %+v", r)
		}
	}
	// The report is gone at its reset without anyone clearing it.
	if left := storedReports(t, state, time.Date(2026, 12, 6, 17, 0, 0, 0, time.UTC)); len(left) != 1 || left[0].Provider != quota.SourceClaude {
		t.Fatalf("after the Codex reset: %+v", left)
	}
	yes, no := true, false
	if doc := reportJSON(t, state, fakes, append(base, "--clear")...); doc.Cleared == nil || *doc.Cleared != yes || doc.Exhausted {
		t.Fatalf("clear %+v", doc)
	}
	if doc := reportJSON(t, state, fakes, append(base, "--clear")...); doc.Cleared == nil || *doc.Cleared != no {
		t.Fatalf("second clear %+v", doc)
	}
	if stored := storedReports(t, state, reportNow); len(stored) != 1 || stored[0].Provider != quota.SourceCodex {
		t.Fatalf("after clear: %+v", stored)
	}
	if fakes.codexCalls+fakes.claudeCalls != 0 {
		t.Fatal("quota read")
	}
}

func TestQuotaReportRejectsInvalidArgumentsBeforeWriting(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	path := filepath.Join(string(state), "ply", "quota-reports.json")
	fakes := &agentFakes{}
	for name, args := range map[string][]string{
		"past reset":            {"--provider", "claude", "--model", "m", "--exhausted", "--resets-at", "2026-12-06T14:01:59Z"},
		"reset now":             {"--provider", "claude", "--model", "m", "--exhausted", "--resets-at", "2026-12-06T14:02:00Z"},
		"reset not a time":      {"--provider", "claude", "--model", "m", "--exhausted", "--resets-at", "17:00"},
		"without exhausted":     {"--provider", "claude", "--model", "m", "--resets-at", "2026-12-06T17:00:00Z"},
		"unknown provider":      {"--provider", "gemini", "--model", "m", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z"},
		"no provider":           {"--model", "m", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z"},
		"no model":              {"--provider", "claude", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z"},
		"clear with exhausted":  {"--provider", "claude", "--model", "m", "--clear", "--exhausted"},
		"clear with reset":      {"--provider", "claude", "--model", "m", "--clear", "--resets-at", "2026-12-06T17:00:00Z"},
		"positional":            {"claude", "--provider", "claude", "--model", "m", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z"},
		"unknown output format": {"--provider", "claude", "--model", "m", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z", "--format", "yaml"},
	} {
		out, err := runQuotaReport(t, state, fakes, args...)
		if err == nil || !strings.HasPrefix(err.Error(), "quota_invalid_arguments:") || out != "" {
			t.Fatalf("%s: %q %v", name, out, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) || fakes.codexCalls+fakes.claudeCalls != 0 {
		t.Fatalf("invalid report had an effect: %v", err)
	}
}

func TestQuotaReportFailsWhenTheReportCannotBeStored(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	if err := os.WriteFile(filepath.Join(string(state), "ply"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runQuotaReport(t, state, &agentFakes{}, "--provider", "claude", "--model", "m", "--exhausted", "--resets-at", "2026-12-06T17:00:00Z")
	if err == nil || out != "" {
		t.Fatalf("unstored report: %q %v", out, err)
	}
}

func TestQuotaReportWarnsWhenTheReportFileCannotBeRead(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	path := filepath.Join(string(state), "ply", "quota-reports.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const unreadable = "{not json"
	if err := os.WriteFile(path, []byte(unreadable), 0o600); err != nil {
		t.Fatal(err)
	}
	base := []string{"--provider", "claude", "--model", "claude-fable-5-2"}

	// --clear says that nothing was cleared and leaves the file as it is.
	out, stderr, err := runQuotaReportWithStderr(t, state, &agentFakes{}, append(base, "--clear")...)
	if err != nil || out != "claude claude-fable-5-2 had no report\n" {
		t.Fatalf("clear: %q %v", out, err)
	}
	if !strings.HasPrefix(stderr, "warning: ") || !strings.Contains(stderr, path) || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("clear warning %q", stderr)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != unreadable {
		t.Fatalf("clear changed the unreadable file: %q %v", data, err)
	}

	// A report that is refused writes nothing and so warns about nothing.
	noReset := &agentFakes{claude: func() (*quota.Snapshot, error) { return nil, nil }}
	if _, stderr, err := runQuotaReportWithStderr(t, state, noReset, append(base, "--exhausted")...); err == nil || stderr != "" {
		t.Fatalf("refused report: %q %v", stderr, err)
	}

	// A report warns and then replaces the file.
	out, stderr, err = runQuotaReportWithStderr(t, state, &agentFakes{}, append(base, "--exhausted", "--resets-at", "2026-12-06T17:00:00Z")...)
	if err != nil || out != "claude claude-fable-5-2 reported exhausted, resets 2026-12-06T17:00:00Z\n" {
		t.Fatalf("report: %q %v", out, err)
	}
	if !strings.HasPrefix(stderr, "warning: ") || !strings.Contains(stderr, path) || strings.Count(stderr, "\n") != 1 {
		t.Fatalf("report warning %q", stderr)
	}
	if stored := storedReports(t, state, reportNow); len(stored) != 1 || stored[0].Model != "claude-fable-5-2" {
		t.Fatalf("stored %+v", stored)
	}

	// A file that can be read gives no warning.
	for _, args := range [][]string{append(base, "--exhausted", "--resets-at", "2026-12-06T18:00:00Z"), append(base, "--clear")} {
		if _, stderr, err := runQuotaReportWithStderr(t, state, &agentFakes{}, args...); err != nil || stderr != "" {
			t.Fatalf("readable file %v: %q %v", args, stderr, err)
		}
	}
}

func TestQuotaReportRemainingStoresAndDisplaysTheValue(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	fakes := &agentFakes{}
	out, err := runQuotaReport(t, state, fakes, "--provider", "claude", "--model", "claude-fable-5-2", "--remaining", "40", "--resets-at", "2026-12-07T14:02:00Z", "--format", "json")
	if err != nil || !strings.Contains(out, `"remaining_percent": 40`) || !strings.Contains(out, `"exhausted": false`) {
		t.Fatalf("remaining report: %s %v", out, err)
	}
}

func TestQuotaReportRemainingRejectsInvalidOrConflictingValues(t *testing.T) {
	t.Parallel()
	state := quota.State(t.TempDir())
	for _, flags := range [][]string{{"--remaining", "-1"}, {"--remaining", "101"}, {"--remaining", "NaN"}, {"--remaining", "Inf"}, {"--remaining", "40", "--exhausted"}, {"--remaining", "40", "--clear"}} {
		args := append([]string{"--provider", "claude", "--model", "claude-fable-5-2"}, flags...)
		if _, err := runQuotaReport(t, state, &agentFakes{}, args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if reports := storedReports(t, state, reportNow); len(reports) != 0 {
		t.Fatalf("invalid report written: %+v", reports)
	}
}

func TestQuotaReportExhaustedMatchesGuardThreshold(t *testing.T) {
	t.Parallel()
	for _, threshold := range []float64{1, 20} {
		for _, remaining := range []float64{0, 1, 2, 20, 21, 40} {
			t.Run(fmt.Sprintf("floor=%g/remaining=%g", threshold, remaining), func(t *testing.T) {
				t.Parallel()
				state := quota.State(t.TempDir())
				store := quota.PolicyStore(t.TempDir())
				policy := quota.DefaultPolicy()
				policy.MinRemainingPercent = threshold
				data, err := json.Marshal(policy)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Write(data); err != nil {
					t.Fatal(err)
				}
				doc := reportJSON(t, state, &agentFakes{policy: store}, "--provider", "claude", "--model", "claude-fable-5-2", "--remaining", fmt.Sprint(remaining), "--resets-at", "2026-12-07T14:02:00Z")
				g := quota.CheckStart(quota.Assess(nil, storedReports(t, state, reportNow), nil, nil, policy, reportNow), quota.SourceClaude, "claude-fable-5-2", false)
				if doc.Exhausted != (remaining <= threshold) || doc.Exhausted != (g.Code == quota.CodeModelExhausted) {
					t.Fatalf("remaining %g: response exhausted=%v, guard=%+v", remaining, doc.Exhausted, g)
				}
			})
		}
	}
}
