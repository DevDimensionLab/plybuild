package inbox

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"strconv"
)

const (
	maxChangesLimit = 500
	// maxChangesBytes bounds how much of the log and how much message text
	// one changes call reads.
	maxChangesBytes = 4 << 20
)

// Changes returns what was written after cursor, in log order: messages,
// events, read marks, follow and name changes, and the archive line of a log
// that replaced another. The empty cursor starts at the beginning of the log
// as it is now. A replayed write is logged again, so a reader may get the same
// change twice and must apply changes by key. A line that can never be used
// is reported under invalid and passed; a line whose file cannot be read now
// (inbox_io_error) ends the page before it, and fails the call when it is the
// first. Without news only the log is read.
func (c *Conversations) Changes(cursor string, limit int) (Changes, error) {
	if limit < 1 || limit > maxChangesLimit {
		return Changes{}, invalidArguments("--limit must be 1-500")
	}
	result := Changes{Kind: ChangesKindV2, SchemaVersion: SchemaVersionV2, ProjectID: c.project, Owner: c.owner, Cursor: cursor, NextCursor: cursor,
		Changes: []Change{}, Invalid: []ChangeInvalid{}}
	var logID string
	var offset int64
	if cursor != "" {
		var err error
		if logID, offset, err = c.decodeChangesCursor(cursor); err != nil {
			return Changes{}, err
		}
	}
	file, header, headerEnd, err := c.openLog()
	switch {
	case errors.Is(err, fs.ErrNotExist) && cursor == "":
		return result, nil
	case errors.Is(err, fs.ErrNotExist):
		return Changes{}, &Error{Class: ClassCursorInvalid, Detail: "the log of this cursor is gone; start again with changes --from-end and the lists"}
	case err != nil:
		return Changes{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return Changes{}, ioError("stat log", err)
	}
	size := info.Size()
	if cursor == "" {
		offset = headerEnd
	} else if logID != header.LogID || offset < headerEnd || offset > size || !lineStart(file, offset) {
		return Changes{}, &Error{Class: ClassCursorInvalid, Detail: "the cursor belongs to another log; start again with changes --from-end and the lists"}
	}
	result.NextCursor = c.encodeChangesCursor(header.LogID, offset)
	if offset == size {
		return result, nil
	}
	chunk := make([]byte, min(size-offset, maxChangesBytes))
	n, err := file.ReadAt(chunk, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return Changes{}, ioError("read log", err)
	}
	chunk = chunk[:n]
	var follow *FollowList
	consumed, text := 0, 0
	for len(result.Changes)+len(result.Invalid) < limit && text < maxChangesBytes {
		end := bytes.IndexByte(chunk[consumed:], '\n')
		if end < 0 {
			break
		}
		line, at := chunk[consumed:consumed+end], offset+int64(consumed)
		entry, err := decodeLogEntry(line)
		var change Change
		if err == nil {
			change, err = c.change(entry, &follow)
		}
		var inboxError *Error
		switch {
		case errors.As(err, &inboxError) && inboxError.Class == ClassIOError && len(result.Changes)+len(result.Invalid) == 0:
			// Nothing to give yet: the caller retries the same cursor.
			return Changes{}, err
		case errors.As(err, &inboxError) && inboxError.Class == ClassIOError:
			// Stop before the line, so the cursor never passes it.
			result.NextCursor, result.More = c.encodeChangesCursor(header.LogID, at), true
			return result, nil
		}
		consumed += end + 1
		if err != nil {
			invalid := ChangeInvalid{Entry: "log@" + strconv.FormatInt(at, 10), Error: errorText(err)}
			invalid.ConversationID, invalid.MessageID = entry.names()
			result.Invalid = append(result.Invalid, invalid)
			continue
		}
		if change.Message != nil {
			text += len(change.Message.Text)
		}
		result.Changes = append(result.Changes, change)
	}
	result.NextCursor = c.encodeChangesCursor(header.LogID, offset+int64(consumed))
	// More lines wait in this chunk, or the chunk stopped before the end of the log.
	result.More = bytes.IndexByte(chunk[consumed:], '\n') >= 0 || offset+int64(n) < size
	return result, nil
}

// change turns one decoded log line into its change. The follow list is read once
// per call and given as it is now.
func (c *Conversations) change(entry logEntry, follow **FollowList) (Change, error) {
	switch entry.Type {
	case ChangeMessage:
		message, err := c.readMessage(entry.ConversationID, entry.File)
		if err != nil {
			return Change{}, err
		}
		// As in show and list, a message whose events cannot be read is not
		// given, so no reader takes it for a message without events.
		if _, err := c.readEvents(entry.ConversationID, entry.MessageID); err != nil {
			return Change{}, err
		}
		if c.messageGone(entry.ConversationID, entry.File) {
			return Change{}, errMessageGone
		}
		return Change{Type: ChangeMessage, Message: &message}, nil
	case ChangeEvent:
		return Change{Type: ChangeEvent, Event: entry.Event}, nil
	case ChangeReadMark:
		return Change{Type: ChangeReadMark, ReadMark: &ReadMarkChange{entry.ConversationID, entry.MessageID, *entry.Read, entry.MarkedAtUTC}}, nil
	case ChangeName:
		return Change{Type: ChangeName, Name: entry.Name}, nil
	case ChangeArchive:
		return Change{Type: ChangeArchive, Archive: &ArchiveChange{*entry.BeforeUTC, entry.AnswerSource}}, nil
	}
	if *follow == nil {
		list, err := c.readFollow()
		if err != nil {
			return Change{}, err
		}
		*follow = &list
	}
	return Change{Type: ChangeFollow, Follow: *follow}, nil
}

// lineStart reports whether offset follows a line break.
func lineStart(file io.ReaderAt, offset int64) bool {
	before := make([]byte, 1)
	n, err := file.ReadAt(before, offset-1)
	return n == 1 && (err == nil || errors.Is(err, io.EOF)) && before[0] == '\n'
}

// names is the conversation and message a decoded log line is about, or nil.
func (entry logEntry) names() (*string, *string) {
	switch {
	case entry.Event != nil:
		return &entry.Event.ConversationID, &entry.Event.MessageID
	case entry.ConversationID != "":
		return &entry.ConversationID, &entry.MessageID
	}
	return nil, nil
}

// ChangesFromEnd returns an empty page whose next_cursor is after the last
// complete line of the log, so a reader can follow changes from now. It reads
// the header, the size and the last byte; only a log that ends inside a line
// in progress has its tail read. Without a log next_cursor is empty.
func (c *Conversations) ChangesFromEnd() (Changes, error) {
	result := Changes{Kind: ChangesKindV2, SchemaVersion: SchemaVersionV2, ProjectID: c.project, Owner: c.owner,
		Changes: []Change{}, Invalid: []ChangeInvalid{}}
	file, header, headerEnd, err := c.openLog()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return result, nil
	case err != nil:
		return Changes{}, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return Changes{}, ioError("stat log", err)
	}
	end := info.Size()
	if !lineStart(file, end) {
		if end, err = completeEnd(file, end, maxLogTailBytes); err != nil {
			return Changes{}, err
		}
	}
	result.NextCursor = c.encodeChangesCursor(header.LogID, max(end, headerEnd))
	return result, nil
}
