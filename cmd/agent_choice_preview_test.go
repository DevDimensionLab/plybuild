package cmd

import (
	"context"
	"encoding/json"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

// choicePreview is the JSON answer of ply agent choose preview.
type choicePreview struct {
	Kind                    string                   `json:"kind"`
	SchemaVersion           int                      `json:"schema_version"`
	Light                   agentChoicePreviewLevel  `json:"light"`
	Standard                agentChoicePreviewLevel  `json:"standard"`
	Expert                  agentChoicePreviewLevel  `json:"expert"`
	Providers               []quota.AssessedProvider `json:"providers"`
	Preference              *quota.Preference        `json:"preference"`
	Reserves                []quota.Reserve          `json:"reserves"`
	ClaudeModelLimitsReadAt *string                  `json:"claude_model_limits_read_at"`
	raw                     map[string]json.RawMessage
}

func readChoicePreview(t *testing.T, fakes *agentFakes) choicePreview {
	t.Helper()
	out, stderr, err := runAgent(t, fakes, "agent", "choose", "preview", "--format", "json")
	var p choicePreview
	if err != nil || json.Unmarshal([]byte(out), &p) != nil || json.Unmarshal([]byte(out), &p.raw) != nil || p.Kind != "PlyAgentChoicePreview@1" || p.SchemaVersion != 1 {
		t.Fatalf("preview %s %s %v", out, stderr, err)
	}
	return p
}

// previewQuota has a reserve and a preference that each matter for a level
// and a measured Fable with less quota than the Claude week.
func previewQuota(t *testing.T) *agentFakes {
	t.Helper()
	if _, err := quota.AddReserve(quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: agentNow.Add(48 * time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.AddReserve(quota.Reserve{Provider: quota.SourceClaude, Kind: quota.ReserveModel, Model: "claude-fable-5-2", ExpiresAt: agentNow.Add(72 * time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	fakes := goalQuota(20, 70)
	fakes.claudeModels = measuredFable(10)
	return fakes
}

// PLAN-394: the preview gives, per level, the choice ply agent choose gives
// from the same quota, reserves, preference, reports and policy.
func TestAgentChoosePreviewGivesTheChoiceOfChooseAtEachLevel(t *testing.T) {
	for _, preference := range []*quota.Preference{nil, {Kind: quota.PreferenceKind, Provider: quota.SourceCodex, Until: agentNow.Add(time.Hour), SetAt: agentNow, Reason: "use the reset"}} {
		quotaReportState(t)
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		if preference != nil {
			if err := quota.WritePreference(*preference); err != nil {
				t.Fatal(err)
			}
		}
		fakes := previewQuota(t)
		preview := readChoicePreview(t, fakes)
		if (preview.Preference == nil) != (preference == nil) {
			t.Fatalf("preference %+v, want %+v", preview.Preference, preference)
		}
		for level, got := range map[string]agentChoicePreviewLevel{quota.LevelLight: preview.Light, quota.LevelStandard: preview.Standard, quota.LevelExpert: preview.Expert} {
			out, _, err := runAgent(t, fakes, "agent", "choose", "--level", level, "--reason", "r", "--format", "json")
			var choice quota.AgentChoice
			if err != nil || json.Unmarshal([]byte(out), &choice) != nil {
				t.Fatalf("choose %s: %s %v", level, out, err)
			}
			if want := (agentChoicePreviewLevel{Provider: choice.Provider, Model: choice.Model, Effort: choice.Effort, Reason: choice.Reason, Code: choice.Code}); got != want || got.Model == "" {
				t.Fatalf("%s preview %+v, choose %+v", level, got, want)
			}
			if !reflect.DeepEqual(preview.Providers, choice.Providers) {
				t.Fatalf("%s providers %+v, choose %+v", level, preview.Providers, choice.Providers)
			}
		}
		if preview.Providers[0].CountedReserve == nil || preview.Providers[1].CountedReserve != nil || len(preview.Reserves) != 2 {
			t.Fatalf("reserves %+v, counted %+v", preview.Reserves, preview.Providers)
		}
	}
}

func TestAgentChoosePreviewTakesNoChooseFlags(t *testing.T) {
	quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for _, args := range [][]string{{"--level", "light"}, {"--reason", "r"}, {"--author-provider", "codex"}, {"--author-model", "gpt-6.2-astra"}, {"--project", "a"}, {"--format", "yaml"}, {"extra"}} {
		if out, _, err := runAgent(t, goalQuota(40, 60), append([]string{"agent", "choose", "preview"}, args...)...); err == nil {
			t.Fatalf("accepted %v: %s", args, out)
		}
	}
	out, _, err := runAgent(t, goalQuota(40, 60), "agent", "choose", "preview")
	if err != nil || strings.Count(out, "\n") != 3 || !strings.HasPrefix(out, "light ") || !strings.Contains(out, "\nstandard ") || !strings.Contains(out, "\nexpert ") || !strings.Contains(out, " — ") {
		t.Fatalf("text %q %v", out, err)
	}
}

// Without a reserve the capacity is the rate of the limiting window, so
// plyapp reads rate_per_day as the capacity without a reserve.
func TestAgentChoosePreviewRateIsTheCapacityWithoutAReserve(t *testing.T) {
	quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) {
		return &quota.Snapshot{Source: quota.SourceCodex, ObservedAt: agentNow, Windows: []quota.Window{{ID: quota.FiveHour, UsedPercent: 30, ResetsAt: agentAt(3*time.Hour + 17*time.Minute)}, {ID: quota.Weekly, UsedPercent: 61, ResetsAt: agentAt(101*time.Hour + 7*time.Minute)}}}, nil
	}, claude: func() (*quota.Snapshot, error) {
		return &quota.Snapshot{Source: quota.SourceClaude, ObservedAt: agentNow, Windows: []quota.Window{{ID: quota.Weekly, UsedPercent: 27, ResetsAt: agentAt(77*time.Hour + 41*time.Minute)}}}, nil
	}}
	for _, p := range readChoicePreview(t, fakes).Providers {
		if p.CountedReserve != nil || p.RatePerDay == 0 || math.Abs(p.RatePerDay-p.CapacityPerDay) > 1e-9 {
			t.Fatalf("%s rate %v, capacity %v, reserve %+v", p.Source, p.RatePerDay, p.CapacityPerDay, p.CountedReserve)
		}
	}
}

// The preview uses the stored measurement of Claude's model limits whatever
// its age, until the limit's reset, and gives its read time.
func TestAgentChoosePreviewUsesAnOldModelMeasurementAndGivesItsReadTime(t *testing.T) {
	report := quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakes := goalQuota(40, 60)
	readers := fakes.readers()
	readers.claudeModels = systemAgentQuotaReaders().claudeModels
	run := func() choicePreview {
		t.Helper()
		root, out, stderr := agentTestRoot(t, newAgentCommand(readers))
		root.SetArgs([]string{"agent", "choose", "preview", "--format", "json"})
		var p choicePreview
		if err := root.Execute(); err != nil || json.Unmarshal(out.Bytes(), &p) != nil || json.Unmarshal(out.Bytes(), &p.raw) != nil {
			t.Fatalf("preview %s %s %v", out, stderr, err)
		}
		return p
	}
	if p := run(); p.ClaudeModelLimitsReadAt != nil || string(p.raw["claude_model_limits_read_at"]) != "null" {
		t.Fatalf("without a measurement: %s", p.raw["claude_model_limits_read_at"])
	}
	stored := filepath.Join(filepath.Dir(report), "claude-model-limits.json")
	if err := os.MkdirAll(filepath.Dir(stored), 0o700); err != nil {
		t.Fatal(err)
	}
	readAt := agentNow.Add(-3 * 24 * time.Hour)
	data := `{"read_at":"` + agentTime(readAt) + `","limits":[{"label":"Fable","used_percent":75,"resets_at":"` + agentTime(agentNow.Add(time.Hour)) + `"}]}`
	if err := os.WriteFile(stored, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	p := run()
	if p.ClaudeModelLimitsReadAt == nil || *p.ClaudeModelLimitsReadAt != agentTime(readAt) {
		t.Fatalf("read_at %v, want %s", p.ClaudeModelLimitsReadAt, agentTime(readAt))
	}
	claude := p.Providers[1]
	if len(claude.Reports) != 1 || claude.Reports[0].Model != "claude-fable-5-2" || *claude.Reports[0].RemainingPercent != 25 {
		t.Fatalf("claude reports %+v", claude.Reports)
	}
	if after, err := os.ReadFile(stored); err != nil || string(after) != data {
		t.Fatalf("the stored measurement changed: %s %v", after, err)
	}
}

// stateFiles is every file below the roots with its content and mtime.
func stateFiles(t *testing.T, roots ...string) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			data, err := os.ReadFile(path)
			files[path] = info.ModTime().String() + "\n" + string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

// The preview writes nothing, also when it sees an early reset that choose
// would record and use a reserve for, and in a Project where choose logs.
func TestAgentChoosePreviewWritesNothing(t *testing.T) {
	root := newAssignmentWorkspace(t)
	f := newEarlyResetFixture(t, quota.SourceClaude)
	t.Chdir(filepath.Join(root, "a", "app"))
	reserve := f.addReserve(t, "2026-12-16T06:08:00Z")
	f.run(t, "agent", "--json")
	f.reset(t)
	state := os.Getenv("XDG_STATE_HOME")
	if err := os.WriteFile(filepath.Join(state, "ply", "claude-model-limits.json"), []byte(`{"read_at":"2026-12-10T00:00:00Z","limits":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.readers.claudeModels = systemAgentQuotaReaders().claudeModels
	before := stateFiles(t, state, root)
	out, _ := f.run(t, "agent", "choose", "preview", "--format", "json")
	var p choicePreview
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatalf("preview %s %v", out, err)
	}
	counted := false
	for _, provider := range p.Providers {
		counted = counted || provider.Source == quota.SourceClaude && provider.CountedReserve != nil && provider.CountedReserve.ID == reserve.ID
	}
	if !counted {
		t.Fatalf("the preview did not count the claude reserve: %s", out)
	}
	if after := stateFiles(t, state, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("the preview wrote:\nbefore %v\nafter  %v", before, after)
	}
	// choose, with the same quota, writes the history, uses the reserve and
	// logs; it measures nothing here, so it starts no Claude Code.
	f.readers.claudeModels = nil
	f.run(t, "agent", "choose", "--level", "light", "--reason", "r")
	after := stateFiles(t, state, root)
	changed := []string{}
	for path, content := range after {
		if before[path] != content {
			changed = append(changed, path)
		}
	}
	joined := strings.Join(changed, "\n")
	for _, want := range []string{"claude.weekly", "quota-reserves.json", "agent-choice"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("choose did not write %s: %v", want, changed)
		}
	}
}
