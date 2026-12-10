package inbox

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"
)

func TestAgentMessagesAreMarkedReadAndUnread(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	cursor := mustChanges(t, c, "", 100).NextCursor
	steps := []struct {
		value  MarkValue
		effect string
		read   bool
	}{{MarkRead, EffectMarked, true}, {MarkRead, EffectNone, true}, {MarkUnread, EffectMarked, false}, {MarkUnread, EffectNone, false}}
	for i, step := range steps {
		// Each mark runs a minute later, so the logged time shows which mark it is.
		c.now = func() time.Time { return fixedNow.Add(time.Duration(i) * time.Minute) }
		result, err := c.MarkMessage(conversationID(1), messageID(1), step.value)
		want := MarkResult{MarkResultKindV2, SchemaVersionV2, conversationID(1), messageID(1), step.read, step.effect}
		if err != nil || result != want {
			t.Fatalf("mark %s: %+v %v", step.value, result, err)
		}
		item, err := c.ShowMessage(conversationID(1), messageID(1))
		if err != nil || item.Read == nil || *item.Read != step.read {
			t.Fatalf("read state after %s: %+v %v", step.value, item.Read, err)
		}
	}
	// A repeated read logs the stored mark's time; without a mark there is none.
	changes := mustChanges(t, c, cursor, 100)
	var reads []string
	for _, change := range changes.Changes {
		if change.Type != ChangeReadMark || change.ReadMark.MessageID != messageID(1) {
			t.Fatalf("change %+v", change)
		}
		at := "null"
		if change.ReadMark.MarkedAtUTC != nil {
			at = *change.ReadMark.MarkedAtUTC
		}
		reads = append(reads, strconv.FormatBool(change.ReadMark.Read)+" "+at)
	}
	want := []string{"true 2026-11-11T15:00:00.000000000Z", "true 2026-11-11T15:00:00.000000000Z", "false null", "false null"}
	if !reflect.DeepEqual(reads, want) {
		t.Fatalf("read mark changes %v, want %v", reads, want)
	}
}

func TestOwnerMessagesCannotBeMarked(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	_, err := c.MarkMessage(conversationID(1), messageID(1), MarkRead)
	expectClass(t, err, ClassInvalidArguments)
	_, err = c.MarkMessage(conversationID(1), messageID(2), MarkRead)
	expectClass(t, err, ClassItemNotFound)
	_, err = c.MarkMessage(conversationID(1), messageID(1), "seen")
	expectClass(t, err, ClassInvalidArguments)
}

// An invalid mark file reads as unknown; unread removes it and read replaces it.
func TestMarkRepairsAnInvalidReadMark(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	path := filepath.Join(root, "owner-1", "v2", "c", conversationID(1), "r", messageID(1)+".json")
	for _, step := range []struct {
		value MarkValue
		read  bool
	}{{MarkUnread, false}, {MarkRead, true}} {
		if _, err := c.MarkMessage(conversationID(1), messageID(1), MarkRead); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		if item, err := c.ShowMessage(conversationID(1), messageID(1)); err != nil || item.Read != nil {
			t.Fatalf("an invalid mark reads as %+v %v", item.Read, err)
		}
		result, err := c.MarkMessage(conversationID(1), messageID(1), step.value)
		if err != nil || result.Effect != EffectMarked || result.Read != step.read {
			t.Fatalf("mark %s over an invalid mark: %+v %v", step.value, result, err)
		}
		if item, err := c.ShowMessage(conversationID(1), messageID(1)); err != nil || item.Read == nil || *item.Read != step.read {
			t.Fatalf("after mark %s: %+v %v", step.value, item.Read, err)
		}
	}
}
