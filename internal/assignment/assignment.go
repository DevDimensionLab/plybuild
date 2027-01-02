// Package assignment stores a Project's Assignments as one JSON file each,
// ASSIGNMENT-<n>.json in the active directory or its archive. An Assignment is written once by Add and
// never changed, with one exception: RenameParty writes the new name of a
// renamed agent in to and from of the messages that are not done. Add numbers
// from <directory>/.counter under an exclusive lock on <directory>/.lock,
// which RenameParty and RemoveExpired also hold; reads take none. Errors
// are *Error with a fixed Class and a detail that never contains absolute
// paths or the submitted text.
package assignment

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/storechange"
)

// Error classes shared with the CLI contract.
const (
	ClassInvalidArguments = "assignment_invalid_arguments"
	ClassNotFound         = "assignment_not_found"
	ClassInvalid          = "assignment_invalid"
	ClassIOError          = "assignment_io_error"
)

// Error is one `<class>: <detail>` failure.
type Error struct{ Class, Detail string }

func (e *Error) Error() string { return e.Class + ": " + e.Detail }

// Assignment is a stored work description or message.
type Assignment struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Text      string   `json:"text"`
	CreatedAt string   `json:"created_at"`
	Repos     []string `json:"repos"`
	Topics    []string `json:"topics,omitempty"`
	// To and From are the agent names of a message; both are empty otherwise.
	To   string `json:"to,omitempty"`
	From string `json:"from,omitempty"`
	// Refs are free-text references to other work, in the order given. Ply
	// stores and filters them and never resolves them.
	Refs []string `json:"refs,omitempty"`
	// Approval is the owner's card an order rests on; nil without one.
	Approval *Approval `json:"approval,omitempty"`

	// Only on disk: identifies the take that produced a reply.
	replyRevision int
}

type Approval struct {
	QuestionID string  `json:"question_id"`
	OptionID   string  `json:"option_id"`
	AnsweredAt string  `json:"answered_at"`
	Comment    *string `json:"comment"`
}

func (a *Approval) valid() bool {
	if a == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339Nano, a.AnsweredAt)
	return err == nil && validLine(a.QuestionID, maxRefRunes) && validLine(a.OptionID, maxRefRunes)
}

// Summary is one Assignment as shown by a list, without its text.
type Summary struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	CreatedAt string   `json:"created_at"`
	Repos     []string `json:"repos"`
	Topics    []string `json:"topics,omitempty"`
	To        string   `json:"to"`
	From      string   `json:"from"`
	Refs      []string `json:"refs"`
}

// InvalidFile is a *.json file that cannot be read as an Assignment.
type InvalidFile struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

// Store reads and writes the Assignments of one directory.
type Store struct {
	dir     string
	now     func() time.Time
	replace func(string, []byte, fs.FileMode) error
	claim   func() (string, error)
	syncDir func(string) error
	lstat   func(string) (fs.FileInfo, error)
	remove  func(string) error
	lock    filelock.Options
	// approval is stored on the Assignments this store adds.
	approval *Approval
}

// Open returns the store for directory, the absolute Assignment directory
// itself (not a project root). Nothing is created.
func Open(directory string) Store {
	return Store{dir: directory, now: time.Now, replace: atomicfile.Replace, claim: newClaim, syncDir: syncDirectory, lstat: os.Lstat, remove: os.Remove}
}

// WithApproval returns the store whose Add and AddMessage store approval on
// the new Assignment.
func (s Store) WithApproval(approval *Approval) Store {
	s.approval = approval
	return s
}

func (s Store) WithClock(now func() time.Time) Store {
	s.now = now
	return s
}

const DeliveryDirectory = ".delivery"

const (
	lockName      = ".lock"
	counterName   = ".counter"
	fileSuffix    = ".json"
	maxNumber     = 999999999
	maxTitleRunes = 200
	maxTextBytes  = 64 * 1024
	maxFileBytes  = 1 << 20
	maxTags       = 32
	maxTopicRunes = 100
	maxNameRunes  = 64
	maxRefRunes   = 200
	timeLayout    = "2006-01-02T15:04:05Z"
)

var (
	idPattern      = regexp.MustCompile(`^ASSIGNMENT-([1-9][0-9]{0,8})$`)
	counterPattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,8})\n?$`)
	// replyRefPattern is a reply's ref: the original's ID, with its Project
	// before it when the reply is stored in another Project.
	replyRefPattern = regexp.MustCompile(`^([^:\s]+:)?ASSIGNMENT-[1-9][0-9]{0,8}$`)
	filePattern     = regexp.MustCompile(`^ASSIGNMENT-([1-9][0-9]{0,8})\.json$`)
	repoPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}$`)
)

// Add validates everything before any effect, then stores a new Assignment
// numbered one above the counter. refs are stored only when there are any.
func (s Store) Add(title, text string, repos, topics []string, refs ...string) (Assignment, error) {
	return s.add(title, text, repos, topics, "", "", refs)
}

// AddMessage is Add for a message from the agent named from to the agent
// named to. The title becomes part of a line typed into the recipient's
// terminal, so it holds no control characters.
func (s Store) AddMessage(title, text string, repos, topics []string, to, from string, refs ...string) (Assignment, error) {
	if !validLine(to, maxNameRunes) || !validLine(from, maxNameRunes) {
		return Assignment{}, invalidArguments("to and from must be agent names of at most 64 characters")
	}
	return s.add(title, text, repos, topics, to, from, refs)
}

func (s Store) AddMessageIf(title, text string, repos []string, to, from string, allowed func([]Summary) bool, refs ...string) error {
	if !validLine(to, maxNameRunes) || !validLine(from, maxNameRunes) {
		return invalidArguments("to and from must be agent names of at most 64 characters")
	}
	_, _, err := s.addUnless(title, text, repos, nil, to, from, refs, func() (Assignment, bool, error) {
		list, err := s.ListAll(Filter{})
		if err != nil {
			return Assignment{}, false, err
		}
		if len(list.Invalid) != 0 {
			return Assignment{}, false, &Error{Class: ClassIOError, Detail: "read assignments: " + list.Invalid[0].File + ": " + list.Invalid[0].Error}
		}
		summaries := make([]Summary, len(list.Items))
		for i, item := range list.Items {
			summaries[i] = item.Summary
		}
		return Assignment{}, !allowed(summaries), nil
	})
	return err
}

// AddMessageUnlessOpen is AddMessage with refs, unless a message from from
// to to with all of refs is open (not done): then it gives that one and
// created false. The look and the add hold the assignments lock together, so
// overlapping calls add one message. An unreadable open Assignment fails the call.
func (s Store) AddMessageUnlessOpen(title, text string, repos []string, to, from string, refs ...string) (a Assignment, created bool, err error) {
	if !validLine(to, maxNameRunes) || !validLine(from, maxNameRunes) {
		return Assignment{}, false, invalidArguments("to and from must be agent names of at most 64 characters")
	}
	open := func() (Assignment, bool, error) {
		list, err := s.ListOpen(Filter{To: to, From: from, Refs: refs})
		if err != nil {
			return Assignment{}, false, err
		}
		if len(list.Invalid) != 0 {
			return Assignment{}, false, &Error{Class: ClassIOError, Detail: "read assignments: " + list.Invalid[0].File + ": " + list.Invalid[0].Error}
		}
		if len(list.Items) == 0 {
			return Assignment{}, false, nil
		}
		found, err := s.read(list.Items[0].ID)
		return found, true, err
	}
	a, existing, err := s.addUnless(title, text, repos, nil, to, from, refs, open)
	return a, !existing && err == nil, err
}

// ValidateMessageContent checks the title and body before a message is scheduled.
func ValidateMessageContent(title, text string) error {
	return validateContent(title, text, true)
}

func validateContent(title, text string, message bool) error {
	if message && strings.ContainsFunc(title, unicode.IsControl) {
		return errors.New("the title of a message must not contain control characters")
	}
	if !validTitle(strings.TrimSpace(title)) {
		return errors.New("title must be one non-empty line of at most 200 characters")
	}
	if !validText(text) {
		return errors.New("text must be non-blank UTF-8 of at most 64 KiB")
	}
	return nil
}

func (s Store) add(title, text string, repos, topics []string, to, from string, refs []string) (Assignment, error) {
	a, _, err := s.addUnless(title, text, repos, topics, to, from, refs, nil)
	return a, err
}

// addUnless is add, unless existing, called under the lock when not nil,
// gives an Assignment: then that one is returned with true.
func (s Store) addUnless(title, text string, repos, topics []string, to, from string, refs []string, existing func() (Assignment, bool, error)) (Assignment, bool, error) {
	if !filepath.IsAbs(s.dir) {
		return Assignment{}, false, invalidArguments("assignment directory must be absolute")
	}
	if err := validateContent(title, text, to != ""); err != nil {
		return Assignment{}, false, invalidArguments(err.Error())
	}
	title = strings.TrimSpace(title)
	repos = trimAll(repos)
	if len(repos) == 0 || !validTags(repos, validRepo) {
		return Assignment{}, false, invalidArguments("repos must be 1 to 32 distinct lowercase ASCII slugs of at most 100 characters")
	}
	topics = trimAll(topics)
	if !validTags(topics, validTopic) {
		return Assignment{}, false, invalidArguments("topics must be at most 32 distinct non-blank lines of at most 100 characters")
	}
	refs = trimAll(refs)
	if !validRefs(refs) {
		return Assignment{}, false, invalidArguments(refsRule)
	}
	if !s.approval.valid() {
		return Assignment{}, false, invalidArguments("approval requires a question, an accepted option and the recorded answer time")
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Assignment{}, false, ioError("create assignments directory", err)
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, lockName), s.lock)
	if err != nil {
		return Assignment{}, false, &Error{Class: ClassIOError, Detail: "lock assignments"}
	}
	if existing != nil {
		found, ok, err := existing()
		if err != nil || ok {
			if releaseErr := lock.Release(); releaseErr != nil && err == nil {
				return Assignment{}, false, ioError("release assignments lock after reading "+found.ID, releaseErr)
			}
			return found, ok, err
		}
	}
	assignment, err := s.addLocked(Assignment{Title: title, Text: text, Repos: repos, Topics: topics, To: to, From: from, Refs: refs, Approval: s.approval})
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		return Assignment{}, false, ioError("release assignments lock after writing "+assignment.ID, releaseErr)
	}
	return assignment, false, err
}

func (s Store) addLocked(assignment Assignment) (Assignment, error) {
	last, err := s.lastNumber()
	if err != nil {
		return Assignment{}, err
	}
	if last >= maxNumber {
		return Assignment{}, &Error{Class: ClassIOError, Detail: "id space exhausted"}
	}
	assignment.ID = fmt.Sprintf("ASSIGNMENT-%d", last+1)
	if s.Stored(assignment.ID) {
		return Assignment{}, invalid("the id counter " + counterName + " is behind " + assignment.ID)
	}
	if err := s.replace(filepath.Join(s.dir, counterName), []byte(strconv.Itoa(last+1)+"\n"), 0o644); err != nil {
		return Assignment{}, ioError("write the id counter", err)
	}
	assignment.CreatedAt = s.now().UTC().Format(timeLayout)
	if err := s.store(assignment); err != nil {
		return Assignment{}, err
	}
	return assignment, nil
}

func (s Store) lastNumber() (int, error) {
	contents, err := os.ReadFile(filepath.Join(s.dir, counterName))
	if errors.Is(err, fs.ErrNotExist) {
		return s.lastNumberWithoutCounter()
	}
	if err != nil {
		return 0, ioError("read the id counter", err)
	}
	if !counterPattern.Match(contents) {
		return 0, invalid("the id counter " + counterName + " does not hold one number")
	}
	return strconv.Atoi(strings.TrimSuffix(string(contents), "\n"))
}

func (s Store) lastNumberWithoutCounter() (int, error) {
	ids, err := s.storedIDs(true, func(string, string) {})
	if err != nil {
		return 0, err
	}
	if len(ids) > 0 {
		return 0, invalid("the id counter " + counterName + " is missing; it must hold the highest ASSIGNMENT number ever given")
	}
	return 0, nil
}

// Read returns one Assignment. It takes no lock and creates nothing.
func (s Store) Read(id string) (Assignment, error) {
	if !idPattern.MatchString(id) {
		return Assignment{}, invalidArguments("invalid assignment id")
	}
	return s.read(id)
}

func (a Assignment) summary() Summary {
	return Summary{ID: a.ID, Title: a.Title, CreatedAt: a.CreatedAt, Repos: a.Repos, Topics: a.Topics, To: a.To, From: a.From, Refs: a.Refs}
}

func (s Store) path(id string) string { return filepath.Join(s.dir, id+fileSuffix) }

func (s Store) read(id string) (Assignment, error) {
	a, _, err := s.readLocated(id, false)
	return a, err
}

func (s Store) readLocated(id string, activeOnly bool) (Assignment, string, error) {
	a, err := s.readFrom(s.dir, id)
	if activeOnly || !isNotFound(err) {
		return a, "", err
	}
	dir, archiveErr := s.archiveDirectory()
	if archiveErr != nil {
		return Assignment{}, "", archiveErr
	}
	if dir == "" {
		return a, "", err
	}
	a, err = s.readFrom(dir, id)
	return a, archiveDir, err
}

func (s Store) readFrom(dir, id string) (Assignment, error) {
	contents, err := s.readLimited(filepath.Join(dir, id+fileSuffix), id, invalid)
	if errors.Is(err, fs.ErrNotExist) {
		return Assignment{}, &Error{Class: ClassNotFound, Detail: id}
	}
	if err != nil {
		return Assignment{}, err
	}
	return decode(id, contents)
}

func (s Store) Stored(id string) bool {
	if _, err := s.lstat(s.path(id)); !errors.Is(err, fs.ErrNotExist) {
		return true
	}
	dir, err := s.archiveDirectory()
	if err != nil || dir == "" {
		return err != nil
	}
	_, err = s.lstat(filepath.Join(dir, id+fileSuffix))
	return !errors.Is(err, fs.ErrNotExist)
}

// fileFields are the exact top-level keys of an Assignment file.
var fileFields = map[string]bool{"reply_revision": true, "id": true, "title": true, "text": true, "created_at": true, "repos": true, "topics": true, "to": true, "from": true, "refs": true, "approval": true}

// checkKeys rejects keys that encoding/json would accept by case folding or
// by letting the last duplicate win, so no content is silently replaced.
func checkKeys(contents []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(contents))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return invalid("invalid JSON")
	}
	seen := map[string]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return invalid("invalid JSON")
		}
		key := token.(string)
		switch {
		case !fileFields[key]:
			return invalid("unknown field")
		case seen[key]:
			return invalid("duplicate field")
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return invalid("invalid JSON")
		}
	}
	return nil
}

// storedAssignment keeps reply recovery metadata out of public readbacks.
type storedAssignment struct {
	Assignment
	ReplyRevision int `json:"reply_revision,omitempty"`
}

func decode(id string, contents []byte) (Assignment, error) {
	if err := checkKeys(contents); err != nil {
		return Assignment{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var stored storedAssignment
	if err := decoder.Decode(&stored); err != nil {
		if strings.HasPrefix(err.Error(), "json: unknown field ") {
			return Assignment{}, invalid("unknown field")
		}
		return Assignment{}, invalid("invalid JSON")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Assignment{}, invalid("data after JSON value")
	}
	a := stored.Assignment
	a.replyRevision = stored.ReplyRevision
	switch {
	case a.replyRevision < 0 || a.replyRevision > 0 && (a.To == "" || len(a.Refs) != 1 || !replyRefPattern.MatchString(a.Refs[0])):
		return Assignment{}, invalid("invalid reply revision")
	case a.ID == "":
		return Assignment{}, invalid("missing id")
	case a.ID != id:
		return Assignment{}, invalid("id does not match file name")
	case a.Title == "":
		return Assignment{}, invalid("missing title")
	case a.Text == "":
		return Assignment{}, invalid("missing text")
	case a.CreatedAt == "":
		return Assignment{}, invalid("missing created_at")
	case a.Repos == nil:
		return Assignment{}, invalid("missing repos")
	case a.Title != strings.TrimSpace(a.Title) || !validTitle(a.Title):
		return Assignment{}, invalid("invalid title")
	case !validText(a.Text):
		return Assignment{}, invalid("invalid text")
	case !validCreatedAt(a.CreatedAt):
		return Assignment{}, invalid("invalid created_at")
	case len(a.Repos) == 0 || !validTags(a.Repos, validRepo):
		return Assignment{}, invalid("invalid repos")
	case !validTags(a.Topics, validTopic):
		return Assignment{}, invalid("invalid topics")
	case (a.To != "" || a.From != "") && (!validLine(a.To, maxNameRunes) || !validLine(a.From, maxNameRunes)):
		return Assignment{}, invalid("invalid to or from")
	case a.To != "" && strings.ContainsFunc(a.Title, unicode.IsControl):
		return Assignment{}, invalid("invalid title")
	case !validRefs(a.Refs):
		return Assignment{}, invalid("invalid refs")
	case !a.Approval.valid():
		return Assignment{}, invalid("invalid approval")
	}
	if len(a.Topics) == 0 {
		a.Topics = nil
	}
	if len(a.Refs) == 0 {
		a.Refs = nil
	}
	return a, nil
}

func validTitle(title string) bool {
	return title != "" && !strings.ContainsAny(title, "\r\n") && utf8.ValidString(title) && utf8.RuneCountInString(title) <= maxTitleRunes
}

func validText(text string) bool {
	return utf8.ValidString(text) && len(text) <= maxTextBytes && strings.TrimSpace(text) != ""
}

func validCreatedAt(value string) bool {
	at, err := time.Parse(time.RFC3339, value)
	return err == nil && at.UTC().Format(timeLayout) == value
}

func trimAll(values []string) []string {
	var out []string
	for _, value := range values {
		out = append(out, strings.TrimSpace(value))
	}
	return out
}

// validTags allows at most 32 valid values without case-insensitive duplicates.
func validTags(values []string, valid func(string) bool) bool {
	for i, value := range values {
		if !valid(value) || slices.ContainsFunc(values[:i], func(kept string) bool { return strings.EqualFold(kept, value) }) {
			return false
		}
	}
	return len(values) <= maxTags
}

func validRepo(value string) bool { return repoPattern.MatchString(value) }

func validTopic(value string) bool {
	return value != "" && value == strings.TrimSpace(value) && utf8.ValidString(value) &&
		utf8.RuneCountInString(value) <= maxTopicRunes && strings.IndexFunc(value, unicode.IsControl) < 0
}

// refsRule is the refusal of refs that validRefs does not accept.
const refsRule = "refs must be at most 32 distinct one-line references of at most 200 characters without control characters"

// validRefs allows at most 32 distinct trimmed lines of at most 200 characters.
func validRefs(refs []string) bool {
	for i, ref := range refs {
		if !validLine(ref, maxRefRunes) || slices.Contains(refs[:i], ref) {
			return false
		}
	}
	return len(refs) <= maxTags
}

// hasRefs reports whether every ref is carried by the Assignment or is its own ID.
func (s Summary) hasRefs(refs []string) bool {
	for _, ref := range refs {
		if ref != s.ID && !slices.Contains(s.Refs, ref) {
			return false
		}
	}
	return true
}

func invalidArguments(detail string) error {
	return &Error{Class: ClassInvalidArguments, Detail: detail}
}
func invalid(detail string) error { return &Error{Class: ClassInvalid, Detail: detail} }

// ioError keeps only the operating-system cause so details never carry absolute paths.
func ioError(operation string, err error) error {
	cause := "unexpected error"
	var pathError *fs.PathError
	var linkError *os.LinkError
	var errno syscall.Errno
	switch {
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

func detail(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Detail
	}
	return err.Error()
}

// RenameParty writes newName where a message that is not done is to or from
// the agent name, and returns how many Assignments changed. Nothing else of
// the file changes, and done messages and every lifecycle stay as they are.
// An Assignment or lifecycle that cannot be read stays as it is.
func (s Store) RenameParty(name, newName string) (int, error) {
	if !validLine(newName, maxNameRunes) {
		return 0, invalidArguments("to and from must be agent names of at most 64 characters")
	}
	if _, err := os.Lstat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, lockName), s.lock)
	if err != nil {
		return 0, &Error{Class: ClassIOError, Detail: "lock assignments"}
	}
	changed, err := s.renamePartyLocked(name, newName)
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		return changed, ioError("release assignments lock after renaming", releaseErr)
	}
	return changed, err
}

func (s Store) renamePartyLocked(name, newName string) (int, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, ioError("read assignments directory", err)
	}
	changed := 0
	for _, entry := range entries {
		if !filePattern.MatchString(entry.Name()) {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), fileSuffix)
		a, err := s.read(id)
		if err != nil || (a.To != name && a.From != name) {
			continue
		}
		if l, _, err := s.readLifecycle(id); err != nil || l.State == StateDone {
			continue
		}
		if a.To == name {
			a.To = newName
		}
		if a.From == name {
			a.From = newName
		}
		if err := s.store(a); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

// store writes a as the content of its file.
func (s Store) store(a Assignment) error {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(storedAssignment{a, a.replyRevision}); err != nil {
		return ioError("encode "+a.ID, err)
	}
	if err := s.replaceData(s.path(a.ID), buffer.Bytes()); err != nil {
		return ioError("write "+a.ID, err)
	}
	return nil
}

func (s Store) replaceData(path string, contents []byte) error {
	return storechange.AfterReplace(s.dir, s.replace(path, contents, 0o644))
}
