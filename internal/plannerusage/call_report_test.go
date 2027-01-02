package plannerusage

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

func TestCallsAndCompactionsAtTheSameTimeHaveStableSourceOrder(t *testing.T) {
	dir := t.TempDir()
	store := Open(filepath.Join(dir, "planner-usage"))
	const stamp = "2027-01-02T10:00:00Z"
	main := func(session string) string { return filepath.Join(dir, "projects", "plan", session+".jsonl") }
	writeLines(t, main("a"),
		claudeLine("one", "first-actor", stamp, 1, 0, 0, 1),
		`{"type":"system","subtype":"compact_boundary","timestamp":"2027-01-02T10:00:00Z","compactMetadata":{"preTokens":40}}`)
	writeLines(t, main("b"),
		claudeLine("later-id", "second-id", stamp, 2, 0, 0, 2),
		claudeLine("earlier-id", "first-id", stamp, 3, 0, 0, 3),
		`{"type":"system","subtype":"compact_boundary","timestamp":"2027-01-02T10:00:00Z","compactMetadata":{"preTokens":20}}`)
	writeLines(t, filepath.Join(dir, "projects", "plan", "b", "subagents", "helper.jsonl"),
		claudeLine("helper", "helper-model", stamp, 4, 0, 0, 4),
		`{"type":"system","subtype":"compact_boundary","timestamp":"2027-01-02T10:00:00Z","compactMetadata":{"preTokens":30}}`)

	zone := oslo(t)
	round := Round{
		At: time.Date(2027, 1, 2, 10, 1, 0, 0, time.UTC), Zone: zone,
		Planners: []Post{{Actor: "claude:a", Name: "plan"}, {Actor: "claude:b", Name: "plan"}},
		Sessions: workmeasure.Sessions{Claude: dir},
		Logged:   func(time.Time) ([]Start, *time.Time) { return nil, nil },
	}
	if err := store.Record(round); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2027, 1, 2, 0, 0, 0, 0, zone)
	report, err := store.Calls("project", "plan", start, round.At, func(string, time.Time) *string { return nil })
	if err != nil {
		t.Fatal(err)
	}
	var models []string
	for _, call := range report.Calls {
		models = append(models, modelName(call.Model))
	}
	if want := []string{"first-id", "second-id", "helper-model", "first-actor"}; !slices.Equal(models, want) {
		t.Errorf("call models = %v, want %v in session hash, file and message ID order", models, want)
	}
	var before []int64
	for _, boundary := range report.Compactions {
		if boundary.Before == nil {
			t.Fatal("missing pre-compaction tokens")
		}
		before = append(before, *boundary.Before)
	}
	if want := []int64{20, 30, 40}; !slices.Equal(before, want) {
		t.Errorf("compaction context = %v, want %v in session hash and file order", before, want)
	}
}
