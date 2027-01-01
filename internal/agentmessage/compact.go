package agentmessage

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentinput"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// ClassCompactLogInvalid is the class of a compaction log that cannot be read.
const ClassCompactLogInvalid = "agent_compact_log_invalid"

// Outcomes of a compaction. Compacted means Herdr saw the agent work on
// /compact and its context afterwards is lower than before; not_compacted
// means nothing was sent. Readers must accept outcomes they do not know.
const (
	OutcomeCompacted    = "compacted"
	OutcomeNotCompacted = "not_compacted"
)

// Reasons of a compaction that is not proven: /compact was sent, but the
// agent did not stop working in time, or its context is not lower or cannot
// be read. The reasons of a delivery that sent nothing apply too.
const (
	ReasonTimeout           = "timeout"
	ReasonContextNotReduced = "context_not_reduced"
	ReasonContextUnreadable = "context_unreadable"
	// The pane has another session or terminal than the agent Ply checked.
	ReasonRecipientChanged = "recipient_changed"
)

const (
	compactCommand = "/compact"
	// compactTimeout bounds how long Herdr is asked every compactPoll whether
	// the agent stopped working. Compacting took 20 to 36 seconds in the
	// probes of 10.12.2026; a full context takes longer.
	compactTimeout = 10 * time.Minute
	compactPoll    = 2 * time.Second
)

// CompactAttempt is one logged compaction of an agent: who asked for it, the
// agent's session, pane and Herdr state as far as they were found, its context
// use in percent before and after when it could be read, and how it ended.
type CompactAttempt struct {
	At            string `json:"at"`
	FinishedAt    string `json:"finished_at,omitempty"`
	RequestedBy   string `json:"requested_by"`
	LoopRunID     string `json:"loop_run_id,omitempty"`
	Name          string `json:"name"`
	Provider      string `json:"provider,omitempty"`
	Session       string `json:"session,omitempty"`
	Pane          string `json:"pane,omitempty"`
	State         string `json:"state,omitempty"`
	ContextBefore *int   `json:"context_before,omitempty"`
	ContextAfter  *int   `json:"context_after,omitempty"`
	Outcome       string `json:"outcome"`
	Reason        string `json:"reason,omitempty"`
}

// InvalidLog is a file in the compaction log directory that is not a log.
type InvalidLog struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

// Compaction sends /compact to one agent by its name, once, under the lock of
// a delivery to that name and with the checks of a delivery, and logs every
// attempt in <Dir>/<name>.json. Delivery is the agent's message store, the
// register posts, Herdr and the clock.
type Compaction struct {
	Dir         string
	Delivery    Delivery
	Register    agentregister.Store
	RequestedBy string
	LoopRunID   string
}

type compactLogFile struct {
	Attempts *[]CompactAttempt `json:"attempts"`
}

// Compact makes one attempt and returns it. A second attempt for the same
// name while a delivery or compaction to it runs sends nothing and is not
// logged: the log belongs to the one that holds the lock.
func (c Compaction) Compact(name string) (CompactAttempt, error) {
	d := c.Delivery
	attempt := CompactAttempt{At: d.at(), RequestedBy: c.RequestedBy, LoopRunID: c.LoopRunID, Name: name}
	if err := os.MkdirAll(filepath.Join(d.Dir, deliveryDir), 0o755); err != nil {
		return CompactAttempt{}, ioError("create the delivery directory")
	}
	lock, err := filelock.Acquire(filepath.Join(d.Dir, deliveryDir, name+".lock"), filelock.Options{Nonblocking: true})
	if errors.Is(err, filelock.ErrBusy) {
		attempt.FinishedAt, attempt.Outcome, attempt.Reason = attempt.At, OutcomeNotCompacted, ReasonDeliveryInProgress
		return attempt, nil
	}
	if err != nil {
		return CompactAttempt{}, ioError("lock the delivery to " + name)
	}
	attempt, err = c.compactLocked(attempt)
	if lock.Release() != nil && err == nil {
		err = ioError("release the delivery lock of " + name)
	}
	return attempt, err
}

func (c Compaction) compactLocked(attempt CompactAttempt) (CompactAttempt, error) {
	d, path := c.Delivery, filepath.Join(c.Dir, attempt.Name+".json")
	attempts, err := readCompactLog(path)
	if err != nil {
		return CompactAttempt{}, err
	}
	save := func(a CompactAttempt) error {
		all := append(attempts[:len(attempts):len(attempts)], a)
		contents, err := json.MarshalIndent(compactLogFile{&all}, "", "  ")
		if err != nil || os.MkdirAll(c.Dir, 0o755) != nil || atomicfile.Replace(path, append(contents, '\n'), 0o644) != nil {
			return ioError("write the compaction log of " + a.Name)
		}
		return nil
	}
	var found Attempt
	target, screen, reason := d.prepare(&found, attempt.Name, "")
	// The recipient's own session, which Herdr may show as an older one.
	_, session, _ := strings.Cut(found.Session, ":")
	attempt.Provider, attempt.Session, attempt.Pane, attempt.State = target.Provider, session, found.Pane, found.State
	if reason == "" && found.State == "working" {
		// A working Claude would queue /compact as a message.
		reason = ReasonRecipientWorking
	}
	if reason == "" {
		if target.Provider == agentregister.Providers[0] {
			attempt.ContextBefore, _ = c.Register.ClaudeContext(session, d.Now())
		} else if before, ok := agentinput.CodexContext(screen); ok {
			attempt.ContextBefore = &before
		}
		// The attempt stands as unknown while /compact is sent, so a crash
		// here never looks like nothing was sent.
		attempt.Outcome, attempt.Reason = OutcomeUnknown, ReasonSending
		if err := save(attempt); err != nil {
			return CompactAttempt{}, err
		}
		attempt.Outcome, attempt.Reason, attempt.ContextAfter = c.send(target, session, attempt.ContextBefore)
	} else {
		attempt.Outcome, attempt.Reason = OutcomeNotCompacted, reason
	}
	attempt.FinishedAt = d.at()
	if err := save(attempt); err != nil {
		return CompactAttempt{}, err
	}
	return attempt, nil
}

// send submits /compact, waits until Herdr no longer sees the agent working
// and reads its context. It returns the outcome, its reason and the context
// after when it could be read.
func (c Compaction) send(target agentwork.Identity, session string, before *int) (string, string, *int) {
	d := c.Delivery
	if reason := c.recheck(target); reason != "" {
		return OutcomeNotCompacted, reason, nil
	}
	submittedAt := d.Now()
	switch err := d.Herdr.PromptUntilWorking(target, compactCommand); {
	case errors.Is(err, agentwork.ErrAgentBlocked):
		return OutcomeNotCompacted, ReasonRecipientBlocked, nil
	case err != nil:
		return OutcomeUnknown, ReasonWorkingNotObserved, nil
	}
	if outcome, reason := d.submitted(target, nil); outcome != OutcomeDelivered {
		return outcome, reason, nil
	}
	deadline := d.Now().Add(compactTimeout)
	for {
		seen, err := d.Herdr.Get(target)
		reason := ReasonHerdrUnavailable
		if err == nil {
			reason = finished(target, seen)
		}
		switch {
		case reason == "":
			return c.after(target, session, submittedAt, before)
		case err == nil && reason != ReasonRecipientWorking:
			return OutcomeUnknown, reason, nil
		case !d.Now().Before(deadline):
			return OutcomeUnknown, ReasonTimeout, nil
		}
		d.Sleep(compactPoll)
	}
}

// after reads the context of an agent Herdr just showed finished, and Herdr
// once more: the reading counts only when the same session and terminal are
// still idle or done.
func (c Compaction) after(target agentwork.Identity, session string, submittedAt time.Time, before *int) (string, string, *int) {
	d := c.Delivery
	var after *int
	if target.Provider == agentregister.Providers[0] {
		read := func() *int {
			percent, at := c.Register.ClaudeContext(session, d.Now())
			if !at.After(submittedAt) {
				return nil
			}
			return percent
		}
		after = read()
		if after == nil || (before != nil && *after >= *before) {
			// Claude's status line update is debounced and may follow Herdr's
			// transition to idle. Give it one poll to publish the new value.
			d.Sleep(compactPoll)
			after = read()
		}
	} else if screen, err := d.Herdr.PaneText(target.Pane, fieldLines, false); err == nil {
		if used, ok := agentinput.CodexContext(screen); ok {
			after = &used
		}
	}
	seen, err := d.Herdr.Get(target)
	if err != nil {
		return OutcomeUnknown, ReasonHerdrUnavailable, nil
	}
	if reason := finished(target, seen); reason != "" {
		return OutcomeUnknown, reason, nil
	}
	switch {
	case after == nil || before == nil:
		return OutcomeUnknown, ReasonContextUnreadable, after
	case *after >= *before:
		return OutcomeUnknown, ReasonContextNotReduced, after
	}
	return OutcomeCompacted, "", after
}

// recheck reads the agent and its field once more right before /compact is
// typed and returns the reason not to type it, or "". Herdr has no guard at
// the moment of typing, so this narrows the window, as for a message, but
// does not close it.
func (c Compaction) recheck(target agentwork.Identity) string {
	d := c.Delivery
	seen, err := d.Herdr.Get(target)
	if err != nil {
		return ReasonHerdrUnavailable
	}
	if reason := finished(target, seen); reason != "" {
		return reason
	}
	return FieldReason(d.Herdr, target)
}

// FieldReason reads the input field of the agent at target once: "" when it
// is empty or holds only a suggestion, ReasonInputHasText when it has text,
// and ReasonInputUnreadable otherwise.
func FieldReason(herdr interface {
	PaneText(pane string, lines int, ansi bool) (string, error)
}, target agentwork.Identity) string {
	screen, err := herdr.PaneText(target.Pane, fieldLines, true)
	if err != nil {
		return ReasonInputUnreadable
	}
	switch reader(target.Provider)(screen) {
	case agentinput.Empty, agentinput.Suggestion:
		return ""
	case agentinput.Typed:
		return ReasonInputHasText
	}
	return ReasonInputUnreadable
}

// finished returns "" when Herdr shows the target agent, with its session
// and terminal, idle or done; otherwise the reason it does not.
func finished(target agentwork.Identity, seen agentwork.Observation) string {
	switch {
	case seen.Provider != target.Provider || seen.Session != target.Session || seen.Pane != target.Pane || seen.Terminal != target.Terminal:
		return ReasonRecipientChanged
	case seen.Status == "idle" || seen.Status == "done":
		return ""
	case seen.Status == "working":
		return ReasonRecipientWorking
	case seen.Status == "blocked":
		return ReasonRecipientBlocked
	}
	return ReasonRecipientStateUnknown
}

// RenameCompactLog moves the attempts of name into the log of newName, with
// newName as their name, under the delivery locks of both names in
// deliveries, and gives how many it moved. An attempt is added only as often
// as the log of newName has it fewer times, so a rename that stopped runs
// again.
func RenameCompactLog(dir, deliveries, name, newName string) (int, error) {
	if err := os.MkdirAll(filepath.Join(deliveries, deliveryDir), 0o755); err != nil {
		return 0, ioError("create the delivery directory")
	}
	for _, locked := range slices.Sorted(slices.Values([]string{name, newName})) {
		lock, err := filelock.Acquire(filepath.Join(deliveries, deliveryDir, locked+".lock"), filelock.Options{})
		if err != nil {
			return 0, ioError("lock the delivery to " + locked)
		}
		defer func() { _ = lock.Release() }()
	}
	from, to := filepath.Join(dir, name+".json"), filepath.Join(dir, newName+".json")
	moved, err := readCompactLog(from)
	if err != nil || moved == nil {
		return 0, err
	}
	attempts, err := readCompactLog(to)
	if err != nil {
		return 0, err
	}
	if attempts == nil {
		attempts = []CompactAttempt{}
	}
	count := func(in []CompactAttempt, attempt CompactAttempt) int {
		n := 0
		for _, kept := range in {
			if reflect.DeepEqual(kept, attempt) {
				n++
			}
		}
		return n
	}
	for i := range moved {
		moved[i].Name = newName
	}
	for i, attempt := range moved {
		if count(moved[:i+1], attempt) > count(attempts, attempt) {
			attempts = append(attempts, attempt)
		}
	}
	slices.SortStableFunc(attempts, func(a, b CompactAttempt) int { return strings.Compare(a.At, b.At) })
	contents, err := json.MarshalIndent(compactLogFile{&attempts}, "", "  ")
	if err != nil || atomicfile.Replace(to, append(contents, '\n'), 0o644) != nil {
		return 0, ioError("write the compaction log of " + newName)
	}
	if os.Remove(from) != nil {
		return 0, ioError("remove the compaction log of " + name)
	}
	return len(moved), nil
}

// CompactLog returns the logged compactions in dir, of one name or of all
// when name is "", ordered by time and name, and the files that are not a
// log. A directory that does not exist holds none.
func CompactLog(dir, name string) ([]CompactAttempt, []InvalidLog, error) {
	if name != "" && !agentregister.NamePattern.MatchString(name) {
		return nil, nil, &assignment.Error{Class: assignment.ClassInvalidArguments, Detail: "the name must be an agent name"}
	}
	files := []string{name + ".json"}
	if name == "" {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return []CompactAttempt{}, []InvalidLog{}, nil
		}
		if err != nil {
			return nil, nil, ioError("read the compaction log directory")
		}
		files = nil
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".json") {
				files = append(files, entry.Name())
			}
		}
	}
	attempts, invalid := []CompactAttempt{}, []InvalidLog{}
	for _, file := range files {
		read, err := readCompactLog(filepath.Join(dir, file))
		if err != nil {
			invalid = append(invalid, InvalidLog{File: file, Error: err.Error()})
			continue
		}
		attempts = append(attempts, read...)
	}
	slices.SortStableFunc(attempts, func(a, b CompactAttempt) int {
		return strings.Compare(a.At+" "+a.Name, b.At+" "+b.Name)
	})
	return attempts, invalid, nil
}

// readCompactLog reads one log file; none when it does not exist. Only a
// regular file is read, never a link. A file without the attempts list, or
// an attempt without time, name or outcome, is not a log.
func readCompactLog(path string) ([]CompactAttempt, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var log compactLogFile
	unreadable := &assignment.Error{Class: ClassCompactLogInvalid, Detail: "the compaction log " + filepath.Base(path) + " cannot be read"}
	if err != nil || !info.Mode().IsRegular() {
		return nil, unreadable
	}
	contents, err := readRegular(path, info)
	if err != nil || json.Unmarshal(contents, &log) != nil || log.Attempts == nil {
		return nil, unreadable
	}
	for _, attempt := range *log.Attempts {
		if attempt.At == "" || attempt.Name == "" || attempt.Outcome == "" {
			return nil, unreadable
		}
	}
	return *log.Attempts, nil
}

// readRegular reads the file at path when it is still the regular file info
// describes.
func readRegular(path string, info fs.FileInfo) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }() // The file was opened for reading.
	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, errors.New("the file changed")
	}
	return io.ReadAll(file)
}
