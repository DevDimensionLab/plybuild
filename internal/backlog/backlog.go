// Package backlog stores a backlog as one JSON file per item in a directory
// chosen by the caller. Item text and notes are kept byte for byte; notes only
// grow, and so do the assessment log and the status changes. Add, AddFile, AddNote, Assess, SetStatus, SetTags, SetNoteTags, Attach, Archive, RenameAgent, the queue edits, Queue and every write of Directions hold an exclusive lock on <directory>/.lock; other reads take none.
// Attach writes only <directory>/attachments/<id>.json and new copies, never the item file.
// Errors are *Error with a fixed Class and a detail that never contains
// absolute paths or the submitted text.
package backlog

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/origin"
)

// Error classes shared with the CLI contract.
// ExportKind is the kind of ply backlog export --format json.
const ExportKind = "BacklogExport@1"

const (
	ClassInvalidArguments = "backlog_invalid_arguments"
	ClassItemNotFound     = "backlog_item_not_found"
	ClassItemInvalid      = "backlog_item_invalid"
	ClassItemUnknownField = "backlog_item_unknown_field"
	ClassIOError          = "backlog_io_error"
)

// Error is one `<class>: <detail>` failure.
type Error struct {
	Class  string
	Detail string
}

func (e *Error) Error() string { return e.Class + ": " + e.Detail }

// Note is one appended addition to an item.
type Note struct {
	At     string   `json:"at"`
	Text   string   `json:"text"`
	Author string   `json:"author,omitempty"`
	Repos  []string `json:"repos,omitempty"`
	Topics []string `json:"topics,omitempty"`
}

// Status is the stored state of an item.
type Status string

// The only valid statuses; any transition between them is allowed.
const (
	StatusOpen Status = "open"
	StatusDone Status = "done"
)

func (s Status) valid() bool { return s == StatusOpen || s == StatusDone }

// StatusChange is one change of an item's status. An item starts open at
// CreatedAt, which is not a change.
type StatusChange struct {
	At    string `json:"at"`
	Value Status `json:"value"`
}

// Item is the exact content of one item file.
type Item struct {
	ID            string         `json:"id"`
	Title         string         `json:"title"`
	Text          string         `json:"text"`
	CreatedAt     string         `json:"created_at"`
	CreatedBy     *origin.Origin `json:"created_by,omitempty"`
	Status        Status         `json:"status"`
	StatusChanges []StatusChange `json:"status_changes,omitempty"`
	Notes         []Note         `json:"notes"`
	File          *File          `json:"file,omitempty"`
	Repos         []string       `json:"repos,omitempty"`
	Topics        []string       `json:"topics,omitempty"`
	Agent         string         `json:"agent,omitempty"`
	Priority      Priority       `json:"priority,omitempty"`
	Type          Type           `json:"type,omitempty"`
	Assessments   []Assessment   `json:"assessments,omitempty"`
	WaitsOn       *Wait          `json:"waits_on,omitempty"`
	OwnerWaits    []Period       `json:"owner_waits,omitempty"`
	InWork        []Period       `json:"in_work,omitempty"`
	MovedToOpenAt string         `json:"moved_to_open_at,omitempty"`
	// QueueRank orders the item in the owner's queue; an item without one is outside it.
	QueueRank  string   `json:"queue_rank,omitempty"`
	Directions []string `json:"directions,omitempty"`
}

// NoteTime is when a note was written and by whom, without its text.
type NoteTime struct {
	At     string `json:"at"`
	Author string `json:"author,omitempty"`
}

// Summary is one item as shown by List. Phase is computed, see Item.Phase.
// Automation and AutomationWhy are derived from the item's latest assessment
// and empty without one. StatusChanges, NoteTimes and Assessments give the
// times a reader needs to compute the phase at an earlier time.
type Summary struct {
	ownerWaits    []Period
	inWork        []Period
	ID            string         `json:"id"`
	Title         string         `json:"title"`
	CreatedAt     string         `json:"created_at"`
	CreatedBy     *origin.Origin `json:"created_by,omitempty"`
	UpdatedAt     string         `json:"updated_at"`
	NoteCount     int            `json:"note_count"`
	Status        Status         `json:"status"`
	StatusChanges []StatusChange `json:"status_changes,omitempty"`
	Phase         Phase          `json:"phase"`
	NoteTimes     []NoteTime     `json:"note_times,omitempty"`
	Repos         []string       `json:"repos,omitempty"`
	Topics        []string       `json:"topics,omitempty"`
	Agent         string         `json:"agent,omitempty"`
	Priority      Priority       `json:"priority,omitempty"`
	Type          Type           `json:"type,omitempty"`
	Automation    Automation     `json:"automation,omitempty"`
	AutomationWhy string         `json:"automation_why,omitempty"`
	Assessments   []Assessment   `json:"assessments,omitempty"`
	WaitsOn       *Wait          `json:"waits_on,omitempty"`
	MovedToOpenAt string         `json:"moved_to_open_at,omitempty"`
	Directions    []string       `json:"directions"`
}

// InvalidFile is a *.json file in the backlog directory that cannot be read as an item.
type InvalidFile struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

// ListResult holds readable items and unreadable files; both are never nil.
type ListResult struct {
	Items   []Summary     `json:"items"`
	Invalid []InvalidFile `json:"invalid"`
	// elsewhere tells whether the items in other Projects that items wait on are open.
	elsewhere map[Dependency]bool
}

// Store reads and writes the backlog in one directory.
type Store struct {
	dir     string
	now     func() time.Time
	random  io.Reader
	replace func(string, []byte, fs.FileMode) error
	written func(Item)
	// creator is stored as created_by on the items Add creates.
	creator *origin.Origin
	// projects opens the backlog of another Project; see WithProjects.
	projects func(project string) (Store, error)
}

// Open returns the store for directory, which must be absolute. Reads never
// create it; Add creates it and missing parents.
func Open(directory string) Store {
	return Store{dir: directory, now: time.Now, random: rand.Reader, replace: atomicfile.Replace}
}

// WithCreator stores creator as created_by on each item it adds; nil, as
// for an unknown origin, stores none.
func (s Store) WithCreator(creator *origin.Origin) Store {
	s.creator = creator
	return s
}

// WithItemWritten observes each successful item write after the lock is released.
func (s Store) WithItemWritten(written func(Item)) Store {
	s.written = written
	return s
}

const (
	lockName       = ".lock"
	fileSuffix     = ".json"
	maxTitleRunes  = 200
	maxTextBytes   = 64 * 1024
	maxIDAttempts  = 5
	randomIDBytes  = 4
	timestampStyle = time.RFC3339
)

var itemID = regexp.MustCompile(`^[0-9]{8}-[0-9a-f]{8}$`)

// ValidID reports whether id has the form of a backlog item ID.
func ValidID(id string) bool { return itemID.MatchString(id) }

// List returns all readable items, newest first, and every unreadable *.json file.
func (s Store) List() (ListResult, error) {
	return s.ListMatching(nil, nil, nil)
}

// ListMatching returns summaries whose title or text contains every word,
// ignoring case. Phases also account for items outside the matches.
func (s Store) ListMatching(words []string, waiting, inWork map[string]bool) (ListResult, error) {
	result := ListResult{Items: []Summary{}, Invalid: []InvalidFile{}}
	items, invalid, err := s.ReadAll()
	if err != nil {
		return result, err
	}
	result.Invalid = invalid
	waits := make([]*Wait, 0, len(items))
	for _, item := range items {
		waits = append(waits, item.WaitsOn)
	}
	result.elsewhere = s.OpenElsewhere(waits)
	for _, item := range items {
		updated := item.CreatedAt
		if len(item.Notes) > 0 {
			updated = item.Notes[len(item.Notes)-1].At
		}
		summary := Summary{ID: item.ID, Title: item.Title, CreatedAt: item.CreatedAt, CreatedBy: item.CreatedBy, UpdatedAt: updated, NoteCount: len(item.Notes), Status: item.Status, StatusChanges: item.StatusChanges, NoteTimes: noteTimes(item.Notes),
			Repos: item.Repos, Topics: item.Topics, Agent: item.Agent, Priority: item.Priority, Type: item.Type, Assessments: item.Assessments, WaitsOn: item.WaitsOn, MovedToOpenAt: item.MovedToOpenAt, Directions: item.Directions, ownerWaits: item.OwnerWaits, inWork: item.InWork}
		if latest, ok := item.LatestAssessment(); ok {
			summary.Automation, summary.AutomationWhy = latest.Automation(), latest.Why
		}
		result.Items = append(result.Items, summary)
	}
	result.SetPhases(waiting, inWork)
	if len(words) > 0 {
		terms := make([]string, len(words))
		for i, word := range words {
			terms[i] = strings.ToLower(word)
		}
		matches := result.Items[:0]
		for i, item := range items {
			title, text := strings.ToLower(item.Title), strings.ToLower(item.Text)
			if !slices.ContainsFunc(terms, func(term string) bool {
				return !strings.Contains(title, term) && !strings.Contains(text, term)
			}) {
				matches = append(matches, result.Items[i])
			}
		}
		result.Items = matches
	}
	return result, nil
}

// ReadAll reads each item file once and returns full items in list order,
// together with the unreadable files.
func (s Store) ReadAll() ([]Item, []InvalidFile, error) {
	items, invalid := []Item{}, []InvalidFile{}
	if err := s.checkDirectory(); err != nil {
		return items, invalid, err
	}
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return items, invalid, nil
	}
	if err != nil {
		return items, invalid, ioError("read backlog directory", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, fileSuffix) {
			continue
		}
		item, err := s.read(strings.TrimSuffix(name, fileSuffix))
		if err != nil {
			invalid = append(invalid, InvalidFile{File: name, Error: detail(err)})
			continue
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.CreatedAt != b.CreatedAt {
			return a.CreatedAt > b.CreatedAt
		}
		return a.ID < b.ID
	})
	return items, invalid, nil
}

// Read returns the item with id.
func (s Store) Read(id string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	return s.read(id)
}

// Add creates a new item with a trimmed one-line title and verbatim text.
func (s Store) Add(title, text, agent string) (Item, error) {
	return s.AddWithAgentAndPriority(title, text, agent, "", "", nil, nil)
}

// AddWithAgentAndPriority creates an item with an agent and optional priority, type, repo IDs and topics.
func (s Store) AddWithAgentAndPriority(title, text, agent string, priority Priority, itemType Type, repos, topics []string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	title, err := checkTitle(title)
	if err != nil {
		return Item{}, err
	}
	if err := checkText(text); err != nil {
		return Item{}, err
	}
	if err := validateRequiredAgent(agent); err != nil {
		return Item{}, err
	}
	if err := priority.Validate(); err != nil {
		return Item{}, err
	}
	if err := itemType.Validate(); err != nil {
		return Item{}, err
	}
	repos, topics, err = checkTags(repos, topics)
	if err != nil {
		return Item{}, err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Item{}, ioError("create backlog directory", err)
	}
	finishWrite, err := s.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finishWrite()
	now := s.now().UTC()
	for attempt := 0; attempt < maxIDAttempts; attempt++ {
		id, taken, err := s.candidateID(now)
		if err != nil {
			return Item{}, err
		}
		if taken {
			continue
		}
		item := Item{ID: id, Title: title, Text: text, CreatedAt: now.Format(timestampStyle), CreatedBy: s.creator, Status: StatusOpen, Notes: []Note{}, Repos: repos, Topics: topics, Agent: agent, Priority: priority, Type: itemType, Directions: []string{}}
		return item, s.write(item)
	}
	return Item{}, errNoUniqueID
}

var errNoUniqueID = &Error{Class: ClassIOError, Detail: "could not allocate a unique item id"}

// candidateID draws one id and reports whether an item file already has it.
func (s Store) candidateID(now time.Time) (string, bool, error) {
	return s.candidateIDAt(now, s.path)
}

// candidateIDAt draws one id and reports whether the file at path(id) exists.
func (s Store) candidateIDAt(now time.Time, path func(string) string) (string, bool, error) {
	random := make([]byte, randomIDBytes)
	if _, err := io.ReadFull(s.random, random); err != nil {
		return "", false, ioError("generate item id", err)
	}
	id := now.Format("20060102") + "-" + hex.EncodeToString(random)
	if _, err := os.Lstat(path(id)); err == nil {
		return id, true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, ioError("check item "+id, err)
	}
	return id, false, nil
}

// AddNote appends a verbatim note to the item with id and returns the whole item.
func (s Store) AddNote(id, text string) (Item, error) { return s.AddNoteAs(id, text, "") }

// AddNoteAs is AddNote with an optional trimmed author.
func (s Store) AddNoteAs(id, text, author string) (Item, error) {
	return s.AddNoteTagged(id, text, author, nil, nil)
}

// SetStatus sets the item's status, appends the change with the current time
// to the item's status changes and returns the whole item.
// When the item already has that status, no item file is written.
func (s Store) SetStatus(id string, status Status) (Item, error) {
	return s.setStatus(id, status, "", "", "")
}

// SetStatusWithNote changes the status and appends the note by author in one
// write. A note already recorded for this change makes a retry a no-op. If
// previousNote is given, only the status change that wrote it can be undone.
func (s Store) SetStatusWithNote(id string, status Status, note, previousNote, author string) (Item, error) {
	if err := checkText(note); err != nil {
		return Item{}, err
	}
	return s.setStatus(id, status, note, previousNote, author)
}

func (s Store) setStatus(id string, status Status, note, previousNote, author string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if !status.valid() {
		return Item{}, invalidArguments("status must be open or done")
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	finishWrite, err := s.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finishWrite()
	item, err := s.read(id)
	if err != nil || item.Status == status {
		return item, err
	}
	now := s.now().UTC()
	at := now.Format(timestampStyle)
	if note != "" {
		if slices.ContainsFunc(item.Notes, func(n Note) bool { return n.Text == note }) {
			return item, nil
		}
		if previousNote != "" {
			changes := item.StatusChanges
			if len(changes) == 0 || !slices.ContainsFunc(item.Notes, func(n Note) bool {
				return n.Text == previousNote && n.At == changes[len(changes)-1].At
			}) {
				return item, nil
			}
		}
		// Identify the change and its note even among updates in the same second.
		at = now.Format(time.RFC3339Nano)
		item.appendNote(Note{At: at, Text: note, Author: author})
	}
	item.Status = status
	item.QueueRank = ""
	item.StatusChanges = append(item.StatusChanges, StatusChange{At: at, Value: status})
	return item, s.write(item)
}

func (s Store) checkDirectory() error {
	if !filepath.IsAbs(s.dir) {
		return invalidArguments("backlog directory must be an absolute path")
	}
	return nil
}

func (s Store) path(id string) string { return filepath.Join(s.dir, id+fileSuffix) }

func (s Store) read(id string) (Item, error) {
	contents, err := os.ReadFile(s.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	if err != nil {
		return Item{}, ioError("read item "+id, err)
	}
	var item Item
	if err := json.Unmarshal(contents, &item); err != nil {
		if _, ok := errors.AsType[*Error](err); ok {
			return Item{}, err
		}
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return Item{}, itemInvalid(fmt.Sprintf("invalid JSON at offset %d", syntax.Offset))
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return Item{}, itemInvalid(fmt.Sprintf("invalid JSON at offset %d", len(contents)))
		}
		return Item{}, itemInvalid("invalid item JSON")
	}
	switch {
	case item.ID == "":
		return Item{}, itemInvalid("missing id")
	case item.Title == "":
		return Item{}, itemInvalid("missing title")
	case item.Text == "" && item.File == nil:
		return Item{}, itemInvalid("missing text")
	case item.ID != id:
		return Item{}, itemInvalid("id does not match file name")
	case item.Status == "":
		return Item{}, itemInvalid("missing status")
	case !item.Status.valid():
		return Item{}, itemInvalid("invalid status")
	case item.File != nil && !validFileName(item.File.Name):
		return Item{}, itemInvalid("invalid file name")
	case item.File != nil && item.File.Size < 0:
		return Item{}, itemInvalid("invalid file size")
	case !validTags(item.Repos, validRepo):
		return Item{}, itemInvalid("invalid repos")
	case !validTags(item.Topics, validLabel):
		return Item{}, itemInvalid("invalid topics")
	case !item.WaitsOn.valid(item.ID):
		return Item{}, itemInvalid("invalid waits_on")
	case ValidateAgent(item.Agent) != nil:
		return Item{}, itemInvalid("invalid agent")
	case !validQueueRank(item.QueueRank):
		return Item{}, itemInvalid("invalid queue_rank")
	case slices.ContainsFunc(item.Directions, func(id string) bool { return !itemID.MatchString(id) }):
		return Item{}, itemInvalid("invalid directions")
	}
	for _, note := range item.Notes {
		switch {
		case note.Author != "" && !validLabel(note.Author):
			return Item{}, itemInvalid("invalid note author")
		case !validTags(note.Repos, validRepo):
			return Item{}, itemInvalid("invalid note repos")
		case !validTags(note.Topics, validLabel):
			return Item{}, itemInvalid("invalid note topics")
		}
	}
	for _, assessment := range item.Assessments {
		if assessment.Outcome == "" {
			return Item{}, itemInvalid("assessment without outcome")
		}
	}
	if item.Notes == nil {
		item.Notes = []Note{}
	}
	if item.Directions == nil {
		item.Directions = []string{}
	}
	return item, nil
}

func (s Store) write(item Item) error {
	if err := s.refuseUnknownFields(item.ID); err != nil {
		return err
	}
	contents, err := encode(item)
	if err != nil {
		return err
	}
	if err := s.replace(s.path(item.ID), contents, 0o644); err != nil {
		return ioError("write item "+item.ID, err)
	}
	if s.written != nil {
		s.written(item)
	}
	return nil
}

func (s Store) refuseUnknownFields(id string) error {
	contents, err := os.ReadFile(s.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ioError("read item "+id, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var stored Item
	if err := decoder.Decode(&stored); err != nil && strings.HasPrefix(err.Error(), "json: unknown field ") {
		return &Error{Class: ClassItemUnknownField, Detail: fmt.Sprintf("item %s has %s, which this ply does not know, so writing the item would drop it: install the current ply when a newer one wrote it, or remove the field when it is left from an older form", id, strings.TrimPrefix(err.Error(), "json: "))}
	}
	return nil
}

func encode(item Item) ([]byte, error) {
	contents, err := encodeIndented(item)
	if err != nil {
		return nil, ioError("encode item "+item.ID, err)
	}
	return contents, nil
}

// encodeIndented is the encoding of item and group files.
func encodeIndented(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// lockItemWrite collects the written item in the operation's Store copy.
func (s *Store) lockItemWrite() (func(), error) {
	unlock, err := s.lock()
	if err != nil || s.written == nil {
		return unlock, err
	}
	observe := s.written
	var written *Item
	s.written = func(item Item) { written = &item }
	return func() {
		unlock()
		if written != nil {
			observe(*written)
		}
	}, nil
}

func (s Store) lock() (func(), error) {
	file, err := os.OpenFile(filepath.Join(s.dir, lockName), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, ioError("open backlog lock", err)
	}
	if err := lockFile(file); err != nil {
		_ = file.Close()
		return nil, ioError("lock backlog", err)
	}
	return func() { _ = unlockFile(file); _ = file.Close() }, nil
}

func checkTitle(title string) (string, error) {
	title = strings.TrimSpace(title)
	if title == "" || strings.ContainsAny(title, "\r\n") || !utf8.ValidString(title) || utf8.RuneCountInString(title) > maxTitleRunes {
		return "", invalidArguments("title must be one non-empty line of at most 200 characters")
	}
	return title, nil
}

func checkText(text string) error {
	if !utf8.ValidString(text) || len(text) > maxTextBytes || strings.TrimSpace(text) == "" {
		return invalidArguments("text must be non-blank UTF-8 of at most 64 KiB")
	}
	return nil
}

func invalidArguments(detail string) error {
	return &Error{Class: ClassInvalidArguments, Detail: detail}
}
func itemInvalid(detail string) error { return &Error{Class: ClassItemInvalid, Detail: detail} }
func notFound(id string) error        { return &Error{Class: ClassItemNotFound, Detail: id} }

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
	var backlogError *Error
	if errors.As(err, &backlogError) {
		return backlogError.Detail
	}
	return err.Error()
}
