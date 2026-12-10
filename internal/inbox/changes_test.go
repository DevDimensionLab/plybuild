package inbox

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestChangesOfAnEmptyInboxStartFromTheEmptyCursor(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	changes := mustChanges(t, c, "", 100)
	if changes.Kind != ChangesKindV2 || changes.NextCursor != "" || changes.More || len(changes.Changes) != 0 || changes.Invalid == nil {
		t.Fatalf("empty changes %+v", changes)
	}
}

func TestChangesGiveEachWriteOnceAndNothingAfterTheLast(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	stored := mustPutMessage(t, c, agentMessage(1, 1)).Message
	first := mustChanges(t, c, "", 100)
	if !reflect.DeepEqual(changeTypes(first), []string{ChangeMessage}) || !reflect.DeepEqual(*first.Changes[0].Message, stored) || first.NextCursor == "" {
		t.Fatalf("first changes %+v", first)
	}
	quiet := mustChanges(t, c, first.NextCursor, 100)
	if len(quiet.Changes) != 0 || quiet.NextCursor != first.NextCursor || quiet.More {
		t.Fatalf("no news %+v", quiet)
	}
	// A replay is logged too, so a crash between the file and the log line loses nothing.
	mustPutMessage(t, c, agentMessage(1, 1))
	mustPutMessage(t, c, ownerMessage(2, 2))
	next := mustChanges(t, c, first.NextCursor, 100)
	if len(next.Changes) != 2 || next.Changes[0].Message.MessageID != messageID(1) || next.Changes[1].Message.Direction != DirectionOwner {
		t.Fatalf("next changes %+v", next)
	}
}

func TestChangesPageByLimit(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	for i := 1; i <= 5; i++ {
		mustPutMessage(t, c, agentMessage(i, i))
	}
	var ids []string
	cursor, pages := "", 0
	for {
		page := mustChanges(t, c, cursor, 2)
		pages++
		for _, change := range page.Changes {
			ids = append(ids, change.Message.MessageID)
		}
		cursor = page.NextCursor
		if !page.More {
			break
		}
	}
	if pages != 3 || len(ids) != 5 || ids[0] != messageID(1) || ids[4] != messageID(5) {
		t.Fatalf("%d pages, ids %v", pages, ids)
	}
	for _, limit := range []int{0, 501} {
		_, err := c.Changes("", limit)
		expectClass(t, err, ClassInvalidArguments)
	}
}

func TestChangesRefuseACursorOfAnotherLog(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	cursor := mustChanges(t, c, "", 100).NextCursor
	if err := os.RemoveAll(filepath.Join(root, "owner-1", "v2")); err != nil {
		t.Fatal(err)
	}
	mustPutMessage(t, c, agentMessage(1, 1))
	_, err := c.Changes(cursor, 100)
	expectClass(t, err, ClassCursorInvalid)
	// Another owner's cursor is no cursor of this one.
	other := newTestConversations(t, root, "owner-2")
	_, err = other.Changes(cursor, 100)
	expectClass(t, err, ClassInvalidArguments)
	_, err = c.Changes("not-a-cursor", 100)
	expectClass(t, err, ClassInvalidArguments)
}

// A line without its line break is a write in progress or a crash: readers
// stop before it, and the next writer cuts it.
func TestChangesStopBeforeAnUnfinishedLineAndTheNextWriteCutsIt(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	log := filepath.Join(root, "owner-1", "v2", "log.jsonl")
	appendBytes(t, log, `{"type":"message","conv`)
	first := mustChanges(t, c, "", 100)
	if len(first.Changes) != 1 || first.More || len(first.Invalid) != 0 {
		t.Fatalf("changes with an unfinished line %+v", first)
	}
	mustPutMessage(t, c, agentMessage(1, 2))
	next := mustChanges(t, c, first.NextCursor, 100)
	if len(next.Changes) != 1 || next.Changes[0].Message.MessageID != messageID(2) || len(next.Invalid) != 0 {
		t.Fatalf("changes after the cut %+v", next)
	}
}

func TestChangesReportAnUnreadableLineAndGoOn(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	appendBytes(t, filepath.Join(root, "owner-1", "v2", "log.jsonl"), "{\"type\":\"unknown\"}\n")
	mustPutMessage(t, c, agentMessage(1, 2))
	// A message line whose file is gone is reported too.
	if err := os.RemoveAll(filepath.Join(root, "owner-1", "v2", "c", conversationID(1), "m")); err != nil {
		t.Fatal(err)
	}
	changes := mustChanges(t, c, "", 100)
	if len(changes.Changes) != 0 || len(changes.Invalid) != 3 || changes.More {
		t.Fatalf("changes %+v", changes)
	}
	if again := mustChanges(t, c, changes.NextCursor, 100); len(again.Changes)+len(again.Invalid) != 0 {
		t.Fatalf("cursor did not pass the invalid lines %+v", again)
	}
	// A line that decodes names its message; one that does not names none.
	var named []string
	for _, invalid := range changes.Invalid {
		name := "-"
		if invalid.ConversationID != nil && invalid.MessageID != nil {
			name = *invalid.ConversationID + "/" + *invalid.MessageID
		}
		named = append(named, name)
	}
	if want := []string{conversationID(1) + "/" + messageID(1), "-", conversationID(1) + "/" + messageID(2)}; !reflect.DeepEqual(named, want) {
		t.Fatalf("invalid names %v, want %v", named, want)
	}
}

// P5 in the suite: work is counted, not timed. changes without news reads no
// directory and only the log; a put reads as much with 50 as with 5000
// messages in other conversations.
func TestChangesWithoutNewsAndPutDoBoundedWork(t *testing.T) {
	c := unsynced(newTestConversations(t, storeRoot(t), "owner-1"))
	for i := 1; i <= 50; i++ {
		mustPutMessage(t, c, agentMessage(i%10, i))
	}
	cursor := mustChanges(t, c, "", 500).NextCursor
	c.ops.dirReads, c.ops.fileReads = 0, 0
	mustChanges(t, c, cursor, 500)
	if c.ops.dirReads != 0 || c.ops.fileReads != 1 {
		t.Fatalf("changes without news read %d directories and %d files", c.ops.dirReads, c.ops.fileReads)
	}

	// Each measured put is the first message of a new conversation.
	measure := func(conversation, message int) [2]int {
		c.ops.dirReads, c.ops.fileReads = 0, 0
		mustPutMessage(t, c, agentMessage(conversation, message))
		return [2]int{c.ops.dirReads, c.ops.fileReads}
	}
	small := measure(999, 100000)
	for i := 51; i <= 5000; i++ {
		mustPutMessage(t, c, agentMessage(i%500, i))
	}
	large := measure(998, 200000)
	if small != large || small[0] > 1 {
		t.Fatalf("put read %v with 50 messages elsewhere and %v with 5000", small, large)
	}
}

func appendBytes(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// A file that cannot be read now may be readable later: changes stops before
// its line, so the cursor never passes it, and fails when nothing came before.
func TestChangesStopBeforeALineThatCannotBeReadNow(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	first := mustPutMessage(t, c, agentMessage(1, 1)).Message
	second := mustPutMessage(t, c, agentMessage(2, 2)).Message
	secondFile := filepath.Join(root, "owner-1", "v2", "c", conversationID(2), "m", messageFileName(second))
	firstFile := filepath.Join(root, "owner-1", "v2", "c", conversationID(1), "m", messageFileName(first))

	chmod(t, secondFile, 0)
	page := mustChanges(t, c, "", 100)
	if len(page.Changes) != 1 || len(page.Invalid) != 0 || !page.More {
		t.Fatalf("page before an unreadable line %+v", page)
	}
	_, err := c.Changes(page.NextCursor, 100)
	expectClass(t, err, ClassIOError)
	chmod(t, secondFile, 0o600)
	next := mustChanges(t, c, page.NextCursor, 100)
	if len(next.Changes) != 1 || next.Changes[0].Message.MessageID != second.MessageID {
		t.Fatalf("page after the file is readable again %+v", next)
	}

	chmod(t, firstFile, 0)
	_, err = c.Changes("", 100)
	expectClass(t, err, ClassIOError)
	chmod(t, firstFile, 0o600)

	// The follow list is read the same way.
	cursor := next.NextCursor
	mustFollow(t)(c.FollowAdd(conversationID(1)))
	chmod(t, filepath.Join(root, "owner-1", "v2", "follow.json"), 0)
	_, err = c.Changes(cursor, 100)
	expectClass(t, err, ClassIOError)
	chmod(t, filepath.Join(root, "owner-1", "v2", "follow.json"), 0o600)
	if follow := mustChanges(t, c, cursor, 100); len(follow.Changes) != 1 || follow.Changes[0].Type != ChangeFollow {
		t.Fatalf("follow page %+v", follow)
	}
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestChangesRefuseACursorInsideALineOrPastTheEnd(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	file, header, headerEnd, err := c.openLog()
	if err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	_ = file.Close()
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int64{headerEnd + 5, info.Size() + 1} {
		_, err := c.Changes(c.encodeChangesCursor(header.LogID, offset), 100)
		expectClass(t, err, ClassCursorInvalid)
	}
	// The end of the last line is a valid cursor without news.
	if end := mustChanges(t, c, c.encodeChangesCursor(header.LogID, info.Size()), 100); len(end.Changes) != 0 || end.More {
		t.Fatalf("cursor at the end %+v", end)
	}
}

// A failed log write after the state is stored loses nothing: the caller
// repeats the write, which is unchanged and logs the line.
func TestARepeatedWriteLogsTheLineAFailedWriteMissed(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	cursor := mustChanges(t, c, "", 100).NextCursor
	log := filepath.Join(root, "owner-1", "v2", "log.jsonl")
	chmod(t, log, 0)
	_, err := c.PutMessage(agentMessage(1, 2))
	expectClass(t, err, ClassIOError)
	chmod(t, log, 0o600)
	if quiet := mustChanges(t, c, cursor, 100); len(quiet.Changes) != 0 {
		t.Fatalf("the failed write was logged %+v", quiet)
	}
	if _, err := os.Stat(filepath.Join(root, "owner-1", "v2", "c", conversationID(1), "m", "20261210T140200.000000000Z_"+messageID(2)+".json")); err != nil {
		t.Fatalf("the message was not stored before the log write: %v", err)
	}
	if repeated := mustPutMessage(t, c, agentMessage(1, 2)); repeated.Effect != EffectUnchanged {
		t.Fatalf("repeat %+v", repeated)
	}
	changes := mustChanges(t, c, cursor, 100)
	if len(changes.Changes) != 1 || changes.Changes[0].Message.MessageID != messageID(2) {
		t.Fatalf("changes after the repeat %+v", changes)
	}
}

// changes stops when the message text of a page reaches 4 MiB and says more.
func TestChangesStopAtTheByteLimitAndSayMore(t *testing.T) {
	c := unsynced(newTestConversations(t, storeRoot(t), "owner-1"))
	big := strings.Repeat("a", maxBodyRunes)
	count := maxChangesBytes/len(big) + 3
	for i := 1; i <= count; i++ {
		req := agentMessage(1, i)
		req.Text = big
		mustPutMessage(t, c, req)
	}
	first := mustChanges(t, c, "", 500)
	if !first.More || len(first.Changes) >= count || len(first.Changes)*len(big) < maxChangesBytes {
		t.Fatalf("first page has %d of %d changes, more %v", len(first.Changes), count, first.More)
	}
	rest := mustChanges(t, c, first.NextCursor, 500)
	if rest.More || len(first.Changes)+len(rest.Changes) != count {
		t.Fatalf("pages %d + %d of %d, more %v", len(first.Changes), len(rest.Changes), count, rest.More)
	}
}

// changes --from-end gives the cursor after the last complete line without
// reading the log's lines, so a reader can start from now.
func TestChangesFromEndGiveTheCursorAfterTheLastLine(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	if empty, err := c.ChangesFromEnd(); err != nil || empty.NextCursor != "" || empty.More || len(empty.Changes)+len(empty.Invalid) != 0 {
		t.Fatalf("from the end of no log %+v %v", empty, err)
	}
	for i := 1; i <= 3; i++ {
		mustPutMessage(t, c, agentMessage(1, i))
	}
	c.ops.dirReads, c.ops.fileReads = 0, 0
	end, err := c.ChangesFromEnd()
	if err != nil || end.Kind != ChangesKindV2 || end.More || len(end.Changes) != 0 || len(end.Invalid) != 0 || end.Changes == nil || end.Invalid == nil {
		t.Fatalf("from the end %+v %v", end, err)
	}
	if c.ops.dirReads != 0 || c.ops.fileReads != 1 {
		t.Fatalf("from the end read %d directories and %d files", c.ops.dirReads, c.ops.fileReads)
	}
	if quiet := mustChanges(t, c, end.NextCursor, 100); len(quiet.Changes) != 0 {
		t.Fatalf("changes after the end %+v", quiet)
	}
	// A line in progress is not passed.
	appendBytes(t, filepath.Join(root, "owner-1", "v2", "log.jsonl"), `{"type":"mess`)
	if again, err := c.ChangesFromEnd(); err != nil || again.NextCursor != end.NextCursor {
		t.Fatalf("from the end with a line in progress %+v %v", again, err)
	}
	mustPutMessage(t, c, agentMessage(2, 4))
	next := mustChanges(t, c, end.NextCursor, 100)
	if len(next.Changes) != 1 || next.Changes[0].Message.MessageID != messageID(4) {
		t.Fatalf("changes after the end %+v", next)
	}
}
