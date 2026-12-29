package inbox

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

// Contract ply-inbox-v2: conversations with messages in both directions,
// delivery events, read marks, the followed conversations and one change log.
// It lives in <root>/<owner>/v2.
const (
	SchemaVersionV2 = 2
	ModeV2          = "inbox_v2"

	MessagePutRequestKindV2 = "InboxMessagePutRequest@2"
	PayloadKindV2           = "InboxPayload@2"
	MessageKindV2           = "InboxMessage@2"
	MessagePutResultKindV2  = "InboxMessagePutResult@2"
	ItemKindV2              = "InboxItem@2"
	ListKindV2              = "InboxList@2"
	MarkResultKindV2        = "InboxMarkResult@2"
	ReadMarkKindV2          = "InboxReadMark@2"
	EventKindV2             = "InboxEvent@2"
	EventPutResultKindV2    = "InboxEventPutResult@2"
	FollowKindV2            = "InboxFollow@2"
	FollowListKindV2        = "InboxFollowList@2"
	FollowResultKindV2      = "InboxFollowResult@2"
	NamesKindV2             = "InboxNames@2"
	NameListKindV2          = "InboxNameList@2"
	NameResultKindV2        = "InboxNameResult@2"
	ChangesKindV2           = "InboxChanges@2"
	LogKindV2               = "InboxLog@2"
	ErrorKindV2             = "InboxError@2"
)

// ClassCursorInvalid: the changes cursor belongs to another log, as after an
// delete run; the consumer starts again as a reader starts.
const ClassCursorInvalid = "inbox_cursor_invalid"

// Directions of a message.
const (
	DirectionOwner = "owner"
	DirectionAgent = "agent"
)

// EffectChanged is the effect of a follow or name write that changed it.
const EffectChanged = "changed"

// Change types in the log and in changes.
const (
	ChangeMessage  = "message"
	ChangeEvent    = "event"
	ChangeReadMark = "read_mark"
	ChangeFollow   = "follow"
	ChangeName     = "name"
)

// ConversationMessage is InboxMessage@2, the exact content of one message
// file. title, answer_source and provider are null for an owner message.
type ConversationMessage struct {
	Kind           string  `json:"kind"`
	SchemaVersion  int     `json:"schema_version"`
	ProjectID      string  `json:"project_id"`
	Owner          string  `json:"owner"`
	ConversationID string  `json:"conversation_id"`
	MessageID      string  `json:"message_id"`
	Direction      string  `json:"direction"`
	SentAtUTC      string  `json:"sent_at_utc"`
	Title          *string `json:"title"`
	Text           string  `json:"text"`
	AnswerSource   *string `json:"answer_source"`
	Provider       *string `json:"provider"`
	WriteKind      string  `json:"write_kind"`
	RecordedAtUTC  string  `json:"recorded_at_utc"`
	PayloadSHA256  string  `json:"payload_sha256"`
}

// ConversationItem is InboxItem@2: the message, its read state and its last
// delivery event. Read is null for an owner message and when the mark is
// unreadable; LastEvent is null without events.
type ConversationItem struct {
	Kind           string  `json:"kind"`
	SchemaVersion  int     `json:"schema_version"`
	ProjectID      string  `json:"project_id"`
	Owner          string  `json:"owner"`
	ConversationID string  `json:"conversation_id"`
	MessageID      string  `json:"message_id"`
	Direction      string  `json:"direction"`
	SentAtUTC      string  `json:"sent_at_utc"`
	Title          *string `json:"title"`
	Text           string  `json:"text"`
	AnswerSource   *string `json:"answer_source"`
	Provider       *string `json:"provider"`
	WriteKind      string  `json:"write_kind"`
	RecordedAtUTC  string  `json:"recorded_at_utc"`
	PayloadSHA256  string  `json:"payload_sha256"`
	Read           *bool   `json:"read"`
	LastEvent      *Event  `json:"last_event"`
}

func newConversationItem(m ConversationMessage, read *bool, last *Event) ConversationItem {
	return ConversationItem{ItemKindV2, SchemaVersionV2, m.ProjectID, m.Owner, m.ConversationID, m.MessageID, m.Direction, m.SentAtUTC, m.Title, m.Text,
		m.AnswerSource, m.Provider, m.WriteKind, m.RecordedAtUTC, m.PayloadSHA256, read, last}
}

// MessagePutResult is InboxMessagePutResult@2.
type MessagePutResult struct {
	Kind          string              `json:"kind"`
	SchemaVersion int                 `json:"schema_version"`
	Effect        string              `json:"effect"`
	Message       ConversationMessage `json:"message"`
}

// ConversationList is InboxList@2: one page of one conversation, or of every
// conversation when ConversationID is null, newest first.
type ConversationList struct {
	Kind           string             `json:"kind"`
	SchemaVersion  int                `json:"schema_version"`
	ProjectID      string             `json:"project_id"`
	Owner          string             `json:"owner"`
	ConversationID *string            `json:"conversation_id"`
	Limit          int                `json:"limit"`
	Cursor         *string            `json:"cursor"`
	NextCursor     *string            `json:"next_cursor"`
	TotalCount     int                `json:"total_count"`
	Items          []ConversationItem `json:"items"`
	Invalid        []InvalidEntry     `json:"invalid"`
}

// Event is InboxEvent@2, one delivery event of a message. Number is 1 for
// the first event and one more than the last for each next.
type Event struct {
	Kind           string `json:"kind"`
	SchemaVersion  int    `json:"schema_version"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Number         int64  `json:"number"`
	State          string `json:"state"`
	OccurredAtUTC  string `json:"occurred_at_utc"`
	WriteKind      string `json:"write_kind"`
	RecordedAtUTC  string `json:"recorded_at_utc"`
}

// EventPutResult is InboxEventPutResult@2.
type EventPutResult struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Effect        string `json:"effect"`
	Event         Event  `json:"event"`
}

// ReadMarkV2 is InboxReadMark@2; its presence means read.
type ReadMarkV2 struct {
	Kind           string `json:"kind"`
	SchemaVersion  int    `json:"schema_version"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	MarkedAtUTC    string `json:"marked_at_utc"`
}

// FollowEntry is one followed conversation.
type FollowEntry struct {
	ConversationID string `json:"conversation_id"`
}

// Follow is InboxFollow@2, the content of follow.json.
type Follow struct {
	Kind          string        `json:"kind"`
	SchemaVersion int           `json:"schema_version"`
	ProjectID     string        `json:"project_id"`
	Owner         string        `json:"owner"`
	Revision      int64         `json:"revision"`
	Conversations []FollowEntry `json:"conversations"`
}

// FollowList is InboxFollowList@2. Initialized is false until the first
// follow write; the list is then empty at revision 0.
type FollowList struct {
	Kind          string        `json:"kind"`
	SchemaVersion int           `json:"schema_version"`
	ProjectID     string        `json:"project_id"`
	Owner         string        `json:"owner"`
	Initialized   bool          `json:"initialized"`
	Revision      int64         `json:"revision"`
	Conversations []FollowEntry `json:"conversations"`
}

// FollowResult is InboxFollowResult@2.
type FollowResult struct {
	Kind          string     `json:"kind"`
	SchemaVersion int        `json:"schema_version"`
	Effect        string     `json:"effect"`
	Follow        FollowList `json:"follow"`
}

// ConversationName is the name last set for a conversation and when it was set.
type ConversationName struct {
	ConversationID string `json:"conversation_id"`
	Name           string `json:"name,omitempty"`
	NamedAtUTC     string `json:"named_at_utc,omitempty"`
	AgentMetadata
}

type AgentMetadata struct {
	AgentName    string `json:"agent_name,omitempty"`
	AgentProject string `json:"agent_project,omitempty"`
	Model        string `json:"model,omitempty"`
}

// Names is InboxNames@2, the content of names.json, ordered by conversation.
type Names struct {
	Kind          string             `json:"kind"`
	SchemaVersion int                `json:"schema_version"`
	ProjectID     string             `json:"project_id"`
	Owner         string             `json:"owner"`
	Names         []ConversationName `json:"names"`
}

// NameList is InboxNameList@2: every name of the owner, ordered by conversation.
type NameList struct {
	Kind          string             `json:"kind"`
	SchemaVersion int                `json:"schema_version"`
	ProjectID     string             `json:"project_id"`
	Owner         string             `json:"owner"`
	Names         []ConversationName `json:"names"`
}

// NameResult is InboxNameResult@2.
type NameResult struct {
	Kind          string           `json:"kind"`
	SchemaVersion int              `json:"schema_version"`
	Effect        string           `json:"effect"`
	Name          ConversationName `json:"name"`
}

// ReadMarkChange is a read mark set or removed. MarkedAtUTC is the time of the
// stored mark while read; without a mark it is null.
type ReadMarkChange struct {
	ConversationID string  `json:"conversation_id"`
	MessageID      string  `json:"message_id"`
	Read           bool    `json:"read"`
	MarkedAtUTC    *string `json:"marked_at_utc"`
}

// Change is one entry of changes; exactly the member named by Type is set.
// A follow change carries the follow list as it is when changes reads it; a
// name change carries the name as it was set.
type Change struct {
	Type     string               `json:"type"`
	Message  *ConversationMessage `json:"message,omitempty"`
	Event    *Event               `json:"event,omitempty"`
	ReadMark *ReadMarkChange      `json:"read_mark,omitempty"`
	Follow   *FollowList          `json:"follow,omitempty"`
	Name     *ConversationName    `json:"name,omitempty"`
	Delete   *DeleteChange        `json:"delete,omitempty"`
}

// ChangeInvalid is a log line changes could not use. ConversationID and
// MessageID name its message when the line could be decoded and names one.
type ChangeInvalid struct {
	Entry          string  `json:"entry"`
	Error          string  `json:"error"`
	ConversationID *string `json:"conversation_id"`
	MessageID      *string `json:"message_id"`
}

// Changes is InboxChanges@2.
type Changes struct {
	Kind          string          `json:"kind"`
	SchemaVersion int             `json:"schema_version"`
	ProjectID     string          `json:"project_id"`
	Owner         string          `json:"owner"`
	Cursor        string          `json:"cursor"`
	NextCursor    string          `json:"next_cursor"`
	More          bool            `json:"more"`
	Changes       []Change        `json:"changes"`
	Invalid       []ChangeInvalid `json:"invalid"`
}

// Conversations is the v2 Inbox of one owner in one project.
type Conversations struct {
	root, project, owner string
	now                  func() time.Time
	replace              func(string, []byte, fs.FileMode) error
	lockTimeout          time.Duration
	// ops counts directory and file reads, so tests can bound the work of
	// an operation without timing it.
	ops     struct{ dirReads, fileReads int }
	syncLog func(*os.File) error
	// newLogID names a new log; tests fix it.
	newLogID func() (string, error)
	// remove deletes one file; tests stop a delete run with it.
	remove func(string) error
	// lstat is the check that a message file is still there; tests let an
	// delete run in before it.
	lstat func(string) (fs.FileInfo, error)
	// deleteBatch is how many messages a delete run removes in one hold of
	// the lock, and betweenBatches is what it does while the lock is free.
	deleteBatch    int
	betweenBatches func()
}

const (
	v2Name           = "v2"
	logName          = "log.jsonl"
	followName       = "follow.json"
	namesName        = "names.json"
	conversationsDir = "c"
	messagesDirV2    = "m"
	eventsDirV2      = "e"
	readDirV2        = "r"
	eventSuffix      = ".jsonl"
)

// OpenConversations returns the v2 store of owner in project below the
// absolute Inbox root. Nothing is created until a write.
func OpenConversations(root, project, owner string) (*Conversations, error) {
	if !filepath.IsAbs(root) {
		return nil, invalidArguments("inbox directory must be an absolute path")
	}
	if err := CheckOwner(owner); err != nil {
		return nil, err
	}
	if project == "" || !oneLine(project) {
		return nil, invalidArguments("invalid project ID")
	}
	return &Conversations{root: root, project: project, owner: owner, now: time.Now, replace: atomicfile.Replace,
		lockTimeout: defaultLockTimeout, syncLog: (*os.File).Sync, newLogID: randomLogID, remove: os.Remove, lstat: os.Lstat,
		deleteBatch: defaultDeleteBatch, betweenBatches: func() { time.Sleep(deletePause) }}, nil
}

// lock takes the exclusive lock on <root>/.lock that every write of every
// owner below the root holds, so writes never interleave.
func (c *Conversations) lock() (func(), error) {
	file, err := openLockFile(filepath.Join(c.root, lockName))
	if err != nil {
		return nil, ioError("open inbox lock", err)
	}
	deadline := time.Now().Add(c.lockTimeout)
	for {
		locked, err := tryLock(file)
		if err != nil {
			_ = file.Close()
			return nil, ioError("lock inbox", err)
		}
		if locked {
			return func() { _ = unlockFile(file); _ = file.Close() }, nil
		}
		if time.Now().After(deadline) {
			_ = file.Close()
			return nil, &Error{Class: ClassBusy, Detail: "inbox lock not acquired within 2 s"}
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (c *Conversations) dir() string     { return filepath.Join(c.root, c.owner, v2Name) }
func (c *Conversations) logPath() string { return filepath.Join(c.dir(), logName) }
func (c *Conversations) conversationDir(conversation string) string {
	return filepath.Join(c.dir(), conversationsDir, conversation)
}
func (c *Conversations) messagesDir(conversation string) string {
	return filepath.Join(c.conversationDir(conversation), messagesDirV2)
}
func (c *Conversations) eventsPath(conversation, message string) string {
	return filepath.Join(c.conversationDir(conversation), eventsDirV2, message+eventSuffix)
}
func (c *Conversations) markPath(conversation, message string) string {
	return filepath.Join(c.conversationDir(conversation), readDirV2, message+fileSuffix)
}

// readFile counts reads of individual store files.
func (c *Conversations) readFile(path string) ([]byte, error) {
	c.ops.fileReads++
	return readRegularFile(path, maxFileBytes)
}

// ensureDirectories creates each missing directory below the Inbox root in order.
func ensureDirectories(paths ...string) error {
	for _, path := range paths {
		if err := ensureDirectory(path); err != nil {
			return err
		}
	}
	return nil
}

// now is the canonical current time.
func (c *Conversations) nowUTC() string { return c.now().UTC().Format(canonicalLayout) }

func validCompactTime(value string) bool {
	parsed, err := time.Parse(compactLayout, value)
	return err == nil && parsed.Format(compactLayout) == value
}

func checkIdentity(conversation, message string) error {
	if !conversationPattern.MatchString(conversation) || !messagePattern.MatchString(message) {
		return invalidArguments("conversation and message must be conv_ and msg_ IDs with 32 lowercase hex")
	}
	return nil
}

var errNotRealDir = itemInvalid("store path component is not a real directory")

// realDirectory reports whether path exists as a directory that is not a symlink.
func realDirectory(path string) (bool, error) {
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		return false, ioError("check store directory", err)
	case !info.IsDir() || info.Mode()&fs.ModeSymlink != 0:
		return false, errNotRealDir
	}
	return true, nil
}

func ensureDirectory(path string) error {
	if err := os.Mkdir(path, dirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return ioError("create store directory", err)
	}
	if exists, err := realDirectory(path); err != nil {
		return err
	} else if !exists {
		return ioError("create store directory", fs.ErrNotExist)
	}
	return nil
}

func readRegularFile(path string, maxBytes int64) ([]byte, error) {
	file, err := openNoFollow(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fs.ErrNotExist
	}
	if errors.Is(err, errNotRegular) {
		return nil, itemInvalid("not a regular file")
	}
	if err != nil {
		return nil, ioError("open store file", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, ioError("stat store file", err)
	}
	if !info.Mode().IsRegular() {
		return nil, itemInvalid("not a regular file")
	}
	var reader io.Reader = file
	if maxBytes > 0 {
		reader = io.LimitReader(file, maxBytes+1)
	}
	contents, err := io.ReadAll(reader)
	if err != nil {
		return nil, ioError("read store file", err)
	}
	if maxBytes > 0 && int64(len(contents)) > maxBytes {
		return nil, itemInvalid("file exceeds 1 MiB")
	}
	return contents, nil
}

var errNotRegular = errors.New("not a regular file")

func errorText(err error) string {
	var inboxError *Error
	if errors.As(err, &inboxError) {
		return inboxError.Error()
	}
	return ClassIOError + ": unexpected error"
}
