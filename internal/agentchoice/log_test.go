package agentchoice

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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
