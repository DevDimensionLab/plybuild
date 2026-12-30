package workmeasure

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

const itemX, itemY = "20261230-0000000a", "20261230-0000000b"

var developing = map[string]backlog.PipelinePhase{itemX: backlog.PipelineDevelopment}

type storeWorld struct {
	t   *testing.T
	dir string
}

func newStoreWorld(t *testing.T) storeWorld {
	return storeWorld{t: t, dir: filepath.Join(t.TempDir(), "measurements")}
}

func (w storeWorld) record(seconds int, items map[string]backlog.PipelinePhase) {
	w.t.Helper()
	o := Observation{At: at(seconds)}
	for id, phase := range items {
		o.Items = append(o.Items, ItemObservation{ID: id, Phase: phase})
	}
	if err := Open(w.dir).Record(o); err != nil {
		w.t.Fatalf("record at %d: %v", seconds, err)
	}
}

func (w storeWorld) rounds(from, to int) {
	w.t.Helper()
	for seconds := from; seconds <= to; seconds += 30 {
		w.record(seconds, developing)
	}
}

func (w storeWorld) read() map[string]ItemMeasurement {
	w.t.Helper()
	got, err := Open(w.dir).Read()
	if err != nil {
		w.t.Fatal(err)
	}
	return got
}

func TestRoundsAcrossRestartAndMidnightKeepTheRunsOfEachItem(t *testing.T) {
	w := newStoreWorld(t)
	w.rounds(-60, 0)
	review := map[string]backlog.PipelinePhase{itemX: backlog.PipelineReview, itemY: backlog.PipelineTest}
	for seconds := 30; seconds <= 330; seconds += 30 {
		w.record(seconds, review)
		w.record(seconds, review)
	}
	w.record(360, developing)
	w.record(390, nil)

	got := w.read()
	wantRuns := []PhaseRun{run(backlog.PipelineDevelopment, -60, 30), run(backlog.PipelineReview, 30, 360), run(backlog.PipelineDevelopment, 360, 360)}
	if !reflect.DeepEqual(got[itemX].Runs, wantRuns) {
		t.Fatalf("runs:\n got %v\nwant %v", got[itemX].Runs, wantRuns)
	}
	if want := []PhaseRun{run(backlog.PipelineTest, 30, 330)}; !reflect.DeepEqual(got[itemY].Runs, want) {
		t.Fatalf("runs of the other item: %v, want %v", got[itemY].Runs, want)
	}
}

func TestRoundsWithoutItemsInWorkMakeNoStore(t *testing.T) {
	w := newStoreWorld(t)
	w.record(0, nil)
	if err := Open(w.dir).RecordFailedRound(at(30)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(w.dir); !os.IsNotExist(err) || len(w.read()) != 0 {
		t.Fatalf("rounds with nothing to keep made the store: %v", err)
	}
	w.rounds(60, 60)
	if got := w.read()[itemX].Runs; !reflect.DeepEqual(got, []PhaseRun{run(backlog.PipelineDevelopment, 60, 60)}) {
		t.Fatalf("the first item in work: %v", got)
	}
}

func TestAFailedRoundSeparatesTheRunsOfTheItemsInWork(t *testing.T) {
	w := newStoreWorld(t)
	w.rounds(0, 30)
	store := Open(w.dir)
	for _, seconds := range []int{60, 60, 45} {
		if err := store.RecordFailedRound(at(seconds)); err != nil {
			t.Fatal(err)
		}
	}
	failed := at(60).UTC()
	first := run(backlog.PipelineDevelopment, 0, 30)
	first.FailedRoundAfter = &failed
	if got := w.read()[itemX].Runs; !reflect.DeepEqual(got, []PhaseRun{first}) {
		t.Fatalf("after the failed round: %+v", got)
	}
	w.rounds(90, 120)
	second := run(backlog.PipelineDevelopment, 90, 120)
	second.FailedRoundBefore = &failed
	if got := w.read()[itemX].Runs; !reflect.DeepEqual(got, []PhaseRun{first, second}) {
		t.Fatalf("after the next rounds: %+v", got)
	}
}

func TestAnItemWithAnInvalidIDFailsTheRoundAndKeepsTheOthers(t *testing.T) {
	w := newStoreWorld(t)
	err := Open(w.dir).Record(Observation{At: at(0), Items: []ItemObservation{{ID: "../escape", Phase: backlog.PipelineDevelopment}, {ID: itemX, Phase: backlog.PipelineDevelopment}}})
	if err == nil {
		t.Fatal("an invalid item ID gave no error")
	}
	if got := w.read(); len(got) != 1 || !reflect.DeepEqual(got[itemX].Runs, []PhaseRun{run(backlog.PipelineDevelopment, 0, 0)}) {
		t.Fatalf("the store: %+v", got)
	}
}

func TestAnItemWhoseMeasurementCouldNotBeStoredKeepsTheGapAfterARestart(t *testing.T) {
	both := map[string]backlog.PipelinePhase{itemX: backlog.PipelineDevelopment, itemY: backlog.PipelineReview}
	for _, observedAgain := range []bool{true, false} {
		w := newStoreWorld(t)
		w.record(30, both)
		w.record(60, both)
		path := filepath.Join(w.dir, "items", itemX+".json")
		stored, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		o := Observation{At: at(90), Items: []ItemObservation{{ID: itemX, Phase: backlog.PipelineDevelopment}, {ID: itemY, Phase: backlog.PipelineReview}}}
		if err := Open(w.dir).Record(o); err == nil {
			t.Fatal("a measurement that could not be read gave no error")
		}
		if err := os.WriteFile(path, stored, 0o600); err != nil {
			t.Fatal(err)
		}
		if observedAgain {
			w.record(120, both)
		} else {
			w.record(120, map[string]backlog.PipelinePhase{itemY: backlog.PipelineReview})
		}
		failed := at(90).UTC()
		first := run(backlog.PipelineDevelopment, 30, 60)
		first.FailedRoundAfter = &failed
		want := []PhaseRun{first}
		if observedAgain {
			second := run(backlog.PipelineDevelopment, 120, 120)
			second.FailedRoundBefore = &failed
			want = append(want, second)
		}
		got := w.read()
		if !reflect.DeepEqual(got[itemX].Runs, want) {
			t.Fatalf("observed again %v: runs of the item\n got %+v\nwant %+v", observedAgain, got[itemX].Runs, want)
		}
		if want := []PhaseRun{run(backlog.PipelineReview, 30, 120)}; !reflect.DeepEqual(got[itemY].Runs, want) {
			t.Fatalf("observed again %v: runs of the item stored in the same round: %+v", observedAgain, got[itemY].Runs)
		}
	}
}

func TestARoundThatCouldNotBeKeptAtAllCountsLikeARoundThatDidNotRun(t *testing.T) {
	w := newStoreWorld(t)
	w.rounds(30, 60)
	items := filepath.Join(w.dir, "items")
	for _, dir := range []string{items, w.dir} {
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	err := Open(w.dir).Record(Observation{At: at(90), Items: []ItemObservation{{ID: itemX, Phase: backlog.PipelineDevelopment}}})
	if chmodErr := errors.Join(os.Chmod(w.dir, 0o700), os.Chmod(items, 0o700)); err == nil || chmodErr != nil {
		t.Fatalf("a round in a store that cannot be written: %v, %v", err, chmodErr)
	}
	w.rounds(120, 120)
	if got, want := w.read()[itemX].Runs, []PhaseRun{run(backlog.PipelineDevelopment, 30, 120)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("runs %+v, want %+v", got, want)
	}
}

func TestAnItemWhoseMeasurementFailsTwiceKeepsTheWholeGap(t *testing.T) {
	both := map[string]backlog.PipelinePhase{itemX: backlog.PipelineDevelopment, itemY: backlog.PipelineDevelopment}
	w := newStoreWorld(t)
	w.record(30, both)
	w.record(60, both)
	path := filepath.Join(w.dir, "items", itemX+".json")
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, second := range []int{90, 120} {
		o := Observation{At: at(second), Items: []ItemObservation{{ID: itemX, Phase: backlog.PipelineDevelopment}, {ID: itemY, Phase: backlog.PipelineDevelopment}}}
		if err := Open(w.dir).Record(o); err == nil {
			t.Fatalf("a measurement that could not be read at %d gave no error", second)
		}
	}
	if err := os.WriteFile(path, stored, 0o600); err != nil {
		t.Fatal(err)
	}
	w.record(150, both)
	w.record(180, both)
	phases := changes(10, backlog.PhaseInWork, 180, backlog.PhaseDone)
	got := w.read()
	for id, want := range map[string]Work{itemX: {InWorkSeconds: 170, DevelopmentSeconds: 80, UndividedSeconds: 90}, itemY: {InWorkSeconds: 170, DevelopmentSeconds: 170}} {
		if work, _ := SplitWork(phases, got[id].Runs, at(9000)); *work != want {
			t.Errorf("%s: work %+v, want %+v (runs %+v)", id, *work, want, got[id].Runs)
		}
	}
}
