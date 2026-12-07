package cmd

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

func TestAgentChooseUsesPreferenceReportsAndPolicy(t *testing.T) {
	quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if err := quota.WritePreference(quota.Preference{Kind: quota.PreferenceKind, Provider: quota.SourceCodex, Until: agentNow.Add(time.Hour), SetAt: agentNow, Reason: "use reserve"}); err != nil {
		t.Fatal(err)
	}
	out, _, err := runAgent(t, goalQuota(5, 90), "agent", "choose", "--work", "develop", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceCodex || choice.Model != "gpt-6-astra" || choice.Effort != "medium" || choice.Preference == nil {
		t.Fatalf("choice %s %v", out, err)
	}
	if err := quota.WriteReport(quota.Report{Provider: quota.SourceCodex, Model: choice.Model, ResetsAt: agentNow.Add(time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	out, _, err = runAgent(t, goalQuota(5, 90), "agent", "choose", "--work", "expert", "--format", "json")
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceClaude || choice.Effort != "high" || !strings.Contains(choice.Reason, "codex") {
		t.Fatalf("fallback %s %v", out, err)
	}
}

func TestAgentChooseFailureIncludesAssessmentAndValidatesReview(t *testing.T) {
	quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, args := range [][]string{{"--work", "review"}, {"--work", "develop", "--format", "bad"}, {"--work", "other"}, {}} {
		if _, _, err := runAgent(t, goalQuotaUnknownFakes(), append([]string{"agent", "choose"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	for _, work := range []string{"review", "develop"} {
		out, _, err := runAgent(t, goalQuota(0, 0), "agent", "choose", "--work", work, "--author-provider", "codex", "--author-model", "gpt-6-astra", "--format", "json")
		var choice quota.AgentChoice
		code := "no_provider"
		if work == "review" {
			code = "no_reviewer"
		}
		if err == nil || !strings.Contains(err.Error(), code) || json.Unmarshal([]byte(out), &choice) != nil || len(choice.Providers) != 2 || choice.Code != code {
			t.Fatalf("failure %s %v", out, err)
		}
	}
}

func TestAgentPolicyCommandsShowSetResetAndRejectInvalidFile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	fakes := &agentFakes{}
	out, _, err := runAgent(t, fakes, "agent", "policy", "show", "--format", "json")
	if err != nil || !strings.Contains(out, `"source": "default"`) {
		t.Fatalf("default %s %v", out, err)
	}
	path := filepath.Join(t.TempDir(), "policy.json")
	data := `{"kind":"PlyAgentPolicy@1","schema_version":1,"min_remaining_percent":4,"providers":{"codex":{"develop":[{"model":"custom","effort":"high"}]}}}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runAgent(t, fakes, "agent", "policy", "set", "--file", path); err != nil {
		t.Fatal(err)
	}
	out, _, err = runAgent(t, fakes, "agent", "policy", "show", "--format", "json")
	if err != nil || !strings.Contains(out, `"source": "file"`) || !strings.Contains(out, `"model": "custom"`) || strings.Contains(out, "claude-fable") {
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
	if _, _, err := runAgent(t, fakes, "agent", "choose", "--work", "develop"); err == nil || !strings.Contains(err.Error(), stored) {
		t.Fatalf("invalid file %v", err)
	}
	if _, _, err := runAgent(t, fakes, "agent", "policy", "reset"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stored); !os.IsNotExist(err) {
		t.Fatalf("not removed %v", err)
	}
}

// corruptAgentPolicy isolates a malformed policy and returns its path.
func corruptAgentPolicy(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	path := filepath.Join(root, "ply", "agent-policy.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{broken policy"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAgentChooseRejectsUnknownAuthorProviderBeforeReadingQuota(t *testing.T) {
	for _, author := range []string{"Claude", "Codex", "future", " claude", ""} {
		t.Run(author, func(t *testing.T) {
			fakes := goalQuotaUnknownFakes()
			out, _, err := runAgent(t, fakes, "agent", "choose", "--work", "review", "--author-provider", author, "--author-model", "claude-opus-5-5")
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
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	reserve, err := quota.AddReserve(quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: agentNow.Add(2 * 24 * time.Hour)}, agentNow)
	if err != nil {
		t.Fatal(err)
	}
	fakes := goalQuota(5, 90)
	out, _, err := runAgent(t, fakes, "agent", "choose", "--work", "expert", "--format", "json")
	var choice quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &choice) != nil || choice.Provider != quota.SourceCodex {
		t.Fatalf("choice %s %v", out, err)
	}
	p := choice.Providers[0]
	if p.RatePerDay != 5 || p.CapacityPerDay != 105 || p.CountedReserve == nil || p.CountedReserve.ID != reserve.ID || p.RefillPercent != 100 {
		t.Fatalf("assessment %+v", p)
	}
	var stderr strings.Builder
	g := checkGoalQuota(context.Background(), &stderr, fakes.readers(), string(choice.Provider), choice.Model)
	if g.Status != quota.GuardOK || g.Providers[0].CapacityPerDay != 105 {
		t.Fatalf("guard %+v %s", g, stderr.String())
	}
	view := goalQuotaView(g)
	if view.Providers[0].CapacityPerDay == nil || *view.Providers[0].CapacityPerDay != 105 || *view.Providers[0].RatePerDay != 5 {
		t.Fatalf("view %+v", view)
	}
	out, _, err = runAgent(t, fakes, "agent", "choose", "--work", "expert")
	if err != nil || !strings.Contains(out, "105.0 %/day capacity") || !strings.Contains(out, reserve.ID) {
		t.Fatalf("text %s %v", out, err)
	}
	if _, err := quota.UseReserve(quota.SourceCodex, quota.ReserveFull, "", reserve.ID, agentNow); err != nil {
		t.Fatal(err)
	}
	out, _, err = runAgent(t, fakes, "agent", "choose", "--work", "expert", "--format", "json")
	var after quota.AgentChoice
	if err != nil || json.Unmarshal([]byte(out), &after) != nil || after.Provider != quota.SourceClaude || after.Providers[0].CapacityPerDay != 5 {
		t.Fatalf("consumed %s %v", out, err)
	}
}
