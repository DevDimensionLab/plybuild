package backlog

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/origin"
)

var fixtureCreator = origin.Origin{Agent: "fixture-planner", Actor: "claude:s1", LoopJob: "backlog-round", LoopRun: "run1", Assignments: []string{"ASSIGNMENT-4"}}

func TestCreatedByIsStoredByAddAndKeptByNoteStatusAndArchive(t *testing.T) {
	f := newArchiveFixture(t)
	store := f.store.WithCreator(fixtureCreator.Known())
	item, err := store.Add("Tittel", "Tekst\n", fixtureAgent)
	if err != nil || !reflect.DeepEqual(item.CreatedBy, &fixtureCreator) {
		t.Fatalf("add: %+v %v", item.CreatedBy, err)
	}
	raw, err := os.ReadFile(filepath.Join(f.store.dir, item.ID+fileSuffix))
	if err != nil || !strings.Contains(string(raw), `"created_by"`) {
		t.Fatalf("stored item: %s %v", raw, err)
	}
	// Later writes go through a store without a creator, as note and status do.
	if _, err := f.store.AddNoteAs(item.ID, "Notat\n", "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetStatus(item.ID, StatusDone); err != nil {
		t.Fatal(err)
	}
	read, err := f.store.Read(item.ID)
	if err != nil || !reflect.DeepEqual(read.CreatedBy, &fixtureCreator) {
		t.Fatalf("after note and status: %+v %v", read.CreatedBy, err)
	}
	list, err := f.store.List()
	if err != nil || len(list.Items) != 1 || !reflect.DeepEqual(list.Items[0].CreatedBy, &fixtureCreator) {
		t.Fatalf("list: %+v %v", list, err)
	}
	archived, err := f.store.Archive(item.ID, f.archive, "g", true)
	if err != nil || !reflect.DeepEqual(archived.CreatedBy, &fixtureCreator) {
		t.Fatalf("archive: %+v %v", archived.CreatedBy, err)
	}
	group, err := f.archive.ReadGroup("g")
	if err != nil || !reflect.DeepEqual(group.Items[0].CreatedBy, &fixtureCreator) || !reflect.DeepEqual(group.Items[0].historySummary().CreatedBy, &fixtureCreator) {
		t.Fatalf("group: %+v %v", group, err)
	}
}

func TestAnItemWithoutAKnownCreatorHasNoCreatedBy(t *testing.T) {
	store := testStore(t).WithCreator(origin.Origin{}.Known())
	item, err := store.Add("Tittel", "Tekst\n", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(item)
	if item.CreatedBy != nil || strings.Contains(string(raw), "created_by") {
		t.Fatalf("item: %s", raw)
	}
}

func TestAFileItemStoresItsCreator(t *testing.T) {
	store := testStore(t).WithCreator(fixtureCreator.Known())
	source := filepath.Join(t.TempDir(), "spec.md")
	if err := os.WriteFile(source, []byte("spec\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	item, err := store.AddFile("Spec", source, fixtureAgent)
	if err != nil || !reflect.DeepEqual(item.CreatedBy, &fixtureCreator) {
		t.Fatalf("add file: %+v %v", item.CreatedBy, err)
	}
}
