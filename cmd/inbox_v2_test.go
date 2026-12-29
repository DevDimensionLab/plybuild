package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const inboxV2FixtureDirectory = "../schemas/ply-inbox-v2"

// runInboxV2 runs ply inbox from cwd against the real workspace lookup.
func runInboxV2(t *testing.T, cwd, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newInboxCommand(workspace.SystemDependenciesAt(cwd))
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

func inboxV2JSON(t *testing.T, cwd, stdin string, target any, args ...string) {
	t.Helper()
	out, err := runInboxV2(t, cwd, stdin, append(args, "--project", "a", "--owner", "owner-1", "--format", "json")...)
	if err != nil {
		t.Fatalf("inbox %v: %v\n%s", args, err, out)
	}
	decodeInboxJSON(t, out, target)
}

func inboxV2Error(t *testing.T, cwd, stdin, class string, args ...string) {
	t.Helper()
	out, err := runInboxV2(t, cwd, stdin, append(args, "--format", "json")...)
	if err == nil {
		t.Fatalf("inbox %v succeeded: %s", args, out)
	}
	var result inbox.ErrorResult
	decodeInboxJSON(t, out, &result)
	if result.Kind != inbox.ErrorKindV2 || result.SchemaVersion != 2 || result.Class != class || !strings.HasPrefix(err.Error(), class+": ") {
		t.Fatalf("inbox %v: %+v %v, want %s", args, result, err, class)
	}
}

func messageV2Request(conversation, message int, direction, sent, text string) string {
	title, source, provider := `"Svar"`, `"claude.stop_hook"`, `"claude"`
	if direction == inbox.DirectionOwner {
		title, source, provider = "null", "null", "null"
	}
	return fmt.Sprintf(`{"kind":"InboxMessagePutRequest@2","conversation_id":"conv_%032x","message_id":"msg_%032x","direction":%q,"sent_at_utc":%q,`+
		`"title":%s,"text":%q,"answer_source":%s,"provider":%s,"write_kind":"live"}`, conversation, message, direction, sent, title, text, source, provider)
}

func TestInboxV2CommandsWriteAndReadOneConversation(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	conversation, owner, agent := fmt.Sprintf("conv_%032x", 1), fmt.Sprintf("msg_%032x", 1), fmt.Sprintf("msg_%032x", 2)

	var put inbox.MessagePutResult
	inboxV2JSON(t, root, messageV2Request(1, 1, "owner", "2026-12-10T14:00:00Z", "Hei"), &put, "message", "put", "--file", "-")
	if put.Kind != inbox.MessagePutResultKindV2 || put.Effect != inbox.EffectCreated || put.Message.Direction != inbox.DirectionOwner {
		t.Fatalf("owner put %+v", put)
	}
	file := filepath.Join(t.TempDir(), "reply.json")
	if err := os.WriteFile(file, []byte(messageV2Request(1, 2, "agent", "2026-12-10T14:01:00Z", "Svar")), 0o600); err != nil {
		t.Fatal(err)
	}
	inboxV2JSON(t, root, "", &put, "message", "put", "--file", file)
	if put.Effect != inbox.EffectCreated || put.Message.MessageID != agent {
		t.Fatalf("agent put %+v", put)
	}
	text, err := runInboxV2(t, root, "", "message", "put", "--file", file, "--project", "a", "--owner", "owner-1")
	if err != nil || !strings.HasPrefix(text, "unchanged "+conversation+"/"+agent+" sha256:") {
		t.Fatalf("text put %q %v", text, err)
	}

	var event inbox.EventPutResult
	eventArgs := []string{"event", "put", "--conversation", conversation, "--message", owner, "--state", "submit_attempting", "--occurred-at", "2026-12-10T14:00:01Z",
		"--write-kind", "live"}
	inboxV2JSON(t, root, "", &event, append(eventArgs, "--number", "1")...)
	if event.Kind != inbox.EventPutResultKindV2 || event.Effect != inbox.EffectCreated || event.Event.Number != 1 {
		t.Fatalf("event %+v", event)
	}
	// P4 through the command: a wrong number is inbox_conflict, a replay unchanged.
	inboxV2Error(t, root, "", inbox.ClassConflict, append(eventArgs, "--number", "3", "--project", "a", "--owner", "owner-1")...)
	inboxV2JSON(t, root, "", &event, append(eventArgs, "--number", "1")...)
	if event.Effect != inbox.EffectUnchanged {
		t.Fatalf("event replay %+v", event)
	}

	var mark inbox.MarkResult
	inboxV2JSON(t, root, "", &mark, "message", "mark", "--conversation", conversation, "--message", agent, "--value", "read")
	if mark.Kind != inbox.MarkResultKindV2 || !mark.Read || mark.Effect != inbox.EffectMarked {
		t.Fatalf("mark %+v", mark)
	}
	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, "message", "mark", "--conversation", conversation, "--message", owner, "--value", "read",
		"--project", "a", "--owner", "owner-1")

	var item inbox.ConversationItem
	inboxV2JSON(t, root, "", &item, "message", "show", "--conversation", conversation, "--message", owner)
	if item.Kind != inbox.ItemKindV2 || item.Read != nil || item.LastEvent == nil || item.LastEvent.State != "submit_attempting" {
		t.Fatalf("show %+v", item)
	}
	var list inbox.ConversationList
	inboxV2JSON(t, root, "", &list, "message", "list", "--conversation", conversation, "--limit", "1")
	if list.Kind != inbox.ListKindV2 || list.TotalCount != 2 || len(list.Items) != 1 || list.Items[0].MessageID != agent || list.NextCursor == nil {
		t.Fatalf("list %+v", list)
	}
	inboxV2JSON(t, root, "", &list, "message", "list", "--conversation", conversation, "--limit", "1", "--cursor", *list.NextCursor)
	if len(list.Items) != 1 || list.Items[0].MessageID != owner || list.NextCursor != nil {
		t.Fatalf("second page %+v", list)
	}
	text, err = runInboxV2(t, root, "", "message", "list", "--conversation", conversation, "--project", "a", "--owner", "owner-1")
	if err != nil || text != "Conversation a/owner-1 "+conversation+": 2 messages\n"+
		"2026-12-10T14:01:00.000000000Z  agent  read  "+agent+"  -  Svar\n"+
		"2026-12-10T14:00:00.000000000Z  owner  -  "+owner+"  submit_attempting  -\n" {
		t.Fatalf("text list %q %v", text, err)
	}

	var changes inbox.Changes
	inboxV2JSON(t, root, "", &changes, "changes")
	want := []string{"message", "message", "message", "event", "event", "read_mark"}
	var types []string
	for _, change := range changes.Changes {
		types = append(types, change.Type)
	}
	if changes.Kind != inbox.ChangesKindV2 || !reflect.DeepEqual(types, want) || changes.More {
		t.Fatalf("changes %v %+v", types, changes)
	}
	cursor := changes.NextCursor
	inboxV2JSON(t, root, "", &changes, "changes", "--after", cursor, "--limit", "10")
	if len(changes.Changes) != 0 || changes.NextCursor != cursor {
		t.Fatalf("changes without news %+v", changes)
	}
	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, "changes", "--after", "x", "--project", "a", "--owner", "owner-1")
}

func TestInboxV2FollowCommands(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	one, two := fmt.Sprintf("conv_%032x", 1), fmt.Sprintf("conv_%032x", 2)
	var list inbox.FollowList
	inboxV2JSON(t, root, "", &list, "follow", "list")
	if list.Kind != inbox.FollowListKindV2 || list.Initialized || len(list.Conversations) != 0 {
		t.Fatalf("list %+v", list)
	}
	var result inbox.FollowResult
	for _, args := range [][]string{
		{"follow", "add", "--conversation", one},
		{"follow", "add", "--conversation", two},
		{"follow", "set", "--conversation", two, "--conversation", one},
		{"follow", "remove", "--conversation", one},
	} {
		inboxV2JSON(t, root, "", &result, args...)
		if result.Kind != inbox.FollowResultKindV2 || result.Effect != inbox.EffectChanged {
			t.Fatalf("%v: %+v", args, result)
		}
	}
	inboxV2JSON(t, root, "", &list, "follow", "list")
	if !list.Initialized || list.Revision != 4 || !reflect.DeepEqual(list.Conversations, []inbox.FollowEntry{{ConversationID: two}}) {
		t.Fatalf("list %+v", list)
	}
	text, err := runInboxV2(t, root, "", "follow", "list", "--project", "a", "--owner", "owner-1")
	if err != nil || text != "Follow a/owner-1: revision 4, 1 conversations\n"+two+"\n" {
		t.Fatalf("text %q %v", text, err)
	}
	// Follow is only the order; the name of a conversation is set with name set.
	if _, err := runInboxV2(t, root, "", "follow", "label", "--conversation", two, "--label", "x", "--project", "a", "--owner", "owner-1"); err == nil {
		t.Fatal("follow label still exists")
	}
}

// The last set name of a conversation needs no follow, is changed only by a
// new name, survives as a file and is a name change in changes.
func TestInboxV2NameCommands(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	one, two := fmt.Sprintf("conv_%032x", 1), fmt.Sprintf("conv_%032x", 2)
	var names inbox.NameList
	inboxV2JSON(t, root, "", &names, "name", "list")
	if names.Kind != inbox.NameListKindV2 || len(names.Names) != 0 {
		t.Fatalf("names before any %+v", names)
	}
	var result inbox.NameResult
	for _, step := range []struct {
		conversation, name, effect string
	}{{two, "plyapp", inbox.EffectChanged}, {two, "plyapp", inbox.EffectUnchanged}, {one, "review go", inbox.EffectChanged}, {two, "plyapp 2", inbox.EffectChanged}} {
		inboxV2JSON(t, root, "", &result, "name", "set", "--conversation", step.conversation, "--name", step.name)
		if result.Kind != inbox.NameResultKindV2 || result.Effect != step.effect || result.Name.ConversationID != step.conversation || result.Name.Name != step.name {
			t.Fatalf("%+v: %+v", step, result)
		}
	}
	inboxV2JSON(t, root, "", &names, "name", "list")
	if len(names.Names) != 2 || names.Names[0].Name != "review go" || names.Names[1].Name != "plyapp 2" {
		t.Fatalf("names %+v", names)
	}
	var follow inbox.FollowList
	inboxV2JSON(t, root, "", &follow, "follow", "list")
	if follow.Initialized {
		t.Fatalf("a name followed the conversation %+v", follow)
	}
	text, err := runInboxV2(t, root, "", "name", "list", "--project", "a", "--owner", "owner-1")
	if err != nil || text != "Names a/owner-1: 2 conversations\n"+one+"  "+names.Names[0].NamedAtUTC+"  review go\n"+two+"  "+names.Names[1].NamedAtUTC+"  plyapp 2\n" {
		t.Fatalf("list text %q %v", text, err)
	}
	text, err = runInboxV2(t, root, "", "name", "set", "--conversation", one, "--name", "review go", "--project", "a", "--owner", "owner-1")
	if err != nil || text != "unchanged "+one+" review go\n" {
		t.Fatalf("set text %q %v", text, err)
	}
	var changes inbox.Changes
	inboxV2JSON(t, root, "", &changes, "changes")
	if len(changes.Changes) != 3 || changes.Changes[2].Type != inbox.ChangeName || *changes.Changes[2].Name != names.Names[1] {
		t.Fatalf("changes %+v", changes)
	}
	text, err = runInboxV2(t, root, "", "changes", "--project", "a", "--owner", "owner-1")
	if err != nil || !strings.Contains(text, "name "+two+" plyapp 2\n") {
		t.Fatalf("changes text %q %v", text, err)
	}
	for _, name := range []string{"", "to\nlinjer", strings.Repeat("x", 65)} {
		inboxV2Error(t, root, "", inbox.ClassInvalidArguments, "name", "set", "--conversation", one, "--name", name, "--project", "a", "--owner", "owner-1")
	}
	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, "name", "set", "--conversation", "conv_x", "--name", "x", "--project", "a", "--owner", "owner-1")
}

// Import: plyapp writes old owner messages and final states with write_kind
// import and their own historical time.
func TestInboxV2ImportsMessagesAndEventsWithHistoricalTime(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	request := strings.Replace(messageV2Request(1, 1, "owner", "2025-02-03T04:05:06Z", "Gammel"), `"write_kind":"live"`, `"write_kind":"import"`, 1)
	var put inbox.MessagePutResult
	inboxV2JSON(t, root, request, &put, "message", "put", "--file", "-")
	if put.Message.WriteKind != inbox.WriteKindImport || put.Message.SentAtUTC != "2025-02-03T04:05:06.000000000Z" {
		t.Fatalf("imported message %+v", put.Message)
	}
	var event inbox.EventPutResult
	inboxV2JSON(t, root, "", &event, "event", "put", "--conversation", put.Message.ConversationID, "--message", put.Message.MessageID, "--number", "1",
		"--state", "answered", "--occurred-at", "2025-02-03T04:06:00Z", "--write-kind", "import")
	if event.Event.WriteKind != inbox.WriteKindImport || event.Event.OccurredAtUTC != "2025-02-03T04:06:00.000000000Z" {
		t.Fatalf("imported event %+v", event.Event)
	}
}

func TestInboxV2ResolvesTheDefinedProjectAndTheWorkspaceFlag(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	inboxV2Error(t, root, "", string(workspace.ErrorProjectNotFound), "follow", "list", "--project", "nobody", "--owner", "owner-1")
	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, "follow", "list", "--owner", "owner-1")
	out, err := runInboxV2(t, root, "", "follow", "list", "--format", "json", "--bogus")
	var flagError inbox.ErrorResult
	decodeInboxJSON(t, out, &flagError)
	if err == nil || flagError.Kind != inbox.ErrorKindV2 || flagError.Class != inbox.ClassInvalidArguments || flagError.Detail != "unknown flag: --bogus" {
		t.Fatalf("flag error %+v %v", flagError, err)
	}
	outside := t.TempDir()
	var result inbox.FollowResult
	out, err = runInboxV2(t, outside, "", "follow", "add", "--conversation", fmt.Sprintf("conv_%032x", 1), "--workspace", root, "--project", "a",
		"--owner", "owner-1", "--format", "json")
	if err != nil {
		t.Fatalf("with --workspace: %v %s", err, out)
	}
	decodeInboxJSON(t, out, &result)
	if _, err := os.Stat(filepath.Join(root, "a", "data", "inbox", "owner-1", "v2", "follow.json")); err != nil || result.Follow.Revision != 1 {
		t.Fatalf("follow.json in the Project's data: %v %+v", err, result)
	}
}

// The v2 data lies in the inbox directory, so ply data usage counts it under inbox.
func TestInboxV2DataIsCountedUnderInbox(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	var put inbox.MessagePutResult
	inboxV2JSON(t, root, messageV2Request(1, 1, "owner", "2026-12-10T14:00:00Z", "Hei"), &put, "message", "put", "--file", "-")
	report, err := dataUsage(context.Background(), workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, "a")
	if err != nil {
		t.Fatal(err)
	}
	var categories []string
	for _, item := range report.Items {
		categories = append(categories, item.Category)
		if item.Category == "inbox" && item.Files != 3 {
			t.Fatalf("inbox counts %d files, want message, log and lock: %+v", item.Files, item)
		}
	}
	if !reflect.DeepEqual(categories, []string{"inbox"}) {
		t.Fatalf("categories %v", categories)
	}
}

// delete removes the messages sent before the time with their events and
// read marks and keeps no copy; a cursor of changes from before is invalid.
func TestInboxV2DeleteCommand(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	conversation, old, later := fmt.Sprintf("conv_%032x", 1), fmt.Sprintf("msg_%032x", 1), fmt.Sprintf("msg_%032x", 2)
	scope := []string{"--project", "a", "--owner", "owner-1"}
	var put inbox.MessagePutResult
	inboxV2JSON(t, root, messageV2Request(1, 1, "owner", "2026-12-10T14:00:00Z", "Hei"), &put, "message", "put", "--file", "-")
	inboxV2JSON(t, root, messageV2Request(1, 2, "agent", "2026-12-10T14:05:00Z", "Svar"), &put, "message", "put", "--file", "-")
	event := []string{"event", "put", "--conversation", conversation, "--message", old, "--state", "delivered", "--occurred-at", "2026-12-10T14:00:01Z", "--write-kind", "live"}
	var stored inbox.EventPutResult
	inboxV2JSON(t, root, "", &stored, append(event, "--number", "1")...)
	var changes inbox.Changes
	inboxV2JSON(t, root, "", &changes, "changes")
	cursor := changes.NextCursor

	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, append([]string{"delete"}, scope...)...)
	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, append([]string{"delete", "--before", "yesterday"}, scope...)...)
	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, append([]string{"delete", "--before", "2026-12-10T14:01:00Z", "--answer-source", "has space"}, scope...)...)
	var result inbox.DeleteResult
	inboxV2JSON(t, root, "", &result, "delete", "--before", "2026-12-10T14:01:00Z")
	if result.Kind != inbox.DeleteResultKindV2 || result.Deleted != 1 || result.BeforeUTC != "2026-12-10T14:01:00.000000000Z" || len(result.Invalid) != 0 {
		t.Fatalf("delete %+v", result)
	}
	text, err := runInboxV2(t, root, "", append([]string{"delete", "--before", "2026-12-10T14:01:00Z"}, scope...)...)
	if err != nil || text != "deleted 0 messages sent before 2026-12-10T14:01:00.000000000Z\n" {
		t.Fatalf("delete again %q %v", text, err)
	}
	v2 := filepath.Join(root, "a", "data", "inbox", "owner-1", "v2")
	if _, err := os.Stat(filepath.Join(v2, "archive")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("delete wrote an archive: %v", err)
	}

	inboxV2Error(t, root, "", inbox.ClassItemNotFound, append([]string{"message", "show", "--conversation", conversation, "--message", old}, scope...)...)
	inboxV2Error(t, root, "", inbox.ClassItemNotFound, append(append(event, "--number", "2"), scope...)...)
	var active inbox.ConversationList
	inboxV2JSON(t, root, "", &active, "message", "list")
	if active.TotalCount != 1 || active.Items[0].MessageID != later {
		t.Fatalf("message list after delete %+v", active)
	}
	inboxV2Error(t, root, "", inbox.ClassCursorInvalid, append([]string{"changes", "--after", cursor}, scope...)...)
	inboxV2JSON(t, root, "", &changes, "changes")
	if len(changes.Changes) != 1 || changes.Changes[0].Type != inbox.ChangeDelete || changes.Changes[0].Delete.BeforeUTC != result.BeforeUTC {
		t.Fatalf("changes of the new log %+v", changes)
	}
	text, err = runInboxV2(t, root, "", append([]string{"changes"}, scope...)...)
	if err != nil || !strings.Contains(text, "delete before 2026-12-10T14:01:00.000000000Z\n") {
		t.Fatalf("changes text %q %v", text, err)
	}
	if out, err := runInboxV2(t, root, "", append([]string{"archive", "--before", "2026-12-10T15:00:00Z"}, scope...)...); err == nil {
		t.Fatalf("archive is still a command: %q", out)
	}
}

// inbox_v2_extensions is always present and is pinned by the v2 fixture.
func TestInboxV2CapabilitiesArePinnedByTheFixture(t *testing.T) {
	catalog := coreCapabilities(capabilityBuild{Version: "test"})
	var ids []string
	for _, op := range catalog.InboxV2Extensions {
		ids = append(ids, op.ID)
		if op.Mode != inbox.ModeV2 || op.ResultSchemas[0].SchemaVersion == nil || *op.ResultSchemas[0].SchemaVersion != 2 ||
			op.ResultSchemas[1].Kind != inbox.ErrorKindV2 || op.Command[0] != "inbox" {
			t.Fatalf("operation %+v", op)
		}
	}
	want := []string{"inbox.message.put", "inbox.message.show", "inbox.message.list", "inbox.message.mark", "inbox.event.put",
		"inbox.follow.list", "inbox.follow.add", "inbox.follow.remove", "inbox.follow.set", "inbox.name.set", "inbox.name.list", "inbox.changes",
		"inbox.delete"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("ids %v", ids)
	}
	var buffer bytes.Buffer
	if err := inbox.Encode(&buffer, struct {
		Kind              string                `json:"kind"`
		InboxV2Extensions []capabilityOperation `json:"inbox_v2_extensions"`
	}{catalog.Kind, catalog.InboxV2Extensions}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(inboxV2FixtureDirectory, "capabilities-excerpt.json")
	if *updateInboxFixtures {
		if err := os.WriteFile(path, buffer.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if fixture, err := os.ReadFile(path); err != nil || !bytes.Equal(fixture, buffer.Bytes()) {
		t.Fatalf("capabilities-excerpt.json differs (%v):\n%s", err, buffer.Bytes())
	}
	// Every advertised command exists with its selectors.
	command := newInboxCommand(workspace.SystemDependencies())
	for _, op := range catalog.InboxV2Extensions {
		found, _, err := command.Find(op.Command[1:])
		if err != nil || found.Name() != op.Command[len(op.Command)-1] {
			t.Fatalf("%s: %v", op.ID, err)
		}
		for _, selector := range op.Selectors {
			if found.Flags().Lookup(strings.TrimPrefix(selector, "--")) == nil && found.InheritedFlags().Lookup(strings.TrimPrefix(selector, "--")) == nil {
				t.Errorf("%s has no %s", op.ID, selector)
			}
		}
	}
	out, err := json.Marshal(catalog)
	if err != nil || !bytes.Contains(out, []byte(`"inbox_v2_extensions":[`)) {
		t.Fatalf("catalog %v", err)
	}
}

// Start up as plyapp does: the cursor from the end, then every conversation's
// messages, then changes from that cursor.
func TestInboxV2StartsFromTheEndAndListsEveryConversation(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	var changes inbox.Changes
	inboxV2JSON(t, root, "", &changes, "changes", "--from-end")
	if changes.NextCursor != "" || changes.More || len(changes.Changes) != 0 {
		t.Fatalf("from the end of no log %+v", changes)
	}
	var put inbox.MessagePutResult
	inboxV2JSON(t, root, messageV2Request(1, 1, "owner", "2026-12-10T14:00:00Z", "Hei"), &put, "message", "put", "--file", "-")
	inboxV2JSON(t, root, messageV2Request(2, 2, "agent", "2026-12-10T14:01:00Z", "Svar"), &put, "message", "put", "--file", "-")
	inboxV2JSON(t, root, "", &changes, "changes", "--from-end")
	if changes.NextCursor == "" || len(changes.Changes) != 0 || changes.More {
		t.Fatalf("from the end %+v", changes)
	}
	cursor := changes.NextCursor
	var list inbox.ConversationList
	inboxV2JSON(t, root, "", &list, "message", "list", "--limit", "50")
	if list.ConversationID != nil || list.TotalCount != 2 || list.Items[0].ConversationID != fmt.Sprintf("conv_%032x", 2) {
		t.Fatalf("list of every conversation %+v", list)
	}
	text, err := runInboxV2(t, root, "", "message", "list", "--project", "a", "--owner", "owner-1")
	if err != nil || text != "Messages a/owner-1: 2 messages\n"+
		"2026-12-10T14:01:00.000000000Z  agent  unread  "+fmt.Sprintf("conv_%032x/msg_%032x", 2, 2)+"  -  Svar\n"+
		"2026-12-10T14:00:00.000000000Z  owner  -  "+fmt.Sprintf("conv_%032x/msg_%032x", 1, 1)+"  -  -\n" {
		t.Fatalf("text %q %v", text, err)
	}
	inboxV2JSON(t, root, messageV2Request(1, 3, "owner", "2026-12-10T14:02:00Z", "Igjen"), &put, "message", "put", "--file", "-")
	inboxV2JSON(t, root, "", &changes, "changes", "--after", cursor)
	if len(changes.Changes) != 1 || changes.Changes[0].Message.MessageID != fmt.Sprintf("msg_%032x", 3) {
		t.Fatalf("changes after the start %+v", changes)
	}
	inboxV2Error(t, root, "", inbox.ClassInvalidArguments, "changes", "--from-end", "--after", cursor, "--project", "a", "--owner", "owner-1")
}

func TestNamedConversationKeepsCurrentAgentAfterItsPaneDisappears(t *testing.T) {
	herdr, root, actor := doneAgent(t, "codex", "reviewer")
	cwd := filepath.Join(root, "a", "app")
	id := agentregister.ActorConversationID(actor)
	register := func(model string) {
		agentHelloJSON(t, &herdr.fakeAgentHerdr, cwd, "--name", "delegate", "--role", "reviewer", "--project", "a", "--model", model)
	}
	register("model-one")
	var set inbox.NameResult
	inboxV2JSON(t, root, "", &set, "name", "set", "--conversation", id, "--name", "Min samtale")
	want := inbox.AgentMetadata{AgentName: "delegate", AgentProject: "a", Model: "model-one"}
	if set.Name.AgentMetadata != want {
		t.Errorf("metadata at name set: %+v, want %+v", set.Name, want)
	}
	register("model-two")
	herdr.agents = nil
	list := agentListJSON(t, &herdr.fakeAgentHerdr, cwd)
	if len(list.Agents) != 1 || !slices.Contains(list.Agents[0].Deviations, agentregister.DeviationGone) || list.Agents[0].ConversationID != id {
		t.Fatalf("agents after external close: %+v", list.Agents)
	}
	var names inbox.NameList
	inboxV2JSON(t, root, "", &names, "name", "list")
	want.Model = "model-two"
	if len(names.Names) != 1 || names.Names[0].AgentMetadata != want || names.Names[0].NamedAtUTC != set.Name.NamedAtUTC {
		t.Fatalf("metadata after external close: %+v, want %+v", names, want)
	}

	out, err := runAgentRegister(t, &herdr.fakeAgentHerdr, cwd, "forget", "--actor", actor)
	if err != nil || !strings.Contains(out, "removed: true") {
		t.Fatalf("forget agent: %q, %v", out, err)
	}
	var before inbox.Changes
	inboxV2JSON(t, root, "", &before, "changes", "--from-end")
	var renamed inbox.NameResult
	inboxV2JSON(t, root, "", &renamed, "name", "set", "--conversation", id, "--name", "Nytt navn")
	wantRow := inbox.ConversationName{ConversationID: id, Name: "Nytt navn", NamedAtUTC: renamed.Name.NamedAtUTC, AgentMetadata: want}
	if renamed.Effect != inbox.EffectChanged || renamed.Name.NamedAtUTC == "" || renamed.Name != wantRow {
		t.Fatalf("rename with stored metadata: %+v, want %+v", renamed, wantRow)
	}
	var after inbox.Changes
	inboxV2JSON(t, root, "", &after, "changes", "--after", before.NextCursor)
	if len(after.Invalid) != 0 || len(after.Changes) != 1 || after.Changes[0].Type != inbox.ChangeName ||
		after.Changes[0].Name == nil || *after.Changes[0].Name != wantRow {
		t.Fatalf("changes after rename: %+v, want %+v", after, wantRow)
	}
}

func TestConversationCanBeNamedWhenAgentMetadataIsUnavailable(t *testing.T) {
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "", "")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "invalid.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	var result inbox.NameResult
	inboxV2JSON(t, root, "", &result, "name", "set", "--conversation", agentregister.ActorConversationID("codex:absent"), "--name", "Les senere")
	if result.Name.Name != "Les senere" || result.Name.AgentMetadata != (inbox.AgentMetadata{}) {
		t.Fatal(result)
	}
}

func TestHelloUpsertsMetadataForConversationsInBothProjects(t *testing.T) {
	root := newAssignmentWorkspace(t)
	registerSession(t, "first", "")
	id := agentregister.ActorConversationID("claude:first")
	cwd := filepath.Join(root, "a", "app")
	for _, project := range []string{"a", "b"} {
		dir, err := inboxV2Directory(workspace.SystemDependenciesAt(root), project)
		if err != nil {
			t.Fatal(err)
		}
		for _, owner := range []string{"named", "only-followed", "empty-owner"} {
			if err := os.MkdirAll(filepath.Join(dir, owner), 0700); err != nil {
				t.Fatal(err)
			}
			c, err := inbox.OpenConversations(dir, project, owner)
			if err != nil {
				t.Fatal(err)
			}
			switch owner {
			case "named":
				_, err = c.NameSet(id, "Min samtale")
			case "only-followed":
				_, err = c.FollowAdd(id)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	for range 2 {
		agentHelloJSON(t, &fakeAgentHerdr{}, cwd, "--name", "review", "--role", "reviewer", "--project", "a")
	}
	want := inbox.AgentMetadata{AgentName: "review", AgentProject: "a"}
	for _, project := range []string{"a", "b"} {
		for _, owner := range []string{"named", "only-followed", "empty-owner"} {
			t.Run(project+"/"+owner, func(t *testing.T) {
				scope := []string{"--project", project, "--owner", owner, "--format", "json"}
				out, err := runInboxV2(t, root, "", append([]string{"name", "list"}, scope...)...)
				var names inbox.NameList
				if err != nil || json.Unmarshal([]byte(out), &names) != nil {
					t.Fatalf("name list: %s, %v", out, err)
				}
				if project == "b" && owner == "empty-owner" {
					if len(names.Names) != 0 {
						t.Fatal(names)
					}
					return
				}
				if len(names.Names) != 1 || names.Names[0].AgentMetadata != want || names.Names[0].ConversationID != id {
					t.Fatalf("names after hello: %+v", names)
				}
				name := names.Names[0]
				if owner == "named" {
					if name.Name != "Min samtale" || name.NamedAtUTC == "" {
						t.Fatal(name)
					}
				} else if name.Name != "" || name.NamedAtUTC != "" || strings.Contains(out, `"named_at_utc"`) || strings.Contains(out, `"name"`) {
					t.Fatalf("name fields on metadata-only row: %s", out)
				}
				out, err = runInboxV2(t, root, "", append([]string{"changes"}, scope...)...)
				var changes inbox.Changes
				if err != nil || json.Unmarshal([]byte(out), &changes) != nil || len(changes.Invalid) != 0 {
					t.Fatalf("changes: %s, %v", out, err)
				}
				count := 2
				if owner == "empty-owner" {
					count = 1
				}
				if len(changes.Changes) != count || changes.Changes[count-1].Name == nil || *changes.Changes[count-1].Name != name {
					t.Fatalf("expected one metadata change, got %s", out)
				}
			})
		}
	}
}

func TestNameSetUpsertsMetadataInTheAgentsProject(t *testing.T) {
	_, root, actor := doneAgent(t, "codex", "reviewer")
	dir, err := inboxV2Directory(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	owner := "another-owner"
	if err := os.MkdirAll(filepath.Join(dir, owner), 0700); err != nil {
		t.Fatal(err)
	}
	id := agentregister.ActorConversationID(actor)
	var result inbox.NameResult
	inboxV2JSON(t, root, "", &result, "name", "set", "--conversation", id, "--name", "Min samtale")
	chat, err := inbox.OpenConversations(dir, "a", owner)
	if err != nil {
		t.Fatal(err)
	}
	names, err := chat.NameList()
	want := inbox.ConversationName{ConversationID: id, AgentMetadata: result.Name.AgentMetadata}
	if err != nil || want.AgentName != "delegate" || len(names.Names) != 1 || names.Names[0] != want {
		t.Fatalf("other owner's name list: %+v, %v, want %+v", names, err, want)
	}
	changes, err := chat.Changes("", 20)
	if err != nil || len(changes.Changes) != 1 || changes.Changes[0].Name == nil || *changes.Changes[0].Name != want {
		t.Fatalf("other owner's changes: %+v, %v", changes, err)
	}
}

func TestRegisteredMetadataBackfillCoversLiveAndAbsentSessions(t *testing.T) {
	herdr, root, actor := doneAgent(t, "codex", "reviewer")
	d := messageDependencies(herdr, workspace.SystemDependenciesAt(root)).register
	store, err := d.store()
	if err != nil {
		t.Fatal(err)
	}
	dead := agentregister.Record{Actor: "claude:closed", Name: "another", Role: "delegate", Project: "a", Cwd: root, Provider: "claude", Model: "last-model", StartedBy: agentregister.StartedByAgent}
	if _, err := store.Put(dead); err != nil {
		t.Fatal(err)
	}
	dir, err := inboxV2Directory(d.workspace, "a")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := inbox.OpenConversations(dir, "a", "owner")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{actor, dead.Actor} {
		if _, err := chat.NameSet(agentregister.ActorConversationID(a), "My chat"); err != nil {
			t.Fatal(err)
		}
	}
	projects, err := workspace.DefinedProjects(d.workspace, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.preserveConversation(projects.Projects, ""); err != nil {
		t.Fatal(err)
	}
	names, err := chat.NameList()
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{agentregister.ActorConversationID(actor): "delegate", agentregister.ActorConversationID(dead.Actor): dead.Name}
	for _, n := range names.Names {
		if n.AgentName != want[n.ConversationID] {
			t.Errorf("metadata after backfill: %+v", n)
		}
	}
}

func TestNameSetKeepsTheExistingNameWhenOnlyMetadataCannotBeWritten(t *testing.T) {
	herdr, root, actor := doneAgent(t, "codex", "reviewer")
	d := messageDependencies(herdr, workspace.SystemDependenciesAt(root)).register
	dir, err := inboxV2Directory(d.workspace, "a")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := inbox.OpenConversations(dir, "a", "owner")
	if err != nil {
		t.Fatal(err)
	}
	id := agentregister.ActorConversationID(actor)
	prior, err := chat.NameSet(id, "Min samtale")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "owner", "v2", "log.jsonl")
	if err := os.Rename(log, log+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log, 0700); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	got, err := setConversationName(d, chat, id, prior.Name.Name, &warnings)
	if err != nil || got.Effect != inbox.EffectUnchanged || got.Name != prior.Name || !strings.Contains(warnings.String(), "warning:") {
		t.Fatalf("name = %+v, warnings = %q, err = %v", got, warnings.String(), err)
	}
	if _, err := setConversationName(d, chat, id, "Nytt navn", &warnings); err == nil {
		t.Fatal("reported success when the new name could not be saved")
	}
}
