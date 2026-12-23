package inbox

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

// Archived messages lie in <owner>/v2/archive/<YYYY-MM>.jsonl, by the month
// of sent_at_utc: one line per message with every event and the read mark.
// A run moves a batch at a time under the lock: it writes and syncs the
// archive lines, then removes the message file and after it the events and
// the mark. A run that stops in between leaves a message in the archive and
// active; the next run archives it again, so the archive can have a message
// twice and never loses one.
//
// The removals are not synced. That rests on a file system that makes
// metadata durable in the order it changed, as APFS and ext4 with a journal
// do: after a power failure the removals are then durable up to some point of
// the order message file, events, mark. A message file that is back has its
// events and mark, and the next run archives it again. Without that order an
// events file could be gone while its message file is back.

const (
	ArchivedMessageKindV2 = "InboxArchivedMessage@2"
	ArchiveResultKindV2   = "InboxArchiveResult@2"
	ArchiveListKindV2     = "InboxArchiveList@2"

	// ChangeArchive is the first line of a log that replaced another after
	// an archive run.
	ChangeArchive = "archive"

	archiveDirName = "archive"
	archiveSuffix  = ".jsonl"
	// logSwapName is present from before an archive run removes its first
	// message until the log is replaced.
	logSwapName         = "log.swap"
	defaultArchiveBatch = 100
	// archivePause is how long the lock is free between two batches. Writers
	// try the lock every 10 ms, so each waiting writer gets a try.
	archivePause = 25 * time.Millisecond
)

// errMessageGone is a message file that is not there: an archive run removed
// it after its name was read.
var errMessageGone = itemInvalid("message file vanished")

// ArchivedMessage is InboxArchivedMessage@2, one line of an archive file.
type ArchivedMessage struct {
	Kind          string              `json:"kind"`
	SchemaVersion int                 `json:"schema_version"`
	ArchivedAtUTC string              `json:"archived_at_utc"`
	Message       ConversationMessage `json:"message"`
	Events        []Event             `json:"events"`
	ReadMark      *ReadMarkV2         `json:"read_mark"`
}

// ArchiveResult is InboxArchiveResult@2. Invalid lists the messages sent
// before BeforeUTC that could not be read whole; they stay where they are.
type ArchiveResult struct {
	Kind          string         `json:"kind"`
	SchemaVersion int            `json:"schema_version"`
	ProjectID     string         `json:"project_id"`
	Owner         string         `json:"owner"`
	BeforeUTC     string         `json:"before_utc"`
	AnswerSource  *string        `json:"answer_source"`
	Archived      int            `json:"archived"`
	Invalid       []InvalidEntry `json:"invalid"`
}

// ArchiveList is InboxArchiveList@2: one page of the archive, month by month
// and in each month in the order the lines were written.
type ArchiveList struct {
	Kind          string            `json:"kind"`
	SchemaVersion int               `json:"schema_version"`
	ProjectID     string            `json:"project_id"`
	Owner         string            `json:"owner"`
	Limit         int               `json:"limit"`
	Cursor        *string           `json:"cursor"`
	NextCursor    *string           `json:"next_cursor"`
	Items         []ArchivedMessage `json:"items"`
	Invalid       []InvalidEntry    `json:"invalid"`
}

// ArchiveChange is the archive change of changes.
type ArchiveChange struct {
	BeforeUTC    string  `json:"before_utc"`
	AnswerSource *string `json:"answer_source"`
}

func (c *Conversations) archiveDir() string { return filepath.Join(c.dir(), archiveDirName) }
func (c *Conversations) archivePath(month string) string {
	return filepath.Join(c.archiveDir(), month+archiveSuffix)
}
func (c *Conversations) logSwapPath() string { return filepath.Join(c.dir(), logSwapName) }

// Archive moves every message sent before the time to the archive, with its
// events and read mark, and then replaces the log. The messages are chosen by
// their file names. The lock is free between the batches, so other writes get
// in. A run that moves nothing writes nothing, unless an earlier run stopped
// before it replaced the log.
//
// With answerSource only the agent messages with that answer_source move.
func (c *Conversations) Archive(before string, answerSource *string) (ArchiveResult, error) {
	canonical, err := canonicalTime(before)
	if err != nil {
		return ArchiveResult{}, invalidArguments("--before must be RFC 3339 with Z and at most 9 fraction digits")
	}
	if answerSource != nil && !sourcePattern.MatchString(*answerSource) {
		return ArchiveResult{}, invalidArguments("--answer-source must be a valid answer_source")
	}
	result := ArchiveResult{ArchiveResultKindV2, SchemaVersionV2, c.project, c.owner, canonical, answerSource, 0, []InvalidEntry{}}
	keys, err := c.sentBefore(compactTime(canonical))
	if err != nil {
		return ArchiveResult{}, err
	}
	for start := 0; start < len(keys); start += c.archiveBatch {
		if start > 0 {
			c.betweenBatches()
		}
		if err := c.archiveBatchOf(keys[start:min(start+c.archiveBatch, len(keys))], answerSource, &result); err != nil {
			return ArchiveResult{}, err
		}
	}
	if err := c.replaceLog(canonical, answerSource); err != nil {
		return ArchiveResult{}, err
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

// archiveBatchOf moves the messages of keys in one hold of the lock.
// With answerSource a message with another answer_source stays.
func (c *Conversations) archiveBatchOf(keys []string, answerSource *string, result *ArchiveResult) error {
	unlock, err := c.lockForWrite(c.archiveDir())
	if err != nil {
		return err
	}
	defer unlock()
	type identity struct{ conversation, message, name string }
	moved, lines, now := []identity{}, map[string][]byte{}, c.nowUTC()
	for _, key := range keys {
		match := allKeyPattern.FindStringSubmatch(key)
		id := identity{match[3], match[2], match[1] + "_" + match[2] + fileSuffix}
		if answerSource != nil {
			stored, err := c.readMessage(id.conversation, id.name)
			if err == nil && (stored.AnswerSource == nil || *stored.AnswerSource != *answerSource) {
				continue
			}
		}
		line, err := c.archiveLine(id.conversation, id.message, id.name, now)
		switch {
		case errors.Is(err, errMessageGone):
			continue // another run moved it
		case transient(err):
			return err
		case err != nil:
			result.Invalid = append(result.Invalid, InvalidEntry{id.conversation + "/" + id.name, errorText(err)})
			continue
		}
		month := id.name[:4] + "-" + id.name[4:6]
		lines[month] = append(lines[month], line...)
		moved = append(moved, id)
	}
	if len(moved) == 0 {
		return nil
	}
	months := make([]string, 0, len(lines))
	for month := range lines {
		months = append(months, month)
	}
	sort.Strings(months)
	for _, month := range months {
		if err := c.appendLines(c.archivePath(month), lines[month], nil, 0); err != nil {
			return err
		}
	}
	if err := syncDirectory(c.archiveDir()); err != nil {
		return ioError("sync archive directory", err)
	}
	if err := c.markLogSwap(); err != nil {
		return err
	}
	conversations := map[string]bool{}
	for _, id := range moved {
		// The message file goes first: a reader that still finds it has the
		// message's own events and mark.
		for _, path := range []string{filepath.Join(c.messagesDir(id.conversation), id.name), c.eventsPath(id.conversation, id.message), c.markPath(id.conversation, id.message)} {
			if err := c.remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return ioError("remove archived message", err)
			}
		}
		conversations[id.conversation] = true
	}
	for conversation := range conversations {
		// A conversation without messages keeps no directory, so the lists
		// do not read it. What is left in it belonged to archived messages.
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
	result.Archived += len(moved)
	return nil
}

// archiveLine is the archive line of one message: the message, its events
// and its read mark, each read as strictly as show reads them.
func (c *Conversations) archiveLine(conversation, message, name, now string) ([]byte, error) {
	stored, err := c.readMessage(conversation, name)
	if err != nil {
		return nil, err
	}
	events, err := c.readEvents(conversation, message)
	if err != nil {
		return nil, err
	}
	mark, err := c.readMark(conversation, message)
	if err != nil {
		return nil, err
	}
	if events == nil {
		events = []Event{}
	}
	line, err := compactLine(ArchivedMessage{ArchivedMessageKindV2, SchemaVersionV2, now, stored, events, mark})
	if err != nil {
		return nil, ioError("encode archive line", err)
	}
	return line, nil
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
// its reader starts again; it holds the archive line and the follow revision,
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
	lines := []any{logHeader{LogKindV2, SchemaVersionV2, id, c.project, c.owner, c.nowUTC()}, logEntry{Type: ChangeArchive, BeforeUTC: &before, AnswerSource: answerSource}}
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

var (
	archiveMonthPattern = regexp.MustCompile(`^[0-9]{4}-(0[1-9]|1[0-2])$`)
	archiveCursorKeys   = []string{"version", "project_id", "owner", "month", "offset"}
)

func (c *Conversations) encodeArchiveCursor(month string, offset int64) string {
	encoded, _ := canonicaljson.Marshal(canonicaljson.Object{
		{Name: "version", Value: int64(SchemaVersionV2)}, {Name: "project_id", Value: c.project}, {Name: "owner", Value: c.owner},
		{Name: "month", Value: month}, {Name: "offset", Value: offset},
	})
	return base64.RawURLEncoding.EncodeToString(encoded)
}

var errArchiveCursor = invalidArguments("--cursor is not a next_cursor of archive list of this project and owner")

func (c *Conversations) decodeArchiveCursor(cursor string) (string, int64, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil {
		return "", 0, errArchiveCursor
	}
	f, err := closedObject(raw, archiveCursorKeys)
	if err != nil {
		return "", 0, errArchiveCursor
	}
	var project, owner, month string
	var offset int64
	if !f.integer("version", SchemaVersionV2) || !f.str("project_id", &project) || !f.str("owner", &owner) || !f.str("month", &month) ||
		!f.int64("offset", &offset) || project != c.project || owner != c.owner || !archiveMonthPattern.MatchString(month) || offset < 0 {
		return "", 0, errArchiveCursor
	}
	return month, offset, nil
}

// archiveMonths lists the months that have an archive file, in order.
func (c *Conversations) archiveMonths() ([]string, error) {
	months := []string{}
	for _, dir := range []string{filepath.Join(c.root, c.owner), c.dir(), c.archiveDir()} {
		if exists, err := realDirectory(dir); err != nil || !exists {
			return months, err
		}
	}
	entries, err := os.ReadDir(c.archiveDir())
	if err != nil {
		return nil, ioError("read archive directory", err)
	}
	for _, entry := range entries {
		if month, ok := trimSuffix(entry.Name(), archiveSuffix); ok && archiveMonthPattern.MatchString(month) {
			months = append(months, month)
		}
	}
	return months, nil
}

func trimSuffix(name, suffix string) (string, bool) {
	if len(name) <= len(suffix) || name[len(name)-len(suffix):] != suffix {
		return "", false
	}
	return name[:len(name)-len(suffix)], true
}

// ArchiveList returns one page of the archive for analysis: month by month,
// and in each month in the order the lines were written. A message a stopped
// run archived twice comes twice; the reader uses the key. A line that is no
// archived message is listed under invalid and passed; a last line without
// its line break is a write in progress and ends that month's part of the
// page: the list goes on with the next month. A cursor that has passed a
// month does not get what is written to it later, so a reader that wants
// everything reads from the empty cursor. A line has no size limit. The page
// ends after limit lines or 4 MiB.
func (c *Conversations) ArchiveList(limit int, cursor string) (ArchiveList, error) {
	if limit < 1 || limit > 50 {
		return ArchiveList{}, invalidArguments("--limit must be 1-50")
	}
	result := ArchiveList{Kind: ArchiveListKindV2, SchemaVersion: SchemaVersionV2, ProjectID: c.project, Owner: c.owner, Limit: limit,
		Items: []ArchivedMessage{}, Invalid: []InvalidEntry{}}
	first, offset := "", int64(0)
	if cursor != "" {
		var err error
		if first, offset, err = c.decodeArchiveCursor(cursor); err != nil {
			return ArchiveList{}, err
		}
		result.Cursor = &cursor
	}
	months, err := c.archiveMonths()
	if err != nil {
		return ArchiveList{}, err
	}
	start := sort.SearchStrings(months, first)
	if cursor != "" && (start == len(months) || months[start] != first) {
		return ArchiveList{}, errArchiveCursor
	}
	read := 0
	for _, month := range months[start:] {
		next, more, err := c.readArchive(month, offset, &result, &read)
		if err != nil {
			return ArchiveList{}, err
		}
		if more {
			encoded := c.encodeArchiveCursor(month, next)
			result.NextCursor = &encoded
			break
		}
		offset = 0
	}
	return result, nil
}

// readArchive adds the complete lines of one archive file from offset to the
// page. more means the page is full and a line waits at next; without more
// the month has no further complete line now.
func (c *Conversations) readArchive(month string, offset int64, result *ArchiveList, read *int) (next int64, more bool, err error) {
	c.ops.fileReads++
	file, err := openNoFollow(c.archivePath(month))
	switch {
	case errors.Is(err, errNotRegular):
		return 0, false, itemInvalid("archive file is not a regular file")
	case err != nil:
		return 0, false, ioError("open archive file", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return 0, false, ioError("stat archive file", err)
	}
	if offset > info.Size() || offset > 0 && !lineStart(file, offset) {
		return 0, false, errArchiveCursor
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(file, offset, info.Size()-offset), 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		switch {
		case errors.Is(err, io.EOF):
			return offset, false, nil // what is left of this month is a line being written
		case err != nil:
			return 0, false, ioError("read archive file", err)
		case len(result.Items)+len(result.Invalid) == result.Limit || *read >= maxChangesBytes:
			return offset, true, nil
		}
		var item ArchivedMessage
		decoder := json.NewDecoder(bytes.NewReader(line))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&item); err != nil || item.Kind != ArchivedMessageKindV2 || item.SchemaVersion != SchemaVersionV2 || item.Events == nil ||
			item.Message.Kind != MessageKindV2 || item.Message.ProjectID != c.project || item.Message.Owner != c.owner ||
			checkIdentity(item.Message.ConversationID, item.Message.MessageID) != nil {
			result.Invalid = append(result.Invalid, InvalidEntry{archiveDirName + "/" + month + archiveSuffix + "@" + strconv.FormatInt(offset, 10),
				ClassItemInvalid + ": archive line is not an archived message"})
		} else {
			result.Items = append(result.Items, item)
		}
		offset += int64(len(line))
		*read += len(line)
	}
}
