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
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

// goalQuotaUnknown are quota readers for goal-start tests that are not about
// quota: neither provider can be read, so the guard never refuses.
func goalQuotaUnknown(t *testing.T) agentQuotaReaders {
	return goalQuotaUnknownFakes().readers(t)
}

func goalQuotaUnknownFakes() *agentFakes {
	return &agentFakes{
		codex:  func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrCLINotFound },
		claude: func() (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured },
	}
}

// goalQuota are fake readers at agentNow where each provider has one shared
// weekly window with the given percent left and a day to its reset.
func goalQuota(codexLeft, claudeLeft float64) *agentFakes {
	snapshot := func(source quota.Source, left float64, observed time.Duration) *quota.Snapshot {
		return &quota.Snapshot{Source: source, ObservedAt: agentNow.Add(-observed), Windows: []quota.Window{{ID: quota.Weekly, UsedPercent: 100 - left, ResetsAt: agentAt(24 * time.Hour)}}}
	}
	return &agentFakes{
		codex: func(context.Context) (*quota.Snapshot, error) {
			return snapshot(quota.SourceCodex, codexLeft, 5*time.Second), nil
		},
		claude: func() (*quota.Snapshot, error) { return snapshot(quota.SourceClaude, claudeLeft, 50*time.Minute), nil },
	}
}

// runGoalStartQuota runs goal-start of the fixture's Codex Goal (model
// gpt-6-astra) with the given quota readers.
func runGoalStartQuota(t *testing.T, d taskwork.Dependencies, fakes *agentFakes, extra ...string) (stdout, stderr string, err error) {
	t.Helper()
	c := newWorkflowGoalStartCommand(d, fakes.readers(t), systemAbsoluteStateDirectory, systemFolderTrustConfig)
	var out, errOut bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(append([]string{"moved", "--spec", "moved-v1", "--revision", "1", "--herdr-workspace", "w1", "--actor", "planner"}, extra...))
	err = c.Execute()
	return out.String(), errOut.String(), err
}

type goalQuotaPreview struct {
	Task       string `json:"task"`
	QuotaGuard *struct {
		Status    string `json:"status"`
		Code      string `json:"code"`
		Providers []struct {
			Source           string   `json:"source"`
			Unknown          string   `json:"unknown"`
			RatePerDay       *float64 `json:"rate_per_day"`
			RemainingPercent *float64 `json:"remaining_percent"`
			ResetsAt         string   `json:"resets_at"`
			ObservedAt       string   `json:"observed_at"`
		} `json:"providers"`
	} `json:"quota_guard"`
}

func previewGoalQuota(t *testing.T, d taskwork.Dependencies, fakes *agentFakes) goalQuotaPreview {
	t.Helper()
	out, _, err := runGoalStartQuota(t, d, fakes)
	if err != nil {
		t.Fatalf("preview refused: %v", err)
	}
	var preview goalQuotaPreview
	if err := json.Unmarshal([]byte(out), &preview); err != nil || preview.Task != "moved" || preview.QuotaGuard == nil {
		t.Fatalf("preview %s: %v", out, err)
	}
	return preview
}

// goalStartReserved are the refs of each goal_start_reserved record of the
// fixture's Task.
func goalStartReserved(t *testing.T, d taskwork.Dependencies) []map[string]string {
	t.Helper()
	out, err := runWorkspaceView(t, d, "task", "journal", "show", "moved", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var snap taskjournal.Snapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatal(err)
	}
	var refs []map[string]string
	for _, ev := range snap.Events {
		var in taskjournal.EventInput
		if ev.Type != "ply_action" || json.Unmarshal(ev.Data, &in) != nil || in.Ply == nil || in.Ply.Operation != "goal_start_reserved" {
			continue
		}
		refs = append(refs, in.Ply.Refs)
	}
	return refs
}

func noHerdrCall(t *testing.T, log string) {
	t.Helper()
	if calls, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("refused start reached Herdr: %s %v", calls, err)
	}
}

func TestGoalStartRefusesAModelReportedUsedUpAlsoWhenQuotaCannotBeRead(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	log := fakeHerdrOnPath(t)
	quotaReportState(t)
	report := quota.Report{Provider: quota.SourceCodex, Model: "gpt-6-astra", ReportedAt: agentNow.Add(-time.Minute), ResetsAt: agentNow.Add(time.Hour), Reporter: "codex:other"}
	if err := quota.SystemState().WriteReport(report, agentNow); err != nil {
		t.Fatal(err)
	}
	unread := &agentFakes{
		codex:  func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrTimeout },
		claude: func() (*quota.Snapshot, error) { return nil, quota.ErrInvalidResponse },
	}
	out, _, err := runGoalStartQuota(t, d, unread, "--apply")
	if err == nil || !strings.HasPrefix(err.Error(), "quota_model_exhausted: ") || out != "" {
		t.Fatalf("reported model started: %q %v", out, err)
	}
	for _, want := range []string{"codex", "gpt-6-astra", "2026-11-07T19:00:00Z", "2026-11-07T17:59:00Z", "codex:other", "new Goal revision", "--quota-override"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	noHerdrCall(t, log)
	if reserved := goalStartReserved(t, d); len(reserved) != 0 {
		t.Fatalf("refused start reserved: %+v", reserved)
	}
	if preview := previewGoalQuota(t, d, unread); preview.QuotaGuard.Status != "refused" || preview.QuotaGuard.Code != "quota_model_exhausted" {
		t.Fatalf("preview %+v", preview.QuotaGuard)
	}
	// A report for another model of the provider does not stop this Goal:
	// the same start goes through once the report is cleared.
	other := report
	other.Model = "gpt-6-astra-mini"
	if err := quota.SystemState().WriteReport(other, agentNow); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SystemState().ClearReport(quota.SourceCodex, "gpt-6-astra", agentNow); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runGoalStartQuota(t, d, unread, "--apply"); err != nil {
		t.Fatalf("start after the report was cleared: %v", err)
	}
}

func TestGoalStartRefusesASkewedProviderAndNamesBothCapacities(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	log := fakeHerdrOnPath(t)
	quotaReportState(t)
	// Codex has 9 %/day left and Claude 30 %/day: under a third.
	fakes := goalQuota(9, 30)
	out, _, err := runGoalStartQuota(t, d, fakes, "--apply")
	if err == nil || !strings.HasPrefix(err.Error(), "quota_skewed: ") || out != "" {
		t.Fatalf("skewed provider started: %q %v", out, err)
	}
	for _, want := range []string{
		"codex 9.0 %/day capacity (9.0% remaining, resets 2026-11-08T18:00:00Z, observed 2026-11-07T17:59:55Z)",
		"claude 30.0 %/day capacity (30.0% remaining, resets 2026-11-08T18:00:00Z, observed 2026-11-07T17:10:00Z)",
		"other provider", "another model", "new Goal revision", "--quota-override",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal lacks %q: %v", want, err)
		}
	}
	noHerdrCall(t, log)
	if reserved := goalStartReserved(t, d); len(reserved) != 0 {
		t.Fatalf("refused start reserved: %+v", reserved)
	}
	if fakes.codexCalls != 1 || fakes.claudeCalls != 1 {
		t.Fatalf("quota read %d/%d times", fakes.codexCalls, fakes.claudeCalls)
	}
	// Exactly a third is not skewed: the same start goes through.
	if _, _, err := runGoalStartQuota(t, d, goalQuota(10, 30), "--apply"); err != nil {
		t.Fatalf("start at exactly a third: %v", err)
	}
	if reserved := goalStartReserved(t, d); len(reserved) != 1 || reserved[0]["quota_override"] != "" || reserved[0]["quota_code"] != "" {
		t.Fatalf("reserved without override: %+v", reserved)
	}
}

func TestGoalStartPreviewShowsTheGuardWithoutRefusing(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	quotaReportState(t)
	skewed := previewGoalQuota(t, d, goalQuota(9, 30)).QuotaGuard
	if skewed.Status != "refused" || skewed.Code != "quota_skewed" || len(skewed.Providers) != 2 {
		t.Fatalf("skewed preview %+v", skewed)
	}
	codex, claude := skewed.Providers[0], skewed.Providers[1]
	if codex.Source != "codex" || codex.RatePerDay == nil || *codex.RatePerDay != 9 || *codex.RemainingPercent != 9 || codex.ResetsAt != "2026-11-08T18:00:00Z" || codex.ObservedAt != "2026-11-07T17:59:55Z" ||
		claude.Source != "claude" || claude.RatePerDay == nil || *claude.RatePerDay != 30 || claude.ObservedAt != "2026-11-07T17:10:00Z" {
		t.Fatalf("providers %+v", skewed.Providers)
	}
	if ok := previewGoalQuota(t, d, goalQuota(30, 30)).QuotaGuard; ok.Status != "ok" || ok.Code != "" {
		t.Fatalf("even preview %+v", ok)
	}
	timeout := goalQuota(9, 30)
	timeout.claude = func() (*quota.Snapshot, error) { return nil, quota.ErrTimeout }
	unknown := previewGoalQuota(t, d, timeout).QuotaGuard
	if unknown.Status != "unknown" || unknown.Code != "" || unknown.Providers[1].Unknown != "timeout" || unknown.Providers[1].RatePerDay != nil || unknown.Providers[0].RatePerDay == nil {
		t.Fatalf("unknown preview %+v", unknown)
	}
}

func TestGoalStartStartsWithAWarningWhenAProviderIsUnknown(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	fakeHerdrOnPath(t)
	path := quotaReportState(t)
	// Codex would be refused against a readable Claude.
	fakes := goalQuota(2, 90)
	fakes.claude = func() (*quota.Snapshot, error) { return nil, nil }
	// An unreadable report file is a warning too, never a refusal.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runGoalStartQuota(t, d, fakes, "--apply")
	var receipt agentstart.Receipt
	if err != nil || json.Unmarshal([]byte(out), &receipt) != nil || receipt.Reached != agentstart.ReachedPromptSubmitted {
		t.Fatalf("start with unknown quota: %q %v", out, err)
	}
	for _, want := range []string{"warning: quota of claude is unknown (missing); the quota guard did not compare the providers", "warning: quota reports could not be read"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q: %q", want, stderr)
		}
	}
}

func TestGoalStartQuotaOverrideStartsAndIsRecordedInTheJournalOnly(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	log := fakeHerdrOnPath(t)
	quotaReportState(t)
	if _, _, err := runGoalStartQuota(t, d, goalQuota(9, 30), "--apply", "--quota-override", " "); err == nil || !strings.Contains(err.Error(), "--quota-override requires a reason") {
		t.Fatalf("override without a reason: %v", err)
	}
	noHerdrCall(t, log)
	out, _, err := runGoalStartQuota(t, d, goalQuota(9, 30), "--apply", "--quota-override", "Codex is the only one with the tool")
	var receipt agentstart.Receipt
	if err != nil || json.Unmarshal([]byte(out), &receipt) != nil || receipt.Reached != agentstart.ReachedPromptSubmitted {
		t.Fatalf("overridden start: %q %v", out, err)
	}
	reserved := goalStartReserved(t, d)
	if len(reserved) != 1 {
		t.Fatalf("reserved %+v", reserved)
	}
	for key, want := range map[string]string{
		"quota_override": "Codex is the only one with the tool", "quota_code": "quota_skewed", "quota_rate_codex": "9.0", "quota_rate_claude": "30.0",
		"spec_id": "moved-v1", "spec_revision": "1", "provider": "codex", "resume": "false",
	} {
		if reserved[0][key] != want {
			t.Errorf("reserved %s = %q, want %q", key, reserved[0][key], want)
		}
	}
	// The receipt and the prompt are those of a start without override.
	if strings.Contains(out, "only one with the tool") {
		t.Fatalf("receipt carries the override: %s", out)
	}
	if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "only one with the tool") || strings.Count(string(calls), "agent prompt") != 1 {
		t.Fatalf("calls: %s", calls)
	}
}

func TestGoalStartQuotaOverrideOfAReportedModelRecordsUnknownRates(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	fakeHerdrOnPath(t)
	quotaReportState(t)
	if err := quota.SystemState().WriteReport(quota.Report{Provider: quota.SourceCodex, Model: "gpt-6-astra", ReportedAt: agentNow, ResetsAt: agentNow.Add(time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runGoalStartQuota(t, d, goalQuotaUnknownFakes(), "--apply", "--quota-override", "the report is wrong"); err != nil {
		t.Fatal(err)
	}
	reserved := goalStartReserved(t, d)
	if len(reserved) != 1 || reserved[0]["quota_code"] != "quota_model_exhausted" || reserved[0]["quota_override"] != "the report is wrong" ||
		reserved[0]["quota_rate_codex"] != "unknown" || reserved[0]["quota_rate_claude"] != "unknown" {
		t.Fatalf("reserved %+v", reserved)
	}
}

// A start that stopped before its prompt is continued without a new quota
// check: neither the readers nor a report can stop it.
func TestGoalStartResumeDoesNotReadQuota(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	log := fakeHerdrOnPath(t)
	quotaReportState(t)
	failStart := filepath.Join(filepath.Dir(log), "fail-start")
	if err := os.WriteFile(failStart, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runGoalStartQuota(t, d, goalQuota(30, 30), "--apply"); err == nil {
		t.Fatal("start did not stop at agent start")
	}
	if err := os.Remove(failStart); err != nil {
		t.Fatal(err)
	}
	if err := quota.SystemState().WriteReport(quota.Report{Provider: quota.SourceCodex, Model: "gpt-6-astra", ReportedAt: agentNow, ResetsAt: agentNow.Add(time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	fakes := goalQuota(2, 90)
	// Before: the same input without --resume is refused by the guard.
	if _, _, err := runGoalStartQuota(t, d, fakes, "--apply"); err == nil || !strings.HasPrefix(err.Error(), "quota_model_exhausted: ") {
		t.Fatalf("new start with the report: %v", err)
	}
	fakes.codexCalls, fakes.claudeCalls = 0, 0
	out, _, err := runGoalStartQuota(t, d, fakes, "--apply", "--resume")
	var receipt agentstart.Receipt
	if err != nil || json.Unmarshal([]byte(out), &receipt) != nil || receipt.Reached != agentstart.ReachedPromptSubmitted {
		t.Fatalf("resume: %q %v", out, err)
	}
	if fakes.codexCalls+fakes.claudeCalls != 0 {
		t.Fatalf("resume read quota %d/%d times", fakes.codexCalls, fakes.claudeCalls)
	}
}

func TestGoalStartHelpDescribesTheQuotaGuard(t *testing.T) {
	long := newWorkflowGoalStartCommand(taskwork.Dependencies{}, goalQuotaUnknown(t), systemAbsoluteStateDirectory, systemFolderTrustConfig).Long
	for _, want := range []string{"quota_model_exhausted", "quota_skewed", "--quota-override", "ply quota report"} {
		if !strings.Contains(long, want) {
			t.Errorf("goal-start help lacks %q", want)
		}
	}
}

func TestGoalStartPreferenceBypassesSkewWithoutOverride(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	log := fakeHerdrOnPath(t)
	quotaReportState(t)
	if _, _, err := runGoalStartQuota(t, d, goalQuota(5, 90), "--apply"); err == nil || !strings.HasPrefix(err.Error(), quota.CodeSkewed+":") {
		t.Fatalf("same start without preference was not refused: %v", err)
	}
	noHerdrCall(t, log)
	if refs := goalStartReserved(t, d); len(refs) != 0 {
		t.Fatalf("refused start reserved: %+v", refs)
	}
	if err := quota.SystemState().WritePreference(quota.Preference{Kind: quota.PreferenceKind, Provider: quota.SourceCodex, Until: agentNow.Add(time.Hour), SetAt: agentNow, Reason: "use reserve"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runGoalStartQuota(t, d, goalQuota(5, 90), "--apply"); err != nil {
		t.Fatalf("preferred start: %v", err)
	}
	if refs := goalStartReserved(t, d); len(refs) != 1 || refs[0]["quota_override"] != "" {
		t.Fatalf("unexpected override: %+v", refs)
	}
}

func TestGoalStartUsesDefaultPolicyWithWarningWhenFileIsBroken(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprint("override=", override), func(t *testing.T) {
			d, _, _, _, _ := goalStartFixture(t)
			fakeHerdrOnPath(t)
			quotaReportState(t)
			store, path := corruptAgentPolicy(t)
			fakes := goalQuota(30, 30)
			args := []string{"--apply"}
			if override {
				fakes = goalQuota(0, 30)
				args = append(args, "--quota-override", "owner permits start")
			}
			fakes.policy = store
			out, stderr, err := runGoalStartQuota(t, d, fakes, args...)
			var receipt agentstart.Receipt
			if err != nil || json.Unmarshal([]byte(out), &receipt) != nil || receipt.Reached != agentstart.ReachedPromptSubmitted {
				t.Fatalf("start: %s %v", out, err)
			}
			if !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, path) || !strings.Contains(stderr, "default") {
				t.Fatalf("missing policy warning: %q", stderr)
			}
			refs := goalStartReserved(t, d)
			if len(refs) != 1 {
				t.Fatalf("reservation: %+v", refs)
			}
			if override && refs[0]["quota_code"] != quota.CodeFloor {
				t.Fatalf("default floor not applied: %+v", refs)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "{broken policy" {
				t.Fatalf("policy changed: %s %v", data, err)
			}
		})
	}
}

func TestGoalQuotaTextKeepsCapacityAndRawWindowsSeparate(t *testing.T) {
	weeklyReset, shortReset := agentNow.Add(24*time.Hour), agentNow.Add(5*time.Hour)
	reading := quota.Reading{Snapshot: &quota.Snapshot{Source: quota.SourceCodex, ObservedAt: agentNow, Windows: []quota.Window{
		{ID: quota.Weekly, UsedPercent: 90, ResetsAt: &weeklyReset},
		{ID: quota.FiveHour, UsedPercent: 95, ResetsAt: &shortReset},
	}}}
	reserves := []quota.Reserve{{ID: "weekly-refill", Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: weeklyReset}}
	a := quota.Assess(map[quota.Source]quota.Reading{quota.SourceCodex: reading}, nil, nil, reserves, quota.DefaultPolicy(), agentNow)
	p := a.Providers[0].GuardProvider
	if p.CapacityPerDay != 24 || p.RatePerDay != 10 {
		t.Fatalf("fixture %+v", p)
	}
	lines := strings.Split(goalQuotaProviderText(p), "\n")
	if len(lines) != 3 {
		t.Fatalf("capacity, raw rate and weekly refill need separate lines: %v", lines)
	}
	if !strings.Contains(lines[0], "24.0 %/day capacity (5.0% remaining, resets 2026-11-07T23:00:00Z") {
		t.Errorf("capacity window: %s", lines[0])
	}
	if !strings.Contains(lines[1], "raw 10.0 %/day (10.0% remaining, resets 2026-11-08T18:00:00Z") {
		t.Errorf("raw window: %s", lines[1])
	}
	if !strings.Contains(lines[2], "weekly refill +100%") || !strings.Contains(lines[2], "weekly-refill") {
		t.Errorf("refill: %s", lines[2])
	}
	data, err := json.Marshal(goalQuotaView(quota.CheckStart(a, quota.SourceCodex, "gpt-6-astra", false)))
	if err != nil || !strings.Contains(string(data), `"capacity_remaining_percent":5`) || !strings.Contains(string(data), `"capacity_resets_at":"2026-11-07T23:00:00Z"`) || !strings.Contains(string(data), `"remaining_percent":10`) {
		t.Fatalf("window metadata %s %v", data, err)
	}
}

func TestGoalStartLetsAReviewerTaskUseASkewedProvider(t *testing.T) {
	for _, tc := range []struct {
		role      string
		codexLeft float64
		refused   string
	}{
		{"reviewer", 9, ""},
		{"developer", 9, "quota_skewed"},
		{"reviewer", 1, "quota_floor"},
	} {
		t.Run(fmt.Sprintf("%s %.0f", tc.role, tc.codexLeft), func(t *testing.T) {
			d, _, _, _, _ := goalStartFixture(t)
			log := fakeHerdrOnPath(t)
			quotaReportState(t)
			if err := recordPly(d, "moved", "planner", "", taskjournal.PlyAction{Operation: "goal_register", Refs: map[string]string{"spec_id": "moved-v1", "spec_revision": "1", "role": tc.role}}); err != nil {
				t.Fatal(err)
			}
			preview := previewGoalQuota(t, d, goalQuota(tc.codexLeft, 30))
			if preview.QuotaGuard.Code != tc.refused || (tc.refused == "" && preview.QuotaGuard.Status != "ok") {
				t.Fatalf("preview %+v", preview.QuotaGuard)
			}
			_, _, err := runGoalStartQuota(t, d, goalQuota(tc.codexLeft, 30), "--apply")
			if tc.refused == "" {
				if err != nil {
					t.Fatalf("reviewer refused: %v", err)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), tc.refused+": ") {
				t.Fatalf("started: %v", err)
			}
			noHerdrCall(t, log)
		})
	}
}

func TestUnknownQuotaWarningLeavesOutAProviderThatIsNotInstalled(t *testing.T) {
	var stderr bytes.Buffer
	warnUnknownQuota(&stderr, quota.Guard{Status: quota.GuardUnknown, Providers: []quota.GuardProvider{
		{Source: quota.SourceCodex, Unknown: quota.UnknownNotInstalled},
		{Source: quota.SourceClaude, Unknown: "missing"},
	}})
	if got := stderr.String(); strings.Contains(got, "codex") || !strings.Contains(got, "warning: quota of claude is unknown (missing)") {
		t.Fatalf("warning %q", got)
	}
}

func TestGoalStartMeasuresClaudeModelsWithRefresh(t *testing.T) {
	d, _, _, _, _ := goalStartFixture(t)
	quotaReportState(t)
	fakes := goalQuota(60, 60)
	fakes.claudeModels = measuredFable(40)
	previewGoalQuota(t, d, fakes)
	if len(fakes.measures) != 1 || fakes.measures[0] != quota.ClaudeMeasureUnpaced {
		t.Fatalf("measures %v, want one unpaced", fakes.measures)
	}
}

func TestGoalStartRefusalNamesAMeasuredReportProviderMeasured(t *testing.T) {
	remaining := 0.0
	report := quota.Report{RemainingPercent: &remaining, Provider: quota.SourceClaude, Model: "claude-fable-5-2", ReportedAt: agentNow, ResetsAt: agentNow.Add(time.Hour), Reporter: "claude get_usage", Measured: true}
	err := goalQuotaRefusal(quota.Guard{Status: quota.GuardRefused, Code: quota.CodeModelExhausted, Report: &report}, "claude", "claude-fable-5-2")
	if !strings.Contains(err.Error(), "(provider-measured 2026-11-07T18:00:00Z by claude get_usage)") || strings.Contains(err.Error(), "agent-reported") {
		t.Fatalf("refusal %v", err)
	}
}
