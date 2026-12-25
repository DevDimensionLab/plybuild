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
	"strings"
	"sync"
	"testing"
	"time"
)

// minute is the sent time of agentMessage(_, i) and ownerMessage(_, i).
func minute(i int) string {
	return time.Date(2026, 12, 10, 14, i, 0, 0, time.UTC).Format(time.RFC3339)
}

func mustDelete(t *testing.T, c *Conversations, before string) DeleteResult {
	t.Helper()
	result, err := c.Delete(before, nil)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	return result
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
// sent at the time stays, and a run that deletes nothing reads no file and
// writes nothing.
func TestDeleteRemovesTheMessagesSentBeforeTheTime(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	for i := 1; i <= 6; i++ {
		mustPutMessage(t, c, agentMessage(i%2, i))
	}
	log := readFile(t, v2Path(root, "log.jsonl"))
	c.ops.fileReads = 0
	if none := mustDelete(t, c, minute(1)); none.Deleted != 0 || c.ops.fileReads != 0 {
		t.Fatalf("nothing sent before the first message: %+v after %d file reads", none, c.ops.fileReads)
	}
	if !bytes.Equal(log, readFile(t, v2Path(root, "log.jsonl"))) {
		t.Fatal("a run that deleted nothing wrote the log")
	}

	result := mustDelete(t, c, minute(4))
	want := DeleteResult{DeleteResultKindV2, SchemaVersionV2, "ply", "owner-1", "2026-12-10T14:04:00.000000000Z", nil, 3, []InvalidEntry{}}
	if !reflect.DeepEqual(result, want) {
		t.Fatalf("result %+v", result)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(0, 6), key(1, 5), key(0, 4)}) {
		t.Fatalf("active %v", got)
	}
	for i := 1; i <= 3; i++ {
		_, err := c.ShowMessage(conversationID(i%2), messageID(i))
		expectClass(t, err, ClassItemNotFound)
	}
	for _, before := range []string{"", "yesterday", "2026-12-10"} {
		_, err := c.Delete(before, nil)
		expectClass(t, err, ClassInvalidArguments)
	}
}

// The events and the read mark go with the message; the conversation's
// directory goes with its last message, and follow and names stand.
func TestDeleteRemovesTheEventsAndReadMark(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	mustPutMessage(t, c, agentMessage(1, 2))
	mustPutEvent(t, c, eventRequest(1, 1, "queued"))
	mustPutEvent(t, c, eventRequest(1, 2, "delivered"))
	if _, err := c.MarkMessage(conversationID(1), messageID(2), MarkRead); err != nil {
		t.Fatal(err)
	}
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))

	if result := mustDelete(t, c, minute(10)); result.Deleted != 2 {
		t.Fatalf("result %+v", result)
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

// A second run with the same time deletes nothing and leaves the log alone.
func TestDeleteAgainRemovesNothing(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	for i := 1; i <= 3; i++ {
		mustPutMessage(t, c, agentMessage(1, i))
	}
	if first := mustDelete(t, c, minute(3)); first.Deleted != 2 {
		t.Fatalf("first run %+v", first)
	}
	cursor := mustChanges(t, c, "", 100).NextCursor
	if again := mustDelete(t, c, minute(3)); again.Deleted != 0 {
		t.Fatalf("second run %+v", again)
	}
	if page := mustChanges(t, c, cursor, 100); len(page.Changes) != 0 {
		t.Fatalf("the cursor after the first run gives %+v", page)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 3)}) {
		t.Fatalf("active %v", got)
	}
}

var errStopped = errors.New("stopped")

// A run that stops before it removed the message file leaves the message
// whole and active; the next run deletes it.
func TestDeleteStoppedBeforeTheRemovalKeepsTheMessage(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, ownerMessage(1, 1))
	mustPutEvent(t, c, eventRequest(1, 1, "queued"))
	c.remove = func(string) error { return errStopped }
	_, err := c.Delete(minute(10), nil)
	expectClass(t, err, ClassIOError)
	if item, err := c.ShowMessage(conversationID(1), messageID(1)); err != nil || item.LastEvent == nil {
		t.Fatalf("the message after the stopped run %+v %v", item, err)
	}

	c.remove = os.Remove
	if again := mustDelete(t, c, minute(10)); again.Deleted != 1 {
		t.Fatalf("next run %+v", again)
	}
	_, err = c.ShowMessage(conversationID(1), messageID(1))
	expectClass(t, err, ClassItemNotFound)
}

// The message file is removed first. A run that stops after it leaves the
// events and the mark behind; a message put again with the same key starts
// without them.
func TestDeleteStoppedAfterTheMessageFileLeavesNothingToANewMessage(t *testing.T) {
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
	_, err := c.Delete(minute(10), nil)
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
// inbox_cursor_invalid, and the new log starts with the delete line and the
// follow revision and has no line of an earlier write.
func TestDeleteReplacesTheLog(t *testing.T) {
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
	mustDelete(t, c, minute(3))

	_, err := c.Changes(old.NextCursor, 100)
	expectClass(t, err, ClassCursorInvalid)
	fresh := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(fresh), []string{ChangeDelete, ChangeFollow}) || len(fresh.Invalid) != 0 ||
		*fresh.Changes[0].Delete != (DeleteChange{"2026-12-10T14:03:00.000000000Z", nil}) || fresh.Changes[1].Follow.Revision != 1 {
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
// run replaces it although it deletes nothing.
func TestDeleteStoppedBeforeTheLogIsReplacedIsFinishedByTheNextRun(t *testing.T) {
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
	_, err := c.Delete(minute(10), nil)
	expectClass(t, err, ClassIOError)
	if got := activeKeys(t, c); len(got) != 0 {
		t.Fatalf("active %v", got)
	}
	mustChanges(t, c, cursor, 100)

	c.replace = replace
	if again := mustDelete(t, c, minute(10)); again.Deleted != 0 {
		t.Fatalf("next run %+v", again)
	}
	_, err = c.Changes(cursor, 100)
	expectClass(t, err, ClassCursorInvalid)
}

// The new log carries the follow revision, so a set that replaces a broken
// follow.json after a run never goes back.
func TestFollowRevisionNeverGoesBackAfterDelete(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	mustFollow(t)(c.FollowAdd(conversationID(2)))
	mustPutMessage(t, c, agentMessage(1, 1))
	mustDelete(t, c, minute(10))
	if err := os.WriteFile(v2Path(root, "follow.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if set := mustFollow(t)(c.FollowSet([]string{conversationID(3)})); set.Follow.Revision != 3 {
		t.Fatalf("revision after the replaced log %+v", set)
	}
}

// An event or a mark for a deleted message is inbox_item_not_found and
// leaves no directory; the same key put again is created and active until the
// next run.
func TestWritesToADeletedMessage(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	mustDelete(t, c, minute(10))
	_, err := c.PutEvent(eventRequest(1, 1, "queued"))
	expectClass(t, err, ClassItemNotFound)
	_, err = c.MarkMessage(conversationID(1), messageID(1), MarkRead)
	expectClass(t, err, ClassItemNotFound)
	if entries, err := os.ReadDir(v2Path(root, "c")); err != nil || len(entries) != 0 {
		t.Fatalf("directories after writes to a deleted message: %v %v", entries, err)
	}

	if put := mustPutMessage(t, c, agentMessage(1, 1)); put.Effect != EffectCreated {
		t.Fatalf("put again %+v", put)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 1)}) {
		t.Fatalf("active %v", got)
	}
	if next := mustDelete(t, c, minute(10)); next.Deleted != 1 {
		t.Fatalf("next run %+v", next)
	}
}

// After a run the list of every conversation reads the directory of the
// conversations and one directory for each conversation with active messages:
// a conversation with only deleted messages costs nothing.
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
	if result := mustDelete(t, c, minute(900)); result.Deleted != 60 {
		t.Fatalf("deleted %+v", result)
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
		t.Fatalf("a conversation with only deleted messages %+v %v", one, err)
	}
}

// A reader that read a message file before the run removed it gets no item
// without the events: the message is gone, not a message without events.
func TestItemOfAMessageDeletedAfterItWasReadIsGone(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	stored := mustPutMessage(t, c, ownerMessage(1, 1)).Message
	mustPutEvent(t, c, eventRequest(1, 1, "delivered"))
	if _, err := c.item(stored); err != nil {
		t.Fatal(err)
	}
	mustDelete(t, c, minute(10))
	if item, err := c.item(stored); !errors.Is(err, errMessageGone) {
		t.Fatalf("item of a deleted message %+v %v", item, err)
	}
}

// A run that deletes a message after a reader read its events and before the
// reader checks its file: the message is gone to that reader. changes lists
// its line under invalid, show is inbox_item_not_found and the lists leave it
// out; none gives the message without its events.
func TestAMessageDeletedBeforeTheReadersCheckIsNeverGivenWithoutItsEvents(t *testing.T) {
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
			deleter := newTestConversations(t, root, "owner-1")
			checks := 0
			c.lstat = func(path string) (fs.FileInfo, error) {
				if checks++; checks == 1 {
					mustDelete(t, deleter, minute(10))
				}
				return os.Lstat(path)
			}
			if err := read(c); err != nil || checks == 0 {
				t.Fatalf("after %d checks of the message file: %v", checks, err)
			}
		})
	}
}

// The run deletes a batch at a time and frees the lock in between: another
// store, as another process has, gets the lock at its first try.
func TestDeleteFreesTheLockBetweenBatches(t *testing.T) {
	root := storeRoot(t)
	c := unsynced(newTestConversations(t, root, "owner-1"))
	for i := 1; i <= 10; i++ {
		mustPutMessage(t, c, agentMessage(1, i))
	}
	mustPutMessage(t, c, ownerMessage(2, 100))
	other := unsynced(newTestConversations(t, root, "owner-1"))
	other.lockTimeout = 0
	c.deleteBatch = 3
	pauses := 0
	c.betweenBatches = func() {
		pauses++
		mustPutMessage(t, other, agentMessage(3, 200+pauses))
		mustPutEvent(t, other, EventRequest{conversationID(2), messageID(100), int64(pauses), "queued", "2026-12-10T15:00:00Z", WriteKindLive})
	}
	if result := mustDelete(t, c, minute(50)); result.Deleted != 10 || pauses != 3 {
		t.Fatalf("deleted %+v in %d batches", result, pauses+1)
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

// Writers and a reader run freely while a run deletes, each with its own
// store as separate processes have. Every write is stored, every old message
// is deleted, and the reader never gets an invalid entry or an old
// message without its event. The test waits for the goroutines, not for time.
func TestDeleteWhileOthersWriteAndReadLosesNothing(t *testing.T) {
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
					failures <- fmt.Errorf("list while deleting: %+v %v", page.Invalid, err)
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

	deleter := open()
	deleter.deleteBatch, deleter.betweenBatches = 7, runtime.Gosched
	result, err := deleter.Delete(minute(500), nil)
	writing.Wait()
	close(done)
	reading.Wait()
	close(failures)
	for failure := range failures {
		t.Error(failure)
	}
	if err != nil || result.Deleted != old || len(result.Invalid) != 0 {
		t.Fatalf("delete %+v %v", result, err)
	}
	c := newTestConversations(t, root, "owner-1")
	if active := activeKeys(t, c); len(active) != writers*each {
		t.Fatalf("%d active messages, want %d", len(active), writers*each)
	}
}

// A delete line needs a canonical before_utc and nothing else, and no other
// line has one.
func TestChangesListBrokenDeleteLinesUnderInvalid(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustName(t)(c.NameSet(conversationID(1), "plyapp"))
	lines := []string{
		`{"type":"delete","before_utc":"2026-12-10T14:00:00.000000000Z"}`,
		`{"type":"delete"}`,
		`{"type":"delete","before_utc":"2026-12-10T14:00:00Z"}`,
		`{"type":"delete","before_utc":"2026-12-10T14:00:00.000000000Z","revision":1}`,
		`{"type":"follow","revision":1,"before_utc":"2026-12-10T14:00:00.000000000Z"}`,
	}
	appendBytes(t, v2Path(root, "log.jsonl"), strings.Join(lines, "\n")+"\n")
	changes := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(changes), []string{ChangeName, ChangeDelete}) || len(changes.Invalid) != 4 {
		t.Fatalf("changes %+v", changes)
	}
}

// The delete fixtures are produced by the real store with a fixed clock and
// fixed log IDs and decoded back with the production types.
func TestDeleteFixturesMatchStoreBehaviour(t *testing.T) {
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
	result := mustDelete(t, c, "2026-12-10T15:00:00Z")
	outputs := map[string]any{"delete-result.json": result, "changes-delete.json": mustChanges(t, c, "", 100)}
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

// With an answer source only that source's messages go; the others stay
// active, and the delete change in the new log names the source.
func TestDeleteOfOneAnswerSourceLeavesTheOtherMessages(t *testing.T) {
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
	result, err := c.Delete(minute(5), &source)
	if err != nil || result.Deleted != 2 || result.AnswerSource == nil || *result.AnswerSource != source {
		t.Fatalf("result %+v %v", result, err)
	}
	if got := activeKeys(t, c); !reflect.DeepEqual(got, []string{key(1, 9), key(0, 4), key(0, 1)}) {
		t.Fatalf("active %v", got)
	}
	changes, err := c.Changes("", 10)
	if err != nil || len(changes.Changes) == 0 || changes.Changes[0].Delete == nil ||
		changes.Changes[0].Delete.AnswerSource == nil || *changes.Changes[0].Delete.AnswerSource != source {
		t.Fatalf("changes %+v %v", changes, err)
	}
	for _, bad := range []string{"", "has space"} {
		_, err := c.Delete(minute(5), &bad)
		expectClass(t, err, ClassInvalidArguments)
	}
}

// A linked e/ or r/ directory is not followed: the message is listed under
// invalid and stays, and the files of the other store the links point to stay.
func TestDeleteFollowsNoLinkedDirectory(t *testing.T) {
	otherRoot := storeRoot(t)
	other := newTestConversations(t, otherRoot, "owner-1")
	mustPutMessage(t, other, agentMessage(1, 1))
	mustPutEvent(t, other, eventRequest(1, 1, "delivered"))
	if _, err := other.MarkMessage(conversationID(1), messageID(1), MarkRead); err != nil {
		t.Fatal(err)
	}
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	for _, dir := range []string{"e", "r"} {
		if err := os.Symlink(v2Path(otherRoot, "c", conversationID(1), dir), v2Path(root, "c", conversationID(1), dir)); err != nil {
			t.Fatal(err)
		}
	}
	result := mustDelete(t, c, minute(10))
	if result.Deleted != 0 || len(result.Invalid) != 1 {
		t.Fatalf("result %+v", result)
	}
	item, err := other.ShowMessage(conversationID(1), messageID(1))
	if err != nil || item.LastEvent == nil || item.Read == nil || !*item.Read {
		t.Fatalf("the files behind the links changed: %+v %v", item, err)
	}
}
