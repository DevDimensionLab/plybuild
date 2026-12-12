package inbox

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMessagePutStoresOnceAndAReplayIsUnchanged(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	req := agentMessage(1, 1)
	created := mustPutMessage(t, c, req)
	if created.Kind != MessagePutResultKindV2 || created.Effect != EffectCreated {
		t.Fatalf("first put %+v", created)
	}
	m := created.Message
	if m.Kind != MessageKindV2 || m.SchemaVersion != 2 || m.ProjectID != "ply" || m.Owner != "owner-1" || m.Direction != DirectionAgent ||
		m.SentAtUTC != "2026-12-10T14:01:00.000000000Z" || m.RecordedAtUTC != "2026-11-11T15:00:00.000000000Z" || *m.Provider != "claude" {
		t.Fatalf("stored message %+v", m)
	}
	// provider and write_kind are first-write metadata, not content.
	replay := req
	replay.Provider, replay.WriteKind = strPtr("codex"), WriteKindImport
	unchanged := mustPutMessage(t, c, replay)
	if unchanged.Effect != EffectUnchanged || !reflect.DeepEqual(unchanged.Message, m) {
		t.Fatalf("replay %+v", unchanged)
	}
	conflicting := req
	conflicting.Text, conflicting.Direction, conflicting.Title, conflicting.AnswerSource, conflicting.Provider = "Annet", DirectionOwner, nil, nil, nil
	_, err := c.PutMessage(conflicting)
	conflict := expectClass(t, err, ClassConflict)
	if want := []string{"direction", "title", "text", "answer_source"}; !reflect.DeepEqual(conflict.ConflictingFields, want) {
		t.Fatalf("conflicting fields %v, want %v", conflict.ConflictingFields, want)
	}
}

func TestOwnerMessageHasNoTitleSourceOrProvider(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	stored := mustPutMessage(t, c, ownerMessage(1, 1)).Message
	if stored.Direction != DirectionOwner || stored.Title != nil || stored.AnswerSource != nil || stored.Provider != nil {
		t.Fatalf("owner message %+v", stored)
	}
	for name, change := range map[string]func(*MessagePutRequest){
		"title":         func(r *MessagePutRequest) { r.Title = strPtr("Tittel") },
		"answer_source": func(r *MessagePutRequest) { r.AnswerSource = strPtr("x") },
		"provider":      func(r *MessagePutRequest) { r.Provider = strPtr("claude") },
	} {
		req := ownerMessage(1, 2)
		change(&req)
		_, err := c.PutMessage(req)
		expectClass(t, err, ClassInvalidArguments)
		_ = name
	}
}

func TestAgentMessageNeedsSourceAndProviderAndMayLackATitle(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	untitled := agentMessage(1, 1)
	untitled.Title = nil
	if stored := mustPutMessage(t, c, untitled).Message; stored.Title != nil {
		t.Fatalf("untitled %+v", stored)
	}
	for _, change := range []func(*MessagePutRequest){
		func(r *MessagePutRequest) { r.AnswerSource = nil },
		func(r *MessagePutRequest) { r.Provider = nil },
		func(r *MessagePutRequest) { r.Provider = strPtr("Claude Code") },
		func(r *MessagePutRequest) { r.Title = strPtr("to\nlinjer") },
		func(r *MessagePutRequest) { r.Direction = "system" },
		func(r *MessagePutRequest) { r.WriteKind = "copy" },
		func(r *MessagePutRequest) { r.SentAtUTC = "2026-12-10 14:00" },
		func(r *MessagePutRequest) { r.ConversationID = "conv_x" },
		func(r *MessagePutRequest) { r.Kind = "InboxPutRequest@1" },
	} {
		req := agentMessage(1, 2)
		change(&req)
		_, err := c.PutMessage(req)
		expectClass(t, err, ClassInvalidArguments)
	}
}

func TestMessagePutRequestIsClosedAndHasNoAgentLabel(t *testing.T) {
	valid := `{"kind":"InboxMessagePutRequest@2","conversation_id":"conv_00000000000000000000000000000001","message_id":"msg_00000000000000000000000000000001",` +
		`"direction":"owner","sent_at_utc":"2026-12-10T14:00:00Z","title":null,"text":"Hei","answer_source":null,"provider":null,"write_kind":"live"`
	req, err := DecodeMessagePutRequest([]byte(valid + "}"))
	if err != nil || req.Direction != DirectionOwner || req.Text != "Hei" || req.Title != nil {
		t.Fatalf("decode %+v %v", req, err)
	}
	_, err = DecodeMessagePutRequest([]byte(valid + `,"agent_label":"ply"}`))
	expectClass(t, err, ClassInvalidArguments)
}

// Import with write_kind import and a historical time is stored as sent and
// orders by its own time.
func TestImportedMessagesKeepTheirHistoricalTime(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	live := agentMessage(1, 2)
	mustPutMessage(t, c, live)
	imported := ownerMessage(1, 1)
	imported.SentAtUTC, imported.WriteKind = "2025-03-01T08:00:00.5Z", WriteKindImport
	stored := mustPutMessage(t, c, imported).Message
	if stored.SentAtUTC != "2025-03-01T08:00:00.500000000Z" || stored.WriteKind != WriteKindImport || stored.RecordedAtUTC != "2026-11-11T15:00:00.000000000Z" {
		t.Fatalf("imported %+v", stored)
	}
	list, err := c.ListConversation(conversationID(1), 10, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 2 || list.Items[0].MessageID != messageID(2) || list.Items[1].MessageID != messageID(1) {
		t.Fatalf("order %+v", list.Items)
	}
}

func TestMessageShowGivesReadStateOnlyForAgentMessages(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	mustPutMessage(t, c, ownerMessage(1, 2))
	agent, err := c.ShowMessage(conversationID(1), messageID(1))
	if err != nil || agent.Kind != ItemKindV2 || agent.Read == nil || *agent.Read || agent.LastEvent != nil || agent.Text != "Svar nummer "+messageID(1) {
		t.Fatalf("agent item %+v %v", agent, err)
	}
	owner, err := c.ShowMessage(conversationID(1), messageID(2))
	if err != nil || owner.Read != nil {
		t.Fatalf("owner item %+v %v", owner, err)
	}
	_, err = c.ShowMessage(conversationID(2), messageID(1))
	expectClass(t, err, ClassItemNotFound)
}

func TestConversationListPagesOneConversationNewestFirst(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	for i := 1; i <= 5; i++ {
		mustPutMessage(t, c, agentMessage(1, i))
	}
	mustPutMessage(t, c, agentMessage(2, 9))
	first, err := c.ListConversation(conversationID(1), 2, "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Kind != ListKindV2 || first.TotalCount != 5 || first.NextCursor == nil || first.Cursor != nil {
		t.Fatalf("first page %+v", first)
	}
	var ids []string
	page := first
	for {
		for _, item := range page.Items {
			ids = append(ids, item.MessageID)
		}
		if page.NextCursor == nil {
			break
		}
		if page, err = c.ListConversation(conversationID(1), 2, *page.NextCursor); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{messageID(5), messageID(4), messageID(3), messageID(2), messageID(1)}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("ids %v", ids)
	}
	// A cursor of one conversation is not one of another.
	_, err = c.ListConversation(conversationID(2), 2, *first.NextCursor)
	expectClass(t, err, ClassInvalidArguments)
	empty, err := c.ListConversation(conversationID(3), 2, "")
	if err != nil || empty.TotalCount != 0 || len(empty.Items) != 0 || empty.Invalid == nil {
		t.Fatalf("empty conversation %+v %v", empty, err)
	}
}

// Without a conversation, list pages every conversation newest first by sent
// time, then message ID and conversation ID descending.
func TestMessageListAcrossConversationsNewestFirst(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	// The same message ID in two conversations at the same time is two messages.
	for _, put := range []MessagePutRequest{agentMessage(1, 1), ownerMessage(2, 1), agentMessage(3, 2), ownerMessage(1, 3), agentMessage(2, 5)} {
		mustPutMessage(t, c, put)
	}
	mustPutEvent(t, c, eventRequest(3, 1, "queued"))
	if _, err := c.MarkMessage(conversationID(3), messageID(2), MarkRead); err != nil {
		t.Fatal(err)
	}
	var got []string
	cursor, pages := "", 0
	for {
		page, err := c.ListMessages(2, cursor)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		if page.Kind != ListKindV2 || page.ConversationID != nil || page.TotalCount != 5 || len(page.Invalid) != 0 {
			t.Fatalf("page %+v", page)
		}
		for _, item := range page.Items {
			got = append(got, item.ConversationID[len(item.ConversationID)-1:]+"/"+item.MessageID[len(item.MessageID)-1:])
			if item.ConversationID == conversationID(3) && (item.Read == nil || !*item.Read) {
				t.Fatalf("read state %+v", item)
			}
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if want := []string{"2/5", "1/3", "3/2", "2/1", "1/1"}; pages != 3 || !reflect.DeepEqual(got, want) {
		t.Fatalf("%d pages %v, want %v", pages, got, want)
	}
	// The cursors of the two lists are not each other's.
	all, err := c.ListMessages(1, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ListConversation(conversationID(2), 1, *all.NextCursor)
	expectClass(t, err, ClassInvalidArguments)
	one, err := c.ListConversation(conversationID(1), 1, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ListMessages(1, *one.NextCursor)
	expectClass(t, err, ClassInvalidArguments)
	for _, limit := range []int{0, 51} {
		_, err = c.ListMessages(limit, "")
		expectClass(t, err, ClassInvalidArguments)
	}
}

// A broken message is reported, and only the page's message files are read.
func TestMessageListAcrossConversationsReadsOnlyThePage(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	for i := 1; i <= 30; i++ {
		mustPutMessage(t, c, agentMessage(i%3, i))
	}
	if empty, err := newTestConversations(t, storeRoot(t), "owner-1").ListMessages(5, ""); err != nil || empty.TotalCount != 0 || empty.Items == nil {
		t.Fatalf("empty %+v %v", empty, err)
	}
	newest := filepath.Join(root, "owner-1", "v2", "c", conversationID(0), "m", "20261210T143000.000000000Z_"+messageID(30)+".json")
	if err := os.WriteFile(newest, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	c.ops.fileReads = 0
	page, err := c.ListMessages(5, "")
	if err != nil || page.TotalCount != 30 || len(page.Items) != 4 || len(page.Invalid) != 1 || page.Invalid[0].Entry != conversationID(0)+"/20261210T143000.000000000Z_"+messageID(30)+".json" {
		t.Fatalf("page %+v %v", page, err)
	}
	// Each page item reads its message, its events and its read mark.
	if c.ops.fileReads > 5*3 {
		t.Fatalf("a page of 5 read %d files", c.ops.fileReads)
	}
}

// A message, event or directory that cannot be read now fails the whole list
// page with inbox_io_error, in both lists, so no reader starts without it;
// only lasting damage is listed under invalid.
func TestMessageListFailsWhileAFileCannotBeReadNow(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	stored := mustPutMessage(t, c, ownerMessage(1, 1)).Message
	mustPutEvent(t, c, eventRequest(1, 1, "queued"))
	conversation := filepath.Join(root, "owner-1", "v2", "c", conversationID(1))
	lists := map[string]func() (ConversationList, error){
		"one":   func() (ConversationList, error) { return c.ListConversation(conversationID(1), 10, "") },
		"every": func() (ConversationList, error) { return c.ListMessages(10, "") },
	}
	for _, path := range []string{filepath.Join(conversation, "m", messageFileName(stored)), filepath.Join(conversation, "e", messageID(1)+".jsonl")} {
		chmod(t, path, 0)
		for _, list := range lists {
			_, err := list()
			expectClass(t, err, ClassIOError)
		}
		_, err := c.ShowMessage(conversationID(1), messageID(1))
		expectClass(t, err, ClassIOError)
		chmod(t, path, 0o600)
		for name, list := range lists {
			if page, err := list(); err != nil || len(page.Items) != 1 || len(page.Invalid) != 0 {
				t.Fatalf("%s list after %s is readable again: %+v %v", name, filepath.Base(path), page, err)
			}
		}
	}
	chmod(t, filepath.Join(conversation, "m"), 0)
	_, err := c.ListMessages(10, "")
	chmod(t, filepath.Join(conversation, "m"), 0o700)
	expectClass(t, err, ClassIOError)
}
