package inbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// minute is the sent time of agentMessage(_, i) and ownerMessage(_, i).
func minute(i int) string {
	return time.Date(2026, 12, 10, 14, i, 0, 0, time.UTC).Format(time.RFC3339)
}

func mustArchive(t *testing.T, c *Conversations, before string) ArchiveResult {
	t.Helper()
	result, err := c.Archive(before, nil)
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	return result
}

// archived reads the whole archive, page by page.
func archived(t *testing.T, c *Conversations) []ArchivedMessage {
	t.Helper()
	all, cursor := []ArchivedMessage{}, ""
	for {
		page, err := c.ArchiveList(50, cursor)
		if err != nil || len(page.Invalid) != 0 {
			t.Fatalf("archive list %+v %v", page.Invalid, err)
		}
		all = append(all, page.Items...)
		if page.NextCursor == nil {
			return all
		}
		cursor = *page.NextCursor
	}
}

func archivedKeys(t *testing.T, c *Conversations) []string {
	t.Helper()
	keys := []string{}
	for _, item := range archived(t, c) {
		keys = append(keys, item.Message.ConversationID+"/"+item.Message.MessageID)
	}
	return keys
}

// activeKeys reads message list of every conversation, page by page.
func activeKeys(t *testing.T, c *Conversations) []string {
	t.Helper()
	keys, cursor := []string{}, ""
	for {
		page, err := c.ListMessages(50, cursor)
		if err != nil || len(page.Invalid) != 0 {
			t.Fatalf("message list %+v %v", page.Invalid, err)
		}
		for _, item := range page.Items {
			keys = append(keys, item.ConversationID+"/"+item.MessageID)
		}
		if page.NextCursor == nil {
			return keys
		}
		cursor = *page.NextCursor
	}
}

func key(conversation, message int) string {
	return conversationID(conversation) + "/" + messageID(message)
}

func v2Path(root string, parts ...string) string {
	return filepath.Join(append([]string{root, "owner-1", "v2"}, parts...)...)
}

// The time is compared with sent_at_utc as the file name has it: a message
// sent at the time stays, and a run that moves nothing reads no file and
// writes nothing.
func TestArchiveMovesTheMessagesSentBeforeTheTime(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	for i := 1; i <= 6; i++ {
		mustPutMessage(t, c, agentMessage(i%2, i))
	}
	log := readFile(t, v2Path(root, "log.jsonl"))
	c.ops.fileReads = 0
	if none := mustArchive(t, c, minute(1)); none.Archived != 0 || c.ops.fileReads != 0 {
		t.Fatalf("nothing sent before the first message: %+v after %d file reads", none, c.ops.fileReads)
	}
	if _, err := os.Stat(v2Path(root, "archive")); !errors.Is(err, fs.ErrNotExist) || !bytes.Equal(log, readFile(t, v2Path(root, "log.jsonl"))) {
		t.Fatalf("a run that moved nothing wrote something: %v", err)
	}

	result := mustArchive(t, c, minute(4))
	want := ArchiveResult{ArchiveResultKindV2, SchemaVersionV2, "ply", "owner-1", "2026-12-10T14:04:00.000000000Z", nil, 3, []InvalidEntry{}}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("result %+v", result)
	}
	if got := archivedKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 1), key(0, 2), key(1, 3)}) {
		t.Fatalf("archived %v", got)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(0, 6), key(1, 5), key(0, 4)}) {
		t.Fatalf("active %v", got)
	}
	for i := 1; i <= 3; i++ {
		_, err := c.ShowMessage(conversationID(i%2), messageID(i))
		expectClass(t, err, ClassItemNotFound)
	}
	for _, before := range []string{"", "yesterday", "2026-12-10"} {
		_, err := c.Archive(before, nil)
		expectClass(t, err, ClassInvalidArguments)
	}
}

// The events and the read mark follow the message; the conversation's
// directory goes with its last message, and follow and names stand.
func TestArchivedMessageCarriesItsEventsAndReadMark(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	owner := mustPutMessage(t, c, ownerMessage(1, 1)).Message
	agent := mustPutMessage(t, c, agentMessage(1, 2)).Message
	first := mustPutEvent(t, c, eventRequest(1, 1, "queued")).Event
	second := mustPutEvent(t, c, eventRequest(1, 2, "delivered")).Event
	if _, err := c.MarkMessage(conversationID(1), messageID(2), MarkRead); err != nil {
		t.Fatal(err)
	}
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))

	c.now = func() time.Time { return fixedNow.Add(time.Hour) }
	mustArchive(t, c, minute(10))
	at := "2026-11-11T16:00:00.000000000Z"
	want := []ArchivedMessage{
		{ArchivedMessageKindV2, SchemaVersionV2, at, owner, []Event{first, second}, nil},
		{ArchivedMessageKindV2, SchemaVersionV2, at, agent, []Event{}, &ReadMarkV2{ReadMarkKindV2, SchemaVersionV2, conversationID(1), messageID(2), "2026-11-11T15:00:00.000000000Z"}},
	}
	if got := archived(t, c); !reflect.DeepEqual(got, want) {
		t.Fatalf("archived %+v", got)
	}
	if _, err := os.Stat(v2Path(root, "c", conversationID(1))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the directory of a conversation without messages is still there: %v", err)
	}
	follow, err := c.FollowList()
	if err != nil || len(follow.Conversations) != 1 {
		t.Fatalf("follow %+v %v", follow, err)
	}
	names, err := c.NameList()
	if err != nil || len(names.Names) != 1 || names.Names[0].Name != "plyapp" {
		t.Fatalf("names %+v %v", names, err)
	}
}

// A second run with the same time moves nothing and leaves the log alone.
func TestArchiveAgainMovesNothing(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	for i := 1; i <= 3; i++ {
		mustPutMessage(t, c, agentMessage(1, i))
	}
	if first := mustArchive(t, c, minute(3)); first.Archived != 2 {
		t.Fatalf("first run %+v", first)
	}
	cursor := mustChanges(t, c, "", 100).NextCursor
	if again := mustArchive(t, c, minute(3)); again.Archived != 0 {
		t.Fatalf("second run %+v", again)
	}
	if page := mustChanges(t, c, cursor, 100); len(page.Changes) != 0 {
		t.Fatalf("the cursor after the first run gives %+v", page)
	}
	if got := archivedKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 1), key(1, 2)}) {
		t.Fatalf("archived %v", got)
	}
}

var errStopped = errors.New("stopped")

// A run that stops after the archive line is written leaves the message whole
// and active. The next run archives it again: twice in the archive, never lost.
func TestArchiveStoppedBeforeTheRemovalKeepsTheMessageAndTheNextRunDuplicatesIt(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	mustPutEvent(t, c, eventRequest(1, 1, "queued"))
	c.remove = func(string) error { return errStopped }
	_, err := c.Archive(minute(10), nil)
	expectClass(t, err, ClassIOError)
	if item, err := c.ShowMessage(conversationID(1), messageID(1)); err != nil || item.LastEvent == nil {
		t.Fatalf("the message after the stopped run %+v %v", item, err)
	}
	if got := archivedKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 1)}) {
		t.Fatalf("archived after the stopped run %v", got)
	}

	c.remove = os.Remove
	if again := mustArchive(t, c, minute(10)); again.Archived != 1 {
		t.Fatalf("next run %+v", again)
	}
	items := archived(t, c)
	if len(items) != 2 || !reflect.DeepEqual(items[0].Message, items[1].Message) || len(items[0].Events) != 1 || len(items[1].Events) != 1 {
		t.Fatalf("archive after the next run %+v", items)
	}
	_, err = c.ShowMessage(conversationID(1), messageID(1))
	expectClass(t, err, ClassItemNotFound)
}

// The message file is removed first. A run that stops after it leaves the
// events and the mark behind; a message put again with the same key starts
// without them.
func TestArchiveStoppedAfterTheMessageFileLeavesNothingToANewMessage(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	mustPutEvent(t, c, eventRequest(1, 1, "delivered"))
	if _, err := c.MarkMessage(conversationID(1), messageID(1), MarkRead); err != nil {
		t.Fatal(err)
	}
	removed := 0
	c.remove = func(path string) error {
		if removed++; removed > 1 {
			return errStopped
		}
		return os.Remove(path)
	}
	_, err := c.Archive(minute(10), nil)
	expectClass(t, err, ClassIOError)
	_, err = c.ShowMessage(conversationID(1), messageID(1))
	expectClass(t, err, ClassItemNotFound)

	c.remove = os.Remove
	if put := mustPutMessage(t, c, agentMessage(1, 1)); put.Effect != EffectCreated {
		t.Fatalf("put again %+v", put)
	}
	item, err := c.ShowMessage(conversationID(1), messageID(1))
	if err != nil || item.LastEvent != nil || item.Read == nil || *item.Read {
		t.Fatalf("the new message has the old events or mark: %+v %v", item, err)
	}
	if event := mustPutEvent(t, c, eventRequest(1, 1, "queued")); event.Effect != EffectCreated {
		t.Fatalf("first event of the new message %+v", event)
	}
}

// A run that moved something replaces the log: an earlier cursor is
// inbox_cursor_invalid, and the new log starts with the archive line and the
// follow revision and has no line of an earlier write.
func TestArchiveReplacesTheLog(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	ids := []string{strings.Repeat("1", 32), strings.Repeat("2", 32)}
	c.newLogID = func() (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}
	for i := 1; i <= 3; i++ {
		mustPutMessage(t, c, agentMessage(1, i))
	}
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	old := mustChanges(t, c, "", 100)
	mustArchive(t, c, minute(3))

	_, err := c.Changes(old.NextCursor, 100)
	expectClass(t, err, ClassCursorInvalid)
	fresh := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(fresh), []string{ChangeArchive, ChangeFollow}) || len(fresh.Invalid) != 0 ||
		*fresh.Changes[0].Archive != (ArchiveChange{"2026-12-10T14:03:00.000000000Z", nil}) || fresh.Changes[1].Follow.Revision != 1 {
		t.Fatalf("the new log %+v", fresh)
	}
	log := string(readFile(t, v2Path(root, "log.jsonl")))
	if !strings.Contains(log, strings.Repeat("2", 32)) || strings.Contains(log, "msg_") {
		t.Fatalf("the new log:\n%s", log)
	}
	if _, err := os.Stat(v2Path(root, "log.swap")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("log.swap after the run: %v", err)
	}
	mustPutMessage(t, c, agentMessage(1, 4))
	if next := mustChanges(t, c, fresh.NextCursor, 100); !reflect.DeepEqual(changeTypes(next), []string{ChangeMessage}) {
		t.Fatalf("a write after the run %+v", next)
	}
}

// A run that stops before it replaced the log leaves the old log; the next
// run replaces it although it moves nothing.
func TestArchiveStoppedBeforeTheLogIsReplacedIsFinishedByTheNextRun(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	cursor := mustChanges(t, c, "", 100).NextCursor
	replace := c.replace
	c.replace = func(path string, contents []byte, mode os.FileMode) error {
		if filepath.Base(path) == "log.jsonl" {
			return errStopped
		}
		return replace(path, contents, mode)
	}
	_, err := c.Archive(minute(10), nil)
	expectClass(t, err, ClassIOError)
	if got := archivedKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 1)}) {
		t.Fatalf("archived %v", got)
	}
	mustChanges(t, c, cursor, 100)

	c.replace = replace
	if again := mustArchive(t, c, minute(10)); again.Archived != 0 {
		t.Fatalf("next run %+v", again)
	}
	_, err = c.Changes(cursor, 100)
	expectClass(t, err, ClassCursorInvalid)
}

// The new log carries the follow revision, so a set that replaces a broken
// follow.json after a run never goes back.
func TestFollowRevisionNeverGoesBackAfterArchive(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	mustFollow(t)(c.FollowAdd(conversationID(2)))
	mustPutMessage(t, c, agentMessage(1, 1))
	mustArchive(t, c, minute(10))
	if err := os.WriteFile(v2Path(root, "follow.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if set := mustFollow(t)(c.FollowSet([]string{conversationID(3)})); set.Follow.Revision != 3 {
		t.Fatalf("revision after the replaced log %+v", set)
	}
}

// An event or a mark for an archived message is inbox_item_not_found and
// leaves no directory; the same key put again is created and active until the
// next run.
func TestWritesToAnArchivedMessage(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	mustArchive(t, c, minute(10))
	_, err := c.PutEvent(eventRequest(1, 1, "queued"))
	expectClass(t, err, ClassItemNotFound)
	_, err = c.MarkMessage(conversationID(1), messageID(1), MarkRead)
	expectClass(t, err, ClassItemNotFound)
	if entries, err := os.ReadDir(v2Path(root, "c")); err != nil || len(entries) != 0 {
		t.Fatalf("directories after writes to an archived message: %v %v", entries, err)
	}

	if put := mustPutMessage(t, c, agentMessage(1, 1)); put.Effect != EffectCreated {
		t.Fatalf("put again %+v", put)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 1)}) {
		t.Fatalf("active %v", got)
	}
	if next := mustArchive(t, c, minute(10)); next.Archived != 1 {
		t.Fatalf("next run %+v", next)
	}
	if got := archivedKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 1), key(1, 1)}) {
		t.Fatalf("archived %v", got)
	}
}

// archive list pages through the month files in order with a cursor bound to
// project and owner, and reads a line of more than 64 KiB.
func TestArchiveListPagesThroughTheMonthsAndReadsLongLines(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	if empty, err := c.ArchiveList(10, ""); err != nil || empty.Kind != ArchiveListKindV2 || empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != nil {
		t.Fatalf("no archive %+v %v", empty, err)
	}
	long := agentMessage(1, 1)
	long.Text = strings.Repeat("😀", 32000)
	earlier := agentMessage(2, 2)
	earlier.SentAtUTC = "2026-11-30T23:59:59Z"
	for _, req := range []MessagePutRequest{long, earlier, agentMessage(1, 3), agentMessage(2, 4), agentMessage(1, 5)} {
		mustPutMessage(t, c, req)
	}
	mustArchive(t, c, minute(10))
	entries, err := os.ReadDir(v2Path(root, "archive"))
	if err != nil || len(entries) != 2 || entries[0].Name() != "2026-11.jsonl" || entries[1].Name() != "2026-12.jsonl" {
		t.Fatalf("archive files %v %v", entries, err)
	}
	if info, err := os.Stat(v2Path(root, "archive", "2026-12.jsonl")); err != nil || info.Size() < 100<<10 {
		t.Fatalf("the long line is not long: %v", err)
	}

	first, err := c.ArchiveList(2, "")
	if err != nil || first.Limit != 2 || first.Cursor != nil || first.NextCursor == nil || len(first.Items) != 2 ||
		first.Items[0].Message.MessageID != messageID(2) || first.Items[1].Message.Text != long.Text {
		t.Fatalf("first page %v", err)
	}
	second, err := c.ArchiveList(2, *first.NextCursor)
	if err != nil || second.Cursor == nil || *second.Cursor != *first.NextCursor || second.NextCursor == nil || len(second.Items) != 2 ||
		second.Items[0].Message.MessageID != messageID(3) || second.Items[1].Message.MessageID != messageID(4) {
		t.Fatalf("second page %+v %v", second, err)
	}
	third, err := c.ArchiveList(2, *second.NextCursor)
	if err != nil || third.NextCursor != nil || len(third.Items) != 1 || third.Items[0].Message.MessageID != messageID(5) {
		t.Fatalf("third page %+v %v", third, err)
	}

	_, err = newTestConversations(t, root, "owner-2").ArchiveList(2, *first.NextCursor)
	expectClass(t, err, ClassInvalidArguments)
	_, err = c.ArchiveList(2, "x")
	expectClass(t, err, ClassInvalidArguments)
	for _, limit := range []int{0, 51} {
		_, err = c.ArchiveList(limit, "")
		expectClass(t, err, ClassInvalidArguments)
	}
}

// A line that is no archived message is listed under invalid and passed. A
// last line without its line break is a write in progress: the list stops
// before it and the next run cuts it, also when it is longer than 64 KiB. In
// an earlier month it ends only that month's part: the list goes on with the
// next month.
func TestArchiveListPassesABrokenLineAndStopsBeforeAnUnfinishedOne(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	mustPutMessage(t, c, agentMessage(1, 2))
	mustArchive(t, c, minute(10))
	file := v2Path(root, "archive", "2026-12.jsonl")
	appendBytes(t, file, "{broken}\n"+strings.Repeat("x", 100<<10))

	page, err := c.ArchiveList(10, "")
	if err != nil || len(page.Items) != 2 || len(page.Invalid) != 1 || !strings.HasPrefix(page.Invalid[0].Entry, "archive/2026-12.jsonl@") || page.NextCursor != nil {
		t.Fatalf("page with a broken and an unfinished line: %d items, %+v %v", len(page.Items), page.Invalid, err)
	}
	mustPutMessage(t, c, agentMessage(1, 3))
	mustArchive(t, c, minute(10))
	page, err = c.ArchiveList(10, "")
	if err != nil || len(page.Items) != 3 || len(page.Invalid) != 1 || page.Items[2].Message.MessageID != messageID(3) {
		t.Fatalf("page after the next run: %d items, %+v %v", len(page.Items), page.Invalid, err)
	}
	if contents := readFile(t, file); bytes.Count(contents, []byte{'\n'}) != 4 || bytes.Contains(contents, []byte("xxxx")) {
		t.Fatalf("the unfinished line was not cut: %d bytes", len(contents))
	}

	earlier := agentMessage(2, 4)
	earlier.SentAtUTC = "2026-11-30T23:59:59Z"
	mustPutMessage(t, c, earlier)
	mustArchive(t, c, minute(10))
	appendBytes(t, v2Path(root, "archive", "2026-11.jsonl"), `{"kind":"InboxArchivedMessage@2","schema_ver`)
	page, err = c.ArchiveList(10, "")
	if err != nil || len(page.Items) != 4 || len(page.Invalid) != 1 || page.Items[0].Message.MessageID != messageID(4) || page.Items[3].Message.MessageID != messageID(3) ||
		page.NextCursor != nil {
		t.Fatalf("page with an unfinished line in the earlier month: %d items, %+v %v", len(page.Items), page.Invalid, err)
	}
	first, err := c.ArchiveList(1, "")
	if err != nil || len(first.Items) != 1 || first.NextCursor == nil {
		t.Fatalf("first page %+v %v", first, err)
	}
	if rest, err := c.ArchiveList(10, *first.NextCursor); err != nil || len(rest.Items) != 3 || len(rest.Invalid) != 1 || rest.Items[0].Message.MessageID != messageID(1) {
		t.Fatalf("the page after the earlier month: %d items, %+v %v", len(rest.Items), rest.Invalid, err)
	}
}

// After a run the list of every conversation reads the directory of the
// conversations and one directory for each conversation with active messages:
// a conversation with only archived messages costs nothing.
func TestMessageListReadsOnlyConversationsWithActiveMessages(t *testing.T) {
	c := unsynced(newTestConversations(t, storeRoot(t), "owner-1"))
	for conversation := 1; conversation <= 20; conversation++ {
		for i := 0; i < 3; i++ {
			mustPutMessage(t, c, agentMessage(conversation, conversation*10+i))
		}
	}
	for i := 0; i < 4; i++ {
		mustPutMessage(t, c, agentMessage(21+i%2, 1000+i))
	}
	if result := mustArchive(t, c, minute(900)); result.Archived != 60 {
		t.Fatalf("archived %+v", result)
	}
	c.ops.dirReads, c.ops.fileReads = 0, 0
	page, err := c.ListMessages(50, "")
	if err != nil || page.TotalCount != 4 || len(page.Items) != 4 || len(page.Invalid) != 0 {
		t.Fatalf("page %+v %v", page, err)
	}
	if c.ops.dirReads != 1+2 || c.ops.fileReads > 4*3 {
		t.Fatalf("the list read %d directories and %d files", c.ops.dirReads, c.ops.fileReads)
	}
	one, err := c.ListConversation(conversationID(1), 10, "")
	if err != nil || one.TotalCount != 0 || len(one.Items) != 0 || len(one.Invalid) != 0 {
		t.Fatalf("a conversation with only archived messages %+v %v", one, err)
	}
}

// A reader that read a message file before the run removed it gets no item
// without the events: the message is gone, not a message without events.
func TestItemOfAMessageArchivedAfterItWasReadIsGone(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	stored := mustPutMessage(t, c, ownerMessage(1, 1)).Message
	mustPutEvent(t, c, eventRequest(1, 1, "delivered"))
	if _, err := c.item(stored); err != nil {
		t.Fatal(err)
	}
	mustArchive(t, c, minute(10))
	if item, err := c.item(stored); !errors.Is(err, errMessageGone) {
		t.Fatalf("item of an archived message %+v %v", item, err)
	}
}

// A run that archives a message after a reader read its events and before the
// reader checks its file: the message is gone to that reader. changes lists
// its line under invalid, show is inbox_item_not_found and the lists leave it
// out; none gives the message without its events.
func TestAMessageArchivedBeforeTheReadersCheckIsNeverGivenWithoutItsEvents(t *testing.T) {
	reads := map[string]func(*Conversations) error{
		"changes": func(c *Conversations) error {
			page, err := c.Changes("", 100)
			if err != nil || len(page.Invalid) != 1 || !strings.HasSuffix(page.Invalid[0].Error, "message file vanished") ||
				!reflect.DeepEqual(changeTypes(page), []string{ChangeEvent}) {
				return fmt.Errorf("changes %+v %v", page, err)
			}
			return nil
		},
		"show": func(c *Conversations) error {
			item, err := c.ShowMessage(conversationID(1), messageID(1))
			var inboxError *Error
			if !errors.As(err, &inboxError) || inboxError.Class != ClassItemNotFound {
				return fmt.Errorf("show %+v %v", item, err)
			}
			return nil
		},
		"list of every conversation": func(c *Conversations) error {
			if page, err := c.ListMessages(10, ""); err != nil || len(page.Items) != 0 || len(page.Invalid) != 0 {
				return fmt.Errorf("list %+v %v", page, err)
			}
			return nil
		},
		"list of one conversation": func(c *Conversations) error {
			if page, err := c.ListConversation(conversationID(1), 10, ""); err != nil || len(page.Items) != 0 || len(page.Invalid) != 0 {
				return fmt.Errorf("list %+v %v", page, err)
			}
			return nil
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			root := storeRoot(t)
			c := newTestConversations(t, root, "owner-1")
			mustPutMessage(t, c, ownerMessage(1, 1))
			mustPutEvent(t, c, eventRequest(1, 1, "delivered"))
			archiver := newTestConversations(t, root, "owner-1")
			checks := 0
			c.lstat = func(path string) (fs.FileInfo, error) {
				if checks++; checks == 1 {
					mustArchive(t, archiver, minute(10))
				}
				return os.Lstat(path)
			}
			if err := read(c); err != nil || checks == 0 {
				t.Fatalf("after %d checks of the message file: %v", checks, err)
			}
		})
	}
}

// The run moves a batch at a time and frees the lock in between: another
// store, as another process has, gets the lock at its first try.
func TestArchiveFreesTheLockBetweenBatches(t *testing.T) {
	root := storeRoot(t)
	c := unsynced(newTestConversations(t, root, "owner-1"))
	for i := 1; i <= 10; i++ {
		mustPutMessage(t, c, agentMessage(1, i))
	}
	mustPutMessage(t, c, ownerMessage(2, 100))
	other := unsynced(newTestConversations(t, root, "owner-1"))
	other.lockTimeout = 0
	c.archiveBatch = 3
	pauses := 0
	c.betweenBatches = func() {
		pauses++
		mustPutMessage(t, other, agentMessage(3, 200+pauses))
		mustPutEvent(t, other, EventRequest{conversationID(2), messageID(100), int64(pauses), "queued", "2026-12-10T15:00:00Z", WriteKindLive})
	}
	if result := mustArchive(t, c, minute(50)); result.Archived != 10 || pauses != 3 {
		t.Fatalf("archived %+v in %d batches", result, pauses+1)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(3, 203), key(3, 202), key(3, 201), key(2, 100)}) {
		t.Fatalf("active %v", got)
	}
	if item, err := c.ShowMessage(conversationID(2), messageID(100)); err != nil || item.LastEvent == nil || item.LastEvent.Number != 3 {
		t.Fatalf("the message written to between the batches %+v %v", item, err)
	}
}

// atomicUnsynced replaces files by rename without fsync, so readers in other
// goroutines never see half a file and the test stays fast.
func atomicUnsynced(c *Conversations) *Conversations {
	c.replace = func(path string, contents []byte, mode os.FileMode) error {
		temporary := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp")
		if err := os.WriteFile(temporary, contents, mode); err != nil {
			return err
		}
		return os.Rename(temporary, path)
	}
	c.syncLog = func(*os.File) error { return nil }
	return c
}

// Writers and a reader run freely while a run archives, each with its own
// store as separate processes have. Every write is stored, every old message
// is archived once, and the reader never gets an invalid entry or an old
// message without its event. The test waits for the goroutines, not for time.
func TestArchiveWhileOthersWriteAndReadLosesNothing(t *testing.T) {
	root := storeRoot(t)
	const old, writers, each = 120, 4, 15
	seed := unsynced(newTestConversations(t, root, "owner-1"))
	for i := 1; i <= old; i++ {
		mustPutMessage(t, seed, ownerMessage(i%6, i))
		mustPutEvent(t, seed, EventRequest{conversationID(i % 6), messageID(i), 1, "delivered", "2026-12-10T15:00:00Z", WriteKindLive})
	}
	open := func() *Conversations {
		c, err := OpenConversations(root, "ply", "owner-1")
		if err != nil {
			t.Fatal(err)
		}
		c.lockTimeout = 1 << 62 // never busy
		return atomicUnsynced(c)
	}
	failures := make(chan error, writers*each+1)
	var writing, reading sync.WaitGroup
	for w := 0; w < writers; w++ {
		writing.Add(1)
		go func(w int, c *Conversations) {
			defer writing.Done()
			for i := 0; i < each; i++ {
				message := 1000 + w*100 + i
				if _, err := c.PutMessage(ownerMessage(10+w, message)); err != nil {
					failures <- fmt.Errorf("writer %d message %d: %w", w, i, err)
				}
				if _, err := c.PutEvent(EventRequest{conversationID(10 + w), messageID(message), 1, "queued", "2026-12-10T15:00:00Z", WriteKindLive}); err != nil {
					failures <- fmt.Errorf("writer %d event %d: %w", w, i, err)
				}
			}
		}(w, open())
	}
	done := make(chan struct{})
	reading.Add(1)
	go func(c *Conversations) {
		defer reading.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			cursor := ""
			for {
				page, err := c.ListMessages(50, cursor)
				if err != nil || len(page.Invalid) != 0 {
					failures <- fmt.Errorf("list while archiving: %+v %v", page.Invalid, err)
					return
				}
				for _, item := range page.Items {
					if item.SentAtUTC < "2026-12-10T17" && item.LastEvent == nil {
						failures <- fmt.Errorf("old message %s without its event", item.MessageID)
						return
					}
				}
				if page.NextCursor == nil {
					break
				}
				cursor = *page.NextCursor
			}
		}
	}(open())

	archiver := open()
	archiver.archiveBatch, archiver.betweenBatches = 7, runtime.Gosched
	result, err := archiver.Archive(minute(500), nil)
	writing.Wait()
	close(done)
	reading.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	if err != nil || result.Archived != old || len(result.Invalid) != 0 {
		t.Fatalf("archive %+v %v", result, err)
	}
	c := newTestConversations(t, root, "owner-1")
	moved := archivedKeys(t, c)
	sort.Strings(moved)
	want := []string{}
	for i := 1; i <= old; i++ {
		want = append(want, key(i%6, i))
	}
	sort.Strings(want)
	if !reflect.DeepEqual(moved, want) {
		t.Fatalf("%d archived, want each of %d once", len(moved), old)
	}
	if active := activeKeys(t, c); len(active) != writers*each {
		t.Fatalf("%d active messages, want %d", len(active), writers*each)
	}
}

// An archive line needs a canonical before_utc and nothing else, and no other
// line has one.
func TestChangesListBrokenArchiveLinesUnderInvalid(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))
	lines := []string{
		`{"type":"archive","before_utc":"2026-12-10T14:00:00.000000000Z"}`,
		`{"type":"archive"}`,
		`{"type":"archive","before_utc":"2026-12-10T14:00:00Z"}`,
		`{"type":"archive","before_utc":"2026-12-10T14:00:00.000000000Z","revision":1}`,
		`{"type":"follow","revision":1,"before_utc":"2026-12-10T14:00:00.000000000Z"}`,
	}
	appendBytes(t, v2Path(root, "log.jsonl"), strings.Join(lines, "\n")+"\n")
	changes := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(changes), []string{ChangeName, ChangeArchive}) || len(changes.Invalid) != 4 {
		t.Fatalf("changes %+v", changes)
	}
}

// The archive fixtures are produced by the real store with a fixed clock and
// fixed log IDs and decoded back with the production types.
func TestArchiveFixturesMatchStoreBehaviour(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	ids := []string{"0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"}
	c.newLogID = func() (string, error) {
		id := ids[0]
		ids = ids[1:]
		return id, nil
	}
	owner, err := DecodeMessagePutRequest(readFile(t, filepath.Join(fixtureDirectoryV2, "message-put-request.json")))
	if err != nil {
		t.Fatal(err)
	}
	mustPutMessage(t, c, owner)
	mustPutEvent(t, c, EventRequest{owner.ConversationID, owner.MessageID, 1, "submit_attempting", "2026-12-10T14:00:01Z", WriteKindLive})
	agent := agentMessage(1, 2)
	mustPutMessage(t, c, agent)
	if _, err := c.MarkMessage(agent.ConversationID, agent.MessageID, MarkRead); err != nil {
		t.Fatal(err)
	}
	mustFollow(t)(c.FollowAdd(owner.ConversationID))
	result := mustArchive(t, c, "2026-12-10T15:00:00Z")
	list, err := c.ArchiveList(2, "")
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]any{"archive-result.json": result, "archive-list.json": list, "changes-archive.json": mustChanges(t, c, "", 100)}
	for name, value := range outputs {
		encoded, err := encodeJSON(value)
		if err != nil {
			t.Fatal(err)
		}
		if *updateFixtures {
			writeFixtureV2(t, name, encoded)
		}
		fixture := readFile(t, filepath.Join(fixtureDirectoryV2, name))
		if !bytes.Equal(fixture, encoded) {
			t.Fatalf("%s differs from store output:\n%s", name, encoded)
		}
		decoded := reflect.New(reflect.TypeOf(value))
		decoder := json.NewDecoder(bytes.NewReader(fixture))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(decoded.Interface()); err != nil || !reflect.DeepEqual(decoded.Elem().Interface(), value) {
			t.Fatalf("%s does not decode back with %T: %v", name, value, err)
		}
	}
}

// With an answer source only that source's messages move; the others stay
// active, and the archive change in the new log names the source.
func TestArchiveOfOneAnswerSourceLeavesTheOtherMessages(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	loop := func(conversation, i int) MessagePutRequest {
		m := agentMessage(conversation, i)
		m.AnswerSource, m.Provider = strPtr("ply.loop"), strPtr("ply")
		return m
	}
	for _, m := range []MessagePutRequest{agentMessage(0, 1), loop(0, 2), loop(1, 3), ownerMessage(0, 4), loop(1, 9)} {
		mustPutMessage(t, c, m)
	}
	source := "ply.loop"
	result, err := c.Archive(minute(5), &source)
	if err != nil || result.Archived != 2 || result.AnswerSource == nil || *result.AnswerSource != source {
		t.Fatalf("result %+v %v", result, err)
	}
	if got := archivedKeys(t, c); !reflect.DeepEqual(got, []string{key(0, 2), key(1, 3)}) {
		t.Fatalf("archived %v", got)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 9), key(0, 4), key(0, 1)}) {
		t.Fatalf("active %v", got)
	}
	changes, err := c.Changes("", 10)
	if err != nil || len(changes.Changes) == 0 || changes.Changes[0].Archive == nil ||
		changes.Changes[0].Archive.AnswerSource == nil || *changes.Changes[0].Archive.AnswerSource != source {
		t.Fatalf("changes %+v %v", changes, err)
	}
	for _, bad := range []string{"", "has space"} {
		_, err := c.Archive(minute(5), &bad)
		expectClass(t, err, ClassInvalidArguments)
	}
}
