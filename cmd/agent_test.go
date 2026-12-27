package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

var agentNow = time.Date(2026, 11, 7, 18, 0, 0, 0, time.UTC)

func agentAt(offset time.Duration) *time.Time {
	t := agentNow.Add(offset)
	return &t
}

func codexOK() *quota.Snapshot {
	return &quota.Snapshot{Source: quota.SourceCodex, Plan: "pro", ObservedAt: agentNow.Add(-5 * time.Second), Windows: []quota.Window{
		{ID: quota.FiveHour, UsedPercent: 38, ResetsAt: agentAt(2 * time.Hour)},
		{ID: quota.Weekly, UsedPercent: 82},
	}}
}

func claudeOK() *quota.Snapshot {
	return &quota.Snapshot{Source: quota.SourceClaude, ObservedAt: agentNow.Add(-10 * time.Minute), Windows: []quota.Window{
		{ID: quota.FiveHour, UsedPercent: 14}, {ID: quota.Weekly, UsedPercent: 61},
	}}
}

type agentFakes struct {
	policy      quota.PolicyStore
	codex       func(context.Context) (*quota.Snapshot, error)
	claude      func() (*quota.Snapshot, error)
	codexCalls  int
	claudeCalls int
	// claudeModels is the measurement of Claude's model limits; nil measures
	// nothing. measures and maxAges record when each call could measure and
	// its maximum age.
	claudeModels func(context.Context) ([]quota.Report, error)
	measures     []quota.ClaudeMeasure
	maxAges      []time.Duration
}

// measuredFable measures Fable with remaining percent left until a day from agentNow.
func measuredFable(remaining float64) func(context.Context) ([]quota.Report, error) {
	return func(context.Context) ([]quota.Report, error) {
		return []quota.Report{{RemainingPercent: &remaining, Provider: quota.SourceClaude, Model: "claude-fable-5-2", ReportedAt: agentNow.Add(-time.Minute), ResetsAt: agentNow.Add(24 * time.Hour), Reporter: "claude get_usage", Measured: true}}, nil
	}
}

func (f *agentFakes) readers(t *testing.T) agentQuotaReaders {
	t.Helper()
	policy := f.policy
	if policy == "" {
		policy = quota.PolicyStore(t.TempDir())
	}
	var claudeModels func(context.Context, io.Writer, quota.State, quota.Policy, time.Time, quota.ClaudeMeasure, time.Duration, func(string, quotahistory.Point)) ([]quota.Report, error)
	if f.claudeModels != nil {
		claudeModels = func(ctx context.Context, _ io.Writer, _ quota.State, _ quota.Policy, _ time.Time, measure quota.ClaudeMeasure, maxAge time.Duration, _ func(string, quotahistory.Point)) ([]quota.Report, error) {
			f.measures, f.maxAges = append(f.measures, measure), append(f.maxAges, maxAge)
			return f.claudeModels(ctx)
		}
	}
	return agentQuotaReaders{state: quota.SystemState,
		policy:             func() quota.PolicyStore { return policy },
		claudeModels:       claudeModels,
		claudeModelsMaxAge: quota.ClaudeModelLimitsMaxAge,
		codex: func(ctx context.Context) (*quota.Snapshot, error) {
			f.codexCalls++
			return f.codex(ctx)
		},
		claude: func() (*quota.Snapshot, error) {
			f.claudeCalls++
			return f.claude()
		},
		now: func() time.Time { return agentNow },
	}
}

func agentTestRoot(t *testing.T, agent *cobra.Command) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	root := &cobra.Command{Use: "ply", PersistentPreRunE: func(*cobra.Command, []string) error {
		t.Error("agent invoked profile initialization")
		return errors.New("profile initialization must not run")
	}}
	root.PersistentFlags().Bool("json", false, "logging")
	root.PersistentFlags().Bool("debug", false, "debug logging")
	root.AddCommand(agent)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SilenceErrors, root.SilenceUsage = true, true
	return root, &stdout, &stderr
}

func runAgent(t *testing.T, fakes *agentFakes, args ...string) (string, string, error) {
	t.Helper()
	root, out, stderr := agentTestRoot(t, newAgentCommand(fakes.readers(t)))
	root.SetArgs(args)
	err := root.Execute()
	return out.String(), stderr.String(), err
}

func TestAgentTextShowsBothProvidersAndWindowsSeparately(t *testing.T) {
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return codexOK(), nil }, claude: func() (*quota.Snapshot, error) { return claudeOK(), nil }}
	out, _, err := runAgent(t, fakes, "agent")
	if err != nil {
		t.Fatal(err)
	}
	want := "Codex   5-hour: 62.0% remaining (resets 2026-11-07T20:00:00Z)   Weekly: 18.0% remaining\n" +
		"        plan pro · observed 2026-11-07T17:59:55Z (5s ago)\n" +
		"Claude  5-hour: 86.0% remaining   Weekly: 39.0% remaining\n" +
		"        observed 2026-11-07T17:50:00Z (10m0s ago)\n"
	if out != want {
		t.Fatalf("text =\n%s\nwant\n%s", out, want)
	}
}

func TestAgentTextStates(t *testing.T) {
	pendingPool := codexOK()
	pendingPool.LimitReached = true
	pendingPool.ObservedAt = agentNow.Add(-121 * time.Second)
	pendingPool.Windows[0].ResetsAt = agentAt(-time.Minute)
	pendingPool.Windows = append(pendingPool.Windows, quota.Window{ID: quota.Weekly, Pool: "Spark", UsedPercent: 99})
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return pendingPool, nil }, claude: func() (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured }}
	out, _, err := runAgent(t, fakes, "agent")
	for _, want := range []string{"5-hour: pending refresh", "Spark Weekly: 1.0% remaining", "LIMIT REACHED", "STALE", "Claude  not configured — configure claude-statusline-relay (see ply agent --help)"} {
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("missing %q (err %v):\n%s", want, err, out)
		}
	}
	fakes = &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrCLINotFound }, claude: func() (*quota.Snapshot, error) { return nil, nil }}
	out, _, err = runAgent(t, fakes, "agent")
	if err != nil || !strings.Contains(out, "Codex   not configured — codex CLI not found") || !strings.Contains(out, "Claude  waiting for the first status line snapshot") {
		t.Fatalf("err %v:\n%s", err, out)
	}
}

func TestAgentJSONStatusesAndExit(t *testing.T) {
	stale := claudeOK()
	stale.ObservedAt = agentNow.Add(-2 * time.Hour)
	poolOnly := &quota.Snapshot{Source: quota.SourceCodex, ObservedAt: agentNow, Windows: []quota.Window{{ID: quota.Weekly, Pool: "Spark", UsedPercent: 10}}}
	cases := []struct {
		name               string
		codexErr           error
		codexSnap          *quota.Snapshot
		claudeErr          error
		claudeSnap         *quota.Snapshot
		codex, claude      string
		code               string
		stale, fail, cSnap bool
	}{
		{name: "both ok", codexSnap: codexOK(), claudeSnap: claudeOK(), codex: "ok", claude: "ok", cSnap: true},
		{name: "claude stale", codexSnap: codexOK(), claudeSnap: stale, codex: "ok", claude: "ok", stale: true, cSnap: true},
		{name: "not configured", codexErr: quota.ErrCLINotFound, claudeErr: quota.ErrNotConfigured, codex: "not_configured", claude: "not_configured"},
		{name: "waiting", codexErr: quota.ErrNoQuotaReported, codex: "not_reported", claude: "waiting"},
		{name: "pool only", codexSnap: poolOnly, claudeSnap: claudeOK(), codex: "not_reported", claude: "ok", cSnap: true},
		{name: "unsupported", codexErr: quota.ErrUnsupportedPlatform, claudeErr: quota.ErrUnsupportedPlatform, codex: "unsupported", claude: "unsupported"},
		{name: "codex timeout keeps claude", codexErr: quota.ErrTimeout, claudeSnap: claudeOK(), codex: "error", claude: "ok", code: "timeout", fail: true, cSnap: true},
		{name: "upstream", codexErr: &quota.UpstreamError{Code: -32603}, claudeErr: quota.ErrInvalidResponse, codex: "error", claude: "error", code: "upstream_error", fail: true},
		{name: "signed out", codexErr: quota.ErrNotSignedIn, claudeErr: quota.ErrNotConfigured, codex: "error", claude: "not_configured", code: "not_signed_in", fail: true},
		{name: "io", codexErr: fmt.Errorf("open /CANARY: %w", os.ErrPermission), claudeErr: quota.ErrNotConfigured, codex: "error", claude: "not_configured", code: "io_error", fail: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakes := &agentFakes{
				codex:  func(context.Context) (*quota.Snapshot, error) { return c.codexSnap, c.codexErr },
				claude: func() (*quota.Snapshot, error) { return c.claudeSnap, c.claudeErr },
			}
			out, stderr, err := runAgent(t, fakes, "agent", "--json")
			if (err != nil) != c.fail || (c.fail && ExitCode(err) != 1) {
				t.Fatalf("err = %v, want failure %v", err, c.fail)
			}
			var report agentReport
			if jsonErr := json.Unmarshal([]byte(out), &report); jsonErr != nil || report.SchemaVersion != 1 || len(report.Providers) != 2 {
				t.Fatalf("report %s: %v", out, jsonErr)
			}
			codex, claude := report.Providers[0], report.Providers[1]
			if codex.Source != "codex" || claude.Source != "claude" || codex.Status != c.codex || claude.Status != c.claude || claude.Stale != c.stale || (claude.Snapshot != nil) != c.cSnap {
				t.Fatalf("providers %s", out)
			}
			if c.code != "" && (codex.Error == nil || codex.Error.Code != c.code || codex.Error.Description == "") {
				t.Fatalf("codex error %+v", codex.Error)
			}
			if c.code == "" && codex.Error != nil {
				t.Fatalf("unexpected error %+v", codex.Error)
			}
			if strings.Contains(out+stderr, "CANARY") || fakes.codexCalls != 1 || fakes.claudeCalls != 1 {
				t.Fatalf("leak or calls %d/%d: %s %s", fakes.codexCalls, fakes.claudeCalls, out, stderr)
			}
		})
	}
}

func TestAgentJSONDocument(t *testing.T) {
	codex := codexOK()
	codex.Windows = append(codex.Windows, quota.Window{ID: quota.WindowID{Minutes: 1440}, Pool: "Spark", UsedPercent: 130, ResetsAt: agentAt(-time.Second)})
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return codex, nil }, claude: func() (*quota.Snapshot, error) { return nil, nil }}
	for _, args := range [][]string{{"agent", "--json"}, {"--json", "agent"}} {
		out, _, err := runAgent(t, fakes, args...)
		want := `{"reserves":[],"preference":null,"schema_version":1,"providers":[` +
			`{"source":"codex","status":"ok","snapshot":{"observed_at":"2026-11-07T17:59:55Z","plan":"pro","limit_reached":false,"windows":[` +
			`{"id_minutes":300,"label":"5-hour","pool":"","used_percent":38,"remaining_percent":62,"resets_at":"2026-11-07T20:00:00Z","reset_pending":false},` +
			`{"id_minutes":10080,"label":"Weekly","pool":"","used_percent":82,"remaining_percent":18,"reset_pending":false},` +
			`{"id_minutes":1440,"label":"1-day","pool":"Spark","used_percent":130,"remaining_percent":0,"resets_at":"2026-11-07T17:59:59Z","reset_pending":true}]},"stale":false,"reports":[]},` +
			`{"source":"claude","status":"waiting","stale":false,"reports":[]}]}` + "\n"
		if err != nil || out != want {
			t.Fatalf("%v: err %v\n%s\nwant\n%s", args, err, out, want)
		}
	}
}

func TestAgentRejectsArgumentsBeforeReading(t *testing.T) {
	fakes := &agentFakes{}
	for _, args := range [][]string{{"agent", "extra"}, {"agent", "--bogus"}} {
		if _, _, err := runAgent(t, fakes, args...); err == nil {
			t.Fatalf("%v accepted", args)
		}
	}
	if fakes.codexCalls+fakes.claudeCalls != 0 {
		t.Fatal("readers called on argument error")
	}
}

func TestAgentPassesCommandContextAndLogsToStderr(t *testing.T) {
	var legacyLog bytes.Buffer
	previous := logrus.StandardLogger().Out
	logrus.SetOutput(&legacyLog)
	defer logrus.SetOutput(previous)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fakes := &agentFakes{
		codex: func(ctx context.Context) (*quota.Snapshot, error) {
			logrus.Warn("agent diagnostic")
			return nil, fmt.Errorf("codex quota read: %w", ctx.Err())
		},
		claude: func() (*quota.Snapshot, error) { return claudeOK(), nil },
	}
	root, out, stderr := agentTestRoot(t, newAgentCommand(fakes.readers(t)))
	root.SetArgs([]string{"--debug", "agent", "--json"})
	err := root.ExecuteContext(ctx)
	if ExitCode(err) != 1 || logrus.StandardLogger().Out != &legacyLog || legacyLog.Len() != 0 || !strings.Contains(stderr.String(), "agent diagnostic") {
		t.Fatalf("err %v restored %v log %q stderr %q", err, logrus.StandardLogger().Out == &legacyLog, &legacyLog, stderr)
	}
	if !json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"code":"canceled"`) {
		t.Fatalf("stdout %s", out)
	}
}

func TestAgentSkipsProfileInitializationWithEmptyHome(t *testing.T) {
	home, workdir := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Chdir(workdir)
	root := &cobra.Command{Use: "ply", PersistentPreRunE: func(cmd *cobra.Command, _ []string) error { return InitGlobals(cmd) }}
	root.PersistentFlags().Bool("json", false, "")
	root.PersistentFlags().Bool("debug", false, "")
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrCLINotFound }, claude: func() (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured }}
	root.AddCommand(newAgentCommand(fakes.readers(t)))
	root.SetOut(&bytes.Buffer{})
	root.SetArgs([]string{"agent"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{home, workdir} {
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("%s written: %v", dir, entries)
		}
	}
}

func TestAgentRegisteredOnRoot(t *testing.T) {
	agent, _, err := RootCmd.Find([]string{"agent"})
	if err != nil || agent.Name() != "agent" || agent.PersistentPreRunE == nil || !strings.Contains(agent.Long, "go build -o") {
		t.Fatalf("agent command %v, %v", agent, err)
	}
}

// agentReports stores a Claude report that still holds at agentNow, one that
// has expired and a Codex report, in the test's own report file.
func agentReports(t *testing.T) {
	t.Helper()
	quotaReportState(t)
	for _, r := range []quota.Report{
		{Provider: quota.SourceClaude, Model: "claude-fable-5-2", ReportedAt: agentNow.Add(-4 * time.Hour), ResetsAt: agentNow.Add(-time.Hour), Reporter: "claude:old"},
		{Provider: quota.SourceClaude, Model: "claude-opus-5-5", ReportedAt: agentNow.Add(-2 * time.Minute), ResetsAt: agentNow.Add(3 * time.Hour), Reporter: "claude:task-1"},
		{Provider: quota.SourceCodex, Model: "gpt-6-astra", ReportedAt: agentNow.Add(-time.Minute), ResetsAt: agentNow.Add(time.Hour)},
	} {
		if err := quota.SystemState().WriteReport(r, agentNow.Add(-5*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentJSONListsTheReportsThatHoldPerProvider(t *testing.T) {
	agentReports(t)
	// Reports show without a snapshot too: Codex is not configured and Claude waits.
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrCLINotFound }, claude: func() (*quota.Snapshot, error) { return nil, nil }}
	out, stderr, err := runAgent(t, fakes, "agent", "--json")
	want := `{"reserves":[],"preference":null,"schema_version":1,"providers":[` +
		`{"source":"codex","status":"not_configured","stale":false,"reports":[` +
		`{"model":"gpt-6-astra","exhausted":true,"reported_at":"2026-11-07T17:59:00Z","resets_at":"2026-11-07T19:00:00Z","reporter":"","source":"agent-reported"}]},` +
		`{"source":"claude","status":"waiting","stale":false,"reports":[` +
		`{"model":"claude-opus-5-5","exhausted":true,"reported_at":"2026-11-07T17:58:00Z","resets_at":"2026-11-07T21:00:00Z","reporter":"claude:task-1","source":"agent-reported"}]}]}` + "\n"
	if err != nil || out != want || stderr != "" {
		t.Fatalf("err %v stderr %q\n%s\nwant\n%s", err, stderr, out, want)
	}
}

func TestAgentJSONLeavesOutAnAgentReportFromBeforeTheRenewedWeeklyWindow(t *testing.T) {
	agentReports(t)
	renewed := func(context.Context) (*quota.Snapshot, error) {
		s := codexOK()
		// The weekly window started half a minute ago, after the Codex report.
		s.Windows[1].ResetsAt = agentAt(7*24*time.Hour - 30*time.Second)
		return s, nil
	}
	fakes := &agentFakes{codex: renewed, claude: func() (*quota.Snapshot, error) { return nil, nil }}
	out, _, err := runAgent(t, fakes, "agent", "--json")
	if err != nil || strings.Contains(out, "gpt-6-astra") || !strings.Contains(out, `"model":"claude-opus-5-5"`) {
		t.Fatalf("err %v\n%s", err, out)
	}
}

func TestAgentTextShowsReportsBeforeReadWindows(t *testing.T) {
	agentReports(t)
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return codexOK(), nil }, claude: func() (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured }}
	out, _, err := runAgent(t, fakes, "agent")
	want := "codex gpt-6-astra  exhausted (agent-reported 2026-11-07T17:59:00Z), resets 2026-11-07T19:00:00Z\n" +
		"claude claude-opus-5-5  exhausted (agent-reported 2026-11-07T17:58:00Z), resets 2026-11-07T21:00:00Z\n" +
		"Codex   5-hour: 62.0% remaining (resets 2026-11-07T20:00:00Z)   Weekly: 18.0% remaining\n" +
		"        plan pro · observed 2026-11-07T17:59:55Z (5s ago)\n" +
		"Claude  not configured — configure claude-statusline-relay (see ply agent --help)\n"
	if err != nil || out != want {
		t.Fatalf("err %v\n%s\nwant\n%s", err, out, want)
	}
}

func TestAgentNeverFailsOnAnUnreadableReportFile(t *testing.T) {
	path := quotaReportState(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return codexOK(), nil }, claude: func() (*quota.Snapshot, error) { return claudeOK(), nil }}
	out, stderr, err := runAgent(t, fakes, "agent", "--json")
	var report agentReport
	if jsonErr := json.Unmarshal([]byte(out), &report); err != nil || jsonErr != nil || len(report.Providers) != 2 || report.Providers[0].Status != "ok" {
		t.Fatalf("err %v %v: %s", err, jsonErr, out)
	}
	for _, provider := range report.Providers {
		if provider.Reports == nil || len(provider.Reports) != 0 {
			t.Fatalf("reports of %s: %+v", provider.Source, provider.Reports)
		}
	}
	if !strings.Contains(stderr, "warning: quota reports could not be read") {
		t.Fatalf("stderr %q", stderr)
	}
}

func TestAgentHelpDescribesTheReports(t *testing.T) {
	for _, want := range []string{"ply quota report", "reports", "agent-reported"} {
		if !strings.Contains(agentLong, want) {
			t.Errorf("ply agent help lacks %q", want)
		}
	}
}

func TestAgentShowsPreferenceAndRemainingReportsBeforeReadWindows(t *testing.T) {
	quotaReportState(t)
	p := quota.Preference{Kind: quota.PreferenceKind, Provider: quota.SourceCodex, Until: agentNow.Add(time.Hour), Reason: "use reserve", SetAt: agentNow}
	if err := quota.SystemState().WritePreference(p); err != nil {
		t.Fatal(err)
	}
	remaining := 40.0
	if err := quota.SystemState().WriteReport(quota.Report{Provider: quota.SourceClaude, Model: "claude-fable-5-2", RemainingPercent: &remaining, ReportedAt: agentNow, ResetsAt: agentNow.Add(time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	out, _, err := runAgent(t, goalQuota(30, 30), "agent")
	if err != nil || !strings.HasPrefix(out, "Preference: codex") || !strings.Contains(out, "40% remaining") || strings.Index(out, "claude-fable-5-2") > strings.Index(out, "Codex") {
		t.Fatalf("display %s %v", out, err)
	}
	out, _, err = runAgent(t, goalQuota(30, 30), "agent", "--json")
	if err != nil || !strings.Contains(out, `"preference":{"kind":"PlyQuotaPreference@1"`) || !strings.Contains(out, `"remaining_percent":40`) || !strings.Contains(out, `"exhausted":false`) {
		t.Fatalf("json %s %v", out, err)
	}
}

func TestAgentWarnsAboutUnreadablePreferenceWithoutApplyingIt(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if err := os.MkdirAll(filepath.Join(state, "ply"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "ply", "quota-preference.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runAgent(t, goalQuotaUnknownFakes(), "agent", "--json")
	if err != nil || !strings.Contains(out, `"preference":null`) || !strings.Contains(stderr, "warning: quota preference") {
		t.Fatalf("unreadable %s %s %v", out, stderr, err)
	}
}

func TestAgentUsesDefaultPolicyWithWarningWhenFileIsBroken(t *testing.T) {
	quotaReportState(t)
	store, path := corruptAgentPolicy(t)
	fakes := goalQuota(30, 30)
	fakes.policy = store
	remaining := 1.0
	if err := quota.SystemState().WriteReport(quota.Report{ReportedAt: agentNow, Provider: quota.SourceClaude, Model: "claude-fable-5-2", RemainingPercent: &remaining, ResetsAt: agentNow.Add(time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"agent"}, {"agent", "--json"}} {
		out, stderr, err := runAgent(t, fakes, args...)
		if err != nil || out == "" {
			t.Fatalf("quota view: %s %v", out, err)
		}
		if !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, path) || !strings.Contains(stderr, "default") {
			t.Fatalf("missing policy warning: %q", stderr)
		}
		if len(args) == 2 {
			var view agentReport
			if err := json.Unmarshal([]byte(out), &view); err != nil {
				t.Fatal(err)
			}
			if !view.Providers[1].Reports[0].Exhausted {
				t.Fatalf("default report threshold not applied: %s", out)
			}
		}
	}
	// Selection still fails with the filename instead of silently replacing policy.
	out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "standard", "--reason", "r")
	if err == nil || !strings.Contains(err.Error(), path) || out != "" {
		t.Fatalf("choose ignored invalid policy: %s %v", out, err)
	}
}

func TestAgentShowsReserveInventoryAndExhaustedModelStock(t *testing.T) {
	quotaReportState(t)
	var ids []string
	for i, kind := range []string{quota.ReserveModel, quota.ReserveModel, quota.ReserveWeekly} {
		model := ""
		if kind == quota.ReserveModel {
			model = "claude-fable-5-2"
		}
		r, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: quota.SourceClaude, Kind: kind, Model: model, ExpiresAt: agentNow.Add(time.Duration(i+1) * 24 * time.Hour)}, agentNow)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	if err := quota.SystemState().WriteReport(quota.Report{ReportedAt: agentNow, Provider: quota.SourceClaude, Model: "claude-fable-5-2", ResetsAt: agentNow.Add(time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	fakes := goalQuota(50, 50)
	out, _, err := runAgent(t, fakes, "agent", "--json")
	var report agentReport
	if err != nil || json.Unmarshal([]byte(out), &report) != nil || len(report.Reserves) != 3 {
		t.Fatalf("JSON %s %v", out, err)
	}
	out, _, err = runAgent(t, fakes, "agent")
	for _, id := range ids {
		if !strings.Contains(out, id) {
			t.Fatalf("missing reserve %s: %s", id, out)
		}
	}
	if err != nil || !strings.Contains(out, "2 model resets in reserve, first until 2026-11-08T18:00:00Z") {
		t.Fatalf("model stock %s %v", out, err)
	}
}

func TestAgentInventoryDistinguishesCountedAndSavedReserves(t *testing.T) {
	quotaReportState(t)
	var ids []string
	for _, days := range []int{2, 3} {
		r, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: agentNow.Add(time.Duration(days) * 24 * time.Hour)}, agentNow)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, r.ID)
	}
	out, _, err := runAgent(t, goalQuota(10, 90), "agent")
	if err != nil || !strings.Contains(out, ids[0]+" counted") || !strings.Contains(out, ids[1]+" saved") {
		t.Fatalf("inventory %s %v", out, err)
	}
}

// ply agent measures paced: at most one attempt in ten minutes (PLAN-395).
func TestAgentJSONShowsAMeasuredModelReportAndMeasuresPaced(t *testing.T) {
	quotaReportState(t)
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrCLINotFound }, claude: func() (*quota.Snapshot, error) { return nil, nil }, claudeModels: measuredFable(40)}
	out, stderr, err := runAgent(t, fakes, "agent", "--json")
	want := `{"source":"claude","status":"waiting","stale":false,"reports":[` +
		`{"remaining_percent":40,"model":"claude-fable-5-2","exhausted":false,"reported_at":"2026-11-07T17:59:00Z","resets_at":"2026-11-08T18:00:00Z","reporter":"claude get_usage","source":"provider-measured"}]}`
	if err != nil || !strings.Contains(out, want) || stderr != "" {
		t.Fatalf("err %v stderr %q\n%s", err, stderr, out)
	}
	if len(fakes.measures) != 1 || fakes.measures[0] != quota.ClaudeMeasurePaced {
		t.Fatalf("measures %v, want one paced", fakes.measures)
	}
}
