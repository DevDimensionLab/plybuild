package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

func TestAgentChooseUsesPreferenceReportsAndPolicy(t *testing.T) {
	quotaReportState(t)
	if err := quota.SystemState().WritePreference(quota.Preference{Kind: quota.PreferenceKind, Provider: quota.SourceCodex, Until: agentNow.Add(time.Hour), SetAt: agentNow, Reason: "use reserve"}); err != nil {
		t.Fatal(err)
	}
	out, _, err := runAgent(t, goalQuota(5, 90), "agent", "choose", "--level", "standard", "--reason", "plain change", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceCodex || choice.Model != "gpt-6.2-sol" || choice.Effort != "medium" || choice.Preference == nil {
		t.Fatalf("choice %s %v", out, err)
	}
	if err := quota.SystemState().WriteReport(quota.Report{ReportedAt: agentNow, Provider: quota.SourceCodex, Model: choice.Model, ResetsAt: agentNow.Add(time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	out, _, err = runAgent(t, goalQuota(5, 90), "agent", "choose", "--level", "standard", "--reason", "plain change", "--format", "json")
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceClaude || choice.Effort != "medium" || !strings.Contains(choice.Reason, "codex") {
		t.Fatalf("fallback %s %v", out, err)
	}
}

func TestAgentChooseFailureIncludesAssessmentAndValidatesReview(t *testing.T) {
	quotaReportState(t)
	for _, args := range [][]string{{"--level", "standard", "--reason", "r", "--author-provider", "codex"}, {"--level", "standard", "--reason", "r", "--format", "bad"}, {"--level", "develop", "--reason", "r"}, {"--level", "standard"}, {"--level", "standard", "--reason", " "}, {"--level", "standard", "--reason", "two\nlines"}, {"--work", "develop", "--reason", "r"}, {}} {
		if _, _, err := runAgent(t, goalQuotaUnknownFakes(), append([]string{"agent", "choose"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, review := range []bool{true, false} {
		args := []string{"agent", "choose", "--level", "expert", "--reason", "r", "--format", "json"}
		code := "no_provider"
		if review {
			args, code = append(args, "--author-provider", "codex", "--author-model", "gpt-6.2-astra"), "no_reviewer"
		}
		out, _, err := runAgent(t, goalQuota(0, 0), args...)
		var choice quota.AgentChoice
		if err == nil || !strings.Contains(err.Error(), code) || json.Unmarshal([]byte(out), &choice) != nil || len(choice.Providers) != 2 || choice.Code != code {
			t.Fatalf("failure %s %v", out, err)
		}
	}
}

func TestAgentPolicyCommandsShowSetResetAndRejectInvalidFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fakes := &agentFakes{policy: quota.PolicyStore(root)}
	out, _, err := runAgent(t, fakes, "agent", "policy", "show", "--format", "json")
	if err != nil || !strings.Contains(out, `"source": "default"`) || strings.Contains(out, "conserve") {
		t.Fatalf("default %s %v", out, err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	data := `{"kind":"PlyAgentPolicy@2","schema_version":2,"min_remaining_percent":4,"providers":{"codex":{"standard":[{"model":"custom","effort":"high"}]}}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runAgent(t, fakes, "agent", "policy", "set", "--file", path); err != nil {
		t.Fatal(err)
	}
	out, _, err = runAgent(t, fakes, "agent", "policy", "show", "--format", "json")
	if err != nil || !strings.Contains(out, `"source": "file"`) || !strings.Contains(out, `"model": "custom"`) || strings.Contains(out, "claude-fable") || strings.Contains(out, "conserve") {
		t.Fatalf("file %s %v", out, err)
	}
	out, _, err = runAgent(t, fakes, "agent", "policy", "show")
	if err != nil || !strings.Contains(out, "replaces") {
		t.Fatalf("replacement not stated %s %v", out, err)
	}
	stored := filepath.Join(root, "ply", "agent-policy.json")
	if err := os.WriteFile(stored, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runAgent(t, fakes, "agent", "choose", "--level", "standard", "--reason", "r"); err == nil || !strings.Contains(err.Error(), stored) {
		t.Fatalf("invalid file %v", err)
	}
	if _, _, err := runAgent(t, fakes, "agent", "policy", "reset"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stored); !os.IsNotExist(err) {
		t.Fatalf("not removed %v", err)
	}
}

func TestAgentPolicyWithConserveBelowPercentIsRefusedUntilReset(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fakes := &agentFakes{policy: quota.PolicyStore(root)}
	stored := filepath.Join(root, "ply", "agent-policy.json")
	if err := os.MkdirAll(filepath.Dir(stored), 0700); err != nil {
		t.Fatal(err)
	}
	data := `{"kind":"PlyAgentPolicy@2","schema_version":2,"min_remaining_percent":1,"conserve_below_percent":25,"providers":{"codex":{"standard":[{"model":"custom","effort":"high"}]}}}`
	if err := os.WriteFile(stored, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"agent", "policy", "show"}, {"agent", "choose", "--level", "standard", "--reason", "r"}} {
		if _, _, err := runAgent(t, fakes, args...); err == nil || !strings.Contains(err.Error(), "conserve_below_percent is removed") || !strings.Contains(err.Error(), "ply agent policy reset") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if _, _, err := runAgent(t, fakes, "agent", "policy", "reset"); err != nil {
		t.Fatal(err)
	}
	if out, _, err := runAgent(t, fakes, "agent", "policy", "show", "--format", "json"); err != nil || !strings.Contains(out, `"source": "default"`) {
		t.Fatalf("after reset %s %v", out, err)
	}
}

// corruptAgentPolicy isolates a malformed policy and returns its path.
func corruptAgentPolicy(t *testing.T) (quota.PolicyStore, string) {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "ply", "agent-policy.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{broken policy"), 0600); err != nil {
		t.Fatal(err)
	}
	return quota.PolicyStore(root), path
}

func TestAgentChooseRejectsUnknownAuthorProviderBeforeReadingQuota(t *testing.T) {
	for _, author := range []string{"Claude", "Codex", "future", " claude", ""} {
		t.Run(author, func(t *testing.T) {
			fakes := goalQuotaUnknownFakes()
			out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "standard", "--reason", "r", "--author-provider", author, "--author-model", "claude-opus-5-5")
			if err == nil || !strings.Contains(err.Error(), "--author-provider") || out != "" {
				t.Fatalf("invalid author accepted: %q %v", out, err)
			}
			if fakes.codexCalls+fakes.claudeCalls != 0 {
				t.Fatal("invalid author read quota")
			}
		})
	}
}

func TestAgentChooseAndStartGuardReadTheSameReserves(t *testing.T) {
	quotaReportState(t)
	reserve, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: agentNow.Add(2 * 24 * time.Hour)}, agentNow)
	if err != nil {
		t.Fatal(err)
	}
	fakes := goalQuota(5, 90)
	out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceCodex {
		t.Fatalf("choice %s %v", out, err)
	}
	p := choice.Providers[0]
	if p.RatePerDay != 5 || p.CapacityPerDay != 105 || p.CountedReserve == nil || p.CountedReserve.ID != reserve.ID || p.RefillPercent != 100 {
		t.Fatalf("assessment %+v", p)
	}
	var stderr strings.Builder
	g, _, err := assessGoalQuota(context.Background(), &stderr, fakes.readers(t), string(choice.Provider), choice.Model, false)
	if err != nil || g.Status != quota.GuardOK || g.Providers[0].CapacityPerDay != 105 {
		t.Fatalf("guard %+v %s", g, stderr.String())
	}
	view := goalQuotaView(g)
	if view.Providers[0].CapacityPerDay == nil || *view.Providers[0].CapacityPerDay != 105 || *view.Providers[0].RatePerDay != 5 {
		t.Fatalf("view %+v", view)
	}
	out, _, err = runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r")
	if err != nil || !strings.Contains(out, "105.0 %/day capacity") || !strings.Contains(out, reserve.ID) {
		t.Fatalf("text %s %v", out, err)
	}
	if _, err := quota.SystemState().UseReserve(io.Discard, quota.SourceCodex, quota.ReserveFull, "", reserve.ID, agentNow); err != nil {
		t.Fatal(err)
	}
	out, _, err = runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	var after quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &after) != nil || after.Provider != quota.SourceClaude || after.Providers[0].CapacityPerDay != 5 {
		t.Fatalf("consumed %s %v", out, err)
	}
}

func TestAgentChooseAnswersWithTheLevelAndReviewsByAnotherProvider(t *testing.T) {
	quotaReportState(t)
	for _, c := range []struct {
		level, author, model string
		provider             quota.Source
		want, effort         string
	}{
		{"light", "", "", quota.SourceClaude, "claude-sonnet-5-5", "low"},
		{"standard", "", "", quota.SourceClaude, "claude-opus-5-5", "medium"},
		{"expert", "", "", quota.SourceClaude, "claude-fable-5-2", "high"},
		{"light", "claude", "claude-sonnet-5-5", quota.SourceCodex, "gpt-6.2-sol", "low"},
		{"expert", "claude", "claude-fable-5-2", quota.SourceCodex, "gpt-6.2-astra", "high"},
	} {
		args := []string{"agent", "choose", "--level", c.level, "--reason", "one line", "--format", "json"}
		if c.author != "" {
			args = append(args, "--author-provider", c.author, "--author-model", c.model)
		}
		out, _, err := runAgent(t, goalQuota(40, 60), args...)
		var raw map[string]any
		if err != nil || json.Unmarshal([]byte(out), &raw) != nil {
			t.Fatalf("%v: %s %v", args, out, err)
		}
		if _, has := raw["work"]; has || raw["level"] != c.level || raw["provider"] != string(c.provider) || raw["model"] != c.want || raw["effort"] != c.effort {
			t.Fatalf("%v: %s", args, out)
		}
	}
}

func TestAgentChooseRefusesAStoredVersionOnePolicyWithTheWayOut(t *testing.T) {
	t.Parallel()
	store, path := corruptAgentPolicy(t)
	if err := os.WriteFile(path, []byte(`{"kind":"PlyAgentPolicy@1","schema_version":1,"min_remaining_percent":1,"providers":{"codex":{"develop":[{"model":"gpt-6-astra","effort":"medium"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	fakes := goalQuotaUnknownFakes()
	fakes.policy = store
	_, _, err := runAgent(t, fakes, "agent", "choose", "--level", "standard", "--reason", "r")
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "ply agent policy reset") {
		t.Fatalf("version 1 policy: %v", err)
	}
}

func TestAgentChooseHelpSaysTheModelOrderIsNoStrictFallback(t *testing.T) {
	out, _, err := runAgent(t, &agentFakes{}, "agent", "choose", "--help")
	if err != nil || !strings.Contains(out, "--level") || !strings.Contains(out, "not a strict order") || strings.Contains(out, "--work") {
		t.Fatalf("help %s %v", out, err)
	}
}

func TestAgentChooseSkipsAFableMeasuredUsedUp(t *testing.T) {
	quotaReportState(t)
	fakes := goalQuota(40, 60)
	fakes.claudeModels = measuredFable(0)
	out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceClaude || choice.Model != "claude-opus-5-5" {
		t.Fatalf("choice %s %v", out, err)
	}
	out, _, err = runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r")
	if err != nil || !strings.Contains(out, "  claude-fable-5-2: quota_model_exhausted\n") {
		t.Fatalf("text %s %v", out, err)
	}
	if want := []quota.ClaudeMeasure{quota.ClaudeMeasureUnpaced, quota.ClaudeMeasureUnpaced}; !slices.Equal(fakes.measures, want) {
		t.Fatalf("measures %v, want %v", fakes.measures, want)
	}
}

// writeExhausted stores a manual report that the Claude model is used up.
func writeExhausted(t *testing.T, model string) {
	t.Helper()
	if err := quota.SystemState().WriteReport(quota.Report{Provider: quota.SourceClaude, Model: model, ReportedAt: agentNow, ResetsAt: agentNow.Add(time.Hour), Reporter: "claude:task"}, agentNow); err != nil {
		t.Fatal(err)
	}
}

func TestAgentChooseMeasuredFableReplacesOnlyTheManualFableReport(t *testing.T) {
	quotaReportState(t)
	writeExhausted(t, "claude-fable-5-2")
	writeExhausted(t, "claude-opus-5-5")
	fakes := goalQuota(40, 60)
	fakes.claudeModels = measuredFable(40)
	out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceClaude || choice.Model != "claude-fable-5-2" {
		t.Fatalf("choice %s %v", out, err)
	}
	out, _, err = runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r")
	if err != nil || strings.Contains(out, "claude-fable-5-2: ") || !strings.Contains(out, "  claude-opus-5-5: quota_model_exhausted\n") {
		t.Fatalf("text %s %v", out, err)
	}
}

func TestAgentChooseUsesTheManualReportWhenMeasuringFails(t *testing.T) {
	quotaReportState(t)
	writeExhausted(t, "claude-fable-5-2")
	fakes := goalQuota(40, 60)
	// Reports that come with a read error are not used.
	fakes.claudeModels = func(ctx context.Context) ([]quota.Report, error) {
		reports, _ := measuredFable(100)(ctx)
		return reports, quota.ErrTimeout
	}
	out, stderr, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Model != "claude-opus-5-5" {
		t.Fatalf("choice %s %v", out, err)
	}
	if strings.Count(stderr, "warning: Claude's model limits could not be measured; reported model limits are used\n") != 1 || strings.Contains(stderr, "could not be stored") {
		t.Fatalf("stderr %q", stderr)
	}
}

func TestAgentChooseUsesAMeasurementThatCouldNotBeStored(t *testing.T) {
	quotaReportState(t)
	writeExhausted(t, "claude-fable-5-2")
	fakes := goalQuota(40, 60)
	fakes.claudeModels = func(ctx context.Context) ([]quota.Report, error) {
		reports, _ := measuredFable(100)(ctx)
		return reports, fmt.Errorf("%w: disk full", quota.ErrClaudeModelLimitsNotStored)
	}
	out, stderr, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Model != "claude-fable-5-2" {
		t.Fatalf("choice %s %v", out, err)
	}
	if strings.Count(stderr, "warning: Claude's model limits were measured but could not be stored; the measurement is used\n") != 1 || strings.Contains(stderr, "could not be measured") {
		t.Fatalf("stderr %q", stderr)
	}
}

// A signal that reaches the channel just before the signals are stopped, when
// no goroutine may have seen it yet, still ends the read: the stop seam
// delivers it there, so the test needs no real signal and no timing.
func TestAgentChooseStopsOnASignalDeliveredJustBeforeTheSignalsStop(t *testing.T) {
	quotaReportState(t)
	notify, stop := notifyQuotaSignals, stopQuotaSignals
	t.Cleanup(func() { notifyQuotaSignals, stopQuotaSignals = notify, stop })
	notifyQuotaSignals = func(chan<- os.Signal) {}
	stopQuotaSignals = func(c chan<- os.Signal) { c <- os.Interrupt }
	fakes := goalQuota(40, 60)
	fakes.claudeModels = measuredFable(40)
	out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	if !errors.Is(err, errQuotaReadInterrupted) || out != "" {
		t.Fatalf("out %q, err %v", out, err)
	}
}
