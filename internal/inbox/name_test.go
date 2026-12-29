package inbox

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// mustName takes the result of a name set and fails the test on its error.
func mustName(t *testing.T) func(NameResult, error) NameResult {
	return func(result NameResult, err error) NameResult {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
}

func TestNameListIsEmptyBeforeTheFirstName(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	list, err := c.NameList()
	want := NameList{NameListKindV2, SchemaVersionV2, "ply", "owner-1", []ConversationName{}}
	if err != nil || !reflect.DeepEqual(list, want) {
		t.Fatalf("list %+v %v", list, err)
	}
}

func TestNameSetKeepsTheLastSetName(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	first := mustName(t)(c.NameSet(conversationID(1), "plyapp"))
	want := ConversationName{conversationID(1), "plyapp", "2026-11-11T15:00:00.000000000Z", AgentMetadata{}}
	if first.Kind != NameResultKindV2 || first.Effect != EffectChanged || first.Name != want {
		t.Fatalf("first %+v", first)
	}
	c.now = func() time.Time { return fixedNow.Add(time.Minute) }
	if same := mustName(t)(c.NameSet(conversationID(1), "plyapp")); same.Effect != EffectUnchanged || same.Name != want {
		t.Fatalf("same name %+v", same)
	}
	renamed := mustName(t)(c.NameSet(conversationID(1), "plyapp 2"))
	if renamed.Effect != EffectChanged || renamed.Name != (ConversationName{conversationID(1), "plyapp 2", "2026-11-11T15:01:00.000000000Z", AgentMetadata{}}) {
		t.Fatalf("renamed %+v", renamed)
	}
}

func TestNameListCanGrowBeyondTheSizeOfOneMessageFile(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustName(t)(c.NameSet(conversationID(1), "first"))
	var names []ConversationName
	for i := 1; i <= 6000; i++ {
		names = append(names, ConversationName{ConversationID: conversationID(i), AgentMetadata: AgentMetadata{AgentName: "planner", Model: strings.Repeat("m", 100)}})
	}
	encoded, err := encodeJSON(Names{NamesKindV2, SchemaVersionV2, c.project, c.owner, names})
	if err != nil || len(encoded) <= maxFileBytes {
		t.Fatalf("name file fixture: %d bytes, %v", len(encoded), err)
	}
	if err := os.WriteFile(c.namesPath(), encoded, fileMode); err != nil {
		t.Fatal(err)
	}
	list, err := c.NameList()
	if err != nil || len(list.Names) != len(names) {
		t.Fatalf("listed %d names: %v", len(list.Names), err)
	}
	renamed := mustName(t)(c.NameSet(conversationID(1), "renamed"))
	if renamed.Name.AgentMetadata != names[0].AgentMetadata {
		t.Fatalf("renamed: %+v", renamed)
	}
	if _, err := c.readFile(c.namesPath()); err == nil {
		t.Fatal("size limit for individual files was lost")
	}
}

func TestNameSetChecksConversationAndName(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	for _, name := range []string{"", "to\nlinjer", "tab\there", strings.Repeat("æ", 65)} {
		_, err := c.NameSet(conversationID(1), name)
		expectClass(t, err, ClassInvalidArguments)
	}
	_, err := c.NameSet("conv_x", "plyapp")
	expectClass(t, err, ClassInvalidArguments)
	mustName(t)(c.NameSet(conversationID(1), strings.Repeat("æ", 64)))
}

// A name needs no follow: the follow list stays untouched.
func TestNameSetNeedsNoFollow(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustName(t)(c.NameSet(conversationID(2), "ended agent"))
	follow, err := c.FollowList()
	if err != nil || follow.Initialized || len(follow.Conversations) != 0 {
		t.Fatalf("follow %+v %v", follow, err)
	}
}

// The names lie on disk, so a new store (a restart) lists them, ordered by conversation.
func TestNameListSurvivesARestart(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustName(t)(c.NameSet(conversationID(2), "two"))
	mustName(t)(c.NameSet(conversationID(1), "one"))
	mustName(t)(c.NameSet(conversationID(2), "two again"))
	list, err := newTestConversations(t, root, "owner-1").NameList()
	at := "2026-11-11T15:00:00.000000000Z"
	want := []ConversationName{{conversationID(1), "one", at, AgentMetadata{}}, {conversationID(2), "two again", at, AgentMetadata{}}}
	if err != nil || !reflect.DeepEqual(list.Names, want) {
		t.Fatalf("list after restart %+v %v", list, err)
	}
	other, err := newTestConversations(t, root, "owner-2").NameList()
	if err != nil || len(other.Names) != 0 {
		t.Fatalf("another owner %+v %v", other, err)
	}
}

// A name change is logged whole, so changes reads no file for it, and only a
// set that changes the name is logged.
func TestNameChangesAreLoggedOnlyWhenTheNameChanges(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))
	mustName(t)(c.NameSet(conversationID(1), "renamed"))
	if err := os.Remove(filepath.Join(root, "owner-1", "v2", "names.json")); err != nil {
		t.Fatal(err)
	}
	changes := mustChanges(t, c, "", 100)
	at := "2026-11-11T15:00:00.000000000Z"
	if !reflect.DeepEqual(changeTypes(changes), []string{ChangeName, ChangeName}) || len(changes.Invalid) != 0 ||
		*changes.Changes[0].Name != (ConversationName{conversationID(1), "plyapp", at, AgentMetadata{}}) ||
		*changes.Changes[1].Name != (ConversationName{conversationID(1), "renamed", at, AgentMetadata{}}) {
		t.Fatalf("changes %+v", changes)
	}
}

func TestNameCommandsFailOnABrokenNamesFile(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))
	if err := os.WriteFile(filepath.Join(root, "owner-1", "v2", "names.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := c.NameList()
	expectClass(t, err, ClassItemInvalid)
	_, err = c.NameSet(conversationID(1), "other")
	expectClass(t, err, ClassItemInvalid)
}

// The log line is written before names.json: a write that fails after the
// line leaves no file, so a new try is changed and logs the name again, and
// changes never misses a name that names.json has.
func TestNameSetLogsBeforeItWritesNamesFile(t *testing.T) {
	failing := errors.New("disk full")
	for _, step := range []struct {
		name       string
		breakWrite func(c *Conversations)
	}{
		{"sync of the log", func(c *Conversations) { c.syncLog = func(*os.File) error { return failing } }},
		{"replace of names.json", func(c *Conversations) {
			c.replace = func(string, []byte, os.FileMode) error { return failing }
		}},
	} {
		t.Run(step.name, func(t *testing.T) {
			c := newTestConversations(t, storeRoot(t), "owner-1")
			syncLog, replace := c.syncLog, c.replace
			step.breakWrite(c)
			_, err := c.NameSet(conversationID(1), "plyapp")
			expectClass(t, err, ClassIOError)
			if list, err := c.NameList(); err != nil || len(list.Names) != 0 {
				t.Fatalf("names after the failed write %+v %v", list, err)
			}
			c.syncLog, c.replace = syncLog, replace
			if again := mustName(t)(c.NameSet(conversationID(1), "plyapp")); again.Effect != EffectChanged {
				t.Fatalf("new try %+v", again)
			}
			changes := mustChanges(t, c, "", 100)
			last := changes.Changes[len(changes.Changes)-1]
			if last.Type != ChangeName || last.Name.Name != "plyapp" {
				t.Fatalf("changes %+v", changes)
			}
			if list, err := c.NameList(); err != nil || len(list.Names) != 1 {
				t.Fatalf("names after the new try %+v %v", list, err)
			}
		})
	}
}

// A name line with a bad name or with members of another type, a name member
// on another type and a follow line with message members are listed under invalid.
func TestChangesListBrokenNameLinesUnderInvalid(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))
	name := func(value string) string {
		return `"name":{"conversation_id":"` + conversationID(1) + `","name":"` + value + `","named_at_utc":"2026-11-11T15:00:00.000000000Z"}`
	}
	lines := []string{
		`{"type":"name",` + name("") + `}`,
		`{"type":"name",` + name("plyapp") + `,"message_id":"` + messageID(1) + `"}`,
		`{"type":"name",` + name("plyapp") + `,"marked_at_utc":"2026-11-11T15:00:00.000000000Z"}`,
		`{"type":"follow","revision":1,` + name("plyapp") + `}`,
		`{"type":"name"}`,
		`{"type":"follow","revision":1,"message_id":"` + messageID(1) + `"}`,
	}
	log, err := os.OpenFile(filepath.Join(root, "owner-1", "v2", "log.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	changes := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(changes), []string{ChangeName}) || len(changes.Invalid) != len(lines) {
		t.Fatalf("changes %+v", changes)
	}
}

func TestNamesFileMustBeOrderedWithoutDuplicates(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	entry := func(i int) string {
		return `{"conversation_id":"` + conversationID(i) + `","name":"n","named_at_utc":"2026-11-11T15:00:00.000000000Z"}`
	}
	file := func(entries ...string) string {
		return `{"kind":"InboxNames@2","schema_version":2,"project_id":"ply","owner":"owner-1","names":[` + strings.Join(entries, ",") + `]}`
	}
	path := filepath.Join(root, "owner-1", "v2", "names.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, contents := range []string{file(entry(2), entry(1)), file(entry(1), entry(1))} {
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := c.NameList()
		expectClass(t, err, ClassItemInvalid)
	}
	if err := os.WriteFile(path, []byte(file(entry(1), entry(2))), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := c.NameList(); err != nil || len(list.Names) != 2 {
		t.Fatalf("ordered names %+v %v", list, err)
	}
}
