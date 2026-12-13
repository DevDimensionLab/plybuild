package backlog

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestArchiveCarriesNoteTagsThroughGroupAppendAndRepeat(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	item, err := f.store.AddNoteTagged(item.ID, "merket", "", []string{"ply"}, []string{"Web app"})
	if err != nil {
		t.Fatal(err)
	}
	active := backlogTree(t, f.store)
	f.archiveOK(t, item.ID, "g", true)
	f.archiveOK(t, f.done(t, "").ID, "g", false)
	restore(t, f.store.dir, active)
	archived := f.archiveOK(t, item.ID, "g", false)
	group, err := f.archive.ReadGroup("g")
	if err != nil || len(group.Items) != 2 {
		t.Fatalf("group = %+v, %v", group, err)
	}
	for _, got := range []ArchivedItem{archived, group.Items[0]} {
		if len(got.Notes) != 3 || got.Notes[0].Repos != nil ||
			!reflect.DeepEqual(got.Notes[2], ArchivedNote{At: item.Notes[2].At, Text: "merket", Repos: []string{"ply"}, Topics: []string{"Web app"}}) {
			t.Fatalf("notes = %+v", got.Notes)
		}
	}
}

func TestArchiveNoteTagDifferenceIsConflict(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	active := backlogTree(t, f.store)
	f.archiveOK(t, item.ID, "g", true)
	restore(t, f.store.dir, active)
	if _, err := f.store.SetNoteTags(item.ID, 0, []string{"ply"}, nil); err != nil {
		t.Fatal(err)
	}
	before := f.tree(t)
	_, err := f.store.Archive(item.ID, f.archive, "g", false)
	requireClass(t, err, ClassArchiveConflict)
	f.requireUnchanged(t, before)
}

func TestArchiveRejectsInvalidNoteTagsInGroup(t *testing.T) {
	for field, value := range map[string]string{"repos": `["Ply"]`, "topics": `["a\u0000b"]`} {
		t.Run(field, func(t *testing.T) {
			f := newArchiveFixture(t)
			target := f.done(t, "")
			writeGroupFile(t, f.archive, "g.json", strings.Replace(groupJSON("g", "20261101-0a0b0c0d"), `"notes":[]`, `"notes":[{"at":"a","text":"x","`+field+`":`+value+`}]`, 1))
			result, err := f.archive.ListGroups()
			if err != nil || !reflect.DeepEqual(result.Invalid, []InvalidFile{{File: "g.json", Error: "invalid note " + field}}) {
				t.Fatalf("list = %+v, %v", result, err)
			}
			before := f.tree(t)
			_, err = f.store.Archive(target.ID, f.archive, "g", false)
			requireClass(t, err, ClassArchiveInvalid)
			f.requireUnchanged(t, before)
		})
	}
}

func TestArchiveCarriesAgentAndDetectsDifferentAgentOnRetry(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	readBacklog := func() string {
		t.Helper()
		data, err := os.ReadFile(f.store.path(item.ID))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	withAgent := strings.Replace(readBacklog(), `"status": "done",`, `"status": "done", "agent": "ply-planner",`, 1)
	writeItemFile(t, f.store, item.ID, withAgent)
	modified := ageFile(t, f.store.path(item.ID))
	current, err := f.store.SetAgent(item.ID, "ply-planner")
	if err != nil || current.Agent != "ply-planner" {
		t.Fatalf("set same agent = %+v, %v", current, err)
	}
	requireFileUnchanged(t, f.store.path(item.ID), withAgent, modified)

	cleared, err := f.store.SetTags(item.ID, nil, nil)
	if err != nil || cleared.Agent != "ply-planner" || len(cleared.Repos) != 0 || len(cleared.Topics) != 0 {
		t.Fatalf("clear tags = %+v, %v", cleared, err)
	}
	withAgent = readBacklog()
	f.archiveOK(t, item.ID, "g", true)
	group, err := f.archive.ReadGroup("g")
	if err != nil || len(group.Items) != 1 {
		t.Fatalf("group = %+v, %v", group, err)
	}
	encoded, err := json.Marshal(group.Items[0])
	if err != nil || !strings.Contains(string(encoded), `"agent":"ply-planner"`) {
		t.Fatalf("archived item = %s, %v", encoded, err)
	}

	writeItemFile(t, f.store, item.ID, strings.Replace(withAgent, "ply-planner", "ply-other", 1))
	before := f.tree(t)
	_, err = f.store.Archive(item.ID, f.archive, "g", false)
	requireClass(t, err, ClassArchiveConflict)
	f.requireUnchanged(t, before)
}

func TestArchiveCarriesPriorityAndDetectsDifferentPriorityOnRetry(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	path := f.store.path(item.ID)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	withPriority := strings.Replace(string(data), `"status": "done",`, `"status": "done", "priority": "p3",`, 1)
	writeItemFile(t, f.store, item.ID, withPriority)

	f.archiveOK(t, item.ID, "g", true)
	group, err := f.archive.ReadGroup("g")
	if err != nil || len(group.Items) != 1 {
		t.Fatalf("group = %+v, %v", group, err)
	}
	encoded, err := json.Marshal(group.Items[0])
	if err != nil || !strings.Contains(string(encoded), `"priority":"p3"`) {
		t.Fatalf("archived item = %s, %v", encoded, err)
	}

	writeItemFile(t, f.store, item.ID, strings.Replace(withPriority, `"p3"`, `"p2"`, 1))
	before := f.tree(t)
	_, err = f.store.Archive(item.ID, f.archive, "g", false)
	requireClass(t, err, ClassArchiveConflict)
	f.requireUnchanged(t, before)
}

func TestReadRejectsInvalidPriority(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	data, err := os.ReadFile(f.store.path(item.ID))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{`"urgent"`, "1", "null", `"0"`, `"11"`, `"07"`, `" 7"`, `"p4"`, `"P1"`} {
		t.Run(value, func(t *testing.T) {
			raw := strings.Replace(string(data), `"status": "done",`, `"status": "done", "priority": `+value+`,`, 1)
			writeItemFile(t, f.store, item.ID, raw)
			_, err := f.store.Read(item.ID)
			requireClass(t, err, ClassInvalidArguments)
		})
	}
}

// Reading accepts 1 to 10 and the p1, p2 and p3 stored before that scale.
func TestReadAcceptsStoredPriorities(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	data, err := os.ReadFile(f.store.path(item.ID))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"1", "7", "10", "p1", "p2", "p3"} {
		t.Run(value, func(t *testing.T) {
			raw := strings.Replace(string(data), `"status": "done",`, `"status": "done", "priority": "`+value+`",`, 1)
			writeItemFile(t, f.store, item.ID, raw)
			read, err := f.store.Read(item.ID)
			if err != nil || read.Priority != Priority(value) {
				t.Fatalf("read = %q, %v", read.Priority, err)
			}
		})
	}
}

// Writing accepts only empty or canonical 1 to 10.
func TestSetPriorityAcceptsOnlyOneToTen(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	for _, value := range []string{"0", "11", "07", "7.0", "+7", " 7", "p1", "p2", "p3"} {
		_, err := f.store.SetPriority(item.ID, Priority(value))
		requireClass(t, err, ClassInvalidArguments)
		_, err = f.store.AddWithAgentAndPriority("t", "x", "", Priority(value), "")
		requireClass(t, err, ClassInvalidArguments)
	}
	for _, value := range []string{"1", "10", ""} {
		if set, err := f.store.SetPriority(item.ID, Priority(value)); err != nil || set.Priority != Priority(value) {
			t.Fatalf("SetPriority(%q) = %q, %v", value, set.Priority, err)
		}
	}
}

func TestArchiveCarriesTypeAndDetectsDifferentTypeOnRetry(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	data, err := os.ReadFile(f.store.path(item.ID))
	if err != nil {
		t.Fatal(err)
	}
	withType := strings.Replace(string(data), `"status": "done",`, `"status": "done", "type": "future",`, 1)
	writeItemFile(t, f.store, item.ID, withType)

	f.archiveOK(t, item.ID, "g", true)
	group, err := f.archive.ReadGroup("g")
	if err != nil || len(group.Items) != 1 {
		t.Fatalf("group = %+v, %v", group, err)
	}
	encoded, err := json.Marshal(group.Items[0])
	if err != nil || !strings.Contains(string(encoded), `"type":"future"`) {
		t.Fatalf("archived item = %s, %v", encoded, err)
	}

	writeItemFile(t, f.store, item.ID, strings.Replace(withType, `"future"`, `"feil"`, 1))
	before := f.tree(t)
	_, err = f.store.Archive(item.ID, f.archive, "g", false)
	requireClass(t, err, ClassArchiveConflict)
	f.requireUnchanged(t, before)
}

func TestReadRejectsNonStringTypes(t *testing.T) {
	f := newArchiveFixture(t)
	item := f.done(t, "")
	data, err := os.ReadFile(f.store.path(item.ID))
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{`null`, `1`, `true`, `[]`, `{}`} {
		t.Run(value, func(t *testing.T) {
			raw := strings.Replace(string(data), `"status": "done",`, `"status": "done", "type": `+value+`,`, 1)
			writeItemFile(t, f.store, item.ID, raw)
			_, err := f.store.Read(item.ID)
			requireClass(t, err, ClassInvalidArguments)
		})
	}
}
