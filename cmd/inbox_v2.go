package cmd

import (
	"fmt"
	"io"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentretire"
	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// inboxV2Directory resolves a Project through the project metadata alone,
// without observing its repositories, and returns its Inbox data path.
func inboxV2Directory(d workspace.Dependencies, value string) (string, error) {
	id, err := workspace.ParseProjectID(value)
	if err != nil {
		return "", inboxInvalidArguments("invalid project ID")
	}
	project, err := workspace.ResolveDefinedProject(d, id)
	if err != nil {
		return "", inboxProjectError(value, err)
	}
	return project.Data().Inbox()
}

// inboxV2Operation is one v2 command as capabilities advertise it.
type inboxV2Operation struct {
	command   []string
	effect    string
	kind      string
	selectors []string
}

// inboxV2Operations are the commands of contract ply-inbox-v2 in capability order.
var inboxV2Operations = []inboxV2Operation{
	{[]string{"message", "put"}, "inbox_message_record", inbox.MessagePutResultKindV2, []string{"--file"}},
	{[]string{"message", "show"}, "read", inbox.ItemKindV2, []string{"--conversation", "--message"}},
	{[]string{"message", "list"}, "read", inbox.ListKindV2, []string{"--conversation", "--limit", "--cursor"}},
	{[]string{"message", "mark"}, "inbox_read_mark", inbox.MarkResultKindV2, []string{"--conversation", "--message", "--value"}},
	{[]string{"event", "put"}, "inbox_event_record", inbox.EventPutResultKindV2,
		[]string{"--conversation", "--message", "--number", "--state", "--occurred-at", "--write-kind"}},
	{[]string{"follow", "list"}, "read", inbox.FollowListKindV2, nil},
	{[]string{"follow", "add"}, "inbox_follow_record", inbox.FollowResultKindV2, []string{"--conversation"}},
	{[]string{"follow", "remove"}, "inbox_follow_record", inbox.FollowResultKindV2, []string{"--conversation"}},
	{[]string{"follow", "set"}, "inbox_follow_record", inbox.FollowResultKindV2, []string{"--conversation"}},
	{[]string{"name", "set"}, "inbox_name_record", inbox.NameResultKindV2, []string{"--conversation", "--name"}},
	{[]string{"name", "list"}, "read", inbox.NameListKindV2, nil},
	{[]string{"changes"}, "read", inbox.ChangesKindV2, []string{"--after", "--limit", "--from-end"}},
	{[]string{"delete"}, "inbox_delete", inbox.DeleteResultKindV2, []string{"--before", "--answer-source"}},
}

// inboxV2Capabilities is the inbox_v2_extensions array; it is always present.
func inboxV2Capabilities() []capabilityOperation {
	version := inbox.SchemaVersionV2
	operations := []capabilityOperation{}
	for _, op := range inboxV2Operations {
		operations = append(operations, capabilityOperation{
			ID: "inbox." + strings.Join(op.command, "."), Command: append([]string{"inbox"}, op.command...), Mode: inbox.ModeV2,
			Selectors: append([]string{"--workspace", "--project", "--owner"}, op.selectors...), Formats: []string{"text", "json"},
			Filters: []string{}, FilterPolicy: "none",
			ResultSchemas: []capabilitySchema{{op.kind, &version}, {inbox.ErrorKindV2, &version}}, Effect: op.effect,
		})
	}
	return operations
}

// newInboxV2Commands are message, event, follow, name, changes and delete of ply inbox.
func newInboxV2Commands(dependencies func() (workspace.Dependencies, error)) []*cobra.Command {
	var project, owner, format, file, conversation, message, value, cursor, state, occurredAt, writeKind, name, after, before, answerSource string
	var limit, changesLimit int
	var fromEnd bool
	var number int64
	var conversations []string
	// fail prints InboxError@2 on stdout for --format json and returns err for stderr and exit 1.
	fail := func(cmd *cobra.Command, err error) error {
		if err == nil || format != "json" {
			return err
		}
		if result, ok := inboxErrorResult(err); ok {
			if writeErr := inbox.Encode(cmd.OutOrStdout(), result); writeErr != nil {
				return writeErr
			}
		}
		return err
	}
	flagError := func(cmd *cobra.Command, err error) error {
		return fail(cmd, inboxInvalidArguments(flagErrorDetail(err)))
	}
	render := func(cmd *cobra.Command, value any, text string) error {
		if format == "json" {
			return inbox.Encode(cmd.OutOrStdout(), value)
		}
		_, err := io.WriteString(cmd.OutOrStdout(), text)
		return err
	}
	// verb builds one command with the common flags; run gets the opened store.
	verb := func(use, short string, run func(*cobra.Command, *inbox.Conversations) error) *cobra.Command {
		command := &cobra.Command{Use: use, Short: short, RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case format != "text" && format != "json":
				return inboxInvalidArguments("--format must be text or json")
			case len(args) != 0:
				return fail(cmd, inboxInvalidArguments(fmt.Sprintf("expected no positional arguments, got %d", len(args))))
			case project == "":
				return fail(cmd, inboxInvalidArguments("--project is required"))
			case owner == "":
				return fail(cmd, inboxInvalidArguments("--owner is required"))
			}
			if err := inbox.CheckOwner(owner); err != nil {
				return fail(cmd, err)
			}
			d, err := dependencies()
			if err != nil {
				return fail(cmd, err)
			}
			directory, err := inboxV2Directory(d, project)
			if err != nil {
				return fail(cmd, err)
			}
			store, err := inbox.OpenConversations(directory, project, owner)
			if err != nil {
				return fail(cmd, err)
			}
			return fail(cmd, run(cmd, store))
		}}
		command.Flags().StringVar(&project, "project", "", "project ID")
		command.Flags().StringVar(&owner, "owner", "", "owner ID ([A-Za-z0-9_.-]{1,64})")
		command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		command.SetFlagErrorFunc(flagError)
		return command
	}
	group := func(use, short, long string, commands ...*cobra.Command) *cobra.Command {
		command := &cobra.Command{Use: use, Short: short, Long: long, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() }}
		command.SetFlagErrorFunc(flagError)
		command.AddCommand(commands...)
		return command
	}
	conversationFlag := func(command *cobra.Command) *cobra.Command {
		command.Flags().StringVar(&conversation, "conversation", "", "conversation ID (conv_ and 32 hex)")
		return command
	}
	identityFlags := func(command *cobra.Command) *cobra.Command {
		command.Flags().StringVar(&message, "message", "", "message ID (msg_ and 32 hex)")
		return conversationFlag(command)
	}

	put := verb("put", "Store one message from an InboxMessagePutRequest@2", func(cmd *cobra.Command, store *inbox.Conversations) error {
		if file == "" {
			return inboxInvalidArguments("--file is required")
		}
		raw, err := readInboxRequest(cmd, file)
		if err != nil {
			return err
		}
		req, err := inbox.DecodeMessagePutRequest(raw)
		if err != nil {
			return err
		}
		result, err := store.PutMessage(req)
		if err != nil {
			return err
		}
		return render(cmd, result, fmt.Sprintf("%s %s/%s %s\n", result.Effect, result.Message.ConversationID, result.Message.MessageID, result.Message.PayloadSHA256))
	})
	put.Flags().StringVar(&file, "file", "", "InboxMessagePutRequest@2 JSON file, or - for stdin")
	show := identityFlags(verb("show", "Show one message with its read state and last event", func(cmd *cobra.Command, store *inbox.Conversations) error {
		item, err := store.ShowMessage(conversation, message)
		if err != nil {
			return err
		}
		return render(cmd, item, inboxV2ItemText(item))
	}))
	list := conversationFlag(verb("list", "List the messages of one conversation, or of every conversation without --conversation, newest first, one page at a time", func(cmd *cobra.Command, store *inbox.Conversations) error {
		var result inbox.ConversationList
		var err error
		if cmd.Flags().Changed("conversation") {
			result, err = store.ListConversation(conversation, limit, cursor)
		} else {
			result, err = store.ListMessages(limit, cursor)
		}
		if err != nil {
			return err
		}
		return render(cmd, result, inboxV2ListText(result))
	}))
	list.Flags().IntVar(&limit, "limit", 20, "page size (1-50)")
	list.Flags().StringVar(&cursor, "cursor", "", "next_cursor of an earlier list of the same conversation, or of every conversation")
	mark := identityFlags(verb("mark", "Mark one agent message read or unread", func(cmd *cobra.Command, store *inbox.Conversations) error {
		result, err := store.MarkMessage(conversation, message, inbox.MarkValue(value))
		if err != nil {
			return err
		}
		return render(cmd, result, fmt.Sprintf("%s %s/%s %s\n", result.Effect, result.ConversationID, result.MessageID, readWord(&result.Read)))
	}))
	mark.Flags().StringVar(&value, "value", "", "read or unread")

	eventPut := identityFlags(verb("put", "Store one delivery event of a message", func(cmd *cobra.Command, store *inbox.Conversations) error {
		result, err := store.PutEvent(inbox.EventRequest{ConversationID: conversation, MessageID: message, Number: number, State: state,
			OccurredAtUTC: occurredAt, WriteKind: writeKind})
		if err != nil {
			return err
		}
		return render(cmd, result, fmt.Sprintf("%s %s/%s #%d %s\n", result.Effect, result.Event.ConversationID, result.Event.MessageID, result.Event.Number, result.Event.State))
	}))
	eventPut.Flags().Int64Var(&number, "number", 0, "event number: 1 for the first, then one more than the last")
	eventPut.Flags().StringVar(&state, "state", "", "delivery state ([a-z][a-z0-9_]{0,63}); its meaning is the caller's")
	eventPut.Flags().StringVar(&occurredAt, "occurred-at", "", "when it happened, RFC 3339 UTC with Z")
	eventPut.Flags().StringVar(&writeKind, "write-kind", "", "live or import")

	followText := func(effect string, list inbox.FollowList) string {
		var b strings.Builder
		if effect != "" {
			b.WriteString(effect + "\n")
		}
		fmt.Fprintf(&b, "Follow %s/%s: revision %d, %d conversations\n", list.ProjectID, list.Owner, list.Revision, len(list.Conversations))
		for _, entry := range list.Conversations {
			fmt.Fprintf(&b, "%s\n", entry.ConversationID)
		}
		return b.String()
	}
	followWrite := func(use, short string, write func(*inbox.Conversations) (inbox.FollowResult, error)) *cobra.Command {
		return verb(use, short, func(cmd *cobra.Command, store *inbox.Conversations) error {
			result, err := write(store)
			if err != nil {
				return err
			}
			return render(cmd, result, followText(result.Effect, result.Follow))
		})
	}
	followList := verb("list", "List the followed conversations in order", func(cmd *cobra.Command, store *inbox.Conversations) error {
		result, err := store.FollowList()
		if err != nil {
			return err
		}
		return render(cmd, result, followText("", result))
	})
	followAdd := conversationFlag(followWrite("add", "Follow a conversation, last in the order; following it again changes nothing",
		func(store *inbox.Conversations) (inbox.FollowResult, error) { return store.FollowAdd(conversation) }))
	followRemove := conversationFlag(followWrite("remove", "Stop following a conversation; removing it again changes nothing",
		func(store *inbox.Conversations) (inbox.FollowResult, error) { return store.FollowRemove(conversation) }))
	followSet := followWrite("set", "Replace the followed conversations with --conversation in the order given",
		func(store *inbox.Conversations) (inbox.FollowResult, error) { return store.FollowSet(conversations) })
	followSet.Flags().StringArrayVar(&conversations, "conversation", nil, "conversation ID, repeatable in order; none follows nothing")

	nameSet := conversationFlag(verb("set", "Set a conversation name and store known agent metadata", func(cmd *cobra.Command, store *inbox.Conversations) error {
		d := systemAgentRegisterDependencies()
		selected, err := dependencies()
		if err != nil {
			return err
		}
		d.workspace = selected
		result, err := setConversationName(d, store, conversation, name, cmd.ErrOrStderr())
		if err != nil {
			return err
		}
		return render(cmd, result, fmt.Sprintf("%s %s %s\n", result.Effect, result.Name.ConversationID, result.Name.Name))
	}))
	nameSet.Flags().StringVar(&name, "name", "", "name, one line of 1-64 code points")
	nameList := verb("list", "List conversation names and stored agent metadata", func(cmd *cobra.Command, store *inbox.Conversations) error {
		result, err := store.NameList()
		if err != nil {
			return err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Names %s/%s: %d conversations\n", result.ProjectID, result.Owner, len(result.Names))
		for _, entry := range result.Names {
			fmt.Fprintf(&b, "%s  %s  %s\n", entry.ConversationID, entry.NamedAtUTC, entry.Name)
		}
		return render(cmd, result, b.String())
	})

	changes := verb("changes", "Show everything written after a cursor: messages, events, read marks, follow and name changes", func(cmd *cobra.Command, store *inbox.Conversations) error {
		var result inbox.Changes
		var err error
		switch {
		case fromEnd && cmd.Flags().Changed("after"):
			return inboxInvalidArguments("--from-end and --after exclude each other")
		case fromEnd:
			result, err = store.ChangesFromEnd()
		default:
			result, err = store.Changes(after, changesLimit)
		}
		if err != nil {
			return err
		}
		return render(cmd, result, inboxV2ChangesText(result))
	})
	changes.Long = "Show, in the order they were written, the messages, delivery events, read marks, follow and name changes after --after\n" +
		"(the next_cursor of an earlier call; empty starts from the beginning). A replayed write is listed again, so apply changes by key.\n" +
		"A follow change carries the follow list as it is now; a name change carries the name as it was set, and only a new name is one.\n" +
		"A line that cannot be used is listed under invalid and passed.\n" +
		"--from-end gives no changes, only next_cursor after the last complete line (empty without a log). To start, take that cursor,\n" +
		"read follow list, name list and message list without --conversation, then follow changes from the cursor; a write in between\n" +
		"can come twice.\n" +
		"inbox_cursor_invalid means the cursor belongs to another log. A delete run that removed messages replaces the log: the new\n" +
		"log starts with a delete change (before_utc) and has nothing written before it. Start again as above; changes from the\n" +
		"empty cursor does not give the messages that are still active."
	changes.Flags().StringVar(&after, "after", "", "next_cursor of an earlier changes call (empty: from the beginning)")
	changes.Flags().IntVar(&changesLimit, "limit", 100, "most changes in one answer (1-500)")
	changes.Flags().BoolVar(&fromEnd, "from-end", false, "give no changes, only the next_cursor at the end of the log, to follow changes from now")

	deleteCommand := verb("delete", "Delete the messages sent before a time, with their events and read marks (ply-inbox-v2)", func(cmd *cobra.Command, store *inbox.Conversations) error {
		if before == "" {
			return inboxInvalidArguments("--before is required")
		}
		var source *string
		if cmd.Flags().Changed("answer-source") {
			source = &answerSource
		}
		result, err := store.Delete(before, source)
		if err != nil {
			return err
		}
		var b strings.Builder
		fmt.Fprintf(&b, "deleted %d messages sent before %s\n", result.Deleted, result.BeforeUTC)
		for _, invalid := range result.Invalid {
			fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.Entry, invalid.Error)
		}
		return render(cmd, result, b.String())
	})
	deleteCommand.Flags().StringVar(&before, "before", "", "delete the messages with sent_at_utc before this time, RFC 3339 UTC with Z")
	deleteCommand.Flags().StringVar(&answerSource, "answer-source", "", "delete only the agent messages with this answer_source, such as ply.loop")

	long := "Contract ply-inbox-v2 (schemas/ply-inbox-v2): conversations of one owner in a project, in <project wrapper>/data/inbox/<owner>/v2/.\n" +
		"The Project is found through the workspace's project metadata."
	deleteCommand.Long = long + "\ndelete --before removes every message whose sent_at_utc is before the time, with its events and read mark; nothing\n" +
		"is kept. With --answer-source only the agent messages with that answer_source (such as ply.loop) go. The conversations'\n" +
		"follow list and names stay. A deleted message is not in message list, message show or changes; event put and message\n" +
		"mark for it are inbox_item_not_found, and message put with the same key creates it again. The messages go a batch at a\n" +
		"time with the lock free in between, so other writes get in. A run that removed messages replaces the log (see changes).\n" +
		"Running it again, or after a run that stopped, is safe. A message that cannot be read whole is listed under invalid and\n" +
		"stays. Ply has no rule about age: the caller chooses the time."
	return []*cobra.Command{
		group("message", "Store, read and mark the messages of a conversation in both directions (ply-inbox-v2)",
			long+"\nmessage put stores one InboxMessagePutRequest@2: direction owner or agent; an owner message has null title, answer_source and\n"+
				"provider and no read mark. A replay of the same payload is unchanged, a different payload under the same conversation and\n"+
				"message is inbox_conflict; provider and write_kind (live or import) are kept from the first write. Both created and unchanged\n"+
				"confirm that the payload is stored.",
			put, show, list, mark),
		group("event", "Store the delivery events of a message (ply-inbox-v2)",
			long+"\nevent put stores one event of an existing message. --number is 1 for the first event and one more than the last for each\n"+
				"next; the same number, state and time as the last is unchanged, anything else is inbox_conflict. Ply checks only the form\n"+
				"of --state. --occurred-at may lie in the past, so import keeps the historical time.",
			eventPut),
		group("follow", "Keep the ordered list of followed conversations (ply-inbox-v2)",
			long+"\nfollow list shows initialized (false until the first write), revision and the conversations in order. add and remove are\n"+
				"idempotent; set replaces the order. The revision grows only when the list changes. Names are kept by name set.",
			followList, followAdd, followRemove, followSet),
		group("name", "Keep the last set name of each conversation (ply-inbox-v2)",
			long+"\nname set stores the name of a conversation, followed or not, with named_at_utc: changed for a new name, unchanged for\n"+
				"the same name, which keeps its time. Only a change is a name change in changes. name list gives every name of the owner\n"+
				"ordered by conversation, to read at start. The names are kept in names.json and survive a restart.",
			nameSet, nameList),
		changes,
		deleteCommand,
	}
}

func inboxV2ItemText(item inbox.ConversationItem) string {
	var b strings.Builder
	title := "-"
	if item.Title != nil {
		title = *item.Title
	}
	fmt.Fprintf(&b, "%s\nItem: %s/%s\nDirection: %s\nSent: %s\n", title, item.ConversationID, item.MessageID, item.Direction, item.SentAtUTC)
	if item.Direction == inbox.DirectionAgent {
		fmt.Fprintf(&b, "Read: %s\nProvider: %s\n", readWord(item.Read), *item.Provider)
	}
	if item.LastEvent != nil {
		fmt.Fprintf(&b, "Delivery: #%d %s at %s\n", item.LastEvent.Number, item.LastEvent.State, item.LastEvent.OccurredAtUTC)
	}
	fmt.Fprintf(&b, "\n%s", withNewline(item.Text))
	return b.String()
}

func inboxV2ListText(list inbox.ConversationList) string {
	var b strings.Builder
	if list.ConversationID != nil {
		fmt.Fprintf(&b, "Conversation %s/%s %s: %d messages\n", list.ProjectID, list.Owner, *list.ConversationID, list.TotalCount)
	} else {
		fmt.Fprintf(&b, "Messages %s/%s: %d messages\n", list.ProjectID, list.Owner, list.TotalCount)
	}
	for _, item := range list.Items {
		read, state, title := "-", "-", "-"
		if item.Direction == inbox.DirectionAgent {
			read = readWord(item.Read)
		}
		if item.LastEvent != nil {
			state = item.LastEvent.State
		}
		if item.Title != nil {
			title = *item.Title
		}
		id := item.MessageID
		if list.ConversationID == nil {
			id = item.ConversationID + "/" + item.MessageID
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s  %s  %s\n", item.SentAtUTC, item.Direction, read, id, state, title)
	}
	for _, invalid := range list.Invalid {
		fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.Entry, invalid.Error)
	}
	if list.NextCursor != nil {
		fmt.Fprintf(&b, "Next cursor: %s\n", *list.NextCursor)
	}
	return b.String()
}

func inboxV2ChangesText(changes inbox.Changes) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Changes %s/%s: %d changes\n", changes.ProjectID, changes.Owner, len(changes.Changes))
	for _, change := range changes.Changes {
		switch change.Type {
		case inbox.ChangeMessage:
			fmt.Fprintf(&b, "message %s/%s %s\n", change.Message.ConversationID, change.Message.MessageID, change.Message.Direction)
		case inbox.ChangeEvent:
			fmt.Fprintf(&b, "event %s/%s #%d %s\n", change.Event.ConversationID, change.Event.MessageID, change.Event.Number, change.Event.State)
		case inbox.ChangeReadMark:
			fmt.Fprintf(&b, "read_mark %s/%s %s\n", change.ReadMark.ConversationID, change.ReadMark.MessageID, readWord(&change.ReadMark.Read))
		case inbox.ChangeFollow:
			fmt.Fprintf(&b, "follow revision %d\n", change.Follow.Revision)
		case inbox.ChangeName:
			fmt.Fprintf(&b, "name %s %s\n", change.Name.ConversationID, change.Name.Name)
		case inbox.ChangeDelete:
			fmt.Fprintf(&b, "delete before %s\n", change.Delete.BeforeUTC)
		}
	}
	for _, invalid := range changes.Invalid {
		fmt.Fprintf(&b, "invalid: %s: %s\n", invalid.Entry, invalid.Error)
	}
	fmt.Fprintf(&b, "Next cursor: %s\n", changes.NextCursor)
	if changes.More {
		b.WriteString("More: yes\n")
	}
	return b.String()
}

func setConversationName(d agentRegisterDependencies, chat *inbox.Conversations, id, name string, stderr io.Writer) (inbox.NameResult, error) {
	withoutAgent := func(err error) (inbox.NameResult, error) {
		agentretire.WarnMetadata(stderr, err)
		return chat.NameSet(id, name)
	}
	store, err := d.store()
	if err != nil {
		return withoutAgent(err)
	}
	var result inbox.NameResult
	wrote := false
	err = store.WithRecords(func(records []agentregister.Record) error {
		var metadata inbox.AgentMetadata
		known := agentretire.RegisteredConversations(records, func() agentregister.Herdr { return d.readHerdr().register() }, "")
		if posts := known[id]; len(posts) == 1 {
			metadata = agentretire.Metadata(posts[0])
		}
		wrote = true
		var err error
		result, err = chat.NameSetWithAgent(id, name, metadata)
		if err != nil && metadata != (inbox.AgentMetadata{}) {
			result, err = withoutAgent(err)
		}
		if err == nil && metadata != (inbox.AgentMetadata{}) {
			projects, metadataErr := dataUsageProjects(d.workspace, "")
			if metadataErr == nil {
				metadataErr = agentretire.PreserveMetadata(projects, map[string][]agentregister.Record{id: known[id]}, false, chat)
			}
			agentretire.WarnMetadata(stderr, metadataErr)
		}
		return err
	})
	if err != nil && !wrote {
		return withoutAgent(err)
	}
	return result, err
}
