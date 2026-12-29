package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const materialRun = "abcdefghijklmnopqrstuvwxyz"

func storedRun(t *testing.T, store Store, job, id string, status Status, ended *time.Time) {
	t.Helper()
	run := Run{Kind: RunKind, SchemaVersion: 1, ID: id, Project: "test", Job: job, Status: status,
		StartedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Trigger: "schedule", EndedAt: ended}
	if err := store.writeRun(run); err != nil {
		t.Fatal(err)
	}
}

func TestRecordMaterialListsItOnTheRunInRecordedOrderWithoutRepeats(t *testing.T) {
	store, _ := loopFixture(t)
	storedRun(t, store, "sweep", materialRun, OK, nil)
	item := Material{Effect: Created, Kind: BacklogItemMaterial, Project: "other", ID: "20261228-682a1d02"}
	learning := Material{Effect: Created, Kind: LearningMaterial, Project: "test", Agent: "planner", ID: "lrn-1"}
	changed := Material{Effect: Changed, Kind: BacklogItemMaterial, Project: "other", ID: "20261228-682a1d02"}
	if err := store.RecordMaterial("sweep", materialRun, item, learning); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMaterial("sweep", materialRun, item, changed, learning); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs("sweep", 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Material{item, learning, changed}; len(runs) != 1 || !slices.Equal(runs[0].Material, want) {
		t.Fatalf("material %+v, want %+v", runs[0].Material, want)
	}
}

func TestRecordMaterialFromParallelWritersKeepsEveryItem(t *testing.T) {
	store, _ := loopFixture(t)
	storedRun(t, store, "sweep", materialRun, Running, nil)
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() {
			errs[i] = store.RecordMaterial("sweep", materialRun, Material{Effect: Created, Kind: ObservationMaterial, Project: "test", ID: fmt.Sprintf("obs-%d", i)})
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	run := Run{Job: "sweep", ID: materialRun}
	store.withMaterial(&run)
	if len(run.Material) != len(errs) {
		t.Fatalf("material %+v", run.Material)
	}
}

func TestRecordMaterialRefusesARunThatIsNotStored(t *testing.T) {
	store, _ := loopFixture(t)
	item := Material{Effect: Created, Kind: BacklogItemMaterial, Project: "test", ID: "x"}
	if err := store.RecordMaterial("sweep", materialRun, item); err == nil {
		t.Fatal("recorded material for a run that is not stored")
	}
	if err := store.RecordMaterial("../sweep", materialRun, item); err == nil {
		t.Fatal("recorded material for an invalid job ID")
	}
	if _, err := os.Stat(store.materialDir("sweep", materialRun)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("material directory: %v", err)
	}
}

func TestRunWithoutMaterialShowsAnEmptyListAndStoresNone(t *testing.T) {
	store, _ := loopFixture(t)
	storedRun(t, store, "sweep", materialRun, OK, nil)
	if err := store.RecordMaterial("sweep", materialRun, Material{Effect: Read, Kind: BacklogItemMaterial, Project: "test", ID: "x"}); err != nil {
		t.Fatal(err)
	}
	storedRun(t, store, "sweep", "bcdefghijklmnopqrstuvwxyza", OK, nil)
	runs, err := store.Runs("sweep", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range runs {
		if run.ID != materialRun {
			body, _ := json.Marshal(run)
			if !strings.Contains(string(body), `"material":[]`) {
				t.Fatalf("run without material: %s", body)
			}
		}
		if err := store.writeRun(run); err != nil {
			t.Fatal(err)
		}
		stored, err := os.ReadFile(filepath.Join(store.root, "runs", "sweep", run.ID+".json"))
		if err != nil || strings.Contains(string(stored), "material") {
			t.Fatalf("stored run %s: %s, %v", run.ID, stored, err)
		}
	}
}

func TestRemoveEndedBeforeRemovesTheMaterialOfTheRun(t *testing.T) {
	store, _ := loopFixture(t)
	ended := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	storedRun(t, store, "sweep", materialRun, Failed, &ended)
	storedRun(t, store, "sweep", "bcdefghijklmnopqrstuvwxyza", OK, &ended)
	newest := ended.Add(time.Hour)
	run := Run{Kind: RunKind, SchemaVersion: 1, ID: "cdefghijklmnopqrstuvwxyzab", Project: "test", Job: "sweep", Status: Skipped,
		StartedAt: newest, Trigger: "schedule", EndedAt: &newest}
	if err := store.writeRun(run); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMaterial("sweep", materialRun, Material{Effect: Created, Kind: BacklogItemMaterial, Project: "test", ID: "x"}); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.RemoveEndedBefore(newest.Add(time.Hour), false, nil); err != nil || removed != 1 {
		t.Fatalf("dry run removed %d, %v", removed, err)
	}
	if _, err := os.Stat(store.materialDir("sweep", materialRun)); err != nil {
		t.Fatalf("dry run removed material: %v", err)
	}
	if removed, err := store.RemoveEndedBefore(newest.Add(time.Hour), true, nil); err != nil || removed != 1 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	if _, err := os.Stat(store.materialDir("sweep", materialRun)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("material after clean: %v", err)
	}
}

func TestAnInvalidMaterialFileIsSkippedAndReportedWithoutBlockingTheJob(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	installFake(t, t.TempDir(), "claude")
	t.Setenv("PLY_TEST_AGENT_REPLY", receipt)
	ended := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	storedRun(t, store, job.ID, materialRun, Failed, &ended)
	item := Material{Effect: Created, Kind: BacklogItemMaterial, Project: "test", ID: "x"}
	if err := store.RecordMaterial(job.ID, materialRun, item); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.materialDir(job.ID, materialRun), "000002.json"), []byte(`{"effect":`), 0o600); err != nil {
		t.Fatal(err)
	}
	other := Material{Effect: Changed, Kind: BacklogItemMaterial, Project: "test", ID: "y"}
	if err := store.RecordMaterial(job.ID, materialRun, other); err != nil {
		t.Fatalf("recording beside an invalid file: %v", err)
	}
	runs, err := store.Runs(job.ID, 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	failure := runs[0].MaterialError
	if !slices.Equal(runs[0].Material, []Material{item, other}) || failure == nil || failure.Code != "material_failed" || !strings.Contains(failure.Description, "000002.json") {
		t.Fatalf("material %+v, error %+v", runs[0].Material, failure)
	}
	if run, err := store.Run(context.Background(), job.ID, "manual"); err != nil || run.Status != OK {
		t.Fatalf("next run = %+v, %v", run, err)
	}
	if removed, err := store.RemoveEndedBefore(time.Now(), true, nil); err != nil || removed != 1 {
		t.Fatalf("clean removed %d, %v", removed, err)
	}
	if _, err := os.Stat(store.materialDir(job.ID, materialRun)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("material after clean: %v", err)
	}
}

func TestTheTakerOfAWakeRunIsRecordedAndReadBack(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Add(Job{ID: "round", Type: WakeJob, Owner: "planner", Enabled: true, Schedule: "0 * * * *"}); err != nil {
		t.Fatal(err)
	}
	storedRun(t, store, "round", materialRun, OK, nil)
	storedRun(t, store, job.ID, materialRun, Failed, nil)
	first := Taker{Actor: "claude:s", Project: "p", Assignment: "ASSIGNMENT-53", TakenAt: time.Date(2026, 12, 28, 5, 0, 0, 1, time.UTC)}
	if recorded, err := store.RecordTaker("round", materialRun, first); err != nil || !recorded {
		t.Fatalf("record = %v, %v", recorded, err)
	}
	again := first
	again.TakenAt = first.TakenAt.Add(time.Nanosecond)
	if _, err := store.RecordTaker("round", materialRun, again); err != nil {
		t.Fatal(err)
	}
	if got, found, err := store.Taker("round", materialRun, "claude:s", "p", "ASSIGNMENT-53"); err != nil || !found || got != again {
		t.Fatalf("taker = %+v, %v, %v", got, found, err)
	}
	for _, other := range [][3]string{{"claude:other", "p", "ASSIGNMENT-53"}, {"claude:s", "q", "ASSIGNMENT-53"}, {"claude:s", "p", "ASSIGNMENT-52"}} {
		if _, found, err := store.Taker("round", materialRun, other[0], other[1], other[2]); err != nil || found {
			t.Fatalf("%v found %v, %v", other, found, err)
		}
	}
	if recorded, err := store.RecordTaker(job.ID, materialRun, first); err != nil || recorded {
		t.Fatalf("a run of a job that is not a wake job was bound: %v, %v", recorded, err)
	}
	if _, err := store.RecordTaker("round", "bcdefghijklmnopqrstuvwxyza", first); err == nil {
		t.Fatal("bound a run that is not stored")
	}
	if _, err := os.Stat(store.takerDir(job.ID, materialRun)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("taker directory of a model job: %v", err)
	}
}

func TestRemoveEndedBeforeRemovesTheTakersOfTheRun(t *testing.T) {
	store, _ := loopFixture(t)
	if _, err := store.Add(Job{ID: "round", Type: WakeJob, Owner: "planner", Enabled: true, Schedule: "0 * * * *"}); err != nil {
		t.Fatal(err)
	}
	ended := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	storedRun(t, store, "round", materialRun, Skipped, &ended)
	storedRun(t, store, "round", "bcdefghijklmnopqrstuvwxyza", OK, &ended)
	if _, err := store.RecordTaker("round", materialRun, Taker{Actor: "claude:s", Project: "p", Assignment: "ASSIGNMENT-1", TakenAt: ended}); err != nil {
		t.Fatal(err)
	}
	newest := ended.Add(time.Hour)
	run := Run{Kind: RunKind, SchemaVersion: 1, ID: "cdefghijklmnopqrstuvwxyzab", Project: "test", Job: "round", Status: Skipped, StartedAt: newest, Trigger: "schedule", EndedAt: &newest}
	if err := store.writeRun(run); err != nil {
		t.Fatal(err)
	}
	if removed, err := store.RemoveEndedBefore(newest.Add(time.Hour), true, nil); err != nil || removed != 1 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	if _, err := os.Stat(store.takerDir("round", materialRun)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("takers after clean: %v", err)
	}
}

func TestMaterialThatCannotBeOpenedIsAnEmptyListWithTheError(t *testing.T) {
	store, _ := loopFixture(t)
	storedRun(t, store, "sweep", materialRun, OK, nil)
	if err := os.WriteFile(store.materialDir("sweep", materialRun), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs("sweep", 10)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs = %+v, %v", runs, err)
	}
	body, err := json.Marshal(runs[0])
	if err != nil {
		t.Fatal(err)
	}
	if failure := runs[0].MaterialError; !strings.Contains(string(body), `"material":[]`) || failure == nil || failure.Code != "material_failed" {
		t.Fatalf("run: %s", body)
	}
}
