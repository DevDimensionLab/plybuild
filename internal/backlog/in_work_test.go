package backlog

import (
	"slices"
	"testing"
	"time"
)

func TestKeptInWorkPeriodsReplaceTheDeletedEpic(t *testing.T) {
	f := newArchiveFixture(t)
	base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	f.store.now = func() time.Time { return base }
	active, err := f.store.Add("Active", "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	archived, err := f.store.Add("Archived", "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	f.store.now = func() time.Time { return base.Add(3 * time.Hour) }
	if _, err := f.store.SetStatus(archived.ID, StatusDone); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.Archive(archived.ID, f.archive, "done", true); err != nil {
		t.Fatal(err)
	}
	period := Period{Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)}
	for _, id := range []string{active.ID, archived.ID} {
		if err := f.store.KeepInWork(f.archive, id, period, false); err != nil {
			t.Fatal(err)
		}
	}
	history, err := f.store.History(f.archive, nil, nil, base.Add(4*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range history.Items {
		if slices.ContainsFunc(item.Phases, func(c PhaseChange) bool { return c.Phase == PhaseInWork }) {
			t.Fatalf("preview kept a period: %+v", item)
		}
	}
	for range 2 {
		for _, id := range []string{active.ID, archived.ID} {
			if err := f.store.KeepInWork(f.archive, id, period, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	history, err = f.store.History(f.archive, nil, nil, base.Add(4*time.Hour))
	if err != nil || len(history.Invalid) != 0 {
		t.Fatalf("history %+v %v", history.Invalid, err)
	}
	inWork := period.Start.Format(time.RFC3339Nano)
	for _, item := range history.Items {
		if !slices.ContainsFunc(item.Phases, func(c PhaseChange) bool { return c.Phase == PhaseInWork && c.At == inWork }) {
			t.Fatalf("kept period missing in %s: %+v", item.ID, item.Phases)
		}
	}
	listed, err := f.store.ListMatching(nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	items, _, err := PipelineItems(listed, f.archive, PipelineFacts{}, func() map[string]bool { return nil })
	if err != nil {
		t.Fatal(err)
	}
	pipeline := NewPipeline(items, PipelineFacts{}, 10)
	end := period.End.Format(time.RFC3339)
	if len(pipeline.Items) != 1 || pipeline.Items[0].Since == nil || *pipeline.Items[0].Since != end {
		t.Fatalf("queue since ignores the kept period: %+v", pipeline.Items)
	}
}
