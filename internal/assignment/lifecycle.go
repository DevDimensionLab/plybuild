package assignment

// The lifecycle of an Assignment is an append-only event list in
// <directory>/.lifecycle/ASSIGNMENT-<n>.json. State and revision are derived
// by replay; no transition writes the original Assignment file. Transitions run
// under the same <directory>/.lock as Add; reads take no lock. Done is
// terminal, and its Assignment file moves into archive/.

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// Lifecycle error classes shared with the CLI contract.
const (
	ClassConflict         = "assignment_conflict"
	ClassLifecycleInvalid = "assignment_lifecycle_invalid"
)

// State is derived from the lifecycle events; it is never stored.
type State string

const (
	StateAvailable State = "available"
	StateTaken     State = "taken"
	StateDone      State = "done"
)

// View selects the Assignments a list returns. ViewArchive is the done ones.
type View string

const (
	ViewAvailable View = "available"
	ViewTaken     View = "taken"
	ViewArchive   View = "archive"
	ViewAll       View = "all"
)

// Views are all View values, the default first.
var Views = []View{ViewAvailable, ViewTaken, ViewArchive, ViewAll}

// stateViews is the one view besides ViewAll that shows each state.
var stateViews = map[State]View{StateAvailable: ViewAvailable, StateTaken: ViewTaken, StateDone: ViewArchive}

// EventKind is the transition one Event records.
type EventKind string

const (
	EventTaken    EventKind = "taken"
	EventReleased EventKind = "released"
	EventRevoked  EventKind = "revoked"
	EventDone     EventKind = "done"
)

// Event is one recorded transition. Claim is set for taken, released and
// done; Reason only for revoked.
type Event struct {
	Seq    int       `json:"seq"`
	At     string    `json:"at"`
	Kind   EventKind `json:"kind"`
	Actor  string    `json:"actor"`
	Claim  string    `json:"claim,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// Holder is the open claim of a taken Assignment.
type Holder struct {
	Actor   string `json:"actor"`
	Claim   string `json:"claim"`
	TakenAt string `json:"taken_at"`
}

// DoneBy says who marked a done Assignment done, and when.
type DoneBy struct {
	Actor string `json:"actor"`
	At    string `json:"at"`
}

// StartedAgent is the agent Ply started for an Assignment: its name and
// Project in the register, its session and By, the name of the agent that
// started it, when that agent was registered.
type StartedAgent struct {
	Name    string `json:"name"`
	Project string `json:"project"`
	Actor   string `json:"actor"`
	By      string `json:"by,omitempty"`
}

func (a StartedAgent) valid() bool {
	return validLine(a.Name, maxActorRunes) && validLine(a.Project, maxActorRunes) && validLine(a.Actor, maxActorRunes) &&
		(a.By == "" || validLine(a.By, maxActorRunes))
}

// Lifecycle is the replayed record: Holder only when taken, Done only when
// done, StartedAgent only when Ply started an agent for the Assignment.
type Lifecycle struct {
	State        State         `json:"state"`
	Revision     int           `json:"revision"`
	Holder       *Holder       `json:"holder"`
	Done         *DoneBy       `json:"done"`
	ReadAt       *time.Time    `json:"read_at"`
	StartedAgent *StartedAgent `json:"started_agent,omitempty"`
	Events       []Event       `json:"events"`
}

// ViewItem is one Assignment in a view, without text or claim.
type ViewItem struct {
	Summary
	State     State      `json:"state"`
	Revision  int        `json:"revision"`
	UpdatedAt string     `json:"updated_at"`
	ReadAt    *time.Time `json:"read_at"`
	TakenAt   string     `json:"taken_at"`
	DoneAt    string     `json:"done_at"`
	Actor     string     `json:"actor,omitempty"`

	StartedAgent *StartedAgent `json:"started_agent,omitempty"`
}

// ViewResult holds one view and every file the list read and could not use;
// both lists are never nil. A lifecycle entry's Error is "<class>: <detail>",
// with class assignment_lifecycle_invalid or, for an unreadable record,
// assignment_io_error.
type ViewResult struct {
	View    View          `json:"view"`
	Items   []ViewItem    `json:"items"`
	Invalid []InvalidFile `json:"invalid"`
}

type record struct {
	Format  string            `json:"format"`
	ID      string            `json:"id"`
	Events  []json.RawMessage `json:"events"`
	Mark    *readMark         `json:"read_mark,omitempty"`
	Started *StartedAgent     `json:"started_agent,omitempty"`
}

// The current mark is independent of the claim and its event history.
type readMark struct {
	At   time.Time `json:"at"`
	Read bool      `json:"read"`
}

func (m *readMark) readAt() *time.Time {
	if m == nil || !m.Read {
		return nil
	}
	return &m.At
}

const (
	lifecycleDir    = ".lifecycle"
	lifecycleFormat = "ply-assignment-lifecycle/v1"
	maxEvents       = 64
	maxActorRunes   = 100
	maxReasonRunes  = 200
	uncertainSuffix = "; result unknown, run show"
)

var claimPattern = regexp.MustCompile(`^c_[0-9a-f]{32}$`)

// recordFields and eventFields are the exact keys of a record and of each
// event kind; nothing else, such as a Task or backlog reference, is accepted.
var (
	recordFields = map[string]bool{"format": true, "id": true, "events": true, "read_mark": true, "started_agent": true}
	eventFields  = map[EventKind]map[string]bool{
		EventTaken:    {"seq": true, "at": true, "kind": true, "actor": true, "claim": true},
		EventReleased: {"seq": true, "at": true, "kind": true, "actor": true, "claim": true},
		EventDone:     {"seq": true, "at": true, "kind": true, "actor": true, "claim": true},
		EventRevoked:  {"seq": true, "at": true, "kind": true, "actor": true, "reason": true},
	}
	anyEventField = map[string]bool{"seq": true, "at": true, "kind": true, "actor": true, "claim": true, "reason": true}
)

func newClaim() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "c_" + hex.EncodeToString(raw[:]), nil
}

// Lifecycle returns the replayed lifecycle of one valid Assignment. It takes
// no lock and creates nothing.
func (s Store) Lifecycle(id string) (Lifecycle, error) {
	if !idPattern.MatchString(id) {
		return Lifecycle{}, invalidArguments("invalid assignment id")
	}
	if _, err := s.read(id); err != nil {
		return Lifecycle{}, err
	}
	l, r, err := s.readLifecycle(id)
	if err == nil && s.removedAfterItWasRead(id, r) {
		return Lifecycle{}, &Error{Class: ClassNotFound, Detail: id}
	}
	return l, err
}

// Take gives the available Assignment one new claim for actor, if revision
// is still the current one.
func (s Store) Take(id string, revision int, actor string) (Lifecycle, error) {
	if err := checkTransition(s, id, revision); err != nil {
		return Lifecycle{}, err
	}
	if !validLine(actor, maxActorRunes) {
		return Lifecycle{}, invalidArguments("actor must be one line of 1 to 100 characters without control characters")
	}
	claim, err := s.claim()
	if err != nil {
		return Lifecycle{}, &Error{Class: ClassIOError, Detail: "generate claim"}
	}
	return s.transition(id, func(l Lifecycle) (*Event, error) {
		if err := requireAvailable(id, l, revision); err != nil {
			return nil, err
		}
		if l.Revision+2 > maxEvents {
			return nil, conflict("lifecycle event limit reached")
		}
		return &Event{Kind: EventTaken, Actor: actor, Claim: claim}, nil
	})
}

// Release gives a taken Assignment back unfinished. Repeating it right after
// it succeeded writes nothing.
func (s Store) Release(id, claim string) (Lifecycle, error) {
	return s.closeClaim(id, claim, EventReleased)
}

// Done marks a taken Assignment done, which puts it in the archive view.
// Repeating it writes nothing.
func (s Store) Done(id, claim string) (Lifecycle, error) {
	return s.closeClaim(id, claim, EventDone)
}

// DoneByHolder is Done for the session whose label holds the Assignment, the
// actor it gave to take, without the claim. Repeating it writes nothing.
func (s Store) DoneByHolder(id, actor string) (Lifecycle, error) {
	return s.DoneBySession(id, actor, func() (string, error) { return "", nil })
}

func (s Store) DoneBySession(id, actor string, registeredName func() (string, error)) (Lifecycle, error) {
	if err := checkTransition(s, id, 0); err != nil {
		return Lifecycle{}, err
	}
	if !validLine(actor, maxActorRunes) {
		return Lifecycle{}, invalidArguments("actor must be one line of 1 to 100 characters without control characters")
	}
	return s.updateAndArchive(id, func(_ Assignment, l Lifecycle, r record) (Lifecycle, bool, error) {
		if l.State == StateDone && l.Done.Actor == actor {
			return l, false, nil
		}
		if l.Holder != nil && l.Holder.Actor == actor {
			return s.appendEvents(l, r, Event{Kind: EventDone, Actor: actor, Claim: l.Holder.Claim})
		}
		if l.StartedAgent != nil && l.StartedAgent.By != "" {
			name, err := registeredName()
			if err != nil {
				return l, false, err
			}
			if name == l.StartedAgent.By {
				switch l.State {
				case StateDone:
					return l, false, nil
				case StateTaken:
					return s.appendEvents(l, r, Event{Kind: EventDone, Actor: l.Holder.Actor, Claim: l.Holder.Claim})
				case StateAvailable:
					claim, err := s.claim()
					if err != nil {
						return l, false, ioError("generate claim", err)
					}
					return s.appendEvents(l, r, Event{Kind: EventTaken, Actor: actor, Claim: claim}, Event{Kind: EventDone, Actor: actor, Claim: claim})
				}
			}
		}
		if l.State == StateDone {
			return l, false, conflict(id + " is done")
		}
		return l, false, conflict("this session does not hold " + id)
	})
}

// Revoke makes a taken Assignment available again without its claim, if
// revision is still the current one. It is the recovery for a lost holder.
func (s Store) Revoke(id string, revision int, actor, reason string) (Lifecycle, error) {
	if err := checkTransition(s, id, revision); err != nil {
		return Lifecycle{}, err
	}
	if !validLine(actor, maxActorRunes) {
		return Lifecycle{}, invalidArguments("actor must be one line of 1 to 100 characters without control characters")
	}
	if !validLine(reason, maxReasonRunes) {
		return Lifecycle{}, invalidArguments("reason must be one line of 1 to 200 characters without control characters")
	}
	return s.transition(id, func(l Lifecycle) (*Event, error) {
		switch {
		case l.State == StateDone:
			return nil, conflict(id + " is done")
		case l.State != StateTaken:
			return nil, conflict(id + " is not taken")
		case l.Revision != revision:
			return nil, staleRevision(revision, l.Revision)
		}
		return &Event{Kind: EventRevoked, Actor: actor, Reason: reason}, nil
	})
}

func (s Store) closeClaim(id, claim string, kind EventKind) (Lifecycle, error) {
	if err := checkTransition(s, id, 0); err != nil {
		return Lifecycle{}, err
	}
	if !claimPattern.MatchString(claim) {
		return Lifecycle{}, invalidArguments("claim must be c_ followed by 32 lowercase hex digits")
	}
	return s.transition(id, func(l Lifecycle) (*Event, error) {
		if n := len(l.Events); n > 0 && l.Events[n-1].Kind == kind && l.Events[n-1].Claim == claim {
			return nil, nil
		}
		switch {
		case l.State == StateDone:
			return nil, conflict(id + " is done")
		case l.State != StateTaken || l.Holder.Claim != claim:
			return nil, conflict("claim does not hold " + id)
		}
		return &Event{Kind: kind, Actor: l.Holder.Actor, Claim: claim}, nil
	})
}

func checkTransition(s Store, id string, revision int) error {
	switch {
	case !filepath.IsAbs(s.dir):
		return invalidArguments("assignment directory must be absolute")
	case !idPattern.MatchString(id):
		return invalidArguments("invalid assignment id")
	case revision < 0:
		return invalidArguments("revision must be a non-negative integer")
	}
	return nil
}

func requireAvailable(id string, l Lifecycle, revision int) error {
	switch {
	case l.State != StateAvailable:
		return conflict(id + " is " + string(l.State))
	case l.Revision != revision:
		return staleRevision(revision, l.Revision)
	}
	return nil
}

// transition runs one critical section under the Assignment lock: read and
// validate, let decide pick the event (nil for an idempotent repeat), append
// it and replace the record atomically.
func (s Store) transition(id string, decide func(Lifecycle) (*Event, error)) (Lifecycle, error) {
	return s.updateAndArchive(id, func(_ Assignment, l Lifecycle, r record) (Lifecycle, bool, error) {
		return s.recordTransition(l, r, decide)
	})
}

func (s Store) updateAndArchive(id string, update func(Assignment, Lifecycle, record) (Lifecycle, bool, error)) (Lifecycle, error) {
	return s.updateLifecycle(id, func(a Assignment, l Lifecycle, r record) (Lifecycle, bool, error) {
		after, wrote, err := update(a, l, r)
		if err == nil && after.State == StateDone {
			if err := s.archiveCompleted(id); err != nil {
				return Lifecycle{}, wrote, &Error{Class: ClassIOError, Detail: detail(err) + uncertainSuffix}
			}
		}
		return after, wrote, err
	})
}

func (s Store) recordTransition(l Lifecycle, r record, decide func(Lifecycle) (*Event, error)) (Lifecycle, bool, error) {
	next, err := decide(l)
	if err != nil || next == nil {
		return l, false, err
	}
	return s.appendEvents(l, r, *next)
}

func (s Store) appendEvents(l Lifecycle, r record, events ...Event) (Lifecycle, bool, error) {
	if l.Revision+len(events) > maxEvents {
		return l, false, conflict("lifecycle event limit reached")
	}
	at := s.now().UTC().Format(timeLayout)
	if l.Revision > 0 {
		at = max(at, l.Events[l.Revision-1].At)
	}
	for i := range events {
		events[i].Seq = l.Revision + i + 1
		events[i].At = at
		raw, err := json.Marshal(events[i])
		if err != nil {
			return l, false, ioError("encode lifecycle "+r.ID, err)
		}
		r.Events = append(r.Events, raw)
	}
	after, err := replay(append(slices.Clone(l.Events), events...))
	if err != nil {
		return l, false, ioError("new lifecycle event does not replay", err)
	}
	after.ReadAt, after.StartedAgent = l.ReadAt, l.StartedAgent
	return after, true, s.writeLifecycle(r)
}

const AgentCloseActor = "ply:agent-close"

func (s Store) RetireMessages(nextState func(ViewItem) State, apply bool) (count int, err error) {
	if _, err := os.Lstat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, lockName), s.lock)
	if err != nil {
		return 0, ioError("lock assignments", err)
	}
	defer func() {
		if releaseErr := lock.Release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	active, err := s.listView(activeAssignments, Filter{})
	if err != nil {
		return 0, err
	}
	if len(active.Invalid) > 0 {
		return 0, invalid(active.Invalid[0].File + ": " + active.Invalid[0].Error)
	}
	for _, item := range active.Items {
		if item.To == "" {
			continue
		}
		target := item.State
		if item.State == StateDone {
			if item.Actor != AgentCloseActor {
				continue
			}
		} else {
			target = nextState(item)
			if target == item.State {
				continue
			}
		}
		if apply && item.State != StateDone {
			l, r, err := s.readLifecycle(item.ID)
			if err != nil {
				return count, err
			}
			var events []Event
			if l.Holder != nil {
				events = append(events, Event{Kind: EventRevoked, Actor: AgentCloseActor, Reason: "recipient closed"})
			}
			if target == StateDone {
				claim, err := s.claim()
				if err != nil {
					return count, ioError("generate claim", err)
				}
				events = append(events, Event{Kind: EventTaken, Actor: AgentCloseActor, Claim: claim}, Event{Kind: EventDone, Actor: AgentCloseActor, Claim: claim})
			}
			if _, _, err := s.appendEvents(l, r, events...); err != nil {
				return count, err
			}
		}
		if target == StateDone {
			if apply {
				if err := s.archiveCompleted(item.ID); err != nil {
					return count, err
				}
			}
			count++
		}
	}
	return count, nil
}

// MarkRead sets the read marker for a message to the specified recipient.
// It leaves the lifecycle revision unchanged.
func (s Store) MarkRead(id, recipient string, read bool) (Lifecycle, error) {
	if err := checkTransition(s, id, 0); err != nil {
		return Lifecycle{}, err
	}
	return s.updateLifecycle(id, func(a Assignment, l Lifecycle, r record) (Lifecycle, bool, error) {
		if a.To == "" || a.To != recipient {
			return Lifecycle{}, false, invalidArguments("mark requires a message to " + recipient)
		}
		if read == (l.ReadAt != nil) {
			return l, false, nil
		}
		at := s.now().UTC()
		updated := lifecycleUpdatedAt(a.CreatedAt, l, r.Mark)
		if !at.After(updated) {
			// A strict --since cursor must see the change even if the clock stalls.
			at = updated.Add(time.Nanosecond)
		}
		r.Mark = &readMark{At: at, Read: read}
		l.ReadAt = r.Mark.readAt()
		return l, true, s.writeLifecycle(r)
	})
}

// SetStartedAgent records started as the agent Ply started for the
// Assignment, in any state, under the Assignment lock. A later start replaces
// an earlier one; repeating the same one writes nothing. It leaves the
// revision and updated_at unchanged.
func (s Store) SetStartedAgent(id string, started StartedAgent) (Lifecycle, error) {
	if err := checkTransition(s, id, 0); err != nil {
		return Lifecycle{}, err
	}
	if !started.valid() {
		return Lifecycle{}, invalidArguments("started agent needs a name, Project and actor, and an optional by, each one line of 1 to 100 characters without control characters")
	}
	return s.updateLifecycle(id, func(_ Assignment, l Lifecycle, r record) (Lifecycle, bool, error) {
		if r.Started != nil && *r.Started == started {
			return l, false, nil
		}
		r.Started = &started
		l.StartedAgent = r.Started
		return l, true, s.writeLifecycle(r)
	})
}

func lifecycleUpdatedAt(createdAt string, l Lifecycle, mark *readMark) time.Time {
	latest := createdAt
	if n := len(l.Events); n > 0 {
		latest = max(latest, l.Events[n-1].At)
	}
	at, _ := time.Parse(timeLayout, latest) // validated timestamp
	if mark != nil && mark.At.After(at) {
		return mark.At
	}
	return at
}

func (s Store) updateLifecycle(id string, update func(Assignment, Lifecycle, record) (Lifecycle, bool, error)) (Lifecycle, error) {
	if _, err := os.Lstat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Lifecycle{}, &Error{Class: ClassNotFound, Detail: id}
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, lockName), s.lock)
	if err != nil {
		return Lifecycle{}, &Error{Class: ClassIOError, Detail: "lock assignments"}
	}
	l, wrote, err := s.updateLifecycleLocked(id, update)
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		if wrote {
			return Lifecycle{}, &Error{Class: ClassIOError, Detail: "release assignments lock after writing lifecycle " + id + uncertainSuffix}
		}
		return Lifecycle{}, ioError("release assignments lock", releaseErr)
	}
	return l, err
}

func (s Store) updateLifecycleLocked(id string, update func(Assignment, Lifecycle, record) (Lifecycle, bool, error)) (Lifecycle, bool, error) {
	a, err := s.read(id)
	if err != nil {
		return Lifecycle{}, false, err
	}
	l, r, err := s.readLifecycle(id)
	if err != nil {
		return Lifecycle{}, false, err
	}
	l, wrote, err := update(a, l, r)
	if err != nil {
		return Lifecycle{}, false, err
	}
	return l, wrote, nil
}

func (s Store) writeLifecycle(r record) error {
	id := r.ID
	contents, err := encodeRecord(r)
	if err != nil {
		return ioError("encode lifecycle "+id, err)
	}
	if err := s.ensureLifecycleDir(); err != nil {
		return err
	}
	if err := s.replaceData(s.recordPath(id), contents); err != nil {
		var replaceError *atomicfile.Error
		if errors.As(err, &replaceError) && (replaceError.Replaced || replaceError.Op == "replace") {
			uncertain := ioError("write lifecycle "+id, err).(*Error)
			uncertain.Detail += uncertainSuffix
			return uncertain
		}
		return ioError("write lifecycle "+id, err)
	}
	return nil
}

func encodeRecord(r record) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(r); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func (s Store) ensureLifecycleDir() error {
	path := filepath.Join(s.dir, lifecycleDir)
	if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return ioError("create lifecycle directory", err)
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		return lifecycleInvalid("not a directory")
	}
	// The record's rename is synced by atomicfile; the directory entry of
	// .lifecycle itself is synced here, on every transition, so a failed
	// earlier sync is retried.
	if err := s.syncDir(s.dir); err != nil {
		return ioError("sync assignments directory", err)
	}
	return nil
}

// syncDirectory makes a directory's entries durable, as atomicfile does after
// a replace; like atomicfile it is a no-op on Windows.
func syncDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	if err := directory.Sync(); err != nil {
		_ = directory.Close()
		return err
	}
	return directory.Close()
}

func (s Store) recordPath(id string) string {
	return filepath.Join(s.dir, lifecycleDir, id+fileSuffix)
}

// readLifecycle reads and replays one record; absent is available at
// revision 0. It also returns the underlying record.
func (s Store) readLifecycle(id string) (Lifecycle, record, error) {
	empty := Lifecycle{State: StateAvailable, Events: []Event{}}
	newRecord := record{Format: lifecycleFormat, ID: id, Events: []json.RawMessage{}}
	info, err := os.Lstat(filepath.Join(s.dir, lifecycleDir))
	if errors.Is(err, fs.ErrNotExist) {
		return empty, newRecord, nil
	}
	if err != nil {
		return Lifecycle{}, record{}, ioError("inspect lifecycle directory", err)
	}
	if !info.IsDir() {
		return Lifecycle{}, record{}, lifecycleInvalid("not a directory")
	}
	contents, err := s.readLimited(s.recordPath(id), "lifecycle "+id, lifecycleInvalid)
	if errors.Is(err, fs.ErrNotExist) {
		return empty, newRecord, nil
	}
	if err != nil {
		return Lifecycle{}, record{}, err
	}
	return decodeRecord(id, contents)
}

const readsOfAFileReplacedWhileOpened = 3

// readLimited reads a regular file of at most 1 MiB without following a
// symlink; fs.ErrNotExist is returned as is.
func (s Store) readLimited(path, name string, invalid func(string) error) ([]byte, error) {
	for range readsOfAFileReplacedWhileOpened {
		contents, replaced, err := s.readInspected(path, name, invalid)
		if !replaced {
			return contents, err
		}
	}
	return nil, invalid("not a regular file")
}

func (s Store) readInspected(path, name string, invalid func(string) error) (contents []byte, replaced bool, err error) {
	info, err := s.lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, fs.ErrNotExist
	}
	if err != nil {
		return nil, false, ioError("inspect "+name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, false, invalid("not a regular file")
	}
	if info.Size() > maxFileBytes {
		return nil, false, invalid("file too large")
	}
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, fs.ErrNotExist
	}
	if err != nil {
		return nil, false, ioError("read "+name, err)
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, false, invalid("not a regular file")
	}
	if !os.SameFile(info, opened) {
		return nil, true, nil
	}
	contents, err = io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, false, ioError("read "+name, err)
	}
	if len(contents) > maxFileBytes {
		return nil, false, invalid("file too large")
	}
	return contents, false, nil
}

func decodeRecord(id string, contents []byte) (Lifecycle, record, error) {
	var r record
	if err := decodeStrict(contents, recordFields, &r); err != nil {
		return Lifecycle{}, record{}, err
	}
	switch {
	case r.Format != lifecycleFormat:
		return Lifecycle{}, record{}, lifecycleInvalid("invalid format")
	case r.ID != id:
		return Lifecycle{}, record{}, lifecycleInvalid("id does not match file name")
	case r.Events == nil || (len(r.Events) == 0 && r.Mark == nil && r.Started == nil) || len(r.Events) > maxEvents:
		return Lifecycle{}, record{}, lifecycleInvalid("invalid events")
	case r.Mark != nil && r.Mark.At.IsZero():
		return Lifecycle{}, record{}, lifecycleInvalid("invalid read mark")
	case r.Started != nil && !r.Started.valid():
		return Lifecycle{}, record{}, lifecycleInvalid("invalid started agent")
	}
	events := make([]Event, 0, len(r.Events))
	for _, raw := range r.Events {
		var e Event
		if err := decodeStrict(raw, anyEventField, &e); err != nil {
			return Lifecycle{}, record{}, err
		}
		if !validEvent(raw, e) {
			return Lifecycle{}, record{}, lifecycleInvalid("invalid event")
		}
		events = append(events, e)
	}
	l, err := replay(events)
	l.ReadAt, l.StartedAgent = r.Mark.readAt(), r.Started
	return l, r, err
}

// decodeStrict decodes one JSON object with exactly known, non-duplicate keys
// and nothing after it.
func decodeStrict(contents []byte, allowed map[string]bool, into any) error {
	keys := json.NewDecoder(bytes.NewReader(contents))
	if token, err := keys.Token(); err != nil || token != json.Delim('{') {
		return lifecycleInvalid("invalid JSON")
	}
	seen := map[string]bool{}
	for keys.More() {
		token, err := keys.Token()
		if err != nil {
			return lifecycleInvalid("invalid JSON")
		}
		key := token.(string)
		switch {
		case !allowed[key]:
			return lifecycleInvalid("unknown field")
		case seen[key]:
			return lifecycleInvalid("duplicate field")
		}
		seen[key] = true
		var value json.RawMessage
		if err := keys.Decode(&value); err != nil {
			return lifecycleInvalid("invalid JSON")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return lifecycleInvalid("invalid JSON")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return lifecycleInvalid("data after JSON value")
	}
	return nil
}

// validEvent checks one event's own keys and values; replay checks the order.
func validEvent(raw json.RawMessage, e Event) bool {
	fields, known := eventFields[e.Kind]
	if !known {
		return false
	}
	var present map[string]json.RawMessage
	if json.Unmarshal(raw, &present) != nil || len(present) != len(fields) {
		return false
	}
	for key := range present {
		if !fields[key] {
			return false
		}
	}
	if !validCreatedAt(e.At) || !validLine(e.Actor, maxActorRunes) {
		return false
	}
	if e.Kind == EventRevoked {
		return validLine(e.Reason, maxReasonRunes)
	}
	return claimPattern.MatchString(e.Claim)
}

// replay derives the lifecycle and rejects any history the transitions
// cannot have written.
func replay(events []Event) (Lifecycle, error) {
	l := Lifecycle{State: StateAvailable, Events: events}
	claims := map[string]bool{}
	for i, e := range events {
		valid := e.Seq == i+1 && (i == 0 || events[i-1].At <= e.At)
		switch e.Kind {
		case EventTaken:
			valid = valid && l.State == StateAvailable && !claims[e.Claim]
			claims[e.Claim] = true
			l.State, l.Holder = StateTaken, &Holder{Actor: e.Actor, Claim: e.Claim, TakenAt: e.At}
		case EventReleased, EventDone:
			valid = valid && l.State == StateTaken && l.Holder.Claim == e.Claim && l.Holder.Actor == e.Actor
			l.State, l.Holder = StateAvailable, nil
			if e.Kind == EventDone {
				l.State, l.Done = StateDone, &DoneBy{Actor: e.Actor, At: e.At}
			}
		case EventRevoked:
			valid = valid && l.State == StateTaken
			l.State, l.Holder = StateAvailable, nil
		}
		if !valid {
			return Lifecycle{}, lifecycleInvalid("invalid replay")
		}
	}
	l.Revision = len(events)
	return l, nil
}

type Filter struct {
	View                View
	To, From            string
	Recipients, Senders []string
	SelectedViews       []View
	Refs                []string
}

// keeps tells whether the filter keeps the Assignment s with started, its
// started agent or nil. From matches the sender of a message or the agent
// that started the started agent.
func (f Filter) keeps(s Summary, started *StartedAgent) bool {
	if !f.keepsBeforeLifecycle(s) {
		return false
	}
	if len(f.Senders) != 0 {
		return slices.Contains(f.Senders, s.From) || started != nil && slices.Contains(f.Senders, started.By)
	}
	return f.From == "" || s.From == f.From || started != nil && started.By == f.From
}

// keepsBeforeLifecycle is keeps for what the Assignment file alone settles.
func (f Filter) keepsBeforeLifecycle(s Summary) bool {
	return (f.To == "" || s.To == f.To) &&
		(len(f.Recipients) == 0 || slices.Contains(f.Recipients, s.To)) && s.hasRefs(f.Refs)
}

func (f Filter) shows(state State) bool {
	if len(f.SelectedViews) != 0 {
		return slices.Contains(f.SelectedViews, ViewAll) || slices.Contains(f.SelectedViews, stateViews[state])
	}
	return f.View == ViewAll || stateViews[state] == f.View
}

type listingScope int

const (
	openAssignments listingScope = iota
	activeAssignments
	allAssignments
)

func (s Store) ListOpen(filter Filter) (ViewResult, error) {
	return s.listView(openAssignments, filter)
}

func (s Store) ListAll(filter Filter) (ViewResult, error) {
	return s.listView(allAssignments, filter)
}

func (s Store) listView(scope listingScope, filter Filter) (ViewResult, error) {
	filter.View = cmp.Or(filter.View, ViewAll)
	if !slices.Contains(Views, filter.View) {
		return ViewResult{}, invalidArguments("view must be available, taken, archive or all")
	}
	filter.Refs = trimAll(filter.Refs)
	if slices.ContainsFunc(filter.Refs, func(ref string) bool { return !validLine(ref, maxRefRunes) }) {
		return ViewResult{}, invalidArguments(refsRule)
	}
	result := ViewResult{View: filter.View, Items: []ViewItem{}, Invalid: []InvalidFile{}}
	ids, err := s.storedIDs(scope == allAssignments, result.report)
	if err != nil {
		return ViewResult{}, err
	}
	recordsReadable, err := s.inspectLifecycleDirectory(scope == allAssignments, result.report)
	if err != nil {
		return ViewResult{}, err
	}
	for _, id := range ids {
		if !recordsReadable {
			continue
		}
		if item, shown := s.viewItem(id, scope, filter, result.report); shown {
			result.Items = append(result.Items, item)
		}
	}
	slices.SortFunc(result.Invalid, func(a, b InvalidFile) int { return strings.Compare(a.File, b.File) })
	return result, nil
}

func (r *ViewResult) report(file, problem string) {
	r.Invalid = append(r.Invalid, InvalidFile{File: file, Error: problem})
}

func (s Store) storedIDs(includeArchive bool, report func(file, problem string)) ([]string, error) {
	var ids []string
	read := func(dir, relativeDir string) error {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return ioError("read assignments directory", err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, fileSuffix) {
				continue
			}
			if !filePattern.MatchString(name) {
				report(path.Join(relativeDir, name), "invalid file name")
				continue
			}
			ids = append(ids, strings.TrimSuffix(name, fileSuffix))
		}
		return nil
	}
	if err := read(s.dir, ""); err != nil {
		return nil, err
	}
	if includeArchive {
		dir, err := s.archiveDirectory()
		if err != nil {
			return nil, err
		}
		if dir != "" {
			if err := read(dir, archiveDir); err != nil {
				return nil, err
			}
		}
	}
	slices.SortFunc(ids, func(a, b string) int { return cmp.Compare(idNumber(a), idNumber(b)) })
	return slices.Compact(ids), nil
}

func (s Store) inspectLifecycleDirectory(inspectEntries bool, report func(file, problem string)) (recordsReadable bool, err error) {
	path := filepath.Join(s.dir, lifecycleDir)
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return true, nil
	case err != nil:
		return false, ioError("inspect lifecycle directory", err)
	case !info.IsDir():
		report(lifecycleDir, lifecycleInvalid("not a directory").Error())
		return false, nil
	}
	if !inspectEntries {
		return true, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, ioError("read lifecycle directory", err)
	}
	// A directory that can be listed but not searched would make every
	// record look unreadable; that is one directory failure, not many.
	if _, err := os.Lstat(path + string(filepath.Separator) + "."); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, ioError("search lifecycle directory", err)
	}
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasPrefix(name, ".") && !filePattern.MatchString(name) {
			report(lifecycleDir+"/"+name, lifecycleInvalid("unexpected entry").Error())
		}
	}
	return true, nil
}

func (s Store) viewItem(id string, scope listingScope, filter Filter, report func(file, problem string)) (ViewItem, bool) {
	var (
		a      Assignment
		l      Lifecycle
		r      record
		stored bool
	)
	if scope != allAssignments {
		if l, r, stored = s.listedLifecycle(id, report); !stored || (scope == openAssignments && l.State == StateDone) {
			return ViewItem{}, false
		}
		if a, stored = s.listedAssignment(id, true, report); !stored {
			return ViewItem{}, false
		}
	} else {
		if a, stored = s.listedAssignment(id, false, report); !stored || !filter.keepsBeforeLifecycle(a.summary()) {
			return ViewItem{}, false
		}
		if l, r, stored = s.listedLifecycle(id, report); !stored || s.removedAfterItWasRead(id, r) {
			return ViewItem{}, false
		}
	}
	summary := a.summary()
	if !filter.keeps(summary, l.StartedAgent) || !filter.shows(l.State) {
		return ViewItem{}, false
	}
	item := ViewItem{Summary: summary, State: l.State, Revision: l.Revision, ReadAt: l.ReadAt, StartedAgent: l.StartedAgent,
		UpdatedAt: lifecycleUpdatedAt(summary.CreatedAt, l, r.Mark).Format(time.RFC3339Nano)}
	for _, event := range l.Events {
		if event.Kind == EventTaken {
			item.TakenAt = event.At
		}
	}
	switch {
	case l.Holder != nil:
		item.Actor = l.Holder.Actor
	case l.Done != nil:
		item.DoneAt, item.Actor = l.Done.At, l.Done.Actor
	}
	return item, true
}

func (s Store) listedAssignment(id string, activeOnly bool, report func(file, problem string)) (Assignment, bool) {
	a, relativeDir, err := s.readLocated(id, activeOnly)
	if isNotFound(err) {
		return Assignment{}, false
	}
	if err != nil {
		report(path.Join(relativeDir, id+fileSuffix), detail(err))
		return Assignment{}, false
	}
	return a, true
}

func (s Store) listedLifecycle(id string, report func(file, problem string)) (Lifecycle, record, bool) {
	l, r, err := s.readLifecycle(id)
	if err != nil {
		report(lifecycleDir+"/"+id+fileSuffix, err.Error())
		return Lifecycle{}, record{}, false
	}
	return l, r, true
}

func (s Store) removedAfterItWasRead(id string, r record) bool {
	return len(r.Events) == 0 && r.Mark == nil && r.Started == nil && !s.Stored(id)
}

func isNotFound(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Class == ClassNotFound
}

// HeldBy returns the IDs of the Assignments actor holds, by ascending
// number, as the taken view gives them. It reads each lifecycle record once
// and the Assignment file only of the records actor holds; a record or file
// that cannot be read leaves its Assignment out, as in a list.
func (s Store) HeldBy(actor string) ([]string, error) {
	active, err := s.storedIDs(false, func(string, string) {})
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, id := range active {
		l, _, err := s.readLifecycle(id)
		if err != nil || l.Holder == nil || l.Holder.Actor != actor {
			continue
		}
		if _, err := s.readFrom(s.dir, id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// validLine is non-blank, trimmed UTF-8 of at most maxRunes characters
// without control characters.
func validLine(value string, maxRunes int) bool {
	return value != "" && value == strings.TrimSpace(value) && utf8.ValidString(value) &&
		utf8.RuneCountInString(value) <= maxRunes && strings.IndexFunc(value, unicode.IsControl) < 0
}

func conflict(detail string) error { return &Error{Class: ClassConflict, Detail: detail} }

func staleRevision(given, current int) error {
	return conflict(fmt.Sprintf("stale revision %d, current %d", given, current))
}

func lifecycleInvalid(detail string) error {
	return &Error{Class: ClassLifecycleInvalid, Detail: detail}
}
