package quota

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyReplacesDefaultsAndPreservesProviderOrder(t *testing.T) {
	t.Parallel()
	store := PolicyStore(t.TempDir())
	p, source, err := store.Read()
	if err != nil || source != "default" || p.Providers[SourceClaude][LevelExpert][0].Model != "claude-fable-5-2" {
		t.Fatalf("default: %+v %s %v", p, source, err)
	}
	data := []byte(`{"kind":"PlyAgentPolicy@2","schema_version":2,"min_remaining_percent":3,"providers":{"future":{"new-level":[{"model":"future-model","effort":"future-effort"}]},"codex":{"standard":[{"model":"new-model","effort":"high"}]}}}`)
	if err := store.Write(data); err != nil {
		t.Fatal(err)
	}
	p, source, err = store.Read()
	if err != nil || source != "file" || len(p.Providers) != 2 || p.ProviderOrder[0] != "future" {
		t.Fatalf("file: %+v %s %v", p, source, err)
	}
	c, err := Choose(Assess(nil, nil, nil, nil, p, guardNow), "new-level", "", "")
	if err != nil || c.Provider != "future" {
		t.Fatalf("unknown provider/level: %+v %v", c, err)
	}
	// The JSON shown to the user must survive set without changing priority.
	roundtrip, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(roundtrip); err != nil {
		t.Fatal(err)
	}
	p, _, _ = store.Read()
	if p.ProviderOrder[0] != "future" {
		t.Fatal("roundtrip changed provider order")
	}
	if err := store.Reset(); err != nil {
		t.Fatal(err)
	}
	_, source, err = store.Read()
	if err != nil || source != "default" {
		t.Fatalf("reset %s %v", source, err)
	}
}

func TestInvalidPolicyNeverFallsBackOrReplacesValidFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := PolicyStore(root)
	good, _ := json.Marshal(DefaultPolicy())
	for _, bad := range []string{`{`, `{}`, `{"kind":"PlyAgentPolicy@1","schema_version":1}`, strings.Replace(string(good), `"min_remaining_percent":1`, `"min_remaining_percent":101`, 1), strings.Replace(string(good), `"model":"gpt-6.2-astra"`, `"model":""`, 1)} {
		if err := store.Write(good); err != nil {
			t.Fatal(err)
		}
		if err := store.Write([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
		if _, _, err := store.Read(); err != nil {
			t.Fatalf("invalid set destroyed policy: %v", err)
		}
		path := filepath.Join(root, "ply", "agent-policy.json")
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.Read(); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("invalid stored policy: %v", err)
		}
	}
}

func TestDefaultPolicyHasTheOwnersLevelTable(t *testing.T) {
	want := map[Source]map[string][]ModelChoice{
		SourceClaude: {
			LevelLight:    {{"claude-sonnet-5-5", "low"}},
			LevelStandard: {{"claude-opus-5-5", "medium"}},
			LevelExpert:   {{"claude-fable-5-2", "high"}, {"claude-opus-5-5", "high"}},
		},
		SourceCodex: {
			LevelLight:    {{"gpt-6.2-sol", "low"}},
			LevelStandard: {{"gpt-6.2-sol", "medium"}},
			LevelExpert:   {{"gpt-6.2-astra", "high"}},
		},
	}
	p := DefaultPolicy()
	if p.Kind != "PlyAgentPolicy@2" || p.SchemaVersion != 2 || fmt.Sprint(p.Providers) != fmt.Sprint(want) {
		t.Fatalf("default policy %+v", p)
	}
	if fmt.Sprint(Levels) != "[light standard expert]" {
		t.Fatalf("levels %v", Levels)
	}
}

func TestAStoredVersionOnePolicyNamesTheFileAndTheReset(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	store := PolicyStore(root)
	path := filepath.Join(root, "ply", "agent-policy.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	old := `{"kind":"PlyAgentPolicy@1","schema_version":1,"min_remaining_percent":1,"providers":{"codex":{"develop":[{"model":"gpt-6-astra","effort":"medium"}]}}}`
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	_, _, err := store.Read()
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "ply agent policy reset") {
		t.Fatalf("version 1 policy: %v", err)
	}
	if err := store.Write([]byte(old)); err == nil {
		t.Fatal("set accepted a version 1 policy")
	}
}

func TestPolicyWithConserveBelowPercentIsRefusedAsRemoved(t *testing.T) {
	t.Parallel()
	data, _ := json.Marshal(DefaultPolicy())
	if strings.Contains(string(data), "conserve") {
		t.Fatalf("default policy shows conserving %s", data)
	}
	with := `{"kind":"PlyAgentPolicy@2","schema_version":2,"min_remaining_percent":1,"conserve_below_percent":25,"providers":{"claude":{"standard":[{"model":"m","effort":"e"}]}}}`
	_, err := parsePolicy([]byte(with))
	if err == nil || !strings.Contains(err.Error(), "conserve_below_percent is removed") || !strings.Contains(err.Error(), "no longer conserves quota") {
		t.Fatalf("parse %v", err)
	}
	root := t.TempDir()
	store := PolicyStore(root)
	if err := store.Write([]byte(with)); err == nil || !strings.Contains(err.Error(), "conserve_below_percent is removed") {
		t.Fatalf("set %v", err)
	}
	path := filepath.Join(root, "ply", "agent-policy.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(with), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Read(); err == nil || !strings.Contains(err.Error(), "conserve_below_percent is removed") || !strings.Contains(err.Error(), "ply agent policy reset") {
		t.Fatalf("read %v", err)
	}
}
