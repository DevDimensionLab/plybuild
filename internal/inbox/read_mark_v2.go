package inbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

var readMarkKeysV2 = []string{"kind", "schema_version", "conversation_id", "message_id", "marked_at_utc"}

// decodeReadMarkV2 strictly decodes the read mark of a message.
func decodeReadMarkV2(contents []byte, conversation, message string) (ReadMarkV2, error) {
	f, err := closedObject(contents, readMarkKeysV2)
	if err != nil {
		return ReadMarkV2{}, itemInvalid("read mark: " + err.Error())
	}
	mark := ReadMarkV2{SchemaVersion: SchemaVersionV2}
	ok := f.str("kind", &mark.Kind) && f.integer("schema_version", SchemaVersionV2) && f.str("conversation_id", &mark.ConversationID) &&
		f.str("message_id", &mark.MessageID) && f.str("marked_at_utc", &mark.MarkedAtUTC)
	switch {
	case !ok:
		return ReadMarkV2{}, itemInvalid("read mark: " + f.problem)
	case mark.Kind != ReadMarkKindV2 || mark.ConversationID != conversation || mark.MessageID != message || !validCanonicalTime(mark.MarkedAtUTC):
		return ReadMarkV2{}, itemInvalid("read mark does not match its message")
	}
	return mark, nil
}

// readMark returns the valid read mark, or nil without one. An invalid one is an error.
func (c *Conversations) readMark(conversation, message string) (*ReadMarkV2, error) {
	contents, err := c.readFile(c.markPath(conversation, message))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	}
	mark, err := decodeReadMarkV2(contents, conversation, message)
	if err != nil {
		return nil, err
	}
	return &mark, nil
}

// readState is the read state of an agent message, or nil when its mark is unreadable.
func (c *Conversations) readState(conversation, message string) *bool {
	mark, err := c.readMark(conversation, message)
	if err != nil {
		return nil
	}
	read := mark != nil
	return &read
}

// MarkMessage sets or removes the read mark of an existing agent message;
// an owner message has none. It never touches the message, and every
// accepted mark is logged.
func (c *Conversations) MarkMessage(conversation, message string, value MarkValue) (MarkResult, error) {
	if err := checkIdentity(conversation, message); err != nil {
		return MarkResult{}, err
	}
	if value != MarkRead && value != MarkUnread {
		return MarkResult{}, invalidArguments("value must be read or unread")
	}
	unlock, err := c.lockForWrite(c.dir())
	if err != nil {
		return MarkResult{}, err
	}
	defer unlock()
	stored, _, found, err := c.lookupMessage(conversation, message)
	switch {
	case err != nil:
		return MarkResult{}, err
	case !found:
		return MarkResult{}, notFound(conversation, message)
	case stored.Direction != DirectionAgent:
		return MarkResult{}, invalidArguments("an owner message has no read mark")
	}
	// Only an existing message gets the directory: a mark for an archived
	// message leaves nothing.
	if err := ensureDirectory(filepath.Dir(c.markPath(conversation, message))); err != nil {
		return MarkResult{}, err
	}
	// An invalid mark reads as unknown; unread removes it and read replaces it.
	mark, err := c.readMark(conversation, message)
	present := mark != nil
	var inboxError *Error
	invalid := errors.As(err, &inboxError) && inboxError.Class == ClassItemInvalid
	if err != nil && !invalid {
		return MarkResult{}, err
	}
	result := MarkResult{MarkResultKindV2, SchemaVersionV2, conversation, message, value == MarkRead, EffectNone}
	// The logged time is the time of the stored mark; without a mark there is none.
	path, at := c.markPath(conversation, message), (*string)(nil)
	if present && value == MarkRead {
		at = &mark.MarkedAtUTC
	}
	switch {
	case value == MarkRead && (!present || invalid):
		now := c.nowUTC()
		at = &now
		encoded, err := encodeJSON(ReadMarkV2{ReadMarkKindV2, SchemaVersionV2, conversation, message, now})
		if err != nil {
			return MarkResult{}, ioError("encode read mark", err)
		}
		if err := c.replace(path, encoded, fileMode); err != nil {
			return MarkResult{}, ioError("write read mark", err)
		}
		result.Effect = EffectMarked
	case value == MarkUnread && (present || invalid):
		if err := os.Remove(path); err != nil {
			return MarkResult{}, ioError("remove read mark", err)
		}
		if err := syncDirectory(filepath.Dir(path)); err != nil {
			return MarkResult{}, ioError("sync read directory", err)
		}
		result.Effect = EffectMarked
	}
	read := result.Read
	if err := c.appendLog(logEntry{Type: ChangeReadMark, ConversationID: conversation, MessageID: message, Read: &read, MarkedAtUTC: at}); err != nil {
		return MarkResult{}, err
	}
	return result, nil
}
