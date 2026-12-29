package inbox

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"regexp"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

// The change log, <owner>/v2/log.jsonl, gets one line per accepted write and
// is never rewritten, except that a writer cuts a last line without its line
// break. Its first line names the log; a cursor is the log ID and the byte
// offset after the last line read, so changes without news reads only the log.

// logHeader is the first line of the log.
type logHeader struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	LogID         string `json:"log_id"`
	ProjectID     string `json:"project_id"`
	Owner         string `json:"owner"`
	CreatedAtUTC  string `json:"created_at_utc"`
}

// logEntry is one line after the header. A message is logged by reference to
// its file; events, read marks, follow revisions, names and the time of an
// delete run are logged whole.
type logEntry struct {
	Type           string            `json:"type"`
	ConversationID string            `json:"conversation_id,omitempty"`
	MessageID      string            `json:"message_id,omitempty"`
	File           string            `json:"file,omitempty"`
	Event          *Event            `json:"event,omitempty"`
	Read           *bool             `json:"read,omitempty"`
	MarkedAtUTC    *string           `json:"marked_at_utc,omitempty"`
	Revision       int64             `json:"revision,omitempty"`
	Name           *ConversationName `json:"name,omitempty"`
	BeforeUTC      *string           `json:"before_utc,omitempty"`
	AnswerSource   *string           `json:"answer_source,omitempty"`
}

const (
	maxHeaderBytes  = 4 << 10
	maxLogTailBytes = 64 << 10
)

var logIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// compactLine is value as one JSON line with its line break.
func compactLine(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// appendLog adds entry to the log under the lock. A missing or empty log is
// started with a new header; a last line without its line break is cut first.
func (c *Conversations) appendLog(entries ...logEntry) error {
	var lines bytes.Buffer
	encoder := json.NewEncoder(&lines)
	encoder.SetEscapeHTML(false)
	for _, entry := range entries {
		if err := encoder.Encode(entry); err != nil {
			return ioError("encode log line", err)
		}
	}
	return c.appendLine(c.logPath(), lines.Bytes(), func() ([]byte, error) {
		id, err := c.newLogID()
		if err != nil {
			return nil, err
		}
		return compactLine(logHeader{LogKindV2, SchemaVersionV2, id, c.project, c.owner, c.nowUTC()})
	})
}

// randomLogID is 128 random bits as hex.
func randomLogID() (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	return hex.EncodeToString(id), nil
}

// appendLine appends line to the JSON lines file path under the lock and syncs
// it. A last line without its line break is cut first; header, when set, starts
// an empty file.
func (c *Conversations) appendLine(path string, line []byte, header func() ([]byte, error)) error {
	return c.appendLines(path, line, header, maxLogTailBytes)
}

// appendLines is appendLine for complete lines of a file whose lines are at
// most maxLine bytes; 0 is no bound.
func (c *Conversations) appendLines(path string, line []byte, header func() ([]byte, error), maxLine int64) error {
	file, err := openLockFile(path)
	if err != nil {
		return ioError("open log", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return ioError("stat log", err)
	}
	if !info.Mode().IsRegular() {
		return itemInvalid("log is not a regular file")
	}
	end, err := completeEnd(file, info.Size(), maxLine)
	if err != nil {
		return err
	}
	if end != info.Size() {
		if err := file.Truncate(end); err != nil {
			return ioError("cut unfinished log line", err)
		}
	}
	if end == 0 && header != nil {
		start, err := header()
		if err != nil {
			return ioError("start log", err)
		}
		line = append(start, line...)
	}
	if _, err := file.WriteAt(line, end); err != nil {
		return ioError("append log", err)
	}
	if err := c.syncLog(file); err != nil {
		return ioError("sync log", err)
	}
	return nil
}

// completeEnd is the offset after the last line break of the first size
// bytes. A last line of maxLine bytes or more is invalid; 0 is no bound.
func completeEnd(file *os.File, size, maxLine int64) (int64, error) {
	for end := size; end > 0; {
		start := max(end-maxLogTailBytes, 0)
		tail := make([]byte, end-start)
		if _, err := file.ReadAt(tail, start); err != nil {
			return 0, ioError("read log tail", err)
		}
		if last := bytes.LastIndexByte(tail, '\n'); last >= 0 {
			return start + int64(last) + 1, nil
		}
		if start > 0 && maxLine > 0 && size-start >= maxLine {
			return 0, itemInvalid("log line exceeds 64 KiB")
		}
		end = start
	}
	return 0, nil
}

// openLog opens the log for reading and returns its header and header length.
// A missing log is fs.ErrNotExist.
func (c *Conversations) openLog() (*os.File, logHeader, int64, error) {
	c.ops.fileReads++
	file, err := openNoFollow(c.logPath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, logHeader{}, 0, fs.ErrNotExist
	case errors.Is(err, errNotRegular):
		return nil, logHeader{}, 0, itemInvalid("log is not a regular file")
	case err != nil:
		return nil, logHeader{}, 0, ioError("open log", err)
	}
	head := make([]byte, maxHeaderBytes)
	n, err := file.ReadAt(head, 0)
	if err != nil && !errors.Is(err, io.EOF) {
		_ = file.Close()
		return nil, logHeader{}, 0, ioError("read log header", err)
	}
	end := bytes.IndexByte(head[:n], '\n')
	if end < 0 {
		// Without a complete header the log is not started yet: the next
		// writer starts it.
		_ = file.Close()
		return nil, logHeader{}, 0, fs.ErrNotExist
	}
	var header logHeader
	decoder := json.NewDecoder(bytes.NewReader(head[:end]))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&header); err != nil || header.Kind != LogKindV2 || header.SchemaVersion != SchemaVersionV2 ||
		!logIDPattern.MatchString(header.LogID) || header.ProjectID != c.project || header.Owner != c.owner {
		_ = file.Close()
		return nil, logHeader{}, 0, itemInvalid("log header is invalid")
	}
	return file, header, int64(end) + 1, nil
}

var changesCursorKeys = []string{"version", "project_id", "owner", "log_id", "offset"}

func (c *Conversations) encodeChangesCursor(logID string, offset int64) string {
	encoded, _ := canonicaljson.Marshal(canonicaljson.Object{
		{Name: "version", Value: int64(SchemaVersionV2)}, {Name: "project_id", Value: c.project}, {Name: "owner", Value: c.owner},
		{Name: "log_id", Value: logID}, {Name: "offset", Value: offset},
	})
	return base64.RawURLEncoding.EncodeToString(encoded)
}

// decodeChangesCursor validates the form and scope of a changes cursor.
func (c *Conversations) decodeChangesCursor(cursor string) (string, int64, error) {
	invalid := invalidArguments("--after is not a next_cursor of changes of this project and owner")
	raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil {
		return "", 0, invalid
	}
	f, err := closedObject(raw, changesCursorKeys)
	if err != nil {
		return "", 0, invalid
	}
	var project, owner, logID string
	var offset int64
	if !f.integer("version", SchemaVersionV2) || !f.str("project_id", &project) || !f.str("owner", &owner) || !f.str("log_id", &logID) ||
		!f.int64("offset", &offset) || project != c.project || owner != c.owner || !logIDPattern.MatchString(logID) || offset < 1 {
		return "", 0, invalid
	}
	return logID, offset, nil
}

// int64 reads a JSON integer member.
func (f *fields) int64(name string, target *int64) bool {
	value, ok := f.values[name].(int64)
	if !ok {
		f.problem = name + " must be an integer"
		return false
	}
	*target = value
	return true
}

// decodeLogEntry strictly decodes one log line and checks its type's members.
func decodeLogEntry(line []byte) (logEntry, error) {
	var entry logEntry
	decoder := json.NewDecoder(bytes.NewReader(line))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&entry); err != nil {
		return logEntry{}, itemInvalid("log line is not a log entry")
	}
	identity := checkIdentity(entry.ConversationID, entry.MessageID) == nil
	switch {
	case entry.Name != nil && entry.Type != ChangeName, entry.BeforeUTC != nil && entry.Type != ChangeDelete:
		return logEntry{}, itemInvalid("log line has an unknown type or members")
	case entry.Type == ChangeMessage && identity && messageFilePattern.MatchString(entry.File) && entry.Event == nil && entry.Read == nil && entry.Revision == 0:
		if match := messageFilePattern.FindStringSubmatch(entry.File); match[2] != entry.MessageID {
			return logEntry{}, itemInvalid("log line names another message file")
		}
	case entry.Type == ChangeEvent && entry.Event != nil && entry.ConversationID == "" && entry.File == "" && entry.Read == nil && entry.Revision == 0:
		if err := checkStoredEvent(*entry.Event, entry.Event.ConversationID, entry.Event.MessageID, entry.Event.Number); err != nil {
			return logEntry{}, err
		}
	case entry.Type == ChangeReadMark && identity && entry.Read != nil && *entry.Read == (entry.MarkedAtUTC != nil) &&
		(entry.MarkedAtUTC == nil || validCanonicalTime(*entry.MarkedAtUTC)) && entry.File == "" && entry.Event == nil && entry.Revision == 0:
	case entry.Type == ChangeFollow && entry.Revision > 0 && entry.ConversationID == "" && entry.MessageID == "" && entry.File == "" && entry.Event == nil && entry.Read == nil && entry.MarkedAtUTC == nil:
	case entry.Type == ChangeName && entry.Name != nil && entry.Revision == 0 && entry.ConversationID == "" && entry.MessageID == "" && entry.File == "" &&
		entry.Event == nil && entry.Read == nil && entry.MarkedAtUTC == nil:
		if err := checkStoredName(*entry.Name); err != nil {
			return logEntry{}, err
		}
	case entry.Type == ChangeDelete && entry.BeforeUTC != nil && validCanonicalTime(*entry.BeforeUTC) && entry.Revision == 0 && entry.ConversationID == "" &&
		entry.MessageID == "" && entry.File == "" && entry.Event == nil && entry.Read == nil && entry.MarkedAtUTC == nil:
	default:
		return logEntry{}, itemInvalid("log line has an unknown type or members")
	}
	return entry, nil
}
