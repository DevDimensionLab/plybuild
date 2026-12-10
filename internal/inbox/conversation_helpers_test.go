package inbox

import (
	"os"
	"testing"
	"time"
)

func newTestConversations(t *testing.T, root, owner string) *Conversations {
	t.Helper()
	c, err := OpenConversations(root, "ply", owner)
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return fixedNow }
	return c
}

// unsynced skips fsync, so tests that write thousands of messages stay fast.
func unsynced(c *Conversations) *Conversations {
	c.replace = func(path string, contents []byte, mode os.FileMode) error { return os.WriteFile(path, contents, mode) }
	c.syncLog = func(*os.File) error { return nil }
	return c
}

// agentMessage returns a valid live agent message; i varies the message and the minute.
func agentMessage(conversation, i int) MessagePutRequest {
	return MessagePutRequest{
		Kind: MessagePutRequestKindV2, ConversationID: conversationID(conversation), MessageID: messageID(i), Direction: DirectionAgent,
		SentAtUTC: time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
		Title:     strPtr("Svar"), Text: "Svar nummer " + messageID(i), AnswerSource: strPtr("claude.stop_hook"), Provider: strPtr("claude"), WriteKind: WriteKindLive,
	}
}

// ownerMessage returns a valid live owner message.
func ownerMessage(conversation, i int) MessagePutRequest {
	m := agentMessage(conversation, i)
	m.Direction, m.Title, m.AnswerSource, m.Provider, m.Text = DirectionOwner, nil, nil, nil, "Spørsmål "+messageID(i)
	return m
}

func mustPutMessage(t *testing.T, c *Conversations, req MessagePutRequest) MessagePutResult {
	t.Helper()
	result, err := c.PutMessage(req)
	if err != nil {
		t.Fatalf("put %s: %v", req.MessageID, err)
	}
	return result
}

func mustChanges(t *testing.T, c *Conversations, after string, limit int) Changes {
	t.Helper()
	changes, err := c.Changes(after, limit)
	if err != nil {
		t.Fatalf("changes: %v", err)
	}
	return changes
}

func changeTypes(changes Changes) []string {
	types := []string{}
	for _, change := range changes.Changes {
		types = append(types, change.Type)
	}
	return types
}
