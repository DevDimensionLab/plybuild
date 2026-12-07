package quota

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyReplacesDefaultsAndPreservesProviderOrder(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	p, source, err := ReadPolicy()
	if err != nil || source != "default" || p.Providers[SourceClaude]["review"][0].Model != "claude-opus-5-5" {
		t.Fatalf("default: %+v %s %v", p, source, err)
	}
	data := []byte(`{"kind":"PlyAgentPolicy@1","schema_version":1,"min_remaining_percent":3,"providers":{"future":{"new-work":[{"model":"future-model","effort":"future-effort"}]},"codex":{"develop":[{"model":"new-model","effort":"high"}]}}}`)
	if err := WritePolicy(data); err != nil {
		t.Fatal(err)
	}
	p, source, err = ReadPolicy()
	if err != nil || source != "file" || len(p.Providers) != 2 || p.ProviderOrder[0] != "future" {
		t.Fatalf("file: %+v %s %v", p, source, err)
	}
	c, err := Choose(Assess(nil, nil, nil, nil, p, guardNow), "new-work", "", "")
	if err != nil || c.Provider != "future" {
		t.Fatalf("unknown provider/work: %+v %v", c, err)
	}
	// The JSON shown to the user must survive set without changing priority.
	roundtrip, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := WritePolicy(roundtrip); err != nil {
		t.Fatal(err)
	}
	p, _, _ = ReadPolicy()
	if p.ProviderOrder[0] != "future" {
		t.Fatal("roundtrip changed provider order")
	}
	if err := ResetPolicy(); err != nil {
		t.Fatal(err)
	}
	_, source, err = ReadPolicy()
	if err != nil || source != "default" {
		t.Fatalf("reset %s %v", source, err)
	}
}

func TestInvalidPolicyNeverFallsBackOrReplacesValidFile(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	good, _ := json.Marshal(DefaultPolicy())
	for _, bad := range []string{`{`, `{}`, `{"kind":"PlyAgentPolicy@2"}`, strings.Replace(string(good), `"min_remaining_percent":1`, `"min_remaining_percent":101`, 1), strings.Replace(string(good), `"model":"gpt-6-astra"`, `"model":""`, 1)} {
		if err := WritePolicy(good); err != nil {
			t.Fatal(err)
		}
		if err := WritePolicy([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
		if _, _, err := ReadPolicy(); err != nil {
			t.Fatalf("invalid set destroyed policy: %v", err)
		}
		path := filepath.Join(root, "ply", "agent-policy.json")
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ReadPolicy(); err == nil || !strings.Contains(err.Error(), path) {
			t.Fatalf("invalid stored policy: %v", err)
		}
	}
}
