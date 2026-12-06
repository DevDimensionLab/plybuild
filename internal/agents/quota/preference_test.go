package quota

import (
	"os"
	"testing"
	"time"
)

func TestPreferenceExpiresReplacesAndClears(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if p, err := ReadPreference(guardNow); err != nil || p != nil {
		t.Fatalf("missing %v %v", p, err)
	}
	for _, provider := range []Source{SourceCodex, SourceClaude} {
		p := preference(provider)
		if err := WritePreference(*p); err != nil {
			t.Fatal(err)
		}
		got, err := ReadPreference(guardNow)
		if err != nil || got == nil || *got != *p {
			t.Fatalf("read %v %v", got, err)
		}
		if got, err := ReadPreference(p.Until); err != nil || got != nil {
			t.Fatalf("expired %v %v", got, err)
		}
	}
	if err := ClearPreference(); err != nil {
		t.Fatal(err)
	}
	if p, err := ReadPreference(guardNow); err != nil || p != nil {
		t.Fatalf("cleared %v %v", p, err)
	}
}

func TestUnreadablePreferenceAndMissingExpiryGiveNoPreference(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := WritePreference(*preference(SourceCodex)); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{`{`, `{"kind":"PlyQuotaPreference@1","provider":"codex","reason":"owner"}`} {
		if err := os.WriteFile(preferencePath(), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if p, err := ReadPreference(guardNow.Add(time.Minute)); err == nil || p != nil {
			t.Fatalf("unreadable %v %v", p, err)
		}
	}
}
