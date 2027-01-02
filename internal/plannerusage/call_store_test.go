package plannerusage

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

func TestRecordRetainsMissingFilesAndReplacesRereadCallsByOsloDate(t *testing.T) {
	actor := "claude:session"
	dir := t.TempDir()
	store := Open(filepath.Join(dir, "planner-usage"))
	main := filepath.Join(dir, "projects", "plan", "session.jsonl")
	helper := filepath.Join(dir, "projects", "plan", "session", "subagents", "h.jsonl")
	writeLines(t, main,
		claudeLine("old", "opus", "2026-12-30T22:59:50Z", 1, 0, 5, 1),
		claudeLine("moved", "opus", "2026-12-30T22:59:55Z", 1, 0, 5, 1),
		claudeLine("main", "opus", "2026-12-30T23:00:01Z", 1, 0, 5, 1),
		`{"type":"system","subtype":"compact_boundary","timestamp":"2026-12-30T23:00:02Z","compactMetadata":{"preTokens":6}}`,
	)
	writeLines(t, helper, claudeLine("helper", "haiku", "2026-12-30T23:00:03Z", 1, 0, 5, 1))
	round := Round{
		At: time.Date(2026, 12, 30, 23, 1, 0, 0, time.UTC), Zone: oslo(t),
		Planners: []Post{{Actor: actor, Name: "plan"}},
		Sessions: workmeasure.Sessions{Claude: dir},
		Logged:   func(time.Time) ([]Start, *time.Time) { return nil, nil },
	}
	path := func(date string) string {
		return filepath.Join(store.dir, "calls", date, fmt.Sprintf("%x.jsonl", sha256.Sum256([]byte(actor))))
	}
	read := func(date string) []workmeasure.Event {
		t.Helper()
		raw, err := os.ReadFile(path(date))
		if err != nil {
			t.Fatal(err)
		}
		var events []workmeasure.Event
		for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
			var event workmeasure.Event
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			events = append(events, event)
		}
		return events
	}
	record := func() {
		t.Helper()
		if err := store.Record(round); err != nil {
			t.Fatal(err)
		}
	}
	record()
	if events := read("2026-12-30"); len(events) != 2 || events[0].CallID() != "old" || events[1].CallID() != "moved" {
		t.Fatalf("first Oslo date: %+v", events)
	}
	if events := read("2026-12-31"); len(events) != 3 || events[1].Compaction == nil || events[2].CallID() != "helper" {
		t.Fatalf("second Oslo date: %+v", events)
	}

	if err := os.Remove(helper); err != nil {
		t.Fatal(err)
	}
	writeLines(t, main,
		`{"type":"assistant","timestamp":"2026-12-30T23:00:01Z","message":{"id":"main","model":"opus","usage":{"input_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":5,"output_tokens":20,"speed":"fast","inference_geo":"us"}}}`,
		claudeLine("moved", "opus", "2026-12-30T23:00:05Z", 1, 0, 5, 9),
	)
	round.At = round.At.Add(ReadInterval)
	record()
	if events := read("2026-12-30"); len(events) != 1 || events[0].CallID() != "old" {
		t.Fatalf("first Oslo date after reread: %+v", events)
	}
	if events := read("2026-12-31"); len(events) != 4 || events[0].CallID() != "main" || events[0].Call.Output == nil || *events[0].Call.Output != 20 ||
		events[1].Compaction == nil || events[2].CallID() != "helper" || events[3].CallID() != "moved" ||
		events[0].Call.Speed == nil || *events[0].Call.Speed != "fast" || events[0].Call.InferenceGeo == nil || *events[0].Call.InferenceGeo != "us" {
		t.Fatalf("second Oslo date after reread: %+v", events)
	}

	round.At = round.At.AddDate(0, 0, Dates-1)
	record()
	if _, err := os.Stat(filepath.Dir(path("2026-12-30"))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("first date folder: %v, want absent", err)
	}
	if events := read("2026-12-31"); len(events) != 4 {
		t.Fatalf("events on retention boundary: %+v", events)
	}
}

func TestASessionReadBeforeCallsWereStoredGetsItsCallsWithoutChanging(t *testing.T) {
	actor := "claude:session"
	dir := t.TempDir()
	store := Open(filepath.Join(dir, "planner-usage"))
	writeLines(t, filepath.Join(dir, "projects", "plan", "session.jsonl"),
		claudeLine("main", "opus", "2026-12-30T23:00:01Z", 1, 0, 5, 1))
	round := Round{
		At: time.Date(2026, 12, 30, 23, 1, 0, 0, time.UTC), Zone: oslo(t),
		Planners: []Post{{Actor: actor, Name: "plan"}},
		Sessions: workmeasure.Sessions{Claude: dir},
		Logged:   func(time.Time) ([]Start, *time.Time) { return nil, nil },
	}
	if err := store.Record(round); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(store.dir, "calls")
	if err := os.RemoveAll(calls); err != nil {
		t.Fatal(err)
	}
	usage := filepath.Join(store.dir, storeFile)
	raw, err := os.ReadFile(usage)
	if err != nil {
		t.Fatal(err)
	}
	var measured map[string]any
	if err := json.Unmarshal(raw, &measured); err != nil {
		t.Fatal(err)
	}
	for _, session := range measured["sessions"].([]any) {
		delete(session.(map[string]any), "calls_signature")
	}
	if raw, err = json.Marshal(measured); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(usage, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	round.At = round.At.Add(ReadInterval)
	if err := store.Record(round); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(filepath.Join(calls, "2026-12-31", fmt.Sprintf("%x.jsonl", sha256.Sum256([]byte(actor)))))
	if err != nil || !strings.Contains(string(stored), `"main"`) {
		t.Fatalf("calls of an unchanged session read by an older recording: %q, %v", stored, err)
	}

	backfilled := round.At
	round.At = round.At.Add(ReadInterval)
	if err := store.Record(round); err != nil {
		t.Fatal(err)
	}
	after, err := store.Read()
	if err != nil {
		t.Fatal(err)
	}
	if session := after.Sessions[0]; !session.ReadAt.Equal(backfilled) || !session.CurrentAt.Equal(round.At) {
		t.Fatalf("unchanged session after its calls were stored: read_at %v current_at %v, want read_at %v current_at %v",
			session.ReadAt, session.CurrentAt, backfilled, round.At)
	}
}
