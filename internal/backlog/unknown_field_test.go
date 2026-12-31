package backlog

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func withStoredField(t *testing.T, store Store, id, field string) []byte {
	t.Helper()
	path := store.path(id)
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(contents, []byte(`"id": `), []byte(field+`, "id": `), 1)
	if bytes.Equal(changed, contents) {
		t.Fatal("field not added")
	}
	if err := os.WriteFile(path, changed, 0o644); err != nil {
		t.Fatal(err)
	}
	return changed
}

func TestAWriteRefusesAnItemWithAFieldThisPlyDoesNotKnow(t *testing.T) {
	for _, field := range []string{`"queue_rank_v2": "a"`, `"created_by": {"owner": true, "machine": "m2"}`} {
		t.Run(field, func(t *testing.T) {
			store := testStore(t)
			item, err := store.Add("Tittel", "Tekst\n", fixtureAgent)
			if err != nil {
				t.Fatal(err)
			}
			stored := withStoredField(t, store, item.ID, field)
			if _, err := store.Read(item.ID); err != nil {
				t.Fatalf("read of the newer item: %v", err)
			}
			_, err = store.AddNote(item.ID, "notat\n")
			requireClass(t, err, ClassItemUnknownField)
			if !strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), item.ID) {
				t.Fatalf("error = %v, want the item and the field", err)
			}
			if contents, err := os.ReadFile(store.path(item.ID)); err != nil || !bytes.Equal(contents, stored) {
				t.Fatalf("item file changed: %v\n%s", err, contents)
			}
		})
	}
}

func TestArchiveRefusesAnItemWithAFieldThisPlyDoesNotKnow(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	stored := withStoredField(t, f.store, item.ID, `"future": 1`)
	_, err := f.store.Archive(item.ID, f.archive, "g", true)
	requireClass(t, err, ClassItemUnknownField)
	if contents, err := os.ReadFile(f.store.path(item.ID)); err != nil || !bytes.Equal(contents, stored) {
		t.Fatalf("item file changed: %v\n%s", err, contents)
	}
}
