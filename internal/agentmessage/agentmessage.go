// Package agentmessage delivers a message, an Assignment with a recipient, to
// the recipient's terminal through Herdr: one line that names the Assignment.
// A delivery is one attempt under a lock per recipient name. DeliverPending
// tries the messages again that were not delivered for a reason that passes.
// Every attempt is logged in <assignments>/.delivery/ASSIGNMENT-<n>.json, a
// list that only grows. The Assignment and its lifecycle are never written.
package agentmessage

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentinput"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/storechange"
)

// Error classes of the recipient lookup and the delivery log.
const (
	ClassRecipientUnknown = "recipient_unknown"
	ClassRecipientProject = "recipient_project_invalid"
	ClassDeliveryInvalid  = "assignment_delivery_invalid"
)

// Outcomes of an attempt. Delivered means Herdr accepted the line and Ply saw
// a sign of it; that the recipient has read it shows only as a take.
const (
	OutcomeStoredForOwner = "stored_for_owner"
	OutcomeDelivered      = "delivered"
	OutcomeNotDelivered   = "not_delivered"
	OutcomeUnknown        = "unknown"
	// OutcomeStoredForPly is a message to a sender of Ply's own, such as a
	// reply to it: it is stored and never delivered.
	OutcomeStoredForPly = "stored_for_ply"
)

// Reasons of an attempt that is not delivered. Nothing was sent for the
// first group; after the second the line may have been sent. input_unreadable
// also follows unknown, when the field could not be read after sending.
const (
	ReasonDeliveryInProgress      = "delivery_in_progress"
	ReasonHerdrUnavailable        = "herdr_unavailable"
	ReasonRecipientNotRunning     = "recipient_not_running"
	ReasonRecipientAmbiguous      = "recipient_ambiguous"
	ReasonRecipientProjectChanged = "recipient_project_changed"
	ReasonRecipientBlocked        = "recipient_blocked"
	ReasonRecipientStateUnknown   = "recipient_state_unknown"
	ReasonRecipientWorking        = "recipient_working"
	ReasonInputHasText            = "input_has_text"
	ReasonInputUnreadable         = "input_unreadable"

	ReasonSending                 = "sending"
	ReasonWorkingNotObserved      = "working_not_observed"
	ReasonPromptFailed            = "prompt_failed"
	ReasonNotInQueue              = "not_in_queue"
	ReasonAlreadyOnScreen         = "already_on_screen"
	ReasonInputMessageNotObserved = "input_message_not_observed"
	ReasonTabFailed               = "tab_failed"
	// The line still stood in the field after Herdr saw the agent working.
	ReasonInputStillHasMessage = "input_still_has_message"

	// Nothing was sent: no live session has the name, but Herdr has an
	// agent pane or tab with that name.
	ReasonSessionNotBound = "session_not_bound"
	// Nothing was sent: no definition or live session, pane or tab matches
	// the recipient. Gone means there is still a register post, and that its
	// session cannot be started again (see Delivery.Resume).
	ReasonRecipientGone          = "recipient_gone"
	ReasonRecipientNotRegistered = "recipient_not_registered"
)

// Herdr is what a delivery reads from and sends through Herdr;
// agentwork.HerdrRuntime is the real one.
type Herdr interface {
	List() ([]agentwork.Observation, error)
	Get(agentwork.Identity) (agentwork.Observation, error)
	PaneText(pane string, lines int, ansi bool) (string, error)
	Prompt(agentwork.Identity, string) error
	PromptUntilWorking(agentwork.Identity, string) error
	SendText(pane, text string) error
	SendKey(pane, key string) error
}

// Attempt is one logged delivery attempt: when its outcome was written, the
// recipient's session and pane and the Herdr state as far as they were found,
// and how it ended.
// Readers must accept outcomes and reasons they do not know.
type Attempt struct {
	At              string  `json:"at"`
	Session         string  `json:"session,omitempty"`
	Pane            string  `json:"pane,omitempty"`
	State           string  `json:"state,omitempty"`
	Outcome         string  `json:"outcome"`
	Reason          string  `json:"reason,omitempty"`
	InputScreenANSI *string `json:"input_screen_ansi,omitempty"`
	// Error is why the start of a closed recipient's session failed.
	Error string `json:"error,omitempty"`
	// Repeat marks the automatic attempt after an unknown one.
	Repeat bool `json:"repeat,omitempty"`
}

// Result is the attempt Deliver made, or the last logged one when it made
// none because the message is not available or is already delivered. Retry
// says that DeliverPending tries the message again.
type Result struct {
	Attempt
	Attempted bool             `json:"attempted"`
	State     assignment.State `json:"state"`
	Retry     bool             `json:"retry"`
}

// Delivery delivers the messages of one assignments directory. Records are
// the posts of the agent register, read by the caller. With Register every
// attempt reads the posts again right before it looks for the recipient, and
// a register that cannot be read fails that message.
type Delivery struct {
	Dir     string
	Project string
	Records []agentregister.Record
	// session is the session the message is bound to (SessionRef), or "".
	session  string
	Register func() ([]agentregister.Record, error)
	// Defined checks whether the recipient has an agent definition in this
	// Project. Without a check, the ability to restart it is unknown.
	Defined func(name string) (bool, error)
	// Resume is how a recipient Ply closed when it was done gets a new
	// message: closed is its post, the newest one with the name, and carries
	// ResumeWorkspace. Resume uses the mark of the post, so
	// a session starts at most once, and starts the session in a new tab with
	// line, the line of the message id, as its prompt. Its error is
	// ErrNothingSent when the tab did not get the line; after any other error
	// the session may have got it. Without Resume no session is started.
	Resume    func(closed agentregister.Record, id, line string) (Resumed, error)
	OnStopped func(assignment.Assignment, Attempt) error
	Herdr     Herdr
	Now       func() time.Time
	Sleep     func(time.Duration)
}

// ResumeWorking is the state Herdr shows a started session in once it works
// on the line; a start of Resume waits for it within its budget.
const ResumeWorking = "working"

// Resumed is the session a start of Resume started and the pane of its new
// tab, with the state Herdr showed last. Session is "" when Herdr did not show
// the session; Pane is set as far as the tab was created, also on an error.
type Resumed struct{ Session, Pane, State string }

// ErrNothingSent is the error of a start of Resume that failed before the
// tab got the line.
var ErrNothingSent = errors.New("the tab did not get the line")

const (
	deliveryDir = assignment.DeliveryDirectory
	timeLayout  = "2006-01-02T15:04:05Z"
	// fieldLines is how much of the pane the field is read from: the prompt
	// box, what stands below it and a dialog in its place.
	fieldLines = 30
	// fieldSettle bounds how long the field is read again, every fieldPoll,
	// for the sent line to appear in it or leave it.
	fieldSettle = 2 * time.Second
	// queueSettle bounds how long a working agent is read for the line to
	// stand queued or submitted: Codex after Tab, Claude after Prompt.
	// Codex 0.177 drew a submitted line 2–3 s after Tab (ASSIGNMENT-6343
	// and -6349, 24.12.2026).
	queueSettle = 10 * time.Second
	fieldPoll   = 250 * time.Millisecond
)

// logFile is the envelope of a delivery log. Attempts must be there: a file
// without the list is not a log, and never an empty history. LastCheckedAt is
// when DeliverPending last ended like the last attempt without logging it.
type logFile struct {
	Attempts      *[]Attempt `json:"attempts"`
	LastCheckedAt string     `json:"last_checked_at,omitempty"`
}

// sessionRefPrefix marks the session a message is for (SessionRef).
const sessionRefPrefix = "to-session:"

// SessionRef is the ref that binds a message to the session actor
// (<provider>:<session>): every delivery attempt reaches only that session,
// never another one registered with the recipient's name.
func SessionRef(actor string) string { return sessionRefPrefix + actor }

// BoundSession is the session a message is bound to by SessionRef, or "".
func BoundSession(refs []string) string {
	for _, ref := range refs {
		if actor, ok := strings.CutPrefix(ref, sessionRefPrefix); ok {
			return actor
		}
	}
	return ""
}

// CompactionPreparationRef marks a loop job's request to prepare for
// compaction; marking it done is the agent's answer that it is prepared.
const CompactionPreparationRef = "ply:PLAN-358/evening-compaction"

// plySenders are the prefixes of the senders of Ply's own messages: a ply
// loop job (loop:<job>) and a Ply command (ply:<command>). No agent name has
// a colon.
var plySenders = []string{"loop:", "ply:"}

// PlySender reports whether name is a sender of Ply's own, which no agent
// is: a message to it is stored and not delivered.
func PlySender(name string) bool {
	return slices.ContainsFunc(plySenders, func(prefix string) bool { return strings.HasPrefix(name, prefix) })
}

// Recipient returns the Project a message to name is stored in and the repo
// it concerns, from the register posts with that name: they must share one
// Project, and repo is "" unless they also share one repo.
func Recipient(records []agentregister.Record, name string) (project, repo string, err error) {
	found, repos := false, map[string]bool{}
	for _, r := range records {
		if r.Name != name {
			continue
		}
		if found && r.Project != project {
			return "", "", &assignment.Error{Class: ClassRecipientProject, Detail: "the agents registered as " + name + " are in several Projects"}
		}
		found, project = true, r.Project
		repos[r.Repo] = true
		repo = r.Repo
	}
	switch {
	case !found:
		return "", "", &assignment.Error{Class: ClassRecipientUnknown, Detail: "no agent is registered as " + name}
	case project == "":
		return "", "", &assignment.Error{Class: ClassRecipientProject, Detail: name + " is registered without a Project; it must run ply agent hello with --project"}
	case len(repos) != 1:
		repo = ""
	}
	return project, repo, nil
}

// Defined is a Project an agent is defined in and the repo of its definition.
type Defined struct{ Project, Repo string }

// DefinedRecipient returns the Project a message to name is stored in and the
// repo it concerns when no register post has the name, from the Projects name
// is defined in: it must be defined in exactly one.
func DefinedRecipient(defined []Defined, name string) (project, repo string, err error) {
	switch len(defined) {
	case 0:
		return "", "", &assignment.Error{Class: ClassRecipientUnknown, Detail: "no agent is registered as " + name}
	case 1:
		return defined[0].Project, defined[0].Repo, nil
	}
	projects := make([]string, len(defined))
	for i, d := range defined {
		projects[i] = d.Project
	}
	return "", "", &assignment.Error{Class: ClassRecipientProject, Detail: name + " is registered nowhere and defined in several Projects: " + strings.Join(projects, ", ")}
}

// Log returns the attempts logged for one Assignment, oldest first; none when
// nothing is logged. A file that is not a log (no attempts list, or an attempt
// without time or outcome) fails this Assignment only; outcomes and reasons
// this version does not know are kept as they are.
func Log(dir, id string) ([]Attempt, error) {
	attempts, _, err := readLog(dir, id)
	return attempts, err
}

// readLog is Log with the time the log was last checked without a new attempt.
func readLog(dir, id string) (attempts []Attempt, lastCheckedAt string, err error) {
	contents, err := os.ReadFile(logPath(dir, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, "", nil
	}
	var log logFile
	unreadable := &assignment.Error{Class: ClassDeliveryInvalid, Detail: "the delivery log of " + id + " cannot be read"}
	if err != nil || json.Unmarshal(contents, &log) != nil || log.Attempts == nil {
		return nil, "", unreadable
	}
	for _, attempt := range *log.Attempts {
		if attempt.At == "" || attempt.Outcome == "" {
			return nil, "", unreadable
		}
	}
	return *log.Attempts, log.LastCheckedAt, nil
}

func logPath(dir, id string) string { return filepath.Join(dir, deliveryDir, id+".json") }

// Deliver makes one attempt to deliver the message id when it is available
// and not already delivered; otherwise it answers with the last attempt. A
// second delivery to the same recipient at the same time is not delivered
// and not logged: the log belongs to the one that holds the lock.
func (d Delivery) Deliver(id string) (Result, error) { return d.deliver(id, false, false) }

// DeliverWaiting is Deliver for a delivery nobody looked at first: the first
// one of a send and the ones DeliverPending makes. It attempts only when the
// log, read under the recipient's lock, Retries, and never repeats an unknown
// attempt by itself. An attempt that ends like the last logged one, without
// anything sent, is not logged again.
func (d Delivery) DeliverWaiting(id string) (Result, error) { return d.deliver(id, true, false) }

// deliver with repeat also repeats an unknown attempt: DeliverPending passes
// it when the unknown attempt stood in the log before the run took the lock,
// so an unknown attempt is repeated by a later run, never the one that met it.
func (d Delivery) deliver(id string, automatic, repeat bool) (Result, error) {
	store := assignment.Open(d.Dir)
	message, err := store.Read(id)
	if err != nil {
		return Result{}, err
	}
	if message.To == "" {
		return Result{}, &assignment.Error{Class: assignment.ClassInvalidArguments, Detail: id + " is not a message: it has no recipient"}
	}
	if message.To == agentregister.OwnerName {
		l, err := store.Lifecycle(id)
		return Result{Attempt: Attempt{At: message.CreatedAt, Outcome: OutcomeStoredForOwner}, State: l.State}, err
	}
	if PlySender(message.To) {
		l, err := store.Lifecycle(id)
		return Result{Attempt: Attempt{At: message.CreatedAt, Outcome: OutcomeStoredForPly}, State: l.State}, err
	}
	if err := os.MkdirAll(filepath.Join(d.Dir, deliveryDir), 0o755); err != nil {
		return Result{}, ioError("create the delivery directory")
	}
	lock, err := filelock.Acquire(filepath.Join(d.Dir, deliveryDir, message.To+".lock"), filelock.Options{Nonblocking: true})
	if errors.Is(err, filelock.ErrBusy) {
		if automatic {
			// Another delivery to the recipient holds the lock. A message that
			// no automatic delivery would try answers as it stands in the log,
			// so nobody is told to wait for an attempt that never comes.
			standing, _, err := d.standing(store, id)
			if err != nil || !standing.Retry {
				return standing, err
			}
		}
		return Result{Attempt: Attempt{At: d.at(), Outcome: OutcomeNotDelivered, Reason: ReasonDeliveryInProgress}, Attempted: true, State: assignment.StateAvailable, Retry: true}, nil
	}
	if err != nil {
		return Result{}, ioError("lock the delivery to " + message.To)
	}
	result, err := d.deliverLocked(store, message, automatic, repeat)
	if lock.Release() != nil && err == nil {
		err = ioError("release the delivery lock of " + message.To)
	}
	return result, err
}

// LockRecipient takes the lock a delivery to name holds while it sends, and
// waits for one in progress. While the caller holds it, a delivery to name
// answers that a delivery is in progress and sends nothing.
func LockRecipient(dir, name string) (*filelock.Lock, error) {
	if !agentregister.NamePattern.MatchString(name) {
		return nil, &assignment.Error{Class: assignment.ClassInvalidArguments, Detail: strconv.Quote(name) + " is not an agent name"}
	}
	if err := os.MkdirAll(filepath.Join(dir, deliveryDir), 0o755); err != nil {
		return nil, ioError("create the delivery directory")
	}
	lock, err := filelock.Acquire(filepath.Join(dir, deliveryDir, name+".lock"), filelock.Options{})
	if err != nil {
		return nil, ioError("lock the delivery to " + name)
	}
	return lock, nil
}

func RecipientBusy(dir, name string) (bool, error) {
	path := filepath.Join(dir, deliveryDir, name+".lock")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	lock, err := filelock.Acquire(path, filelock.Options{Nonblocking: true})
	if errors.Is(err, filelock.ErrBusy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := lock.Release(); err != nil {
		return false, err
	}
	return false, nil
}

// standing is the message as it stands without a new attempt: its state, its
// last logged attempt and whether an automatic delivery tries it again, with
// the attempts logged so far.
func (d Delivery) standing(store assignment.Store, id string) (Result, []Attempt, error) {
	attempts, _, err := readLog(d.Dir, id)
	if err != nil {
		return Result{}, nil, err
	}
	lifecycle, err := store.Lifecycle(id)
	if err != nil {
		return Result{}, nil, err
	}
	result := Result{State: lifecycle.State}
	if len(attempts) > 0 {
		result.Attempt = attempts[len(attempts)-1]
	}
	result.Retry = lifecycle.State == assignment.StateAvailable && Retries(attempts)
	return result, attempts, nil
}

func (d Delivery) deliverLocked(store assignment.Store, message assignment.Assignment, automatic, repeat bool) (Result, error) {
	result, attempts, err := d.standing(store, message.ID)
	if err != nil {
		return Result{}, err
	}
	if result.State != assignment.StateAvailable || result.Outcome == OutcomeDelivered ||
		automatic && (!result.Retry || result.Outcome == OutcomeUnknown && !repeat) {
		return result, nil
	}
	if d.Register != nil {
		if d.Records, err = d.Register(); err != nil {
			return Result{}, err
		}
	}
	write := func(all []Attempt, lastCheckedAt string) error {
		contents, err := json.MarshalIndent(logFile{&all, lastCheckedAt}, "", "  ")
		if err != nil || storechange.AfterReplace(d.Dir, atomicfile.Replace(logPath(d.Dir, message.ID), append(contents, '\n'), 0o644)) != nil {
			return ioError("write the delivery log of " + message.ID)
		}
		return nil
	}
	save := func(a Attempt) error { return write(append(attempts[:len(attempts):len(attempts)], a), "") }
	attempt := Attempt{At: d.at(), Repeat: automatic && result.Outcome == OutcomeUnknown}
	mark := message.From + ": message " + message.ID + ": "
	line := mark + message.Title + ". Run: ply assignment show " + message.ID + " --project " + d.Project
	// Bind reads the whole register; only the bound session is chosen after it.
	d.session = BoundSession(message.Refs)
	target, screen, reason := d.prepare(&attempt, message.To, mark)
	if attempt.Repeat && attempt.State == "working" {
		return result, nil
	}
	var start func() (Resumed, error)
	if reason == ReasonRecipientNotRunning {
		if reason, start, err = d.absent(message.To, message.ID, line); err != nil {
			return Result{}, err
		}
	}
	switch {
	case reason == "":
		// The attempt stands as unknown while the line is sent, so a crash
		// here never looks like nothing was sent.
		attempt.Outcome, attempt.Reason = OutcomeUnknown, ReasonSending
		if err := save(attempt); err != nil {
			return Result{}, err
		}
		if start != nil {
			attempt.Outcome, attempt.Reason = resume(start, &attempt)
			// A message bound to a session that Herdr shows started as
			// another session gave the line to that one.
			if attempt.Outcome == OutcomeDelivered && d.session != "" && attempt.Session != "" && attempt.Session != d.session {
				attempt.Outcome, attempt.Reason = OutcomeUnknown, ReasonWorkingNotObserved
			}
			if attempt.Outcome == OutcomeUnknown {
				if result.State, err = d.takenByRecipient(store, message, &attempt); err != nil {
					return Result{}, err
				}
			}
		} else {
			attempt.Outcome, attempt.Reason = d.send(target, &attempt, screen, mark, line)
		}
	case reason == ReasonAlreadyOnScreen:
		attempt.Outcome, attempt.Reason = OutcomeUnknown, reason
	default:
		attempt.Outcome, attempt.Reason = OutcomeNotDelivered, reason
	}
	// Every result is logged with the time it is written: looking for the
	// recipient and sending take time, and the outcome of a sent line replaces
	// the unknown written before sending, so a reader that saw that one finds
	// this one later.
	attempt.At = d.at()
	retry := result.State == assignment.StateAvailable && Retries(append(attempts[:len(attempts):len(attempts)], attempt))
	var noticeErr error
	if d.OnStopped != nil && result.State == assignment.StateAvailable && !retry && attempt.Outcome != OutcomeDelivered {
		noticeErr = d.OnStopped(message, attempt)
	}
	if last := result.Attempt; automatic && attempt.Outcome == OutcomeNotDelivered && len(attempts) > 0 &&
		last.Outcome == attempt.Outcome && last.Reason == attempt.Reason && last.Session == attempt.Session && last.Pane == attempt.Pane {
		err = write(attempts, attempt.At)
	} else {
		err = save(attempt)
	}
	if err != nil {
		return Result{}, err
	}
	return Result{Attempt: attempt, Attempted: true, State: result.State, Retry: retry}, noticeErr
}

// takenByRecipient decides an uncertain start of a closed recipient from the
// message itself: when a session registered with the recipient's name has
// taken it, or taken it and marked it done, the line reached the session and
// the attempt is delivered; for a message bound to a session (SessionRef),
// only that session counts. It returns the message's state as it is now.
func (d Delivery) takenByRecipient(store assignment.Store, message assignment.Assignment, attempt *Attempt) (assignment.State, error) {
	lifecycle, err := store.Lifecycle(message.ID)
	if err != nil {
		return "", err
	}
	actor := ""
	switch {
	case lifecycle.Holder != nil:
		actor = lifecycle.Holder.Actor
	case lifecycle.Done != nil:
		actor = lifecycle.Done.Actor
	}
	recipient := actor != "" && actor == attempt.Session
	for _, r := range d.Records {
		recipient = recipient || (actor != "" && r.Name == message.To && r.Actor == actor)
	}
	// A message bound to a session (SessionRef) reached only that session.
	if d.session != "" {
		recipient = actor == d.session
	}
	if recipient {
		attempt.Outcome, attempt.Reason = OutcomeDelivered, ""
	}
	return lifecycle.State, nil
}

// absent is why a message to a recipient that does not run is not delivered:
// it is not registered, it is gone, or it has a definition and can start
// again. A recipient that would be gone whose newest post Ply closed when it
// was done has reason "" and the start of its session instead, when Resume
// can start it now; a newest post of the same time as another one is no post
// to start.
func (d Delivery) absent(to, id, line string) (reason string, start func() (Resumed, error), err error) {
	defined := false
	if d.Defined != nil {
		if defined, err = d.Defined(to); err != nil {
			return "", nil, err
		}
	}
	records := d.Records
	if d.session != "" {
		// Only the bound session can be started again.
		records = slices.DeleteFunc(slices.Clone(records), func(r agentregister.Record) bool { return r.Actor != d.session })
	}
	newest, registered, only := agentregister.Newest(records, to)
	switch {
	case !defined && !registered:
		return ReasonRecipientNotRegistered, nil, nil
	case defined || d.Defined == nil:
		return ReasonRecipientNotRunning, nil, nil
	case !only || newest.ResumeWorkspace == "" || d.Resume == nil:
		return ReasonRecipientGone, nil, nil
	}
	return "", func() (Resumed, error) { return d.Resume(newest, id, line) }, nil
}

// resume starts the session of a closed recipient with the line as its
// prompt and returns the outcome with its reason. Delivered means Herdr
// showed the agent working in the new tab; a session it showed in another
// state, such as one at a dialog of its own, may not have taken the line and
// is unknown working_not_observed, unless the recipient has taken the
// message (see takenByRecipient). A failed start leaves its error and the
// pane of a tab it opened on the attempt.
func resume(start func() (Resumed, error), attempt *Attempt) (string, string) {
	resumed, err := start()
	attempt.Session, attempt.Pane, attempt.State = resumed.Session, resumed.Pane, resumed.State
	if err != nil {
		attempt.Error = err.Error()
	}
	switch {
	case errors.Is(err, ErrNothingSent):
		return OutcomeNotDelivered, ReasonRecipientGone
	case err != nil, resumed.State != ResumeWorking:
		return OutcomeUnknown, ReasonWorkingNotObserved
	}
	return OutcomeDelivered, ""
}

// prepare checks the recipient's posts, finds its pane, checks its state and
// reads its input field. It fills in the attempt as far as it gets and returns
// the reason nothing can be sent, or "" with the pane and the screen it read.
// A field it cannot read is read again every fieldPoll for at most
// fieldSettle; when it gives up on a Claude message delivery, the attempt
// records the last screen read.
// Only message delivery passes a message mark and can queue to a working Codex.
func (d Delivery) prepare(attempt *Attempt, to, messageMark string) (agentwork.Identity, string, string) {
	// The register may have changed since the message was stored: the posts
	// with the name must still agree on the Project it is stored in.
	for _, r := range d.Records {
		if r.Name == to && r.Project != d.Project {
			return agentwork.Identity{}, "", ReasonRecipientProjectChanged
		}
	}
	agents, err := d.Herdr.List()
	if err != nil {
		return agentwork.Identity{}, "", ReasonHerdrUnavailable
	}
	shown := make([]agentregister.LiveAgent, len(agents))
	for i, a := range agents {
		shown[i] = agentregister.LiveAgent{Provider: a.Provider, Session: a.Session, Pane: a.Pane}
	}
	bound := agentregister.Bind(d.Records, shown)
	var live []agentwork.Observation
	var actor string
	for _, r := range d.Records {
		if binding, found := bound[r.Actor]; found && r.Name == to && (d.session == "" || r.Actor == d.session) {
			for _, i := range binding.Indexes {
				live, actor = append(live, agents[i]), r.Actor
			}
		}
	}
	switch {
	case len(live) == 0 && d.session != "":
		// Herdr shows the bound session nowhere, also when another session
		// with the name took its pane.
		return agentwork.Identity{}, "", ReasonRecipientNotRunning
	case len(live) == 0:
		return agentwork.Identity{}, "", d.unbound(attempt, to, agents)
	case len(live) > 1:
		return agentwork.Identity{}, "", ReasonRecipientAmbiguous
	}
	// Herdr is addressed with the session it shows, which may be an older
	// one than the recipient's own (see agentregister.Bind).
	target := live[0].Identity
	attempt.Session, attempt.Pane = actor, target.Pane
	seen, err := d.Herdr.Get(target)
	switch {
	case err != nil:
		return target, "", ReasonHerdrUnavailable
	case seen.Provider != target.Provider || seen.Session != target.Session || seen.Pane != target.Pane:
		return target, "", ReasonRecipientStateUnknown
	}
	attempt.State = seen.Status
	switch {
	case seen.Status == "blocked":
		return target, "", ReasonRecipientBlocked
	// Only an explicit interactive_ready false stops the delivery. A pane a
	// human started, such as a plan agent's, has no such field in Herdr, and a
	// missing field is accepted (owner's choice through plybuild-plan, 7.12.2026).
	case seen.LaunchPending || seen.Ready != nil && !*seen.Ready,
		seen.Status != "idle" && seen.Status != "done" && seen.Status != "working":
		return target, "", ReasonRecipientStateUnknown
	case messageMark == "" && seen.Status == "working" && seen.Provider == agentregister.Providers[1]:
		return target, "", ReasonRecipientWorking
	}
	read := reader(seen.Provider)
	deadline := d.Now().Add(fieldSettle)
	for {
		screen, err := d.Herdr.PaneText(target.Pane, fieldLines, true)
		if err != nil {
			return target, "", ReasonHerdrUnavailable
		}
		if seen.Status == "working" && seen.Provider == agentregister.Providers[1] {
			plain := style.ReplaceAllString(screen, "")
			if strings.Contains(strings.Join(strings.Fields(plain), " "), strings.TrimSpace(messageMark)) ||
				agentinput.CodexSubmitted(screen, messageMark) {
				return target, "", ReasonAlreadyOnScreen
			}
		}
		switch read(screen) {
		case agentinput.Empty, agentinput.Suggestion:
			return target, screen, ""
		case agentinput.Typed:
			return target, "", ReasonInputHasText
		}
		if d.Now().Before(deadline) {
			d.Sleep(fieldPoll)
			continue
		}
		if messageMark != "" && seen.Provider == agentregister.Providers[0] {
			attempt.InputScreenANSI = &screen
		}
		return target, "", ReasonInputUnreadable
	}
}

// unbound is the reason when no live session has the name: session_not_bound
// when Herdr has an agent pane with the name or a pane a post with the name
// was registered from. Otherwise the recipient is not running.
func (d Delivery) unbound(attempt *Attempt, to string, agents []agentwork.Observation) string {
	var panes []string
	for _, r := range d.Records {
		if r.Name != to || r.RegisteredPane == "" {
			continue
		}
		for _, a := range agents {
			if a.Pane == r.RegisteredPane {
				if !slices.Contains(panes, a.Pane) {
					panes = append(panes, a.Pane)
				}
			}
		}
	}
	for _, a := range agents {
		if a.Name == to {
			panes = append(panes, a.Pane)
		}
	}
	if len(panes) == 0 {
		return ReasonRecipientNotRunning
	}
	attempt.Pane = strings.Join(panes, ",")
	return ReasonSessionNotBound
}

// reader is the input field reader of the provider.
func reader(provider string) func(string) agentinput.Reading {
	if provider == agentregister.Providers[1] {
		return agentinput.Codex
	}
	return agentinput.Claude
}

var style = regexp.MustCompile(`\x1b\[[0-9;]*m`)

// send submits the one line and returns the outcome with its reason.
func (d Delivery) send(target agentwork.Identity, attempt *Attempt, screen, mark, line string) (string, string) {
	if attempt.State != "working" {
		switch err := d.Herdr.PromptUntilWorking(target, line); {
		case err == nil:
			return d.submitted(target, attempt)
		case errors.Is(err, agentwork.ErrAgentBlocked):
			return OutcomeNotDelivered, ReasonRecipientBlocked
		}
		return OutcomeUnknown, ReasonWorkingNotObserved
	}
	if target.Provider == agentregister.Providers[1] {
		return d.queueCodex(target.Pane, mark, line)
	}
	// A working Claude queues the line. It is delivered when it then stands
	// on the screen; a line from an earlier attempt would prove nothing.
	if strings.Contains(style.ReplaceAllString(screen, ""), mark) {
		attempt.InputScreenANSI = &screen
		return OutcomeUnknown, ReasonAlreadyOnScreen
	}
	if d.Herdr.Prompt(target, line) != nil {
		return OutcomeUnknown, ReasonPromptFailed
	}
	// Claude draws the queued line a moment after Prompt (ASSIGNMENT-6695,
	// 25.12.2026), so the pane is read until it stands there.
	deadline := d.Now().Add(queueSettle)
	for {
		if after, err := d.Herdr.PaneText(target.Pane, fieldLines, false); err == nil && strings.Contains(after, mark) {
			return OutcomeDelivered, ""
		}
		if !d.Now().Before(deadline) {
			return OutcomeUnknown, ReasonNotInQueue
		}
		d.Sleep(fieldPoll)
	}
}

// submitted reads the field of an agent Herdr saw working after the line was
// sent to it, with the reader used before sending, until the field is empty
// or holds only a suggestion, for at most fieldSettle. On an unknown Claude
// message delivery it records the last screen passed to the reader, even if
// the last pane read failed. Compaction has no message attempt.
func (d Delivery) submitted(target agentwork.Identity, attempt *Attempt) (string, string) {
	read := reader(target.Provider)
	deadline := d.Now().Add(fieldSettle)
	var lastScreen *string
	for {
		reading := agentinput.Unreadable
		if screen, err := d.Herdr.PaneText(target.Pane, fieldLines, true); err == nil {
			reading = read(screen)
			if attempt != nil && target.Provider == agentregister.Providers[0] {
				lastScreen = &screen
			}
		}
		switch {
		case reading == agentinput.Empty || reading == agentinput.Suggestion:
			return OutcomeDelivered, ""
		case d.Now().Before(deadline):
			d.Sleep(fieldPoll)
		default:
			if lastScreen != nil {
				attempt.InputScreenANSI = lastScreen
			}
			if reading == agentinput.Typed {
				return OutcomeUnknown, ReasonInputStillHasMessage
			}
			return OutcomeUnknown, ReasonInputUnreadable
		}
	}
}

func (d Delivery) at() string { return d.Now().UTC().Format(timeLayout) }

func ioError(detail string) error {
	return &assignment.Error{Class: assignment.ClassIOError, Detail: detail}
}
