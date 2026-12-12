package inbox

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

var updateFixtures = flag.Bool("update-fixtures", false, "rewrite schemas/ply-inbox-v2 from the store")

const fixtureDirectoryV2 = "../../schemas/ply-inbox-v2"

// The v2 fixtures are the producer contract plyapp tests against. They are
// produced by the real store with a fixed clock and log ID and decoded back
// with the production types; message-put-request.json is the only input.
func TestConversationFixturesMatchStoreBehaviour(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	c.newLogID = func() (string, error) { return "0123456789abcdef0123456789abcdef", nil }
	request := readFile(t, filepath.Join(fixtureDirectoryV2, "message-put-request.json"))
	owner, err := DecodeMessagePutRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	ownerPut := mustPutMessage(t, c, owner)
	agent := agentMessage(1, 2)
	agentPut := mustPutMessage(t, c, agent)
	stored := readFile(t, filepath.Join(root, "owner-1", "v2", "c", owner.ConversationID, "m", messageFileName(ownerPut.Message)))
	event := mustPutEvent(t, c, EventRequest{owner.ConversationID, owner.MessageID, 1, "submit_attempting", "2026-12-10T14:00:01Z", WriteKindLive})
	_, err = c.PutEvent(EventRequest{owner.ConversationID, owner.MessageID, 3, "started", "2026-12-10T14:00:02Z", WriteKindLive})
	conflict := expectClass(t, err, ClassConflict)
	marked, err := c.MarkMessage(agent.ConversationID, agent.MessageID, MarkRead)
	if err != nil {
		t.Fatal(err)
	}
	shown, err := c.ShowMessage(owner.ConversationID, owner.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	list, err := c.ListConversation(owner.ConversationID, 1, "")
	if err != nil {
		t.Fatal(err)
	}
	followed := mustFollow(t)(c.FollowAdd(owner.ConversationID))
	following, err := c.FollowList()
	if err != nil {
		t.Fatal(err)
	}
	named := mustName(t)(c.NameSet(owner.ConversationID, "plyapp"))
	names, err := c.NameList()
	if err != nil {
		t.Fatal(err)
	}
	changes := mustChanges(t, c, "", 100)
	fromEnd, err := c.ChangesFromEnd()
	if err != nil {
		t.Fatal(err)
	}
	listAll, err := c.ListMessages(1, "")
	if err != nil {
		t.Fatal(err)
	}
	// A message file that is gone is invalid for good; the page stops at its limit.
	if err := os.Remove(filepath.Join(root, "owner-1", "v2", "c", agent.ConversationID, "m", messageFileName(agentPut.Message))); err != nil {
		t.Fatal(err)
	}
	invalidPage := mustChanges(t, c, "", 2)
	if len(invalidPage.Invalid) != 1 || !invalidPage.More {
		t.Fatalf("page with an invalid line %+v", invalidPage)
	}

	outputs := map[string]any{
		"message-put-result.json": ownerPut, "agent-message-put-result.json": agentPut, "item.json": shown, "list.json": list, "mark.json": marked,
		"event-put-result.json": event, "error-conflict.json": NewErrorResult(conflict), "follow-result.json": followed, "follow-list.json": following,
		"name-result.json": named, "name-list.json": names,
		"changes.json": changes, "changes-invalid.json": invalidPage,
		"changes-from-end.json": fromEnd, "list-all.json": listAll,
	}
	if *updateFixtures {
		writeFixtureV2(t, "message.json", stored)
		for name, value := range outputs {
			encoded, err := encodeJSON(value)
			if err != nil {
				t.Fatal(err)
			}
			writeFixtureV2(t, name, encoded)
		}
	}
	if !bytes.Equal(readFile(t, filepath.Join(fixtureDirectoryV2, "message.json")), stored) {
		t.Fatalf("message.json differs from the stored file:\n%s", stored)
	}
	for name, value := range outputs {
		encoded, err := encodeJSON(value)
		if err != nil {
			t.Fatal(err)
		}
		fixture := readFile(t, filepath.Join(fixtureDirectoryV2, name))
		if !bytes.Equal(fixture, encoded) {
			t.Fatalf("%s differs from store output:\n%s", name, encoded)
		}
		decoded := reflect.New(reflect.TypeOf(value))
		decoder := json.NewDecoder(bytes.NewReader(fixture))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(decoded.Interface()); err != nil {
			t.Fatalf("%s does not decode with %T: %v", name, value, err)
		}
		if !reflect.DeepEqual(decoded.Elem().Interface(), value) {
			t.Fatalf("%s round trip differs", name)
		}
	}
}

func writeFixtureV2(t *testing.T, name string, contents []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(fixtureDirectoryV2, name), contents, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Golden vector: the fixture message's payload hashes to its payload_sha256.
func TestConversationFixtureMessageGoldenPayloadHash(t *testing.T) {
	c := newTestConversations(t, storeRoot(t), "owner-1")
	contents := readFile(t, filepath.Join(fixtureDirectoryV2, "message.json"))
	message, err := c.decodeMessageFile(contents, conversationID(1), "20261210T140000.000000000Z_"+messageID(1)+".json")
	if err != nil {
		t.Fatal(err)
	}
	// Computed independently (Python json.dumps sort_keys, compact, ensure_ascii=False) from the RFC 8785 payload.
	const golden = "sha256:6dbe32f2b97d1c7b4853f524b508e98cda0a25c5ab631b978c37ff287b782806"
	if hash, err := messagePayloadSHA256(message); err != nil || hash != golden || message.PayloadSHA256 != golden {
		t.Fatalf("payload hash %s %v, stored %s, golden %s", hash, err, message.PayloadSHA256, golden)
	}
}
