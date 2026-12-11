package inbox

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func followed(list FollowList) []string {
	ids := []string{}
	for _, entry := range list.Conversations {
		ids = append(ids, entry.ConversationID)
	}
	return ids
}

// mustFollow takes the result of a follow write and fails the test on its error.
func mustFollow(t *testing.T) func(FollowResult, error) FollowResult {
	return func(result FollowResult, err error) FollowResult {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
}

func TestFollowListIsUninitializedUntilTheFirstWrite(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	list, err := c.FollowList()
	want := FollowList{FollowListKindV2, SchemaVersionV2, "ply", "owner-1", false, 0, []FollowEntry{}}
	if err != nil || !reflect.DeepEqual(list, want) {
		t.Fatalf("list %+v %v", list, err)
	}
	set := mustFollow(t)(c.FollowSet(nil))
	if set.Kind != FollowResultKindV2 || set.Effect != EffectChanged || !set.Follow.Initialized || set.Follow.Revision != 1 || len(set.Follow.Conversations) != 0 {
		t.Fatalf("empty set %+v", set)
	}
}

func TestFollowAddAndRemoveAreIdempotent(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	for i, step := range []struct {
		run      func() (FollowResult, error)
		effect   string
		revision int64
		ids      []string
	}{
		{func() (FollowResult, error) { return c.FollowAdd(conversationID(1)) }, EffectChanged, 1, []string{conversationID(1)}},
		{func() (FollowResult, error) { return c.FollowAdd(conversationID(2)) }, EffectChanged, 2, []string{conversationID(1), conversationID(2)}},
		{func() (FollowResult, error) { return c.FollowAdd(conversationID(1)) }, EffectUnchanged, 2, []string{conversationID(1), conversationID(2)}},
		{func() (FollowResult, error) { return c.FollowRemove(conversationID(1)) }, EffectChanged, 3, []string{conversationID(2)}},
		{func() (FollowResult, error) { return c.FollowRemove(conversationID(1)) }, EffectUnchanged, 3, []string{conversationID(2)}},
	} {
		result := mustFollow(t)(step.run())
		if result.Effect != step.effect || result.Follow.Revision != step.revision || !reflect.DeepEqual(followed(result.Follow), step.ids) {
			t.Fatalf("step %d: %+v", i, result)
		}
	}
	list, err := c.FollowList()
	if err != nil || !list.Initialized || list.Revision != 3 || !reflect.DeepEqual(followed(list), []string{conversationID(2)}) {
		t.Fatalf("list %+v %v", list, err)
	}
	_, err = c.FollowAdd("conv_x")
	expectClass(t, err, ClassInvalidArguments)
}

func TestFollowSetReplacesTheOrder(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustFollow(t)(c.FollowSet([]string{conversationID(1), conversationID(2), conversationID(3)}))
	result := mustFollow(t)(c.FollowSet([]string{conversationID(2), conversationID(4)}))
	want := []FollowEntry{{conversationID(2)}, {conversationID(4)}}
	if !reflect.DeepEqual(result.Follow.Conversations, want) || result.Follow.Revision != 2 {
		t.Fatalf("set %+v", result.Follow)
	}
	if again := mustFollow(t)(c.FollowSet([]string{conversationID(2), conversationID(4)})); again.Effect != EffectUnchanged || again.Follow.Revision != 2 {
		t.Fatalf("same set %+v", again)
	}
	_, err := c.FollowSet([]string{conversationID(1), conversationID(1)})
	expectClass(t, err, ClassInvalidArguments)
}

// Follow is only the order: a written entry is the conversation alone.
func TestFollowEntriesHaveNoLabel(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	if stored := string(readFile(t, filepath.Join(root, "owner-1", "v2", "follow.json"))); strings.Contains(stored, "label") {
		t.Fatalf("follow.json %s", stored)
	}
}

func TestFollowWritesAreChangesWithTheCurrentList(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	mustFollow(t)(c.FollowAdd(conversationID(2)))
	changes := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(changes), []string{ChangeFollow, ChangeFollow, ChangeFollow}) {
		t.Fatalf("changes %+v", changes)
	}
	for _, change := range changes.Changes {
		if change.Follow.Revision != 2 || !reflect.DeepEqual(followed(*change.Follow), []string{conversationID(1), conversationID(2)}) {
			t.Fatalf("follow change %+v", change.Follow)
		}
	}
}

// A broken follow.json stops every follow command but set, which replaces it
// with a revision above every revision logged, so the revision never goes back.
func TestFollowSetReplacesABrokenListAndKeepsTheRevisionGrowing(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	mustFollow(t)(c.FollowAdd(conversationID(2)))
	mustFollow(t)(c.FollowAdd(conversationID(3)))
	if err := os.WriteFile(filepath.Join(root, "owner-1", "v2", "follow.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := c.FollowList()
	expectClass(t, err, ClassItemInvalid)
	_, err = c.FollowAdd(conversationID(3))
	expectClass(t, err, ClassItemInvalid)
	result := mustFollow(t)(c.FollowSet([]string{conversationID(4)}))
	if result.Effect != EffectChanged || result.Follow.Revision != 4 || !reflect.DeepEqual(followed(result.Follow), []string{conversationID(4)}) {
		t.Fatalf("set over a broken list %+v", result)
	}
	if list, err := c.FollowList(); err != nil || list.Revision != 4 || !list.Initialized {
		t.Fatalf("list %+v %v", list, err)
	}
}

// A follow.json written before name set has label and labeled_at_utc in each
// entry. They are read past, and the next write of the list leaves them out.
// Only one of the two, or a value the old rule refused, is still invalid.
func TestFollowReadsPastTheLabelOfEntriesFromBeforeNameSet(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	path := filepath.Join(root, "owner-1", "v2", "follow.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(entries ...string) {
		t.Helper()
		contents := `{"kind":"InboxFollow@2","schema_version":2,"project_id":"ply","owner":"owner-1","revision":7,"conversations":[` + strings.Join(entries, ",") + `]}`
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(i int, rest string) string { return `{"conversation_id":"` + conversationID(i) + `"` + rest + `}` }
	const at = `"2026-12-10T23:34:52.503146000Z"`

	write(entry(1, `,"label":"ply-setup-plan","labeled_at_utc":`+at), entry(2, `,"label":null,"labeled_at_utc":null`), entry(3, ""))
	list, err := c.FollowList()
	want := []FollowEntry{{conversationID(1)}, {conversationID(2)}, {conversationID(3)}}
	if err != nil || !list.Initialized || list.Revision != 7 || !reflect.DeepEqual(list.Conversations, want) {
		t.Fatalf("list of the old form %+v %v", list, err)
	}
	added := mustFollow(t)(c.FollowAdd(conversationID(4)))
	if added.Effect != EffectChanged || added.Follow.Revision != 8 || len(added.Follow.Conversations) != 4 {
		t.Fatalf("add to the old form %+v", added)
	}
	if stored := string(readFile(t, path)); strings.Contains(stored, "label") || !strings.Contains(stored, conversationID(1)) {
		t.Fatalf("follow.json after the write:\n%s", stored)
	}

	for _, rest := range []string{
		`,"label":"x"`,
		`,"labeled_at_utc":` + at,
		`,"label":"x","labeled_at_utc":null`,
		`,"label":null,"labeled_at_utc":` + at,
		`,"label":"","labeled_at_utc":` + at,
		`,"label":"to\nlinjer","labeled_at_utc":` + at,
		`,"label":"` + strings.Repeat("æ", 65) + `","labeled_at_utc":` + at,
		`,"label":"x","labeled_at_utc":"2026-12-10T23:34:52Z"`,
		`,"label":7,"labeled_at_utc":` + at,
		`,"label":"x","labeled_at_utc":` + at + `,"other":1`,
		`,"other":1`,
	} {
		write(entry(1, rest))
		_, err := c.FollowList()
		if err == nil {
			t.Fatalf("entry with %s is read", rest)
		}
		expectClass(t, err, ClassItemInvalid)
		_, err = c.FollowAdd(conversationID(2))
		expectClass(t, err, ClassItemInvalid)
	}
}
