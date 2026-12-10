package inbox

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func eventRequest(message, number int, state string) EventRequest {
	return EventRequest{ConversationID: conversationID(1), MessageID: messageID(message), Number: int64(number), State: state,
		OccurredAtUTC: "2026-12-10T15:00:00Z", WriteKind: WriteKindLive}
}

func mustPutEvent(t *testing.T, c *Conversations, req EventRequest) EventPutResult {
	t.Helper()
	result, err := c.PutEvent(req)
	if err != nil {
		t.Fatalf("event %d %s: %v", req.Number, req.State, err)
	}
	return result
}

// P4: the number of a new event is one more than the last; the same number
// and content as the last is unchanged; anything else is a conflict.
func TestEventNumbersFollowTheLastEvent(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	first := mustPutEvent(t, c, eventRequest(1, 1, "submit_attempting"))
	want := Event{EventKindV2, SchemaVersionV2, conversationID(1), messageID(1), 1, "submit_attempting", "2026-12-10T15:00:00.000000000Z", WriteKindLive,
		"2026-11-11T15:00:00.000000000Z"}
	if first.Kind != EventPutResultKindV2 || first.Effect != EffectCreated || first.Event != want {
		t.Fatalf("first event %+v", first)
	}
	if again := mustPutEvent(t, c, eventRequest(1, 1, "submit_attempting")); again.Effect != EffectUnchanged || again.Event != want {
		t.Fatalf("replay %+v", again)
	}
	for _, req := range []EventRequest{eventRequest(1, 1, "started"), eventRequest(1, 3, "started"), eventRequest(1, 0, "started")} {
		_, err := c.PutEvent(req)
		if req.Number == 0 {
			expectClass(t, err, ClassInvalidArguments)
			continue
		}
		expectClass(t, err, ClassConflict)
	}
	mustPutEvent(t, c, eventRequest(1, 2, "delivery_unknown"))
	// An earlier event is no longer the last, so repeating it conflicts.
	_, err := c.PutEvent(eventRequest(1, 1, "submit_attempting"))
	expectClass(t, err, ClassConflict)
	item, err := c.ShowMessage(conversationID(1), messageID(1))
	if err != nil || item.LastEvent == nil || item.LastEvent.Number != 2 || item.LastEvent.State != "delivery_unknown" {
		t.Fatalf("item %+v %v", item, err)
	}
}

// C: Ply checks only the form of a state; plyapp-server owns the words.
func TestEventStateIsCheckedOnlyForItsForm(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	mustPutEvent(t, c, eventRequest(1, 1, "a_state_ply_does_not_know"))
	for _, state := range []string{"", "Started", "1st", "two words", "x-y"} {
		_, err := c.PutEvent(eventRequest(1, 2, state))
		expectClass(t, err, ClassInvalidArguments)
	}
}

func TestEventNeedsAnExistingMessage(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	_, err := c.PutEvent(eventRequest(1, 1, "stored"))
	expectClass(t, err, ClassItemNotFound)
}

func TestImportedEventsKeepTheirHistoricalTime(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	req := eventRequest(1, 1, "answered")
	req.OccurredAtUTC, req.WriteKind = "2025-03-01T08:00:01Z", WriteKindImport
	event := mustPutEvent(t, c, req).Event
	if event.OccurredAtUTC != "2025-03-01T08:00:01.000000000Z" || event.WriteKind != WriteKindImport || event.RecordedAtUTC != "2026-11-11T15:00:00.000000000Z" {
		t.Fatalf("imported event %+v", event)
	}
	// write_kind is provenance, not content.
	req.WriteKind = WriteKindLive
	if again := mustPutEvent(t, c, req); again.Effect != EffectUnchanged {
		t.Fatalf("replay with another write kind %+v", again)
	}
	req.WriteKind = "copy"
	req.Number = 2
	_, err := c.PutEvent(req)
	expectClass(t, err, ClassInvalidArguments)
}

func TestEventsAreChanges(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	cursor := mustChanges(t, c, "", 100).NextCursor
	event := mustPutEvent(t, c, eventRequest(1, 1, "queued")).Event
	changes := mustChanges(t, c, cursor, 100)
	if !reflect.DeepEqual(changeTypes(changes), []string{ChangeEvent}) || *changes.Changes[0].Event != event {
		t.Fatalf("changes %+v", changes)
	}
}

// A crash can leave an event line without its line break: readers ignore it
// and the next event write cuts it.
func TestAnUnfinishedEventLineIsCutByTheNextEvent(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	mustPutEvent(t, c, eventRequest(1, 1, "queued"))
	appendBytes(t, filepath.Join(root, "owner-1", "v2", "c", conversationID(1), "e", messageID(1)+".jsonl"), `{"kind":"InboxEvent@2","num`)
	if item, err := c.ShowMessage(conversationID(1), messageID(1)); err != nil || item.LastEvent.Number != 1 {
		t.Fatalf("item %+v %v", item, err)
	}
	mustPutEvent(t, c, eventRequest(1, 2, "started"))
	contents, err := os.ReadFile(filepath.Join(root, "owner-1", "v2", "c", conversationID(1), "e", messageID(1)+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := len(splitLines(contents)); lines != 2 {
		t.Fatalf("%d event lines: %s", lines, contents)
	}
}

func splitLines(contents []byte) []string {
	lines := []string{}
	start := 0
	for i, b := range contents {
		if b == '\n' {
			lines = append(lines, string(contents[start:i]))
			start = i + 1
		}
	}
	return lines
}

// A message whose event file is broken is invalid in show, list and changes
// alike, so no reader takes it for a message without events; an event file
// that cannot be read now stops changes before the message.
func TestAMessageWithABrokenEventFileIsInvalidEverywhere(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	mustPutEvent(t, c, eventRequest(1, 1, "queued"))
	events := filepath.Join(root, "owner-1", "v2", "c", conversationID(1), "e", messageID(1)+".jsonl")

	chmod(t, events, 0)
	_, err := c.Changes("", 100)
	expectClass(t, err, ClassIOError)
	chmod(t, events, 0o600)

	appendBytes(t, events, "{\"kind\":\"other\"}\n")
	_, err = c.ShowMessage(conversationID(1), messageID(1))
	expectClass(t, err, ClassItemInvalid)
	if list, err := c.ListConversation(conversationID(1), 10, ""); err != nil || len(list.Items) != 0 || len(list.Invalid) != 1 {
		t.Fatalf("list %+v %v", list, err)
	}
	changes := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(changes), []string{ChangeEvent}) || len(changes.Invalid) != 1 {
		t.Fatalf("changes %+v", changes)
	}
}
