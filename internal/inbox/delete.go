package inbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// A delete run removes a batch at a time under the lock: the message file
// first, then its events and its read mark. A run that stops in between
// leaves a message active, which the next run deletes, or events and a mark
// without their message, which message put removes before it stores a new
// message with that key. Nothing is kept of a deleted message.
//
// The removals are not synced. That rests on a file system that makes
// metadata durable in the order it changed, as APFS and ext4 with a journal
// do: after a power failure the removals are then durable up to some point of
// the order message file, events, mark. A message file that is back has its
// events and mark, and the next run deletes it again.

const (
	DeleteResultKindV2 = "InboxDeleteResult@2"

	// ChangeDelete is the first line of a log that replaced another after
	// a delete run.
	ChangeDelete = "delete"

	// logSwapName is present from before a delete run removes its first
	// message until the log is replaced.
	logSwapName        = "log.swap"
	defaultDeleteBatch = 100
	// deletePause is how long the lock is free between two batches. Writers
	// try the lock every 10 ms, so each waiting writer gets a try.
	deletePause = 25 * time.Millisecond
)

// errMessageGone is a message file that is not there: a delete run removed
// it after its name was read.
var errMessageGone = itemInvalid("message file vanished")

// DeleteResult is InboxDeleteResult@2. Invalid lists the messages sent
// before BeforeUTC that could not be read whole; they stay where they are.
type DeleteResult struct {
	Kind          string         `json:"kind"`
	SchemaVersion int            `json:"schema_version"`
	ProjectID     string         `json:"project_id"`
	Owner         string         `json:"owner"`
	BeforeUTC     string         `json:"before_utc"`
	AnswerSource  *string        `json:"answer_source"`
	Deleted       int            `json:"deleted"`
	Invalid       []InvalidEntry `json:"invalid"`
}

// DeleteChange is the delete change of changes.
type DeleteChange struct {
	BeforeUTC    string  `json:"before_utc"`
	AnswerSource *string `json:"answer_source"`
}

func (c *Conversations) logSwapPath() string { return filepath.Join(c.dir(), logSwapName) }

// Delete removes every message sent before the time, with its events and
// read mark, and then replaces the log. The messages are chosen by their file
// names. The lock is free between the batches, so other writes get in. A run
// that deletes nothing writes nothing, unless an earlier run stopped before
// it replaced the log.
//
// With answerSource only the agent messages with that answer_source go.
func (c *Conversations) Delete(before string, answerSource *string) (DeleteResult, error) {
	canonical, err := canonicalTime(before)
	if err != nil {
		return DeleteResult{}, invalidArguments("--before must be RFC 3339 with Z and at most 9 fraction digits")
	}
	if answerSource != nil && !sourcePattern.MatchString(*answerSource) {
		return DeleteResult{}, invalidArguments("--answer-source must be a valid answer_source")
	}
	result := DeleteResult{DeleteResultKindV2, SchemaVersionV2, c.project, c.owner, canonical, answerSource, 0, []InvalidEntry{}}
	keys, err := c.sentBefore(compactTime(canonical))
	if err != nil {
		return DeleteResult{}, err
	}
	for start := 0; start < len(keys); start += c.deleteBatch {
		if start > 0 {
			c.betweenBatches()
		}
		if err := c.deleteBatchOf(keys[start:min(start+c.deleteBatch, len(keys))], answerSource, &result); err != nil {
			return DeleteResult{}, err
		}
	}
	if err := c.replaceLog(canonical, answerSource); err != nil {
		return DeleteResult{}, err
	}
	return result, nil
}

// sentBefore returns, oldest first, the key of every message whose file name
// has a sent time before the compact time. A file with an invalid name and a
// message with two files are not among them; message list reports those.
func (c *Conversations) sentBefore(before string) ([]string, error) {
	all, err := c.allMessageKeys(&[]InvalidEntry{})
	if err != nil {
		return nil, err
	}
	keys := []string{}
	for _, key := range all {
		if key[:len(compactLayout)] < before {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// deleteBatchOf removes the messages of keys in one hold of the lock.
// With answerSource a message with another answer_source stays.
func (c *Conversations) deleteBatchOf(keys []string, answerSource *string, result *DeleteResult) error {
	unlock, err := c.lockForWrite(c.dir())
	if err != nil {
		return err
	}
	defer unlock()
	type identity struct{ conversation, message, name string }
	chosen := []identity{}
	for _, key := range keys {
		match := allKeyPattern.FindStringSubmatch(key)
		id := identity{match[3], match[2], match[1] + "_" + match[2] + fileSuffix}
		err := c.readWhole(id.conversation, id.message, id.name, answerSource)
		switch {
		case errors.Is(err, errOtherSource):
			continue
		case errors.Is(err, errMessageGone):
			continue // another run deleted it
		case transient(err):
			return err
		case err != nil:
			result.Invalid = append(result.Invalid, InvalidEntry{id.conversation + "/" + id.name, errorText(err)})
			continue
		}
		chosen = append(chosen, id)
	}
	if len(chosen) == 0 {
		return nil
	}
	if err := c.markLogSwap(); err != nil {
		return err
	}
	conversations := map[string]bool{}
	for _, id := range chosen {
		// The message file goes first: a reader that still finds it has the
		// message's own events and mark.
		for _, path := range []string{filepath.Join(c.messagesDir(id.conversation), id.name), c.eventsPath(id.conversation, id.message), c.markPath(id.conversation, id.message)} {
			if err := c.remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return ioError("remove deleted message", err)
			}
		}
		conversations[id.conversation] = true
	}
	for conversation := range conversations {
		// A conversation without messages keeps no directory, so the lists
		// do not read it. What is left in it belonged to deleted messages.
		entries, err := os.ReadDir(c.messagesDir(conversation))
		if err != nil {
			return ioError("read conversation directory", err)
		}
		if len(entries) == 0 {
			if err := os.RemoveAll(c.conversationDir(conversation)); err != nil {
				return ioError("remove conversation directory", err)
			}
		}
	}
	result.Deleted += len(chosen)
	return nil
}

// errOtherSource is a message of another answer_source than the run's.
var errOtherSource = errors.New("other answer_source")

// readWhole reads the message, its events and its read mark as strictly as
// show reads them; a message that cannot be read whole is not deleted. With
// answerSource the read that accepts the message also checks its source. The
// directories on the way must be real directories in the inbox, so a link
// is never followed to read or delete.
func (c *Conversations) readWhole(conversation, message, name string, answerSource *string) error {
	directory := c.conversationDir(conversation)
	for _, path := range []string{filepath.Dir(directory), directory, filepath.Join(directory, messagesDirV2), filepath.Join(directory, eventsDirV2), filepath.Join(directory, readDirV2)} {
		info, err := os.Lstat(path)
		switch {
		case errors.Is(err, fs.ErrNotExist) && path != directory && path != filepath.Dir(directory) && path != filepath.Join(directory, messagesDirV2):
			continue // a message without events or mark has no e/ or r/
		case errors.Is(err, fs.ErrNotExist):
			return errMessageGone
		case err != nil:
			return ioError("check conversation directory", err)
		case !info.IsDir():
			return itemInvalid("conversation directory is not a directory")
		}
	}
	stored, err := c.readMessage(conversation, name)
	if err != nil {
		return err
	}
	if answerSource != nil && (stored.AnswerSource == nil || *stored.AnswerSource != *answerSource) {
		return errOtherSource
	}
	if _, err := c.readEvents(conversation, message); err != nil {
		return err
	}
	_, err = c.readMark(conversation, message)
	return err
}

// logSwapPending reports whether log.swap is there.
func (c *Conversations) logSwapPending() (bool, error) {
	_, err := os.Lstat(c.logSwapPath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, ioError("check log.swap", err)
	}
	return true, nil
}

// markLogSwap writes log.swap under the lock before a message is removed, so
// a run that stops before it replaced the log is finished by the next run.
func (c *Conversations) markLogSwap() error {
	if pending, err := c.logSwapPending(); err != nil || pending {
		return err
	}
	if err := c.replace(c.logSwapPath(), nil, fileMode); err != nil {
		return ioError("write log.swap", err)
	}
	return nil
}

// replaceLog replaces the log when log.swap says a run removed messages. The
// new log has a new ID, so every earlier cursor is inbox_cursor_invalid and
// its reader starts again; it holds the delete line and the follow revision,
// which a set that replaces a broken follow.json reads. Nothing of the old
// log is kept: message list has the active messages.
func (c *Conversations) replaceLog(before string, answerSource *string) error {
	if pending, err := c.logSwapPending(); err != nil || !pending {
		return err
	}
	unlock, err := c.lockForWrite(c.dir())
	if err != nil {
		return err
	}
	defer unlock()
	if pending, err := c.logSwapPending(); err != nil || !pending {
		return err // another run replaced it
	}
	id, err := c.newLogID()
	if err != nil {
		return ioError("start log", err)
	}
	revision, err := c.followRevision()
	if err != nil {
		return err
	}
	lines := []any{logHeader{LogKindV2, SchemaVersionV2, id, c.project, c.owner, c.nowUTC()}, logEntry{Type: ChangeDelete, BeforeUTC: &before, AnswerSource: answerSource}}
	if revision > 0 {
		lines = append(lines, logEntry{Type: ChangeFollow, Revision: revision})
	}
	var contents []byte
	for _, value := range lines {
		line, err := compactLine(value)
		if err != nil {
			return ioError("encode log line", err)
		}
		contents = append(contents, line...)
	}
	if err := c.replace(c.logPath(), contents, fileMode); err != nil {
		return ioError("replace log", err)
	}
	if err := c.remove(c.logSwapPath()); err != nil {
		return ioError("remove log.swap", err)
	}
	return nil
}

// followRevision is the revision of follow.json, or of the log when
// follow.json is malformed.
func (c *Conversations) followRevision() (int64, error) {
	list, err := c.readFollow()
	var inboxError *Error
	if errors.As(err, &inboxError) && inboxError.Class == ClassItemInvalid {
		return c.lastFollowRevision()
	}
	return list.Revision, err
}
