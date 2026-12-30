package agentchoice

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func percent(v float64) *float64 { return &v }

func TestAppendAndReadKeepEveryEntryInTimeOrder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-choice")
	entries := []Entry{
		{At: "2026-12-11T08:00:00Z", Event: EventAgentStart, By: "owner", Target: "plybuild-plan", Level: "standard", Provider: "claude", Model: "claude-opus-5-5", Effort: "medium", ChoiceReason: "highest eligible quota capacity",
			Quota: []Quota{{Provider: "codex", RemainingPercent: percent(40), CapacityPerDay: percent(10), Selectable: true}, {Provider: "claude", Selectable: true, Unknown: "missing"}}},
		{At: "2026-12-10T21:00:00Z", Event: EventChoose, By: "plybuild-plan", Level: "light", Reason: "rename a test", Provider: "codex", Model: "gpt-6-luna", Effort: "low"},
		{At: "2026-12-10T22:00:00Z", Event: EventGoalStart, By: "plybuild-plan", Target: "task-7", Provider: "codex", Model: "gpt-6.2-sol", Effort: "medium"},
	}
	for _, e := range entries {
		if err := Append(dir, e); err != nil {
			t.Fatal(err)
		}
	}
	got, invalid, err := Read(dir, "")
	if err != nil || len(invalid) != 0 || len(got) != 3 || got[0].Event != EventChoose || got[1].Event != EventGoalStart || got[2].Event != EventAgentStart {
		t.Fatalf("read %+v %+v %v", got, invalid, err)
	}
	if q := got[2].Quota; *q[0].RemainingPercent != 40 || q[1].Unknown != "missing" || q[1].RemainingPercent != nil {
		t.Fatalf("quota %+v", got[2].Quota)
	}
	// A name is the one who asked or the agent started.
	got, _, err = Read(dir, "plybuild-plan")
	if err != nil || len(got) != 3 {
		t.Fatalf("by or target %+v %v", got, err)
	}
	got, _, err = Read(dir, "owner")
	if err != nil || len(got) != 1 || got[0].Target != "plybuild-plan" {
		t.Fatalf("by %+v %v", got, err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 2 || files[0].Name() != "2026-12-10.jsonl" {
		t.Fatalf("one file per day: %v", files)
	}
}

func TestReadOfAMissingLogIsEmpty(t *testing.T) {
	got, invalid, err := Read(filepath.Join(t.TempDir(), "agent-choice"), "")
	if err != nil || got == nil || invalid == nil || len(got)+len(invalid) != 0 {
		t.Fatalf("missing %v %v %v", got, invalid, err)
	}
}

func TestReadListsUnreadableLinesAndLinksAndKeepsTheRest(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-choice")
	if err := Append(dir, Entry{At: "2026-12-10T21:00:00Z", Event: EventChoose, By: "a"}); err != nil {
		t.Fatal(err)
	}
	day := filepath.Join(dir, "2026-12-10.jsonl")
	f, err := os.OpenFile(day, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	// A future event and field are kept; a broken line and one without time are not.
	fmt.Fprint(f, "{broken\n"+`{"event":"choose","by":"b"}`+"\n"+`{"at":"2026-12-10T22:00:00Z","event":"future_start","by":"c","new":1}`+"\n")
	f.Close()
	if err := os.Symlink(day, filepath.Join(dir, "2026-12-11.jsonl")); err != nil {
		t.Fatal(err)
	}
	got, invalid, err := Read(dir, "")
	if err != nil || len(got) != 2 || got[1].Event != "future_start" || len(invalid) != 3 {
		t.Fatalf("read %+v %+v %v", got, invalid, err)
	}
	if invalid[0].File != "2026-12-10.jsonl" || !strings.Contains(invalid[0].Error, "line 2") || invalid[2].File != "2026-12-11.jsonl" {
		t.Fatalf("invalid %+v", invalid)
	}
	if err := Append(dir, Entry{At: "2026-12-11T01:00:00Z", Event: EventChoose, By: "a"}); err == nil {
		t.Fatal("appended through a link")
	}
}

func TestAppendRefusesAnEntryWithoutTimeOrEvent(t *testing.T) {
	dir := t.TempDir()
	for _, e := range []Entry{{Event: EventChoose, By: "a"}, {At: "yesterday", Event: EventChoose, By: "a"}, {At: "2026-12-10T21:00:00Z", By: "a"}} {
		if err := Append(dir, e); err == nil {
			t.Fatalf("accepted %+v", e)
		}
	}
}

func TestConcurrentAppendsLoseNoEntry(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-choice")
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := Append(dir, Entry{At: "2026-12-10T21:00:00Z", Event: EventChoose, By: fmt.Sprint("agent-", i), Reason: strings.Repeat("x", 200)}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	got, invalid, err := Read(dir, "")
	if err != nil || len(got) != 40 || len(invalid) != 0 {
		t.Fatalf("read %d %+v %v", len(got), invalid, err)
	}
}

func TestAChoiceWithoutAModelKeepsItsCode(t *testing.T) {
	dir := t.TempDir()
	if err := Append(dir, Entry{At: "2026-12-10T21:00:00Z", Event: EventChoose, By: "a", Level: "expert", Code: "no_reviewer"}); err != nil {
		t.Fatal(err)
	}
	got, _, err := Read(dir, "")
	if err != nil || len(got) != 1 || got[0].Code != "no_reviewer" || got[0].Model != "" {
		t.Fatalf("read %+v %v", got, err)
	}
}

func appendAll(t *testing.T, dir string, entries ...Entry) {
	t.Helper()
	for _, e := range entries {
		if err := Append(dir, e); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNewIDsAreDistinctChoiceIDs(t *testing.T) {
	a, b := NewID(), NewID()
	if a == b || !ValidID(a) || !ValidID(b) || ValidID("ch_xyz") || ValidID("") {
		t.Fatalf("ids %q %q", a, b)
	}
}

func TestAnOlderEntryWithoutIDIsReadAsBeforeAndGetsNoOutcome(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "2026-12-10.jsonl"), []byte(`{"at":"2026-12-10T21:00:00Z","event":"choose","by":"a","level":"light"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, invalid, err := Read(dir, "")
	if err != nil || len(invalid) != 0 || len(got) != 1 || got[0].ID != "" || got[0].Outcome != nil {
		t.Fatalf("read %+v %+v %v", got, invalid, err)
	}
	if _, ok, err := Find(dir, ""); ok || err != nil {
		t.Fatalf("found an entry without id: %v", err)
	}
}

func TestTheLatestOutcomeHoldsAndBothStay(t *testing.T) {
	dir := t.TempDir()
	// The outcomes are in a later day file than the choice, the later one first.
	appendAll(t, dir,
		Entry{ID: "ch_000000000001", At: "2026-12-10T21:00:00Z", Event: EventChoose, By: "planner", Level: "standard", Model: "claude-opus-5-5"},
		Entry{ID: "ch_000000000003", At: "2026-12-11T10:00:00Z", Event: EventOutcome, By: "planner", Ref: "ch_000000000001", LevelFit: FitOK, Reason: "second"},
		Entry{ID: "ch_000000000002", At: "2026-12-11T09:00:00Z", Event: EventOutcome, By: "planner", Ref: "ch_000000000001", LevelFit: FitLow, ModelFit: FitHigh, Reason: "first"},
	)
	got, _, err := Read(dir, "")
	if err != nil || len(got) != 3 || got[0].Outcome == nil || got[0].Outcome.Reason != "second" || got[0].Outcome.ModelFit != "" {
		t.Fatalf("read %+v %v", got, err)
	}
	if got[1].Event != EventOutcome || got[2].Event != EventOutcome || got[1].Outcome != nil {
		t.Fatalf("outcome events %+v", got[1:])
	}
	e, ok, err := Find(dir, "ch_000000000001")
	if err != nil || !ok || e.Event != EventChoose {
		t.Fatalf("find %+v %v %v", e, ok, err)
	}
}

func TestANameKeepsTheOutcomeOfItsEntryAndAStartTakesTheLevelOfItsChoice(t *testing.T) {
	dir := t.TempDir()
	appendAll(t, dir,
		Entry{ID: "ch_00000000000a", At: "2026-12-10T21:00:00Z", Event: EventChoose, By: "planner", Level: "expert", Model: "claude-fable-5-2"},
		Entry{ID: "ch_00000000000b", At: "2026-12-10T21:01:00Z", Event: EventAssignmentStart, By: "planner", Target: "ASSIGNMENT-7", Choice: "ch_00000000000a", Model: "claude-fable-5-2"},
		// Recorded by someone else than the name.
		Entry{ID: "ch_00000000000c", At: "2026-12-11T09:00:00Z", Event: EventOutcome, By: "owner", Ref: "ch_00000000000b", LevelFit: FitHigh, Reason: "too much"},
	)
	got, _, err := Read(dir, "ASSIGNMENT-7")
	if err != nil || len(got) != 2 || got[0].Event != EventAssignmentStart || got[0].Level != "expert" || got[0].Outcome == nil || got[0].Outcome.LevelFit != FitHigh || got[1].Event != EventOutcome {
		t.Fatalf("read %+v %v", got, err)
	}
	// The choice itself has no outcome.
	got, _, _ = Read(dir, "")
	if got[0].Outcome != nil {
		t.Fatalf("choice %+v", got[0])
	}
}

func TestAppendNeverStoresADerivedOutcome(t *testing.T) {
	dir := t.TempDir()
	appendAll(t, dir, Entry{ID: "ch_00000000000a", At: "2026-12-10T21:00:00Z", Event: EventChoose, By: "a", Outcome: &Entry{Reason: "derived"}})
	contents, err := os.ReadFile(filepath.Join(dir, "2026-12-10.jsonl"))
	if err != nil || strings.Contains(string(contents), "derived") {
		t.Fatalf("stored %s %v", contents, err)
	}
}

func TestSummaryCountsTheLatestOutcomePerLevelAndModel(t *testing.T) {
	dir := t.TempDir()
	appendAll(t, dir,
		Entry{ID: "ch_00000000000a", At: "2026-12-10T21:00:00Z", Event: EventChoose, By: "p", Level: "light", Model: "m1"},
		Entry{ID: "ch_00000000000b", At: "2026-12-10T21:01:00Z", Event: EventChoose, By: "p", Level: "light", Model: "m2"},
		Entry{ID: "ch_00000000000c", At: "2026-12-10T21:02:00Z", Event: EventGoalStart, By: "p", Target: "task-1", Model: "m1"},
		Entry{ID: "ch_00000000000d", At: "2026-12-10T21:03:00Z", Event: EventChoose, By: "p", Level: "expert", Model: "m1"},
		Entry{ID: "ch_0000000000a1", At: "2026-12-11T09:00:00Z", Event: EventOutcome, By: "p", Ref: "ch_00000000000a", LevelFit: FitHigh, ModelFit: FitOK},
		Entry{ID: "ch_0000000000a2", At: "2026-12-11T09:01:00Z", Event: EventOutcome, By: "p", Ref: "ch_00000000000a", LevelFit: FitOK, ModelFit: FitOK},
		Entry{ID: "ch_0000000000b1", At: "2026-12-11T09:02:00Z", Event: EventOutcome, By: "p", Ref: "ch_00000000000b", LevelFit: FitOK},
		Entry{ID: "ch_0000000000c1", At: "2026-12-11T09:03:00Z", Event: EventOutcome, By: "p", Ref: "ch_00000000000c", LevelFit: FitLow, ModelFit: FitLow},
	)
	got, _, err := Read(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	s := Summarize(got)
	if s.Levels["light"] != (FitCount{OK: 2}) || s.Levels["unknown"] != (FitCount{Low: 1}) || len(s.Levels) != 2 {
		t.Fatalf("levels %+v", s.Levels)
	}
	if s.Models["m1"] != (FitCount{OK: 1, Low: 1}) || len(s.Models) != 1 {
		t.Fatalf("models %+v", s.Models)
	}
}

func TestReadFromLeavesOutTheFilesOfEarlierDaysAndNamesTheDayOfAnInvalidOne(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent-choice")
	for _, at := range []string{"2026-12-09T23:59:59Z", "2026-12-10T00:00:01Z", "2026-12-11T08:00:00Z"} {
		if err := Append(dir, Entry{At: at, Event: EventAgentStart, By: "owner", Target: "plybuild-plan"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-09.jsonl"), []byte("{broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "2026-12-11.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(f, "{broken\n")
	f.Close()
	from := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
	got, invalid, err := ReadFrom(dir, from)
	if err != nil || len(got) != 2 || got[0].At != "2026-12-10T00:00:01Z" || got[1].At != "2026-12-11T08:00:00Z" || len(invalid) != 1 {
		t.Fatalf("read %+v %+v %v", got, invalid, err)
	}
	if day, dated := Day(invalid[0].File); !dated || !day.Equal(time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("day of %s: %s %t", invalid[0].File, day, dated)
	}
	if _, dated := Day("notes.txt"); dated {
		t.Fatal("a file that is no log has a day")
	}
}
