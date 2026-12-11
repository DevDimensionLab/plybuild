package inbox

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

// MessagePutRequest is InboxMessagePutRequest@2. Project and owner come from
// the store. An owner message has null title, answer_source and provider.
type MessagePutRequest struct {
	Kind           string  `json:"kind"`
	ConversationID string  `json:"conversation_id"`
	MessageID      string  `json:"message_id"`
	Direction      string  `json:"direction"`
	SentAtUTC      string  `json:"sent_at_utc"`
	Title          *string `json:"title"`
	Text           string  `json:"text"`
	AnswerSource   *string `json:"answer_source"`
	Provider       *string `json:"provider"`
	WriteKind      string  `json:"write_kind"`
}

var (
	messagePutRequestKeys = []string{"kind", "conversation_id", "message_id", "direction", "sent_at_utc", "title", "text", "answer_source", "provider", "write_kind"}
	messageKeysV2         = []string{"kind", "schema_version", "project_id", "owner", "conversation_id", "message_id", "direction", "sent_at_utc", "title", "text",
		"answer_source", "provider", "write_kind", "recorded_at_utc", "payload_sha256"}
	// messagePayloadFields is the order conflicting_fields are reported in.
	messagePayloadFields = []string{"direction", "sent_at_utc", "title", "text", "answer_source"}
	messageFilePattern   = regexp.MustCompile(`^([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)_(msg_[0-9a-f]{32})\.json$`)
)

// DecodeMessagePutRequest reads one closed InboxMessagePutRequest@2 of at most
// 512 KiB. Field rules are checked by PutMessage.
func DecodeMessagePutRequest(raw []byte) (MessagePutRequest, error) {
	if len(raw) > maxRequestBytes {
		return MessagePutRequest{}, invalidArguments("request exceeds 512 KiB")
	}
	f, err := closedObject(raw, messagePutRequestKeys)
	if err != nil {
		return MessagePutRequest{}, invalidArguments("request: " + err.Error())
	}
	var req MessagePutRequest
	ok := f.str("kind", &req.Kind) && f.str("conversation_id", &req.ConversationID) && f.str("message_id", &req.MessageID) &&
		f.str("direction", &req.Direction) && f.str("sent_at_utc", &req.SentAtUTC) && f.nullableStr("title", &req.Title) && f.str("text", &req.Text) &&
		f.nullableStr("answer_source", &req.AnswerSource) && f.nullableStr("provider", &req.Provider) && f.str("write_kind", &req.WriteKind)
	if !ok {
		return MessagePutRequest{}, invalidArguments("request: " + f.problem)
	}
	return req, nil
}

// checkMessage validates req and returns it with the canonical sent time and
// trimmed title.
func checkMessage(req MessagePutRequest) (MessagePutRequest, error) {
	switch {
	case req.Kind != MessagePutRequestKindV2:
		return req, invalidArguments("kind must be " + MessagePutRequestKindV2)
	case !conversationPattern.MatchString(req.ConversationID):
		return req, invalidArguments("conversation_id must match conv_ and 32 lowercase hex")
	case !messagePattern.MatchString(req.MessageID):
		return req, invalidArguments("message_id must match msg_ and 32 lowercase hex")
	case req.Direction != DirectionOwner && req.Direction != DirectionAgent:
		return req, invalidArguments("direction must be owner or agent")
	case !utf8.ValidString(req.Text) || utf8.RuneCountInString(req.Text) > maxBodyRunes:
		return req, invalidArguments("text must be UTF-8 of at most 32000 code points")
	case req.WriteKind != WriteKindLive && req.WriteKind != WriteKindImport:
		return req, invalidArguments("write_kind must be live or import")
	}
	sent, err := canonicalTime(req.SentAtUTC)
	if err != nil {
		return req, invalidArguments("sent_at_utc must be RFC 3339 with Z and at most 9 fraction digits")
	}
	req.SentAtUTC = sent
	if req.Direction == DirectionOwner {
		if req.Title != nil || req.AnswerSource != nil || req.Provider != nil {
			return req, invalidArguments("an owner message has null title, answer_source and provider")
		}
		return req, nil
	}
	if req.Title != nil {
		trimmed := strings.TrimSpace(*req.Title)
		if !oneLine(*req.Title) || !validTitle(trimmed) {
			return req, invalidArguments("title must be null or one line of 1-60 code points without control or format characters")
		}
		req.Title = &trimmed
	}
	switch {
	case req.AnswerSource == nil || !sourcePattern.MatchString(*req.AnswerSource):
		return req, invalidArguments("an agent message needs a valid answer_source")
	case req.Provider == nil || !providerPattern.MatchString(*req.Provider):
		return req, invalidArguments("an agent message needs a valid provider")
	}
	return req, nil
}

func messagePayloadValues(m ConversationMessage) map[string]canonicaljson.Value {
	return map[string]canonicaljson.Value{"direction": m.Direction, "sent_at_utc": m.SentAtUTC, "title": nullable(m.Title), "text": m.Text,
		"answer_source": nullable(m.AnswerSource)}
}

// messagePayloadSHA256 is "sha256:" + hex SHA-256 of the RFC 8785 InboxPayload@2.
func messagePayloadSHA256(m ConversationMessage) (string, error) {
	object := canonicaljson.Object{
		{Name: "kind", Value: PayloadKindV2}, {Name: "project_id", Value: m.ProjectID}, {Name: "owner", Value: m.Owner},
		{Name: "conversation_id", Value: m.ConversationID}, {Name: "message_id", Value: m.MessageID},
	}
	values := messagePayloadValues(m)
	for _, name := range messagePayloadFields {
		object = append(object, canonicaljson.Member{Name: name, Value: values[name]})
	}
	encoded, err := canonicaljson.Marshal(object)
	if err != nil {
		return "", invalidArguments("payload is not canonical JSON")
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func messageFileName(m ConversationMessage) string {
	return compactTime(m.SentAtUTC) + "_" + m.MessageID + fileSuffix
}

// PutMessage stores the message once. A replay of the same payload is
// unchanged; a different payload under the same identity is a conflict. Both
// created and unchanged confirm that the payload is stored, and both are logged.
func (c *Conversations) PutMessage(req MessagePutRequest) (MessagePutResult, error) {
	req, err := checkMessage(req)
	if err != nil {
		return MessagePutResult{}, err
	}
	message := ConversationMessage{Kind: MessageKindV2, SchemaVersion: SchemaVersionV2, ProjectID: c.project, Owner: c.owner,
		ConversationID: req.ConversationID, MessageID: req.MessageID, Direction: req.Direction, SentAtUTC: req.SentAtUTC, Title: req.Title,
		Text: req.Text, AnswerSource: req.AnswerSource, Provider: req.Provider, WriteKind: req.WriteKind, RecordedAtUTC: c.nowUTC()}
	if message.PayloadSHA256, err = messagePayloadSHA256(message); err != nil {
		return MessagePutResult{}, err
	}
	unlock, err := c.lockForWrite(c.messagesDir(message.ConversationID))
	if err != nil {
		return MessagePutResult{}, err
	}
	defer unlock()
	existing, name, found, err := c.lookupMessage(message.ConversationID, message.MessageID)
	if err != nil {
		return MessagePutResult{}, err
	}
	result := MessagePutResult{MessagePutResultKindV2, SchemaVersionV2, EffectUnchanged, existing}
	switch {
	case found && existing.PayloadSHA256 != message.PayloadSHA256:
		return MessagePutResult{}, &Error{Class: ClassConflict, Detail: "payload differs", ConflictingFields: messageConflicts(existing, message),
			ExistingPayloadSHA256: existing.PayloadSHA256, SubmittedPayloadSHA256: message.PayloadSHA256}
	case !found:
		contents, err := encodeJSON(message)
		if err != nil {
			return MessagePutResult{}, ioError("encode message", err)
		}
		// An archive run that stopped after the message file left the events
		// and the mark of the archived message; a new message has none.
		for _, left := range []string{c.eventsPath(message.ConversationID, message.MessageID), c.markPath(message.ConversationID, message.MessageID)} {
			if err := c.remove(left); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return MessagePutResult{}, ioError("remove what an archived message left", err)
			}
		}
		name = messageFileName(message)
		if err := c.replace(filepath.Join(c.messagesDir(message.ConversationID), name), contents, fileMode); err != nil {
			return MessagePutResult{}, ioError("write message", err)
		}
		result.Effect, result.Message = EffectCreated, message
	}
	if err := c.appendLog(logEntry{Type: ChangeMessage, ConversationID: message.ConversationID, MessageID: message.MessageID, File: name}); err != nil {
		return MessagePutResult{}, err
	}
	return result, nil
}

// lockForWrite creates the Inbox root, takes the lock and then creates the
// v2 directories down to dir, which lies inside the v2 directory.
func (c *Conversations) lockForWrite(dir string) (func(), error) {
	if err := os.MkdirAll(c.root, dirMode); err != nil {
		return nil, ioError("create inbox directory", err)
	}
	unlock, err := c.lock()
	if err != nil {
		return nil, err
	}
	paths := []string{filepath.Join(c.root, c.owner), c.dir()}
	if rel, err := filepath.Rel(c.dir(), dir); err == nil && rel != "." {
		next := c.dir()
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			next = filepath.Join(next, part)
			paths = append(paths, next)
		}
	}
	if err := ensureDirectories(paths...); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func messageConflicts(a, b ConversationMessage) []string {
	left, right := messagePayloadValues(a), messagePayloadValues(b)
	fields := []string{}
	for _, name := range messagePayloadFields {
		if left[name] != right[name] {
			fields = append(fields, name)
		}
	}
	return fields
}

// messageFiles lists the valid message file names of a conversation by
// message ID and reports every other name. A missing conversation has none.
func (c *Conversations) messageFiles(conversation string) (map[string][]string, []InvalidEntry, error) {
	byMessage, invalid := map[string][]string{}, []InvalidEntry{}
	for _, dir := range []string{filepath.Join(c.root, c.owner), c.dir(), filepath.Join(c.dir(), conversationsDir), c.conversationDir(conversation), c.messagesDir(conversation)} {
		if exists, err := realDirectory(dir); err != nil || !exists {
			return byMessage, invalid, err
		}
	}
	c.ops.dirReads++
	entries, err := os.ReadDir(c.messagesDir(conversation))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// An archive run removed the directory with its last message.
		return byMessage, invalid, nil
	case err != nil:
		return nil, nil, ioError("read conversation directory", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		match := messageFilePattern.FindStringSubmatch(name)
		switch {
		case match == nil || !validCompactTime(match[1]):
			invalid = append(invalid, InvalidEntry{conversation + "/" + name, ClassItemInvalid + ": invalid file name"})
		case !entry.Type().IsRegular():
			invalid = append(invalid, InvalidEntry{conversation + "/" + name, ClassItemInvalid + ": not a regular file"})
		default:
			byMessage[match[2]] = append(byMessage[match[2]], name)
		}
	}
	return byMessage, invalid, nil
}

// lookupMessage finds a message by identity; two files with it are invalid.
func (c *Conversations) lookupMessage(conversation, message string) (ConversationMessage, string, bool, error) {
	files, _, err := c.messageFiles(conversation)
	if err != nil {
		return ConversationMessage{}, "", false, err
	}
	switch names := files[message]; len(names) {
	case 0:
		return ConversationMessage{}, "", false, nil
	case 1:
		stored, err := c.readMessage(conversation, names[0])
		if errors.Is(err, errMessageGone) {
			return ConversationMessage{}, "", false, nil
		}
		return stored, names[0], err == nil, err
	}
	return ConversationMessage{}, "", false, itemInvalid("duplicate identity")
}

// readMessage reads and strictly decodes one message file of conversation.
// A file that cannot be read now is inbox_io_error, which may pass; a
// malformed file is inbox_item_invalid, and a missing one errMessageGone.
func (c *Conversations) readMessage(conversation, name string) (ConversationMessage, error) {
	contents, err := c.readFile(filepath.Join(c.messagesDir(conversation), name))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ConversationMessage{}, errMessageGone
	case err != nil:
		return ConversationMessage{}, err
	}
	return c.decodeMessageFile(contents, conversation, name)
}

func (c *Conversations) decodeMessageFile(contents []byte, conversation, name string) (ConversationMessage, error) {
	f, err := closedObject(contents, messageKeysV2)
	if err != nil {
		return ConversationMessage{}, itemInvalid(err.Error())
	}
	m := ConversationMessage{SchemaVersion: SchemaVersionV2}
	ok := f.str("kind", &m.Kind) && f.integer("schema_version", SchemaVersionV2) && f.str("project_id", &m.ProjectID) && f.str("owner", &m.Owner) &&
		f.str("conversation_id", &m.ConversationID) && f.str("message_id", &m.MessageID) && f.str("direction", &m.Direction) &&
		f.str("sent_at_utc", &m.SentAtUTC) && f.nullableStr("title", &m.Title) && f.str("text", &m.Text) && f.nullableStr("answer_source", &m.AnswerSource) &&
		f.nullableStr("provider", &m.Provider) && f.str("write_kind", &m.WriteKind) && f.str("recorded_at_utc", &m.RecordedAtUTC) &&
		f.str("payload_sha256", &m.PayloadSHA256)
	switch {
	case !ok:
		return ConversationMessage{}, itemInvalid(f.problem)
	case m.Kind != MessageKindV2:
		return ConversationMessage{}, itemInvalid("unsupported kind")
	case m.ProjectID != c.project || m.Owner != c.owner || m.ConversationID != conversation:
		return ConversationMessage{}, itemInvalid("project, owner or conversation does not match the store")
	case !validCanonicalTime(m.SentAtUTC) || !validCanonicalTime(m.RecordedAtUTC):
		return ConversationMessage{}, itemInvalid("times must be canonical")
	case name != messageFileName(m):
		return ConversationMessage{}, itemInvalid("content does not match file name")
	}
	checked, err := checkMessage(MessagePutRequest{MessagePutRequestKindV2, m.ConversationID, m.MessageID, m.Direction, m.SentAtUTC, m.Title, m.Text,
		m.AnswerSource, m.Provider, m.WriteKind})
	if err != nil {
		return ConversationMessage{}, itemInvalid("stored message: " + err.(*Error).Detail)
	}
	if m.Title != nil && *checked.Title != *m.Title {
		return ConversationMessage{}, itemInvalid("title is not trimmed")
	}
	if hash, err := messagePayloadSHA256(m); err != nil || hash != m.PayloadSHA256 {
		return ConversationMessage{}, itemInvalid("payload_sha256 does not match the payload")
	}
	return m, nil
}

// ShowMessage returns one message with its read state and last event.
func (c *Conversations) ShowMessage(conversation, message string) (ConversationItem, error) {
	if err := checkIdentity(conversation, message); err != nil {
		return ConversationItem{}, err
	}
	stored, _, found, err := c.lookupMessage(conversation, message)
	switch {
	case err != nil:
		return ConversationItem{}, err
	case !found:
		return ConversationItem{}, notFound(conversation, message)
	}
	item, err := c.item(stored)
	if errors.Is(err, errMessageGone) {
		return ConversationItem{}, notFound(conversation, message)
	}
	return item, err
}

// messageGone reports that the message file is not there. An archive run
// removes the message file before the events and the mark, so events and a
// mark read before a file that is still there are the message's own.
func (c *Conversations) messageGone(conversation, name string) bool {
	_, err := c.lstat(filepath.Join(c.messagesDir(conversation), name))
	return errors.Is(err, fs.ErrNotExist)
}

// item adds the read state and last event to a stored message. A message
// archived meanwhile is errMessageGone, never an item without its events.
func (c *Conversations) item(m ConversationMessage) (ConversationItem, error) {
	events, err := c.readEvents(m.ConversationID, m.MessageID)
	if err != nil {
		return ConversationItem{}, err
	}
	var last *Event
	if len(events) > 0 {
		last = &events[len(events)-1]
	}
	var read *bool
	if m.Direction == DirectionAgent {
		read = c.readState(m.ConversationID, m.MessageID)
	}
	if c.messageGone(m.ConversationID, messageFileName(m)) {
		return ConversationItem{}, errMessageGone
	}
	return newConversationItem(m, read, last), nil
}

// uniqueNames returns the file name of each message ID with exactly one file
// and reports the files of every other.
func uniqueNames(conversation string, files map[string][]string, invalid *[]InvalidEntry) []string {
	ids := make([]string, 0, len(files))
	for id := range files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	names := []string{}
	for _, id := range ids {
		found := files[id]
		if len(found) > 1 {
			for _, name := range found {
				*invalid = append(*invalid, InvalidEntry{conversation + "/" + name, ClassItemInvalid + ": duplicate identity"})
			}
			continue
		}
		names = append(names, found[0])
	}
	return names
}

// allKeyPattern is the key of a message in the list of every conversation:
// <time>_<message>_<conversation>, so descending order is newest first, then
// message ID and conversation ID descending.
var allKeyPattern = regexp.MustCompile(`^([0-9]{8}T[0-9]{6}\.[0-9]{9}Z)_(msg_[0-9a-f]{32})_(conv_[0-9a-f]{32})$`)

// ListMessages returns one page of every conversation, newest first by sent
// time, then by message ID and conversation ID descending. It reads the
// directory names of every conversation and only the page's files. A file or
// directory that cannot be read now fails the page; lasting damage is listed
// under invalid.
func (c *Conversations) ListMessages(limit int, cursor string) (ConversationList, error) {
	if limit < 1 || limit > 50 {
		return ConversationList{}, invalidArguments("--limit must be 1-50")
	}
	result := ConversationList{Kind: ListKindV2, SchemaVersion: SchemaVersionV2, ProjectID: c.project, Owner: c.owner, Limit: limit,
		Items: []ConversationItem{}, Invalid: []InvalidEntry{}}
	after := ""
	if cursor != "" {
		key, err := c.decodeListCursor("", cursor)
		if err != nil {
			return ConversationList{}, err
		}
		after, result.Cursor = key, &cursor
	}
	keys, err := c.allMessageKeys(&result.Invalid)
	if err != nil {
		return ConversationList{}, err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(keys)))
	result.TotalCount = len(keys)
	start := sort.Search(len(keys), func(i int) bool { return after == "" || keys[i] < after })
	end := min(start+limit, len(keys))
	for _, key := range keys[start:end] {
		match := allKeyPattern.FindStringSubmatch(key)
		conversation, name := match[3], match[1]+"_"+match[2]+fileSuffix
		stored, err := c.readMessage(conversation, name)
		var item ConversationItem
		if err == nil {
			item, err = c.item(stored)
		}
		if errors.Is(err, errMessageGone) {
			continue // archived since the directory was read
		}
		if transient(err) {
			return ConversationList{}, err
		}
		if err != nil {
			result.Invalid = append(result.Invalid, InvalidEntry{conversation + "/" + name, errorText(err)})
			continue
		}
		result.Items = append(result.Items, item)
	}
	if end < len(keys) {
		next := c.encodeListCursor("", keys[end-1])
		result.NextCursor = &next
	}
	return result, nil
}

// allMessageKeys returns the key of every message with one file in every
// conversation and reports every other directory entry.
func (c *Conversations) allMessageKeys(invalid *[]InvalidEntry) ([]string, error) {
	keys := []string{}
	root := filepath.Join(c.dir(), conversationsDir)
	for _, dir := range []string{filepath.Join(c.root, c.owner), c.dir(), root} {
		if exists, err := realDirectory(dir); err != nil || !exists {
			return keys, err
		}
	}
	c.ops.dirReads++
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, ioError("read conversations directory", err)
	}
	for _, entry := range entries {
		conversation := entry.Name()
		switch {
		case strings.HasPrefix(conversation, "."):
			continue
		case !conversationPattern.MatchString(conversation) || !entry.IsDir():
			*invalid = append(*invalid, InvalidEntry{conversation, ClassItemInvalid + ": not a conversation directory"})
			continue
		}
		files, found, err := c.messageFiles(conversation)
		if transient(err) {
			return nil, err
		}
		if err != nil {
			*invalid = append(*invalid, InvalidEntry{conversation, errorText(err)})
			continue
		}
		*invalid = append(*invalid, found...)
		for _, name := range uniqueNames(conversation, files, invalid) {
			keys = append(keys, strings.TrimSuffix(name, fileSuffix)+"_"+conversation)
		}
	}
	return keys, nil
}

var listCursorKeysV2 = []string{"version", "project_id", "owner", "conversation_id", "key"}

// encodeListCursor binds key to the list it came from; conversation is empty
// for the list of every conversation.
func (c *Conversations) encodeListCursor(conversation, key string) string {
	encoded, _ := canonicaljson.Marshal(canonicaljson.Object{
		{Name: "version", Value: int64(SchemaVersionV2)}, {Name: "project_id", Value: c.project}, {Name: "owner", Value: c.owner},
		{Name: "conversation_id", Value: conversation}, {Name: "key", Value: key},
	})
	return base64.RawURLEncoding.EncodeToString(encoded)
}

func (c *Conversations) decodeListCursor(conversation, cursor string) (string, error) {
	invalid := invalidArguments("--cursor is not a next_cursor of this project, owner and conversation")
	raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil {
		return "", invalid
	}
	f, err := closedObject(raw, listCursorKeysV2)
	if err != nil {
		return "", invalid
	}
	var project, owner, scope, key string
	if !f.integer("version", SchemaVersionV2) || !f.str("project_id", &project) || !f.str("owner", &owner) || !f.str("conversation_id", &scope) ||
		!f.str("key", &key) || project != c.project || owner != c.owner || scope != conversation {
		return "", invalid
	}
	pattern := messageFilePattern
	if conversation == "" {
		pattern = allKeyPattern
	}
	if match := pattern.FindStringSubmatch(key); match == nil || !validCompactTime(match[1]) {
		return "", invalid
	}
	return key, nil
}

// ListConversation returns one page of a conversation, newest first by sent
// time and then by message ID. Only page items are read. A file that cannot be
// read now fails the page; lasting damage is listed under invalid.
func (c *Conversations) ListConversation(conversation string, limit int, cursor string) (ConversationList, error) {
	if !conversationPattern.MatchString(conversation) {
		return ConversationList{}, invalidArguments("conversation must match conv_ and 32 lowercase hex")
	}
	if limit < 1 || limit > 50 {
		return ConversationList{}, invalidArguments("--limit must be 1-50")
	}
	result := ConversationList{Kind: ListKindV2, SchemaVersion: SchemaVersionV2, ProjectID: c.project, Owner: c.owner, ConversationID: &conversation,
		Limit: limit, Items: []ConversationItem{}}
	after := ""
	if cursor != "" {
		key, err := c.decodeListCursor(conversation, cursor)
		if err != nil {
			return ConversationList{}, err
		}
		after, result.Cursor = key, &cursor
	}
	files, invalid, err := c.messageFiles(conversation)
	if err != nil {
		return ConversationList{}, err
	}
	result.Invalid = invalid
	names := uniqueNames(conversation, files, &result.Invalid)
	// File names are <time>_<message>.json with a fixed-width time, so
	// descending name order is newest first, then message ID descending.
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	result.TotalCount = len(names)
	start := sort.Search(len(names), func(i int) bool { return after == "" || names[i] < after })
	end := min(start+limit, len(names))
	for _, name := range names[start:end] {
		stored, err := c.readMessage(conversation, name)
		var item ConversationItem
		if err == nil {
			item, err = c.item(stored)
		}
		if errors.Is(err, errMessageGone) {
			continue // archived since the directory was read
		}
		if transient(err) {
			return ConversationList{}, err
		}
		if err != nil {
			result.Invalid = append(result.Invalid, InvalidEntry{conversation + "/" + name, errorText(err)})
			continue
		}
		result.Items = append(result.Items, item)
	}
	if end < len(names) {
		next := c.encodeListCursor(conversation, names[end-1])
		result.NextCursor = &next
	}
	return result, nil
}

// transient reports an inbox_io_error: a file that cannot be read now may be
// readable later, so a list fails instead of passing what it cannot read.
func transient(err error) bool {
	var inboxError *Error
	return errors.As(err, &inboxError) && inboxError.Class == ClassIOError
}
