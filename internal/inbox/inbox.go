// Package inbox stores the conversations of one project owner (contract
// ply-inbox-v2): messages in both directions, their delivery events and read
// marks, the followed conversations, the conversation names and one change
// log. Writes hold an exclusive lock on <root>/.lock for at most two seconds;
// reads take none and never create anything.
// Errors are *Error with a fixed Class and a detail that never contains
// absolute paths, text or title.
package inbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"regexp"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

// Error classes shared with the CLI contract.
const (
	ClassInvalidArguments = "inbox_invalid_arguments"
	ClassConflict         = "inbox_conflict"
	ClassItemNotFound     = "inbox_item_not_found"
	ClassItemInvalid      = "inbox_item_invalid"
	ClassBusy             = "inbox_busy"
	ClassIOError          = "inbox_io_error"
)

// Write effects.
const (
	EffectCreated   = "created"
	EffectUnchanged = "unchanged"
	EffectMarked    = "marked"
	EffectNone      = "none"
)

// Write kinds are provenance only.
const (
	WriteKindLive   = "live"
	WriteKindImport = "import"
)

// MarkValue is the requested read state.
type MarkValue string

const (
	MarkRead   MarkValue = "read"
	MarkUnread MarkValue = "unread"
)

// Error is one `<class>: <detail>` failure. The conflict fields are set only
// for ClassConflict and name fields and hashes, never their values.
type Error struct {
	Class                  string
	Detail                 string
	ConflictingFields      []string
	ExistingPayloadSHA256  string
	SubmittedPayloadSHA256 string
}

func (e *Error) Error() string { return e.Class + ": " + e.Detail }

// Retryable reports whether the same request may succeed later.
func (e *Error) Retryable() bool { return e.Class == ClassBusy || e.Class == ClassIOError }

// ErrorResult is InboxError@2.
type ErrorResult struct {
	Kind                   string   `json:"kind"`
	SchemaVersion          int      `json:"schema_version"`
	Class                  string   `json:"class"`
	Detail                 string   `json:"detail"`
	Retryable              bool     `json:"retryable"`
	ConflictingFields      []string `json:"conflicting_fields,omitempty"`
	ExistingPayloadSHA256  string   `json:"existing_payload_sha256,omitempty"`
	SubmittedPayloadSHA256 string   `json:"submitted_payload_sha256,omitempty"`
}

// NewErrorResult is the InboxError@2 of err.
func NewErrorResult(err *Error) ErrorResult {
	return ErrorResult{ErrorKindV2, SchemaVersionV2, err.Class, err.Detail, err.Retryable(), err.ConflictingFields, err.ExistingPayloadSHA256, err.SubmittedPayloadSHA256}
}

// MarkResult is InboxMarkResult@2.
type MarkResult struct {
	Kind           string `json:"kind"`
	SchemaVersion  int    `json:"schema_version"`
	ConversationID string `json:"conversation_id"`
	MessageID      string `json:"message_id"`
	Read           bool   `json:"read"`
	Effect         string `json:"effect"`
}

// InvalidEntry is a directory entry or page item that could not be used.
type InvalidEntry struct {
	Entry string `json:"entry"`
	Error string `json:"error"`
}

const (
	lockName           = ".lock"
	fileSuffix         = ".json"
	defaultLockTimeout = 2 * time.Second
	maxFileBytes       = 1 << 20
	dirMode            = 0o700
	fileMode           = 0o600
)

var ownerPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// CheckOwner accepts an opaque owner slug of 1-64 [A-Za-z0-9_.-] other than . and ..
func CheckOwner(owner string) error {
	if !ownerPattern.MatchString(owner) || owner == "." || owner == ".." {
		return invalidArguments("owner must match [A-Za-z0-9_.-]{1,64} and not be . or ..")
	}
	return nil
}

// encodeJSON is the encoding of files and JSON results.
func encodeJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// Encode writes value as a JSON result with the file encoding.
func Encode(out io.Writer, value any) error {
	contents, err := encodeJSON(value)
	if err != nil {
		return err
	}
	_, err = out.Write(contents)
	return err
}

func invalidArguments(detail string) *Error {
	return &Error{Class: ClassInvalidArguments, Detail: detail}
}
func itemInvalid(detail string) *Error { return &Error{Class: ClassItemInvalid, Detail: detail} }
func notFound(conversation, message string) *Error {
	return &Error{Class: ClassItemNotFound, Detail: conversation + "/" + message}
}

// ioError keeps only the operating-system cause so details never carry paths.
func ioError(operation string, err error) *Error {
	cause := "unexpected error"
	var pathError *fs.PathError
	var linkError *os.LinkError
	var atomicError *atomicfile.Error
	var errno syscall.Errno
	switch {
	case errors.As(err, &atomicError) && atomicError.Replaced:
		cause = "effect uncertain after " + atomicError.Op
	case errors.As(err, &pathError):
		cause = pathError.Err.Error()
	case errors.As(err, &linkError):
		cause = linkError.Err.Error()
	case errors.As(err, &errno):
		cause = errno.Error()
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		cause = err.Error()
	}
	return &Error{Class: ClassIOError, Detail: operation + ": " + cause}
}

const (
	maxRequestBytes = 512 * 1024
	maxBodyRunes    = 32000
	maxTitleRunes   = 60
	maxLabelRunes   = 64
	canonicalLayout = "2006-01-02T15:04:05.000000000Z"
	compactLayout   = "20060102T150405.000000000Z"
)

var (
	conversationPattern = regexp.MustCompile(`^conv_[0-9a-f]{32}$`)
	messagePattern      = regexp.MustCompile(`^msg_[0-9a-f]{32}$`)
	timePattern         = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,9})?Z$`)
	canonicalPattern    = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{9}Z$`)
	sourcePattern       = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	providerPattern     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
)

func nullable(value *string) canonicaljson.Value {
	if value == nil {
		return nil
	}
	return *value
}

func validTitle(title string) bool {
	if title == "" || utf8.RuneCountInString(title) > maxTitleRunes || !utf8.ValidString(title) {
		return false
	}
	for _, r := range title {
		if unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return oneLine(title)
}

// oneLine rejects invalid UTF-8, control characters and line or paragraph separators.
func oneLine(value string) bool {
	if !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if unicode.Is(unicode.Cc, r) || r == ' ' || r == ' ' {
			return false
		}
	}
	return true
}

// canonicalTime parses an RFC 3339 UTC time with a Z offset and 0-9 fraction
// digits and returns it with exactly nine.
func canonicalTime(value string) (string, error) {
	if !timePattern.MatchString(value) {
		return "", invalidArguments("time must be RFC 3339 with Z and at most 9 fraction digits")
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "", invalidArguments("not a valid time")
	}
	return parsed.UTC().Format(canonicalLayout), nil
}

// compactTime turns a canonical time into the file name form; it assumes canonical input.
func compactTime(canonical string) string {
	parsed, err := time.Parse(canonicalLayout, canonical)
	if err != nil {
		return ""
	}
	return parsed.Format(compactLayout)
}

func validCanonicalTime(value string) bool {
	if !canonicalPattern.MatchString(value) {
		return false
	}
	canonical, err := canonicalTime(value)
	return err == nil && canonical == value
}

// fields reads typed members of one closed JSON object.
type fields struct {
	values  map[string]canonicaljson.Value
	problem string
}

// closedObject strictly decodes raw as one object with exactly keys.
func closedObject(raw []byte, keys []string) (fields, error) {
	value, err := canonicaljson.DecodeStrict(raw)
	if err != nil {
		return fields{}, errString("invalid JSON")
	}
	object, ok := value.(canonicaljson.Object)
	if !ok {
		return fields{}, errString("not a JSON object")
	}
	values := map[string]canonicaljson.Value{}
	for _, member := range object {
		values[member.Name] = member.Value
	}
	for _, key := range keys {
		if _, present := values[key]; !present {
			return fields{}, errString("missing " + key)
		}
	}
	if len(values) != len(keys) {
		return fields{}, errString("unknown field")
	}
	return fields{values: values}, nil
}

type errString string

func (e errString) Error() string { return string(e) }

func (f *fields) str(name string, target *string) bool {
	value, ok := f.values[name].(string)
	if !ok {
		f.problem = name + " must be a string"
		return false
	}
	*target = value
	return true
}

func (f *fields) nullableStr(name string, target **string) bool {
	switch value := f.values[name].(type) {
	case nil:
		*target = nil
		return true
	case string:
		*target = &value
		return true
	}
	f.problem = name + " must be a string or null"
	return false
}

func (f *fields) boolean(name string, target *bool) bool {
	value, ok := f.values[name].(bool)
	if !ok {
		f.problem = name + " must be a boolean"
		return false
	}
	*target = value
	return true
}

func (f *fields) integer(name string, want int64) bool {
	value, ok := f.values[name].(int64)
	if !ok || value != want {
		f.problem = "unsupported " + name
		return false
	}
	return true
}
