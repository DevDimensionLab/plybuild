// Package agentmessage delivers a message, an Assignment with a recipient, to
// the recipient's terminal through Herdr: one line that names the Assignment.
// A delivery is one attempt under a lock per recipient name; nothing is ever
// tried again by itself. Every attempt is logged in
// <assignments>/.delivery/ASSIGNMENT-<n>.json, a list that only grows. The
// Assignment and its lifecycle are never written.
package agentmessage

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentinput"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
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

	// Nothing was sent: no live session has the name, but Herdr has agent
	// panes with it as name or tab label; they are the attempt's pane.
	ReasonSessionNotBound = "session_not_bound"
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
	Tabs() ([]agentwork.Tab, error)
}

// Attempt is one logged delivery attempt: when, the recipient's session and
// pane and the Herdr state as far as they were found, and how it ended.
// Readers must accept outcomes and reasons they do not know.
type Attempt struct {
	At              string  `json:"at"`
	Session         string  `json:"session,omitempty"`
	Pane            string  `json:"pane,omitempty"`
	State           string  `json:"state,omitempty"`
	Outcome         string  `json:"outcome"`
	Reason          string  `json:"reason,omitempty"`
	InputScreenANSI *string `json:"input_screen_ansi,omitempty"`
}

// Result is the attempt Deliver made, or the last logged one when it made
// none because the message is not available or is already delivered.
type Result struct {
	Attempt
	Attempted bool             `json:"attempted"`
	State     assignment.State `json:"state"`
}

// Delivery delivers the messages of one assignments directory. Records are
// the posts of the agent register, read by the caller.
type Delivery struct {
	Dir     string
	Project string
	Records []agentregister.Record
	Herdr   Herdr
	Now     func() time.Time
	Sleep   func(time.Duration)
}

const (
	deliveryDir = ".delivery"
	timeLayout  = "2006-01-02T15:04:05Z"
	// fieldLines is how much of the pane the field is read from: the prompt
	// box, what stands below it and a dialog in its place.
	fieldLines = 30
	// fieldSettle bounds how long the field is read again, every fieldPoll,
	// for the sent line to appear in it or leave it.
	fieldSettle = 2 * time.Second
	fieldPoll   = 250 * time.Millisecond
)

// logFile is the envelope of a delivery log. Attempts must be there: a file
// without the list is not a log, and never an empty history.
type logFile struct {
	Attempts *[]Attempt `json:"attempts"`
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

// Log returns the attempts logged for one Assignment, oldest first; none when
// nothing is logged. A file that is not a log (no attempts list, or an attempt
// without time or outcome) fails this Assignment only; outcomes and reasons
// this version does not know are kept as they are.
func Log(dir, id string) ([]Attempt, error) {
	contents, err := os.ReadFile(logPath(dir, id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var log logFile
	unreadable := &assignment.Error{Class: ClassDeliveryInvalid, Detail: "the delivery log of " + id + " cannot be read"}
	if err != nil || json.Unmarshal(contents, &log) != nil || log.Attempts == nil {
		return nil, unreadable
	}
	for _, attempt := range *log.Attempts {
		if attempt.At == "" || attempt.Outcome == "" {
			return nil, unreadable
		}
	}
	return *log.Attempts, nil
}

func logPath(dir, id string) string { return filepath.Join(dir, deliveryDir, id+".json") }

// Deliver makes one attempt to deliver the message id when it is available
// and not already delivered; otherwise it answers with the last attempt. A
// second delivery to the same recipient at the same time is not delivered
// and not logged: the log belongs to the one that holds the lock.
func (d Delivery) Deliver(id string) (Result, error) {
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
	if err := os.MkdirAll(filepath.Join(d.Dir, deliveryDir), 0o755); err != nil {
		return Result{}, ioError("create the delivery directory")
	}
	lock, err := filelock.Acquire(filepath.Join(d.Dir, deliveryDir, message.To+".lock"), filelock.Options{Nonblocking: true})
	if errors.Is(err, filelock.ErrBusy) {
		return Result{Attempt: Attempt{At: d.at(), Outcome: OutcomeNotDelivered, Reason: ReasonDeliveryInProgress}, Attempted: true, State: assignment.StateAvailable}, nil
	}
	if err != nil {
		return Result{}, ioError("lock the delivery to " + message.To)
	}
	result, err := d.deliverLocked(store, message)
	if lock.Release() != nil && err == nil {
		err = ioError("release the delivery lock of " + message.To)
	}
	return result, err
}

func (d Delivery) deliverLocked(store assignment.Store, message assignment.Assignment) (Result, error) {
	attempts, err := Log(d.Dir, message.ID)
	if err != nil {
		return Result{}, err
	}
	lifecycle, err := store.Lifecycle(message.ID)
	if err != nil {
		return Result{}, err
	}
	result := Result{State: lifecycle.State}
	if len(attempts) > 0 {
		result.Attempt = attempts[len(attempts)-1]
	}
	if lifecycle.State != assignment.StateAvailable || result.Outcome == OutcomeDelivered {
		return result, nil
	}
	save := func(a Attempt) error {
		all := append(attempts[:len(attempts):len(attempts)], a)
		contents, err := json.MarshalIndent(logFile{&all}, "", "  ")
		if err != nil || atomicfile.Replace(logPath(d.Dir, message.ID), append(contents, '\n'), 0o644) != nil {
			return ioError("write the delivery log of " + message.ID)
		}
		return nil
	}
	attempt := Attempt{At: d.at()}
	mark := message.From + ": message " + message.ID + ": "
	target, screen, reason := d.prepare(&attempt, message.To, mark)
	if reason == "" {
		// The attempt stands as unknown while the line is sent, so a crash
		// here never looks like nothing was sent.
		attempt.Outcome, attempt.Reason = OutcomeUnknown, ReasonSending
		if err := save(attempt); err != nil {
			return Result{}, err
		}
		line := mark + message.Title + ". Run: ply assignment show " + message.ID + " --project " + d.Project
		attempt.Outcome, attempt.Reason = d.send(target, &attempt, screen, mark, line)
	} else if reason == ReasonAlreadyOnScreen {
		attempt.Outcome, attempt.Reason = OutcomeUnknown, reason
	} else {
		attempt.Outcome, attempt.Reason = OutcomeNotDelivered, reason
	}
	if err := save(attempt); err != nil {
		return Result{}, err
	}
	return Result{Attempt: attempt, Attempted: true, State: lifecycle.State}, nil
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
		if binding, found := bound[r.Actor]; found && r.Name == to {
			for _, i := range binding.Indexes {
				live, actor = append(live, agents[i]), r.Actor
			}
		}
	}
	switch {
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
			if strings.Contains(strings.Join(strings.Fields(plain), " "), strings.TrimSpace(messageMark)) {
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
// with the panes in the attempt when Herdr has agent panes named or in a tab
// labelled like the recipient behind Ply's status prefix, so the agent may run without the session the
// register knows; otherwise recipient_not_running.
func (d Delivery) unbound(attempt *Attempt, to string, agents []agentwork.Observation) string {
	tabs, err := d.Herdr.Tabs()
	if err != nil {
		return ReasonHerdrUnavailable
	}
	labels := map[string]string{}
	for _, t := range tabs {
		_, labels[t.ID] = agenttab.Split(t.Label)
	}
	var panes []string
	for _, a := range agents {
		if a.Name == to || labels[a.Tab] == to {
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
		return d.queueCodex(target.Pane, line)
	}
	// A working Claude queues the line. It is delivered when it then stands
	// on the screen; a line from an earlier attempt would prove nothing.
	if strings.Contains(style.ReplaceAllString(screen, ""), mark) {
		return OutcomeUnknown, ReasonAlreadyOnScreen
	}
	if d.Herdr.Prompt(target, line) != nil {
		return OutcomeUnknown, ReasonPromptFailed
	}
	if after, err := d.Herdr.PaneText(target.Pane, fieldLines, false); err == nil && strings.Contains(after, mark) {
		return OutcomeDelivered, ""
	}
	return OutcomeUnknown, ReasonNotInQueue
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
