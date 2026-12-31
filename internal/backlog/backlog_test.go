package backlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

var fixedTime = time.Date(2026, 11, 4, 21, 30, 0, 0, time.UTC)

const fixtureAgent = "fixture-planner"

const schedulerTitle = "Scheduler: kjør nattlig opprydding"

func testStore(t *testing.T, random ...byte) Store {
	t.Helper()
	store := Open(filepath.Join(t.TempDir(), "backlog"))
	store.now = func() time.Time { return fixedTime }
	if len(random) == 0 {
		random = []byte{0x47, 0x53, 0x0e, 0x79}
	}
	store.random = bytes.NewReader(random)
	return store
}

func requireClass(t *testing.T, err error, class string) {
	t.Helper()
	var backlogError *Error
	if !errors.As(err, &backlogError) || backlogError.Class != class {
		t.Fatalf("error = %v, want class %s", err, class)
	}
}

func backlogFiles(t *testing.T, store Store) map[string]string {
	t.Helper()
	files := map[string]string{}
	entries, err := os.ReadDir(store.dir)
	if errors.Is(err, os.ErrNotExist) {
		return files
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		contents, err := os.ReadFile(filepath.Join(store.dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(contents)
	}
	return files
}

func TestListWithoutBacklogIsEmptyAndCreatesNothing(t *testing.T) {
	store := testStore(t)
	result, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(result)
	if err != nil || string(encoded) != `{"items":[],"invalid":[]}` {
		t.Fatalf("list = %s, %v", encoded, err)
	}
	if _, err := os.Stat(store.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backlog directory stat = %v", err)
	}
}

func TestAddPreservesTextAndWritesIndentedItemFile(t *testing.T) {
	store := testStore(t)
	text := "  a\n\n## b\n---\n"
	item, err := store.Add("  "+schedulerTitle+"  ", text, fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	if item.ID != "20261104-47530e79" || item.Title != schedulerTitle || item.Text != text {
		t.Fatalf("item = %+v", item)
	}
	contents, err := os.ReadFile(filepath.Join(store.dir, "20261104-47530e79.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n" +
		"  \"id\": \"20261104-47530e79\",\n" +
		"  \"title\": \"Scheduler: kjør nattlig opprydding\",\n" +
		"  \"text\": \"  a\\n\\n## b\\n---\\n\",\n" +
		"  \"created_at\": \"2026-11-04T21:30:00Z\",\n" +
		"  \"status\": \"open\",\n" +
		"  \"notes\": [],\n" +
		"  \"agent\": \"" + fixtureAgent + "\"\n" +
		"}\n"
	if string(contents) != want {
		t.Fatalf("file =\n%s\nwant\n%s", contents, want)
	}
	read, err := store.Read(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	readJSON, _ := json.Marshal(read)
	addJSON, _ := json.Marshal(item)
	if !bytes.Equal(readJSON, addJSON) {
		t.Fatalf("read = %s, add = %s", readJSON, addJSON)
	}
}

func TestAddDoesNotEscapeHTMLCharacters(t *testing.T) {
	store := testStore(t)
	item, err := store.Add("a <b> & c", "x <y> & z\n", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filepath.Join(store.dir, item.ID+".json"))
	if err != nil || !strings.Contains(string(contents), `"text": "x <y> & z\n"`) {
		t.Fatalf("file = %s, %v", contents, err)
	}
}

func TestNotesAppendInOrderAndKeepExistingFields(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text\n", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return fixedTime.Add(time.Hour) }
	if _, err := store.AddNote(item.ID, "first\n"); err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return fixedTime.Add(2*time.Hour + 500*time.Millisecond) }
	noted, err := store.AddNote(item.ID, "  second")
	if err != nil {
		t.Fatal(err)
	}
	want := []Note{{At: "2026-11-04T22:30:00Z", Text: "first\n"}, {At: "2026-11-04T23:30:00Z", Text: "  second"}}
	if noted.Text != "text\n" || noted.CreatedAt != "2026-11-04T21:30:00Z" || fmt.Sprint(noted.Notes) != fmt.Sprint(want) {
		t.Fatalf("item = %+v", noted)
	}
	read, err := store.Read(item.ID)
	if err != nil || fmt.Sprint(read) != fmt.Sprint(noted) {
		t.Fatalf("read = %+v, %v", read, err)
	}
	result, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	wantSummary := Summary{ID: item.ID, Title: schedulerTitle, CreatedAt: "2026-11-04T21:30:00Z", UpdatedAt: "2026-11-04T23:30:00Z", NoteCount: 2, Status: StatusOpen, Phase: PhaseNew,
		NoteTimes: []NoteTime{{At: "2026-11-04T22:30:00Z"}, {At: "2026-11-04T23:30:00Z"}}, Agent: fixtureAgent, Directions: []string{}}
	if len(result.Items) != 1 || !reflect.DeepEqual(result.Items[0], wantSummary) {
		t.Fatalf("list = %+v", result)
	}
}

func TestParallelNotesAreNotLost(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	const writers = 20
	var group sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			_, err := store.AddNote(item.ID, fmt.Sprintf("note %d", i))
			errs <- err
		}(i)
	}
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	read, err := store.Read(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, note := range read.Notes {
		seen[note.Text] = true
	}
	if len(read.Notes) != writers || len(seen) != writers {
		t.Fatalf("notes = %d, distinct = %d", len(read.Notes), len(seen))
	}
}

func TestListSortsByCreatedAtDescendingThenID(t *testing.T) {
	store := testStore(t, 0xbb, 0xbb, 0xbb, 0xbb, 0xaa, 0xaa, 0xaa, 0xaa, 0xcc, 0xcc, 0xcc, 0xcc)
	for i := 0; i < 2; i++ {
		if _, err := store.Add(fmt.Sprintf("same %d", i), "x", fixtureAgent); err != nil {
			t.Fatal(err)
		}
	}
	store.now = func() time.Time { return fixedTime.Add(time.Second) }
	if _, err := store.Add("newest", "x", fixtureAgent); err != nil {
		t.Fatal(err)
	}
	result, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range result.Items {
		ids = append(ids, item.ID)
	}
	if strings.Join(ids, ",") != "20261104-cccccccc,20261104-aaaaaaaa,20261104-bbbbbbbb" {
		t.Fatalf("ids = %v", ids)
	}
}

func TestInvalidFileIsIsolated(t *testing.T) {
	store := testStore(t)
	valid, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	directory := store.dir
	writes := map[string]string{
		"20261103-0badf00d.json": "{\"id\": ",
		"20261103-00000001.json": `{"id":"20261103-00000002","title":"t","text":"x"}`,
		"20261103-00000003.json": `{"id":"20261103-00000003","title":"t"}`,
		"notes.txt":              "ignored",
		".atomicfile-1.tmp":      "ignored",
	}
	for name, contents := range writes {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	result, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || result.Items[0].ID != valid.ID {
		t.Fatalf("items = %+v", result.Items)
	}
	want := []InvalidFile{
		{File: "20261103-00000001.json", Error: "id does not match file name"},
		{File: "20261103-00000003.json", Error: "missing text"},
		{File: "20261103-0badf00d.json", Error: "invalid JSON at offset 7"},
	}
	if fmt.Sprint(result.Invalid) != fmt.Sprint(want) {
		t.Fatalf("invalid = %+v", result.Invalid)
	}
	for _, id := range []string{"20261103-0badf00d", "20261103-00000001", "20261103-00000003"} {
		_, err := store.Read(id)
		requireClass(t, err, ClassItemInvalid)
		before := backlogFiles(t, store)
		_, err = store.AddNote(id, "note")
		requireClass(t, err, ClassItemInvalid)
		if fmt.Sprint(backlogFiles(t, store)) != fmt.Sprint(before) {
			t.Fatalf("note on invalid %s changed files", id)
		}
	}
}

func TestRejectedInputsChangeNoFiles(t *testing.T) {
	store := testStore(t, 0x01, 0x01, 0x01, 0x01, 0x02, 0x02, 0x02, 0x02)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	before := backlogFiles(t, store)
	tooLarge := strings.Repeat("a", 64*1024+1)
	cases := []struct {
		name  string
		class string
		run   func() error
	}{
		{"empty text", ClassInvalidArguments, func() error { _, err := store.Add("t", "", fixtureAgent); return err }},
		{"blank text", ClassInvalidArguments, func() error { _, err := store.Add("t", " \n\t ", fixtureAgent); return err }},
		{"large text", ClassInvalidArguments, func() error { _, err := store.Add("t", tooLarge, fixtureAgent); return err }},
		{"invalid utf8", ClassInvalidArguments, func() error { _, err := store.Add("t", "a\xff", fixtureAgent); return err }},
		{"multiline title", ClassInvalidArguments, func() error { _, err := store.Add("a\nb", "x", fixtureAgent); return err }},
		{"carriage return title", ClassInvalidArguments, func() error { _, err := store.Add("a\rb", "x", fixtureAgent); return err }},
		{"blank title", ClassInvalidArguments, func() error { _, err := store.Add("  ", "x", fixtureAgent); return err }},
		{"long title", ClassInvalidArguments, func() error { _, err := store.Add(strings.Repeat("æ", 201), "x", fixtureAgent); return err }},
		{"blank note", ClassInvalidArguments, func() error { _, err := store.AddNote(item.ID, "  "); return err }},
		{"large note", ClassInvalidArguments, func() error { _, err := store.AddNote(item.ID, tooLarge); return err }},
		{"invalid utf8 note", ClassInvalidArguments, func() error { _, err := store.AddNote(item.ID, "\xff"); return err }},
		{"bad id show", ClassInvalidArguments, func() error { _, err := store.Read("../x"); return err }},
		{"bad id note", ClassInvalidArguments, func() error { _, err := store.AddNote("20261104-ABCDEF12", "x"); return err }},
		{"unknown show", ClassItemNotFound, func() error { _, err := store.Read("20261104-00000000"); return err }},
		{"unknown note", ClassItemNotFound, func() error { _, err := store.AddNote("20261104-00000000", "x"); return err }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.run()
			requireClass(t, err, c.class)
			if strings.Contains(err.Error(), store.dir) || strings.Contains(err.Error(), "aaaa") {
				t.Fatalf("error leaks path or text: %v", err)
			}
			if fmt.Sprint(backlogFiles(t, store)) != fmt.Sprint(before) {
				t.Fatal("files changed")
			}
		})
	}
	if _, err := store.Add(strings.Repeat("æ", 200), strings.Repeat("a", 64*1024), fixtureAgent); err != nil {
		t.Fatalf("limits are inclusive: %v", err)
	}
}

func TestNoteWithoutBacklogIsNotFoundAndCreatesNothing(t *testing.T) {
	store := testStore(t)
	_, err := store.AddNote("20261104-00000000", "x")
	requireClass(t, err, ClassItemNotFound)
	if _, err := os.Stat(store.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backlog directory stat = %v", err)
	}
}

func TestDirectoryMustBeAbsolute(t *testing.T) {
	store := Open("relative/backlog")
	_, err := store.List()
	requireClass(t, err, ClassInvalidArguments)
	_, err = store.Read(statusItemID)
	requireClass(t, err, ClassInvalidArguments)
	_, err = store.Add("t", "x", fixtureAgent)
	requireClass(t, err, ClassInvalidArguments)
	_, err = store.AddNote(statusItemID, "x")
	requireClass(t, err, ClassInvalidArguments)
	_, err = store.SetStatus(statusItemID, StatusDone)
	requireClass(t, err, ClassInvalidArguments)
	if strings.Contains(err.Error(), "relative") {
		t.Fatalf("error leaks directory: %v", err)
	}
}

func TestDirectoryThatIsAFileIsAnIOError(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	store := Open(file)
	_, err := store.List()
	requireClass(t, err, ClassIOError)
	_, err = store.Add("t", "x", fixtureAgent)
	requireClass(t, err, ClassIOError)
	if strings.Contains(err.Error(), file) {
		t.Fatalf("error leaks directory: %v", err)
	}
}

func TestOpenUsesGivenDirectoryWithoutAddingAName(t *testing.T) {
	root := t.TempDir()
	store := Open(filepath.Join(root, "workflow", "backlog"))
	store.now = func() time.Time { return fixedTime }
	store.random = bytes.NewReader([]byte{0x47, 0x53, 0x0e, 0x79})
	if result, err := store.List(); err != nil || len(result.Items) != 0 {
		t.Fatalf("list = %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(root, "workflow")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("list created a directory: %v", err)
	}
	item, err := store.Add("t", "x", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "workflow", "backlog", item.ID+".json")); err != nil {
		t.Fatalf("item file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "workflow", "backlog", "backlog")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested backlog directory: %v", err)
	}
}

func TestAddRetriesExistingIDAtMostFiveTimes(t *testing.T) {
	store := testStore(t, 0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x22, 0x22)
	if err := os.MkdirAll(store.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.dir, "20261104-11111111.json"), []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	item, err := store.Add("t", "x", fixtureAgent)
	if err != nil || item.ID != "20261104-22222222" {
		t.Fatalf("item = %+v, %v", item, err)
	}
	if files := backlogFiles(t, store); files["20261104-11111111.json"] != "keep" {
		t.Fatalf("existing file changed: %q", files["20261104-11111111.json"])
	}

	exhausted := testStore(t, bytes.Repeat([]byte{0x33}, 4*7)...)
	if _, err := exhausted.Add("t", "x", fixtureAgent); err != nil {
		t.Fatal(err)
	}
	_, err = exhausted.Add("t", "x", fixtureAgent)
	requireClass(t, err, ClassIOError)
	if remaining := exhausted.random.(*bytes.Reader).Len(); remaining != 4 {
		t.Fatalf("attempts used = %d, want 5", 6-remaining/4)
	}
}

func TestPackageDependsOnlyOnAllowedPackages(t *testing.T) {
	output, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, dependency := range strings.Fields(string(output)) {
		if dependency != "github.com/devdimensionlab/plybuild/internal/backlog" &&
			dependency != "github.com/devdimensionlab/plybuild/internal/atomicfile" &&
			dependency != "github.com/devdimensionlab/plybuild/internal/origin" &&
			!strings.HasPrefix(dependency, "golang.org/x/sys/") {
			t.Fatalf("unexpected dependency %s", dependency)
		}
	}
}

const statusItemID = "20261104-47530e79"

func writeItemFile(t *testing.T, store Store, id, contents string) string {
	t.Helper()
	path := filepath.Join(store.dir, id+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func readOnlyBacklog(t *testing.T, store Store) {
	t.Helper()
	directory := store.dir
	if err := os.Chmod(directory, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(directory, 0o755) })
}

func requireFileUnchanged(t *testing.T, path, contents string, modified time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != contents || !info.ModTime().Equal(modified) {
		t.Fatalf("file changed: %q, mtime %v want %v, %v", after, info.ModTime(), modified, err)
	}
}

func ageFile(t *testing.T, path string) time.Time {
	t.Helper()
	old := fixedTime.Add(-24 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	return old
}

func statusItemFile(status string) string {
	return "{\n  \"id\": \"" + statusItemID + "\",\n  \"title\": \"t\",\n  \"text\": \"x\",\n  \"created_at\": \"2026-11-04T21:30:00Z\",\n" + status + "  \"notes\": []\n}\n"
}

func TestMissingNullOrUnknownStatusIsInvalidWithoutRewrite(t *testing.T) {
	cases := map[string]struct{ status, detail string }{
		"missing":              {"", "missing status"},
		"null":                 {"  \"status\": null,\n", "missing status"},
		"empty":                {"  \"status\": \"\",\n", "missing status"},
		"legacy ready":         {"  \"ready\": true,\n", "missing status"},
		"unknown":              {"  \"status\": \"closed\",\n", "invalid status"},
		"removed ready status": {"  \"status\": \"ready\",\n", "invalid status"},
		"wrong case":           {"  \"status\": \"Ready\",\n", "invalid status"},
		"not a string":         {"  \"status\": 1,\n", "invalid item JSON"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			store := testStore(t)
			contents := statusItemFile(c.status)
			path := writeItemFile(t, store, statusItemID, contents)
			modified := ageFile(t, path)
			_, err := store.Read(statusItemID)
			requireClass(t, err, ClassItemInvalid)
			if err.Error() != ClassItemInvalid+": "+c.detail {
				t.Fatalf("read = %v", err)
			}
			result, err := store.List()
			want := []InvalidFile{{File: statusItemID + ".json", Error: c.detail}}
			if err != nil || len(result.Items) != 0 || fmt.Sprint(result.Invalid) != fmt.Sprint(want) {
				t.Fatalf("list = %+v, %v", result, err)
			}
			_, err = store.AddNote(statusItemID, "note")
			requireClass(t, err, ClassItemInvalid)
			_, err = store.SetStatus(statusItemID, StatusOpen)
			requireClass(t, err, ClassItemInvalid)
			requireFileUnchanged(t, path, contents, modified)
		})
	}
}

func TestSetStatusAllowsEveryTransitionAndRecordsEachChange(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text\n", fixtureAgent)
	if err != nil || item.StatusChanges != nil {
		t.Fatalf("add = %+v, %v", item, err)
	}
	store.now = func() time.Time { return fixedTime.Add(time.Hour) }
	if _, err := store.AddNote(item.ID, "first\n"); err != nil {
		t.Fatal(err)
	}
	now := fixedTime.Add(4 * time.Hour)
	store.now = func() time.Time { now = now.Add(time.Hour); return now }
	path := filepath.Join(store.dir, item.ID+".json")
	encoded := func(status Status, changes []StatusChange) string {
		entries := []string{}
		for _, change := range changes {
			entries = append(entries, "    {\n      \"at\": \""+change.At+"\",\n      \"value\": \""+string(change.Value)+"\"\n    }")
		}
		return "{\n" +
			"  \"id\": \"20261104-47530e79\",\n" +
			"  \"title\": \"Scheduler: kjør nattlig opprydding\",\n" +
			"  \"text\": \"text\\n\",\n" +
			"  \"created_at\": \"2026-11-04T21:30:00Z\",\n" +
			"  \"status\": \"" + string(status) + "\",\n" +
			"  \"status_changes\": [\n" + strings.Join(entries, ",\n") + "\n  ],\n" +
			"  \"notes\": [\n" +
			"    {\n" +
			"      \"at\": \"2026-11-04T22:30:00Z\",\n" +
			"      \"text\": \"first\\n\"\n" +
			"    }\n" +
			"  ],\n" +
			"  \"agent\": \"" + fixtureAgent + "\"\n" +
			"}\n"
	}
	// open→done→open covers every transition, including reopening.
	wantChanges := []StatusChange{}
	for i, status := range []Status{StatusDone, StatusOpen} {
		set, err := store.SetStatus(item.ID, status)
		wantChanges = append(wantChanges, StatusChange{At: []string{"2026-11-05T02:30:00Z", "2026-11-05T03:30:00Z"}[i], Value: status})
		if err != nil || set.Status != status || set.Text != "text\n" || len(set.Notes) != 1 || !reflect.DeepEqual(set.StatusChanges, wantChanges) {
			t.Fatalf("set status %s = %+v, %v", status, set, err)
		}
		contents, err := os.ReadFile(path)
		if err != nil || string(contents) != encoded(status, wantChanges) {
			t.Fatalf("file =\n%s\nwant\n%s", contents, encoded(status, wantChanges))
		}
		result, err := store.List()
		want := Summary{ID: item.ID, Title: schedulerTitle, CreatedAt: "2026-11-04T21:30:00Z", UpdatedAt: "2026-11-04T22:30:00Z", NoteCount: 1, Status: status, StatusChanges: wantChanges,
			Phase: []Phase{PhaseDone, PhaseNew}[i], NoteTimes: []NoteTime{{At: "2026-11-04T22:30:00Z"}}, Agent: fixtureAgent, Directions: []string{}}
		if err != nil || len(result.Items) != 1 || !reflect.DeepEqual(result.Items[0], want) {
			t.Fatalf("list = %+v, %v", result, err)
		}
	}
	// A repeated status is no change, and other writes keep the history.
	if _, err := store.SetStatus(item.ID, StatusOpen); err != nil {
		t.Fatal(err)
	}
	noted, err := store.AddNote(item.ID, "second")
	if err != nil || !reflect.DeepEqual(noted.StatusChanges, wantChanges) {
		t.Fatalf("status changes after a repeat and a note = %+v, %v", noted.StatusChanges, err)
	}
}

func TestSetStatusToSameValueWritesNothing(t *testing.T) {
	for _, status := range []Status{StatusOpen, StatusDone} {
		t.Run(string(status), func(t *testing.T) {
			store := testStore(t)
			contents := statusItemFile("  \"status\": \"" + string(status) + "\",\n")
			path := writeItemFile(t, store, statusItemID, contents)
			if err := os.WriteFile(filepath.Join(store.dir, ".lock"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			modified := ageFile(t, path)
			// A read-only directory makes any temp file creation fail.
			readOnlyBacklog(t, store)
			item, err := store.SetStatus(statusItemID, status)
			if err != nil || item.ID != statusItemID || item.Status != status {
				t.Fatalf("set status = %+v, %v", item, err)
			}
			requireFileUnchanged(t, path, contents, modified)
			for file := range backlogFiles(t, store) {
				if strings.HasPrefix(file, ".atomicfile-") {
					t.Fatalf("temp file left: %s", file)
				}
			}
		})
	}
}

func TestListShowsEveryStatus(t *testing.T) {
	store := testStore(t, 0x01, 0x01, 0x01, 0x01, 0x02, 0x02, 0x02, 0x02)
	statuses := map[string]Status{}
	for _, status := range []Status{StatusOpen, StatusDone} {
		item, err := store.Add(string(status), "x", fixtureAgent)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetStatus(item.ID, status); err != nil {
			t.Fatal(err)
		}
		statuses[item.ID] = status
	}
	result, err := store.List()
	if err != nil || len(result.Items) != len(statuses) {
		t.Fatalf("list = %+v, %v", result, err)
	}
	for _, summary := range result.Items {
		if summary.Status != statuses[summary.ID] {
			t.Fatalf("summary = %+v, want %s", summary, statuses[summary.ID])
		}
	}
}

func TestStatusIsKeptByNotesAndAddStartsOpen(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil || item.Status != StatusOpen {
		t.Fatalf("add = %+v, %v", item, err)
	}
	if _, err := store.SetStatus(item.ID, StatusDone); err != nil {
		t.Fatal(err)
	}
	noted, err := store.AddNote(item.ID, "note")
	if err != nil || noted.Status != StatusDone || len(noted.Notes) != 1 {
		t.Fatalf("note = %+v, %v", noted, err)
	}
	contents, err := os.ReadFile(filepath.Join(store.dir, item.ID+".json"))
	if err != nil || !strings.Contains(string(contents), "\"status\": \"done\",\n") {
		t.Fatalf("file = %s, %v", contents, err)
	}
}

func TestParallelNotesAndStatusAreNotLost(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	const writers = 20
	var group sync.WaitGroup
	errs := make(chan error, 2*writers)
	for i := 0; i < writers; i++ {
		group.Add(2)
		go func(i int) {
			defer group.Done()
			_, err := store.AddNote(item.ID, fmt.Sprintf("note %d", i))
			errs <- err
		}(i)
		go func() {
			defer group.Done()
			_, err := store.SetStatus(item.ID, StatusDone)
			errs <- err
		}()
	}
	group.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	read, err := store.Read(item.ID)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, note := range read.Notes {
		seen[note.Text] = true
	}
	if len(read.Notes) != writers || len(seen) != writers || read.Status != StatusDone {
		t.Fatalf("notes = %d, distinct = %d, status = %s", len(read.Notes), len(seen), read.Status)
	}
}

func TestSetStatusWaitsForBacklogLock(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	held, err := os.OpenFile(filepath.Join(store.dir, ".lock"), os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := lockFile(held); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := store.SetStatus(item.ID, StatusDone)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("set status returned while lock was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := unlockFile(held); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if read, err := store.Read(item.ID); err != nil || read.Status != StatusDone {
		t.Fatalf("read = %+v, %v", read, err)
	}
}

func TestSetStatusErrors(t *testing.T) {
	store := testStore(t)
	_, err := store.SetStatus("../x", StatusDone)
	requireClass(t, err, ClassInvalidArguments)
	_, err = store.SetStatus(statusItemID, StatusDone)
	requireClass(t, err, ClassItemNotFound)
	if _, err := os.Stat(store.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backlog directory stat = %v", err)
	}

	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(store.dir, item.ID+".json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []Status{"", "closed", "Ready"} {
		_, err := store.SetStatus(item.ID, status)
		requireClass(t, err, ClassInvalidArguments)
		if err.Error() != ClassInvalidArguments+": status must be open or done" {
			t.Fatalf("set status %q = %v", status, err)
		}
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("file changed after rejected status: %s, %v", after, err)
	}
	_, err = store.SetStatus("20261104-00000000", StatusDone)
	requireClass(t, err, ClassItemNotFound)
	invalidPath := writeItemFile(t, store, "20261103-0badf00d", "{\"id\": ")
	modified := ageFile(t, invalidPath)
	_, err = store.SetStatus("20261103-0badf00d", StatusDone)
	requireClass(t, err, ClassItemInvalid)
	requireFileUnchanged(t, invalidPath, "{\"id\": ", modified)

	readOnlyBacklog(t, store)
	_, err = store.SetStatus(item.ID, StatusDone)
	requireClass(t, err, ClassIOError)
	if strings.Contains(err.Error(), store.dir) {
		t.Fatalf("error leaks root: %v", err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("file changed after failed write: %s, %v", after, err)
	}
}

func TestAssessAppendsToLogAndLatestGivesAutomation(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	if list, err := store.List(); err != nil || list.Items[0].Automation != "" || list.Items[0].AutomationWhy != "" || list.Items[0].Assessments != nil {
		t.Fatalf("list before assessment = %+v, %v", list, err)
	}
	now := fixedTime
	store.now = func() time.Time { now = now.Add(time.Hour); return now }
	first := Assessment{Outcome: OutcomeReady, Why: "  Liten, avgrenset feil  ", Agent: fixtureAgent, Job: " backlog-assess ", Checked: "ply@e799e03a"}
	if _, err := store.Assess(item.ID, first); err != nil {
		t.Fatal(err)
	}
	if list, err := store.List(); err != nil || list.Items[0].Automation != AutomationYes || list.Items[0].AutomationWhy != "Liten, avgrenset feil" {
		t.Fatalf("list after ready = %+v, %v", list, err)
	}
	second := Assessment{Outcome: OutcomeOwnerChoice, Why: "Krever eierens valg", Agent: "other-planner", Next: "\n Spør eieren om A eller B.\n"}
	if _, err := store.Assess(item.ID, second); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddNote(item.ID, "note"); err != nil {
		t.Fatal(err)
	}
	read, err := store.SetStatus(item.ID, StatusDone)
	want := []Assessment{
		{At: "2026-11-04T22:30:00Z", Outcome: OutcomeReady, Why: "Liten, avgrenset feil", Agent: fixtureAgent, Job: "backlog-assess", Checked: "ply@e799e03a"},
		{At: "2026-11-04T23:30:00Z", Outcome: OutcomeOwnerChoice, Why: "Krever eierens valg", Agent: "other-planner", Next: "Spør eieren om A eller B."},
	}
	if err != nil || !reflect.DeepEqual(read.Assessments, want) {
		t.Fatalf("assessments = %+v, %v\nwant %+v", read.Assessments, err, want)
	}
	if latest, ok := read.LatestAssessment(); !ok || latest != want[1] || latest.Automation() != AutomationNo {
		t.Fatalf("latest = %+v, %v", latest, ok)
	}
	list, err := store.List()
	if err != nil || list.Items[0].Automation != AutomationNo || list.Items[0].AutomationWhy != "Krever eierens valg" || !reflect.DeepEqual(list.Items[0].Assessments, want) {
		t.Fatalf("list = %+v, %v", list, err)
	}
	stored, err := os.ReadFile(store.path(item.ID))
	wantLog := "  \"assessments\": [\n    {\n      \"at\": \"2026-11-04T22:30:00Z\",\n      \"outcome\": \"ready\",\n      \"why\": \"Liten, avgrenset feil\",\n      \"agent\": \"fixture-planner\",\n      \"job\": \"backlog-assess\",\n      \"checked\": \"ply@e799e03a\"\n    },\n" +
		"    {\n      \"at\": \"2026-11-04T23:30:00Z\",\n      \"outcome\": \"owner_choice\",\n      \"why\": \"Krever eierens valg\",\n      \"agent\": \"other-planner\",\n      \"next\": \"Spør eieren om A eller B.\"\n    }\n  ]\n}\n"
	if err != nil || !strings.HasSuffix(string(stored), wantLog) || strings.Contains(string(stored), "\"automation\"") || strings.Contains(string(stored), "\"phase\"") {
		t.Fatalf("stored = %s, %v", stored, err)
	}
}

func TestEveryOutcomeIsStoredAndOnlyReadyGivesAutomationYes(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	for outcome, automation := range map[Outcome]Automation{OutcomeReady: AutomationYes, OutcomeOwnerChoice: AutomationNo, OutcomeUnknownCause: AutomationNo, OutcomeOtherOwner: AutomationNo, OutcomeClose: AutomationNo} {
		next := "what a later assessment needs"
		assessed, err := store.Assess(item.ID, Assessment{Outcome: outcome, Why: "why", Agent: fixtureAgent, Next: next})
		latest, ok := assessed.LatestAssessment()
		if err != nil || !ok || latest.Outcome != outcome || latest.Next != next || latest.Automation() != automation {
			t.Fatalf("assess %s = %+v, %v", outcome, latest, err)
		}
		if list, err := store.List(); err != nil || list.Items[0].Automation != automation {
			t.Fatalf("list after %s = %+v, %v", outcome, list, err)
		}
	}
}

func TestAssessAcceptsTheLongestWhyAndNext(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	why, next := strings.Repeat("å", 240), strings.Repeat("ø", 1000)
	assessed, err := store.Assess(item.ID, Assessment{Outcome: OutcomeUnknownCause, Why: why, Agent: fixtureAgent, Next: next})
	if err != nil || len(assessed.Assessments) != 1 || assessed.Assessments[0].Why != why || assessed.Assessments[0].Next != next {
		t.Fatalf("assess = %+v, %v", assessed, err)
	}
}

func TestAssessRejectsInvalidInputWithoutWriting(t *testing.T) {
	store := testStore(t)
	item, err := store.Add(schedulerTitle, "text", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	valid := Assessment{Outcome: OutcomeOwnerChoice, Why: "why", Agent: fixtureAgent}
	if _, err := store.Assess(item.ID, valid); err != nil {
		t.Fatal(err)
	}
	before := backlogFiles(t, store)
	with := func(change func(*Assessment)) Assessment {
		a := valid
		change(&a)
		return a
	}
	const outcomes = "outcome must be one of ready, owner_choice, unknown_cause, other_owner, close"
	for name, test := range map[string]struct {
		id     string
		a      Assessment
		detail string
	}{
		"no outcome":        {item.ID, with(func(a *Assessment) { a.Outcome = "" }), outcomes},
		"unknown outcome":   {item.ID, with(func(a *Assessment) { a.Outcome = "maybe" }), outcomes},
		"removed yes":       {item.ID, with(func(a *Assessment) { a.Outcome = "yes" }), outcomes},
		"a phase":           {item.ID, with(func(a *Assessment) { a.Outcome = "new" }), outcomes},
		"no why":            {item.ID, with(func(a *Assessment) { a.Why = " \t" }), "why must be one non-empty line of at most 240 characters"},
		"two-line why":      {item.ID, with(func(a *Assessment) { a.Why = "a\nb" }), "why must be one non-empty line of at most 240 characters"},
		"too long why":      {item.ID, with(func(a *Assessment) { a.Why = strings.Repeat("å", 241) }), "why must be one non-empty line of at most 240 characters"},
		"invalid why":       {item.ID, with(func(a *Assessment) { a.Why = "\xff" }), "why must be one non-empty line of at most 240 characters"},
		"no agent":          {item.ID, with(func(a *Assessment) { a.Agent = "" }), "agent name is required"},
		"two-line agent":    {item.ID, with(func(a *Assessment) { a.Agent = "a\nb" }), "agent must be one line of at most 100 characters"},
		"two-line job":      {item.ID, with(func(a *Assessment) { a.Job = "a\nb" }), "job must be one line of at most 100 characters"},
		"checked no commit": {item.ID, with(func(a *Assessment) { a.Checked = "ply" }), "checked must be <repo>@<commit> with 7 to 64 hexadecimal digits"},
		"checked no repo":   {item.ID, with(func(a *Assessment) { a.Checked = "@e799e03a" }), "checked must be <repo>@<commit> with 7 to 64 hexadecimal digits"},
		"checked not hex":   {item.ID, with(func(a *Assessment) { a.Checked = "ply@master" }), "checked must be <repo>@<commit> with 7 to 64 hexadecimal digits"},
		"checked short":     {item.ID, with(func(a *Assessment) { a.Checked = "ply@e799e0" }), "checked must be <repo>@<commit> with 7 to 64 hexadecimal digits"},
		"too long next":     {item.ID, with(func(a *Assessment) { a.Next = strings.Repeat("ø", 1001) }), "next must be UTF-8 of at most 1000 characters"},
		"invalid next":      {item.ID, with(func(a *Assessment) { a.Next = "\xff" }), "next must be UTF-8 of at most 1000 characters"},
		"own timestamp":     {item.ID, with(func(a *Assessment) { a.At = "2026-01-01T00:00:00Z" }), "the assessment time is set by the store"},
		"invalid id":        {"../x", valid, "invalid item id"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := store.Assess(test.id, test.a)
			requireClass(t, err, ClassInvalidArguments)
			if got := detail(err); got != test.detail {
				t.Fatalf("detail = %q, want %q", got, test.detail)
			}
		})
	}
	_, err = store.Assess("20261104-00000000", valid)
	requireClass(t, err, ClassItemNotFound)
	if after := backlogFiles(t, store); !reflect.DeepEqual(after, before) {
		t.Fatalf("rejected assessments changed the backlog:\nbefore %v\nafter  %v", before, after)
	}
}

func TestStoredAutomationWithoutLogIsNoAssessment(t *testing.T) {
	store := testStore(t)
	writeItemFile(t, store, statusItemID, statusItemFile("  \"status\": \"open\",\n  \"automation\": \"yes\",\n"))
	item, err := store.Read(statusItemID)
	if _, ok := item.LatestAssessment(); err != nil || ok || item.Assessments != nil {
		t.Fatalf("read = %+v, %v", item, err)
	}
	if list, err := store.List(); err != nil || len(list.Items) != 1 || list.Items[0].Automation != "" || len(list.Invalid) != 0 {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

func TestStoredAssessmentWithUnknownOutcomeIsReadable(t *testing.T) {
	store := testStore(t)
	log := "  \"assessments\": [{\"at\": \"2026-11-04T21:30:00Z\", \"outcome\": \"future\", \"why\": \"w\", \"agent\": \"a\"}],\n"
	writeItemFile(t, store, statusItemID, statusItemFile("  \"status\": \"open\",\n"+log))
	list, err := store.List()
	if err != nil || len(list.Items) != 1 || list.Items[0].Automation != AutomationNo || list.Items[0].AutomationWhy != "w" || list.Items[0].Phase != "future" {
		t.Fatalf("list = %+v, %v", list, err)
	}
}

// An assessment in the removed form (value yes or no) has no outcome.
func TestStoredAssessmentWithoutOutcomeIsInvalid(t *testing.T) {
	for name, outcome := range map[string]string{"removed value": "\"value\": \"yes\"", "null": "\"outcome\": null", "empty": "\"outcome\": \"\""} {
		t.Run(name, func(t *testing.T) {
			store := testStore(t)
			log := "  \"assessments\": [{\"at\": \"2026-11-04T21:30:00Z\", " + outcome + ", \"why\": \"w\", \"agent\": \"a\"}],\n"
			writeItemFile(t, store, statusItemID, statusItemFile("  \"status\": \"open\",\n"+log))
			_, err := store.Read(statusItemID)
			requireClass(t, err, ClassItemInvalid)
			list, listErr := store.List()
			want := []InvalidFile{{File: statusItemID + ".json", Error: "assessment without outcome"}}
			if detail(err) != "assessment without outcome" || listErr != nil || len(list.Items) != 0 || !reflect.DeepEqual(list.Invalid, want) {
				t.Fatalf("read = %v, list = %+v, %v", err, list, listErr)
			}
		})
	}
}

func TestItemWrittenObserverRunsAfterUnlock(t *testing.T) {
	store := testStore(t)
	var observed string
	store = store.WithItemWritten(func(item Item) {
		lock, err := filelock.Acquire(filepath.Join(store.dir, lockName), filelock.Options{Nonblocking: true})
		if err != nil {
			t.Fatalf("observer could not acquire backlog lock: %v", err)
		}
		if err := lock.Release(); err != nil {
			t.Fatal(err)
		}
		observed = item.ID
	})
	item, err := store.Add("New item", "Text", fixtureAgent)
	if err != nil || observed != item.ID || observed == "" {
		t.Fatalf("item %q, observed %q, error %v", item.ID, observed, err)
	}
}

func TestRenameAgentRewritesAgentAssessmentsAndNoteAuthorsOfOpenAndDoneItems(t *testing.T) {
	store := testStore(t, 1, 1, 1, 1, 2, 2, 2, 2, 3, 3, 3, 3)
	add := func(agent string) string {
		t.Helper()
		item, err := store.AddWithAgentAndPriority("plyapp viser feil", "plyapp må rettes", agent, "", "", []string{"plyapp"}, []string{"plyapp"})
		if err != nil {
			t.Fatal(err)
		}
		return item.ID
	}
	must := func(_ Item, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	done, open, other := add("plyapp"), add("ply-plan"), add("ply-plan")
	must(store.Assess(done, Assessment{Outcome: OutcomeReady, Why: "plyapp kan ta den", Agent: "plyapp", Job: "backlog-round-plyapp"}))
	must(store.AddNoteTagged(done, "plyapp: rettet", "plyapp", []string{"plyapp"}, nil))
	must(store.AddNoteAs(done, "vekket", "loop:backlog-round-plyapp"))
	must(store.SetStatus(done, StatusDone))
	must(store.Assess(open, Assessment{Outcome: OutcomeOtherOwner, Why: "hører til ply-plan", Agent: "ply-plan"}))
	must(store.AddNoteAs(open, "sendt videre", "plyapp"))
	must(store.AddNoteAs(other, "plyapp er nevnt i teksten", "ply-plan"))
	before := backlogFiles(t, store)

	observed := store.WithItemWritten(func(item Item) { t.Errorf("item write of %s was observed", item.ID) })
	changed, err := observed.RenameAgent("plyapp", "plyapp-utvikling")
	if err != nil || changed != 2 {
		t.Fatalf("changed %d %v", changed, err)
	}
	after := backlogFiles(t, store)
	// Only the three fields that name an agent change; text, repos, topics,
	// the job of an assessment and a loop author keep the same string.
	want := map[string]string{
		done + ".json": strings.NewReplacer(`"agent": "plyapp"`, `"agent": "plyapp-utvikling"`, `"author": "plyapp"`, `"author": "plyapp-utvikling"`).Replace(before[done+".json"]),
		open + ".json": strings.Replace(before[open+".json"], `"author": "plyapp"`, `"author": "plyapp-utvikling"`, 1),
	}
	for name, contents := range before {
		expected, renamed := want[name]
		if !renamed {
			expected = contents
		} else if expected == contents {
			t.Fatalf("%s does not name the agent: %s", name, contents)
		}
		if after[name] != expected {
			t.Errorf("%s = %s, want %s", name, after[name], expected)
		}
	}
	if item, err := store.Read(done); err != nil || item.Agent != "plyapp-utvikling" || item.Assessments[0].Agent != "plyapp-utvikling" ||
		item.Notes[0].Author != "plyapp-utvikling" || item.Notes[1].Author != "loop:backlog-round-plyapp" || item.Status != StatusDone {
		t.Fatalf("done item %+v %v", item, err)
	}
	if changed, err := observed.RenameAgent("plyapp", "plyapp-utvikling"); err != nil || changed != 0 {
		t.Fatalf("repeated: %d %v", changed, err)
	}
}

func TestRenameAgentWithoutBacklogChangesAndCreatesNothing(t *testing.T) {
	store := testStore(t)
	if changed, err := store.RenameAgent("plyapp", "plyapp-utvikling"); err != nil || changed != 0 {
		t.Fatalf("changed %d %v", changed, err)
	}
	if _, err := os.Stat(store.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backlog directory: %v", err)
	}
}
