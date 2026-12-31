package backlog

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"testing"
	"time"
)

func testDirections(t *testing.T, store Store) Directions {
	t.Helper()
	return store.Directions(filepath.Join(filepath.Dir(store.dir), "backlog-directions"))
}

func TestDirectionAddStoresOneActiveDirectionWithItsActivationLogged(t *testing.T) {
	directions := testDirections(t, testStore(t).WithCreator(fixtureCreator.Known()))
	added, err := directions.Add(" Fewer manual steps ", "Agents finish work without the owner.\nSecond line.\n", []string{"Deliver without asking", "Install by itself"})
	if err != nil {
		t.Fatal(err)
	}
	want := Direction{ID: "20261104-47530e79", Name: "Fewer manual steps", Description: "Agents finish work without the owner.\nSecond line.\n",
		Examples: []string{"Deliver without asking", "Install by itself"}, Active: true,
		Log: []DirectionChange{{At: "2026-11-04T21:30:00Z", By: &fixtureCreator, Active: true}}}
	if !reflect.DeepEqual(added, want) {
		t.Fatalf("added = %+v, want %+v", added, want)
	}
	raw, err := os.ReadFile(filepath.Join(directions.dir, want.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	const stored = `{
  "id": "20261104-47530e79",
  "name": "Fewer manual steps",
  "description": "Agents finish work without the owner.\nSecond line.\n",
  "examples": [
    "Deliver without asking",
    "Install by itself"
  ],
  "active": true,
  "log": [
    {
      "at": "2026-11-04T21:30:00Z",
      "by": {
        "agent": "fixture-planner",
        "actor": "claude:s1",
        "loop_job": "backlog-round",
        "loop_run": "run1",
        "assignments": [
          "ASSIGNMENT-4"
        ]
      },
      "active": true
    }
  ]
}
`
	if string(raw) != stored {
		t.Fatalf("stored = %s", raw)
	}
	if read, err := directions.Read(want.ID); err != nil || !reflect.DeepEqual(read, want) {
		t.Fatalf("read = %+v, %v", read, err)
	}
}

func TestDirectionWithoutExamplesOrKnownWriterHasAnEmptyListAndNoBy(t *testing.T) {
	directions := testDirections(t, testStore(t))
	added, err := directions.Add("Name", "Text", nil)
	if err != nil || added.Examples == nil || len(added.Examples) != 0 || added.Log[0].By != nil {
		t.Fatalf("added = %+v, %v", added, err)
	}
	read, err := directions.Read(added.ID)
	if err != nil || !reflect.DeepEqual(read, added) {
		t.Fatalf("read = %+v, %v", read, err)
	}
}

func TestDirectionAddRefusesInvalidFieldsAndWritesNothing(t *testing.T) {
	store := testStore(t)
	directions := testDirections(t, store)
	for _, tc := range []struct {
		name, description string
		examples          []string
	}{
		{"", "Text", nil}, {"Two\nlines", "Text", nil}, {"Name", "\xff", nil},
		{"Name", "Text", []string{""}}, {"Name", "Text", []string{"Two\nlines"}},
	} {
		_, err := directions.Add(tc.name, tc.description, tc.examples)
		requireClass(t, err, ClassInvalidArguments)
	}
	if _, err := os.Stat(directions.dir); !os.IsNotExist(err) {
		t.Fatalf("directions directory = %v", err)
	}
}

func TestDirectionEditReplacesOnlyTheGivenFields(t *testing.T) {
	directions := testDirections(t, testStore(t))
	added, err := directions.Add("Name", "Text", []string{"One"})
	if err != nil {
		t.Fatal(err)
	}
	name, description, examples := "New name", "New text", []string{"Two", "Three"}
	edited, err := directions.Edit(added.ID, DirectionEdit{Name: &name})
	if want := (Direction{ID: added.ID, Name: name, Description: "Text", Examples: []string{"One"}, Active: true, Log: added.Log}); err != nil || !reflect.DeepEqual(edited, want) {
		t.Fatalf("edit name = %+v, %v", edited, err)
	}
	edited, err = directions.Edit(added.ID, DirectionEdit{Description: &description, Examples: &examples})
	if want := (Direction{ID: added.ID, Name: name, Description: description, Examples: examples, Active: true, Log: added.Log}); err != nil || !reflect.DeepEqual(edited, want) {
		t.Fatalf("edit description and examples = %+v, %v", edited, err)
	}
	none := []string{}
	if edited, err = directions.Edit(added.ID, DirectionEdit{Examples: &none}); err != nil || len(edited.Examples) != 0 || edited.Examples == nil {
		t.Fatalf("clear examples = %+v, %v", edited, err)
	}
	if read, err := directions.Read(added.ID); err != nil || !reflect.DeepEqual(read, edited) {
		t.Fatalf("read = %+v, %v", read, err)
	}

	path := filepath.Join(directions.dir, added.ID+".json")
	oldTime := time.Unix(123456789, 0)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if _, err := directions.Edit(added.ID, DirectionEdit{Name: &name, Examples: &none}); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatalf("an edit without change rewrote the direction: %v", err)
	}

	blank := " "
	_, err = directions.Edit(added.ID, DirectionEdit{Name: &blank})
	requireClass(t, err, ClassInvalidArguments)
	_, err = directions.Edit(added.ID, DirectionEdit{})
	requireClass(t, err, ClassInvalidArguments)
	_, err = directions.Edit("20261104-00000000", DirectionEdit{Name: &name})
	requireClass(t, err, ClassItemNotFound)
}

func TestDirectionActivationAndDeactivationAreLoggedAndARepeatIsRefused(t *testing.T) {
	store := testStore(t)
	directions := testDirections(t, store)
	added, err := directions.Add("Name", "Text", nil)
	if err != nil {
		t.Fatal(err)
	}
	later := fixedTime.Add(time.Hour)
	store.now = func() time.Time { return later }
	directions = store.WithCreator(fixtureCreator.Known()).Directions(directions.dir)
	_, err = directions.SetActive(added.ID, true)
	requireClass(t, err, ClassInvalidArguments)
	deactivated, err := directions.SetActive(added.ID, false)
	wantLog := append(slices.Clone(added.Log), DirectionChange{At: "2026-11-04T22:30:00Z", By: &fixtureCreator, Active: false})
	if err != nil || deactivated.Active || !reflect.DeepEqual(deactivated.Log, wantLog) {
		t.Fatalf("deactivate = %+v, %v", deactivated, err)
	}
	_, err = directions.SetActive(added.ID, false)
	requireClass(t, err, ClassInvalidArguments)
	activated, err := directions.SetActive(added.ID, true)
	wantLog = append(wantLog, DirectionChange{At: "2026-11-04T22:30:00Z", By: &fixtureCreator, Active: true})
	if err != nil || !activated.Active || !reflect.DeepEqual(activated.Log, wantLog) {
		t.Fatalf("activate = %+v, %v", activated, err)
	}
	_, err = directions.SetActive("20261104-00000000", true)
	requireClass(t, err, ClassItemNotFound)
}

func TestDirectionListGivesEveryDirectionInCreationOrderAndUnreadableFiles(t *testing.T) {
	store := testStore(t, 0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x01)
	directions := testDirections(t, store)
	if list, err := directions.List(); err != nil || list.Items == nil || len(list.Items) != 0 || list.Invalid == nil {
		t.Fatalf("empty list = %+v, %v", list, err)
	}
	first, err := directions.Add("First", "Text", nil)
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return fixedTime.Add(time.Minute) }
	second, err := store.Directions(directions.dir).Add("Second", "Text", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directions.dir, "20261104-0000000f.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	list, err := directions.List()
	if err != nil || !reflect.DeepEqual(list.Items, []Direction{first, second}) || len(list.Invalid) != 1 || list.Invalid[0].File != "20261104-0000000f.json" {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func TestItemDirectionsAcceptOnlyActiveDirectionsAndKeepOneDeactivatedLater(t *testing.T) {
	store := testStore(t, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x03, 0x00, 0x00, 0x00, 0x04)
	directions := testDirections(t, store)
	item, err := store.Add("Title", "Text", fixtureAgent)
	if err != nil || item.Directions == nil || len(item.Directions) != 0 {
		t.Fatalf("new item = %+v, %v", item, err)
	}
	a, err := directions.Add("A", "Text", nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := directions.Add("B", "Text", nil)
	if err != nil {
		t.Fatal(err)
	}
	inactive, err := directions.Add("Inactive", "Text", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := directions.SetActive(inactive.ID, false); err != nil {
		t.Fatal(err)
	}
	set, err := directions.SetItemDirections(item.ID, []string{b.ID, a.ID})
	if err != nil || !slices.Equal(set.Directions, []string{b.ID, a.ID}) {
		t.Fatalf("set = %+v, %v", set, err)
	}
	for _, ids := range [][]string{{inactive.ID}, {"20261104-0000ffff"}, {a.ID, a.ID}, {"not-an-id"}} {
		_, err := directions.SetItemDirections(item.ID, ids)
		requireClass(t, err, ClassInvalidArguments)
	}
	if _, err := directions.SetActive(a.ID, false); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(item.ID)
	if err != nil || !slices.Equal(read.Directions, []string{b.ID, a.ID}) {
		t.Fatalf("after deactivation = %+v, %v", read, err)
	}
	list, err := store.List()
	if err != nil || !slices.Equal(list.Items[0].Directions, []string{b.ID, a.ID}) {
		t.Fatalf("list = %+v, %v", list, err)
	}
	kept, err := directions.SetItemDirections(item.ID, []string{a.ID})
	if err != nil || !slices.Equal(kept.Directions, []string{a.ID}) {
		t.Fatalf("removing the active direction and keeping the deactivated one = %+v, %v", kept, err)
	}
	_, err = directions.SetItemDirections(item.ID, []string{a.ID, inactive.ID})
	requireClass(t, err, ClassInvalidArguments)
	cleared, err := directions.SetItemDirections(item.ID, nil)
	if err != nil || cleared.Directions == nil || len(cleared.Directions) != 0 {
		t.Fatalf("cleared = %+v, %v", cleared, err)
	}
	_, err = directions.SetItemDirections("20261104-0000ffff", []string{b.ID})
	requireClass(t, err, ClassItemNotFound)
}

func TestAnItemStoredWithoutDirectionsReadsWithAnEmptyListAndInvalidOnesAreRefused(t *testing.T) {
	store := testStore(t)
	if err := os.MkdirAll(store.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(id, directions string) {
		t.Helper()
		raw := `{"id":"` + id + `","title":"T","text":"x","created_at":"2026-11-04T21:30:00Z","status":"open","notes":[]` + directions + `}`
		if err := os.WriteFile(filepath.Join(store.dir, id+".json"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("20261104-00000001", "")
	write("20261104-00000002", `,"directions":["bad"]`)
	if item, err := store.Read("20261104-00000001"); err != nil || item.Directions == nil || len(item.Directions) != 0 {
		t.Fatalf("item without directions = %+v, %v", item, err)
	}
	_, err := store.Read("20261104-00000002")
	requireClass(t, err, ClassItemInvalid)
}

func TestADirectionWithoutADescriptionIsAcceptedOnAddAndEdit(t *testing.T) {
	store := testStore(t)
	store.random = rand.Reader
	directions := testDirections(t, store)
	for _, description := range []string{"", " \n"} {
		added, err := directions.Add("Name "+strconv.Quote(description), description, nil)
		if err != nil || added.Description != "" {
			t.Fatalf("add with description %q = %+v, %v", description, added, err)
		}
		if read, err := directions.Read(added.ID); err != nil || read.Description != "" {
			t.Fatalf("show = %+v, %v", read, err)
		}
	}
	described, err := directions.Add("Described", "Text", nil)
	if err != nil {
		t.Fatal(err)
	}
	empty := ""
	if edited, err := directions.Edit(described.ID, DirectionEdit{Description: &empty}); err != nil || edited.Description != "" || edited.Name != "Described" {
		t.Fatalf("edit to no description = %+v, %v", edited, err)
	}
}

func TestDirectionListKeepsTheOrderOfDirectionsAddedInTheSameSecond(t *testing.T) {
	store := testStore(t, 0x00, 0x00, 0x00, 0x09, 0x00, 0x00, 0x00, 0x05, 0x00, 0x00, 0x00, 0x01)
	directions := testDirections(t, store)
	var added []Direction
	for i, name := range []string{"First", "Second", "Third"} {
		store.now = func() time.Time { return fixedTime.Add(time.Duration(i) * time.Millisecond) }
		direction, err := store.Directions(directions.dir).Add(name, "Text", nil)
		if err != nil {
			t.Fatal(err)
		}
		added = append(added, direction)
	}
	if !(added[0].ID > added[1].ID && added[1].ID > added[2].ID) {
		t.Fatalf("IDs %s %s %s should sort against the order they were added", added[0].ID, added[1].ID, added[2].ID)
	}
	list, err := directions.List()
	if err != nil || !reflect.DeepEqual(list.Items, added) {
		t.Fatalf("list = %+v, %v; want %+v", list.Items, err, added)
	}
}
