package agentmessage

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
)

var now = time.Date(2026, 12, 7, 19, 30, 0, 0, time.UTC)

const (
	rule          = "\x1b[0m\x1b[38;2;136;136;136m────────────────────\x1b[0m"
	claudeEmpty   = rule + "\r\n❯ \r\n" + rule + "\r\n  Opus 5.5 · ctx 5%"
	claudeDim     = rule + "\r\n❯ \x1b[0m\x1b[2m1 og 1\x1b[0m\r\n" + rule
	claudeTyped   = rule + "\r\n❯ hei verden\r\n" + rule
	claudeSent    = rule + "\r\n❯ " + messageLine + "\r\n" + rule
	pad           = "\x1b[0m\x1b[48;2;65;69;76m                    \x1b[0m"
	codexEmpty    = pad + "\r\n\x1b[0m\x1b[1m\x1b[48;2;65;69;76m›\x1b[0m\x1b[48;2;65;69;76m \x1b[0m\x1b[2m\x1b[48;2;65;69;76mAsk Codex to do anything\x1b[0m\r\n" + pad
	messageLine   = "plyapp-plan: message ASSIGNMENT-1: Spørsmål om plan. Run: ply assignment show ASSIGNMENT-1 --project ply"
	recipientName = "ply-planner"
)

// fakeHerdr is Herdr as the delivery sees it: one agent list, the screen of
// the recipient's pane and what was submitted.
type fakeHerdr struct {
	agents           []agentwork.Observation
	listErr, getErr  error
	readErr, waitErr error
	promptErr        error
	screen, after    string
	// afterSend are the screens read with styles after a line was sent,
	// one per read; the last one stays.
	afterSend []string
	// afterPlain are the screens read without styles after a line was
	// sent, one per read; the last one stays. Without them, after is read.
	afterPlain  []string
	afterTab    []string
	beforeTab   func()
	sent        []string
	reads       [][2]any
	beforeSend  func()
	compactDone func()
	// getAs is what Get answers instead of the listed agent.
	getAs *agentwork.Observation
	// states are the states Get answers after a line was sent, one per
	// call; the last one stays.
	states []string
	// afterFieldRead changes Herdr once, after the first read with styles;
	// afterPlainRead after the first read without them.
	afterFieldRead, afterPlainRead func(*fakeHerdr)
}

func (f *fakeHerdr) List() ([]agentwork.Observation, error) { return f.agents, f.listErr }

func (f *fakeHerdr) Get(i agentwork.Identity) (agentwork.Observation, error) {
	if f.getAs != nil {
		return *f.getAs, nil
	}
	for _, a := range f.agents {
		if a.Pane == i.Pane {
			if len(f.sent) > 0 && len(f.states) > 0 {
				a.Status = f.states[0]
				if a.Status == "done" && f.compactDone != nil {
					f.compactDone()
				}
				if len(f.states) > 1 {
					f.states = f.states[1:]
				}
			}
			return a, f.getErr
		}
	}
	return agentwork.Observation{}, errors.New("agent_not_found")
}

func (f *fakeHerdr) PaneText(pane string, lines int, ansi bool) (string, error) {
	f.reads = append(f.reads, [2]any{pane, ansi})
	if change := f.afterFieldRead; ansi && change != nil {
		f.afterFieldRead = nil
		defer change(f)
	}
	if change := f.afterPlainRead; !ansi && change != nil {
		f.afterPlainRead = nil
		defer change(f)
	}
	switch {
	case !ansi && len(f.sent) > 0 && len(f.afterPlain) > 0:
		screen := f.afterPlain[0]
		if len(f.afterPlain) > 1 {
			f.afterPlain = f.afterPlain[1:]
		}
		return screen, f.readErr
	case !ansi:
		return f.after, f.readErr
	case len(f.sent) > 0 && len(f.afterSend) > 0:
		screen := f.afterSend[0]
		if len(f.afterSend) > 1 {
			f.afterSend = f.afterSend[1:]
		}
		return screen, f.readErr
	}
	return f.screen, f.readErr
}

func (f *fakeHerdr) Prompt(i agentwork.Identity, message string) error {
	if f.beforeSend != nil {
		f.beforeSend()
	}
	f.sent = append(f.sent, "queue "+i.Pane+" "+message)
	return f.promptErr
}

func (f *fakeHerdr) PromptUntilWorking(i agentwork.Identity, message string) error {
	if f.beforeSend != nil {
		f.beforeSend()
	}
	if f.waitErr != agentwork.ErrAgentBlocked {
		f.sent = append(f.sent, "wait "+i.Pane+" "+message)
	}
	return f.waitErr
}

func (f *fakeHerdr) SendText(pane, message string) error {
	f.sent = append(f.sent, "text "+pane+" "+message)
	return f.promptErr
}

func (f *fakeHerdr) SendKey(pane, key string) error {
	if f.beforeTab != nil {
		f.beforeTab()
	}
	f.sent = append(f.sent, "key "+pane+" "+key)
	f.afterSend = f.afterTab
	return f.waitErr
}

func live(provider, session, pane, status string) agentwork.Observation {
	return agentwork.Observation{Identity: agentwork.Identity{Provider: provider, Session: session, Workspace: "w1", Tab: "w1:t1", Pane: pane, Terminal: "term"}, Status: status}
}

func post(provider, session, name string) agentregister.Record {
	return agentregister.Record{Actor: provider + ":" + session, Name: name, Provider: provider, Project: "ply", Repo: "ply-planner"}
}

// fixture is one stored message to ply-planner, registered as the Claude
// session s1 in pane w1:p1 with an empty field.
func fixture(t *testing.T, status string) (Delivery, *fakeHerdr, assignment.Store) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "assignments")
	store := assignment.Open(dir)
	if _, err := store.AddMessage("Spørsmål om plan", "text\n", []string{"ply-planner"}, nil, recipientName, "plyapp-plan"); err != nil {
		t.Fatal(err)
	}
	herdr := &fakeHerdr{agents: []agentwork.Observation{live("claude", "s1", "w1:p1", status)}, screen: claudeEmpty}
	clock := now
	return Delivery{Dir: dir, Project: "ply", Records: []agentregister.Record{post("claude", "s1", recipientName), post("claude", "s9", "other")},
		Herdr: herdr, Now: func() time.Time { return clock }, Sleep: func(d time.Duration) { clock = clock.Add(d) }}, herdr, store
}

func deliver(t *testing.T, d Delivery) Result {
	t.Helper()
	result, err := d.Deliver("ASSIGNMENT-1")
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func requireOutcome(t *testing.T, got Result, outcome, reason string) {
	t.Helper()
	if got.Outcome != outcome || got.Reason != reason || !got.Attempted {
		t.Fatalf("result %+v, want %s %s", got, outcome, reason)
	}
}

func requireLog(t *testing.T, d Delivery, want ...Attempt) {
	t.Helper()
	got, err := Log(d.Dir, "ASSIGNMENT-1")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("log %+v, %v\nwant %+v", got, err, want)
	}
}

func TestDeliverToAnIdleClaudeSubmitsOneLineAndLogsIt(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if want := []string{"wait w1:p1 " + messageLine}; !reflect.DeepEqual(herdr.sent, want) {
		t.Fatalf("sent %q", herdr.sent)
	}
	requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeDelivered})
	// The field was read with styles right before sending and once after.
	if want := [][2]any{{"w1:p1", true}, {"w1:p1", true}}; !reflect.DeepEqual(herdr.reads, want) {
		t.Fatalf("reads %v", herdr.reads)
	}
}

func TestDeliverToADoneCodex(t *testing.T) {
	d, herdr, _ := fixture(t, "done")
	herdr.agents = []agentwork.Observation{live("codex", "t1", "w2:p4", "done")}
	herdr.screen = codexEmpty
	d.Records = []agentregister.Record{post("codex", "t1", recipientName)}
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if want := []string{"wait w2:p4 " + messageLine}; !reflect.DeepEqual(herdr.sent, want) {
		t.Fatalf("sent %q", herdr.sent)
	}
	requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "codex:t1", Pane: "w2:p4", State: "done", Outcome: OutcomeDelivered})
}

func TestDeliverToAWorkingCodexQueuesOnlyAfterTheMessageAppearsInTheField(t *testing.T) {
	codexTyped := pad + "\r\n\x1b[1m\x1b[48;2;65;69;76m› " + messageLine + "\x1b[0m\r\n" + pad
	queued := "\x1b[2m• \x1b[0mQueued follow-up inputs\r\n  ↳ \x1b[2;3m" + messageLine + "\x1b[0m\r\n"
	wrapped := strings.Replace(queued, "Spørsmål om plan", "Spørsmål om\r\n    plan", 1)
	submitted := pad + "\r\n\x1b[2m\x1b[48;2;74;77;84m› \x1b[22m" + messageLine + "\x1b[0m\r\n" + pad + "\r\n\r\n"
	submittedWrapped := strings.Replace(submitted, "message ASSIGNMENT-1:", "message ASSIGNMENT-\r\n  1:", 1)
	for name, tc := range map[string]struct {
		screen          string
		afterSend       []string
		afterTab        []string
		outcome, reason string
		actions         int
	}{
		"queued after the field and queue draw":       {codexEmpty, []string{codexEmpty, codexEmpty, codexTyped}, []string{codexTyped, wrapped + codexEmpty}, OutcomeDelivered, "", 2},
		"submitted when Codex finishes before Tab":    {codexEmpty, []string{codexEmpty, codexEmpty, codexTyped}, []string{submittedWrapped + codexEmpty}, OutcomeDelivered, "", 2},
		"submitted seconds after Tab":                 {codexEmpty, []string{codexEmpty, codexEmpty, codexTyped}, append(slices.Repeat([]string{codexEmpty}, 12), submitted+codexEmpty), OutcomeDelivered, "", 2},
		"line already submitted before typing":        {submitted + codexEmpty, nil, nil, OutcomeUnknown, ReasonAlreadyOnScreen, 0},
		"earlier submission scrolls into view":        {codexEmpty, []string{codexEmpty, codexEmpty, submitted + codexTyped}, nil, OutcomeUnknown, ReasonAlreadyOnScreen, 1},
		"line never appears in the field":             {codexEmpty, []string{codexEmpty}, nil, OutcomeUnknown, ReasonInputMessageNotObserved, 1},
		"line appears outside the field":              {codexEmpty, []string{messageLine + "\r\n" + codexEmpty}, nil, OutcomeUnknown, ReasonInputMessageNotObserved, 1},
		"line already in the queue":                   {queued + codexEmpty, nil, nil, OutcomeUnknown, ReasonAlreadyOnScreen, 0},
		"line already in the field":                   {codexTyped, nil, nil, OutcomeUnknown, ReasonAlreadyOnScreen, 0},
		"field contains other text":                   {strings.Replace(codexTyped, messageLine, "other text", 1), nil, nil, OutcomeNotDelivered, ReasonInputHasText, 0},
		"line still in the field after Tab":           {codexEmpty, []string{codexEmpty, codexEmpty, codexTyped}, []string{codexTyped}, OutcomeUnknown, ReasonInputStillHasMessage, 2},
		"queue shows the line but the field has text": {codexEmpty, []string{codexEmpty, codexEmpty, codexTyped}, []string{queued + codexTyped}, OutcomeUnknown, ReasonInputStillHasMessage, 2},
		"line outside the queue after Tab":            {codexEmpty, []string{codexEmpty, codexEmpty, codexTyped}, []string{"• Queued follow-up inputs\r\n  ↳ other text\r\n    ⇧← edit last queued message\r\n  ↳ " + messageLine + "\r\n" + codexEmpty}, OutcomeUnknown, ReasonNotInQueue, 2},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "working")
			herdr.agents = []agentwork.Observation{live("codex", "t1", "w1:p1", "working")}
			herdr.screen, herdr.afterSend, herdr.afterTab = tc.screen, tc.afterSend, tc.afterTab
			d.Records = []agentregister.Record{post("codex", "t1", recipientName)}
			herdr.beforeTab = func() {
				if len(herdr.reads) != 4 {
					t.Fatalf("Tab followed %d screen reads, want four (one before typing and three after)", len(herdr.reads))
				}
			}
			requireOutcome(t, deliver(t, d), tc.outcome, tc.reason)
			want := []string{"text w1:p1 " + messageLine, "key w1:p1 tab"}[:tc.actions]
			if !slices.Equal(herdr.sent, want) {
				t.Fatalf("sent %q, want %q", herdr.sent, want)
			}
		})
	}
}

func TestDeliverToAWorkingClaudeQueuesAndLooksForTheMessage(t *testing.T) {
	for name, tc := range map[string]struct {
		screen, after   string
		promptErr       error
		outcome, reason string
		sends           int
	}{
		"in the queue":        {claudeEmpty, "  svar\n❯ " + messageLine + "\n", nil, OutcomeDelivered, "", 1},
		"not in the queue":    {claudeEmpty, "  svar\n", nil, OutcomeUnknown, ReasonNotInQueue, 1},
		"prompt failed":       {claudeEmpty, "❯ " + messageLine, errors.New("herdr_ack_unknown"), OutcomeUnknown, ReasonPromptFailed, 1},
		"already on screen":   {"❯ \x1b[0m\x1b[48;2;55;55;55m" + messageLine + "\x1b[0m\r\n" + claudeEmpty, "❯ " + messageLine, nil, OutcomeUnknown, ReasonAlreadyOnScreen, 0},
		"reread failed":       {claudeEmpty, "", nil, OutcomeUnknown, ReasonNotInQueue, 1},
		"other message there": {claudeEmpty, "❯ plyapp-plan: message ASSIGNMENT-11: x", nil, OutcomeUnknown, ReasonNotInQueue, 1},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "working")
			herdr.screen, herdr.after, herdr.promptErr = tc.screen, tc.after, tc.promptErr
			requireOutcome(t, deliver(t, d), tc.outcome, tc.reason)
			if len(herdr.sent) != tc.sends || tc.sends == 1 && herdr.sent[0] != "queue w1:p1 "+messageLine {
				t.Fatalf("sent %q", herdr.sent)
			}
			at := "2026-12-07T19:30:00Z"
			if tc.reason == ReasonNotInQueue {
				at = "2026-12-07T19:30:10Z" // after queueSettle
			}
			requireLog(t, d, Attempt{At: at, Session: "claude:s1", Pane: "w1:p1", State: "working", Outcome: tc.outcome, Reason: tc.reason})
		})
	}
}

// Claude draws the queued line some reads after Prompt (ASSIGNMENT-6695,
// 25.12.2026); the delivery reads until it stands there or queueSettle ends.
func TestDeliverToAWorkingClaudeReadsUntilTheQueuedLineIsDrawn(t *testing.T) {
	queued := "  svar\n❯ " + messageLine + "\n"
	for name, tc := range map[string]struct {
		afterPlain      []string
		outcome, reason string
		reads           int
	}{
		"drawn after three reads": {[]string{"  svar\n", "  svar\n", "  svar\n", queued}, OutcomeDelivered, "", 4},
		"drawn at the last read":  {append(slices.Repeat([]string{"  svar\n"}, 40), queued), OutcomeDelivered, "", 41},
		"drawn after queueSettle": {append(slices.Repeat([]string{"  svar\n"}, 41), queued), OutcomeUnknown, ReasonNotInQueue, 41},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "working")
			herdr.afterPlain = tc.afterPlain
			requireOutcome(t, deliver(t, d), tc.outcome, tc.reason)
			plain := 0
			for _, r := range herdr.reads {
				if r[1] == false {
					plain++
				}
			}
			if plain != tc.reads {
				t.Fatalf("read the pane %d times after Prompt, want %d", plain, tc.reads)
			}
		})
	}
}

func TestDeliverRefusesWithoutSending(t *testing.T) {
	no, yes := false, true
	for name, tc := range map[string]struct {
		change func(*Delivery, *fakeHerdr)
		reason string
		logged Attempt
	}{
		"blocked":          {func(_ *Delivery, h *fakeHerdr) { h.agents[0].Status = "blocked" }, ReasonRecipientBlocked, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "blocked"}},
		"refused by herdr": {func(_ *Delivery, h *fakeHerdr) { h.waitErr = agentwork.ErrAgentBlocked }, ReasonRecipientBlocked, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle"}},
		"state unknown":    {func(_ *Delivery, h *fakeHerdr) { h.agents[0].Status = "unknown" }, ReasonRecipientStateUnknown, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "unknown"}},
		"state not known":  {func(_ *Delivery, h *fakeHerdr) { h.agents[0].Status = "napping" }, ReasonRecipientStateUnknown, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "napping"}},
		"launch pending":   {func(_ *Delivery, h *fakeHerdr) { h.agents[0].LaunchPending = true }, ReasonRecipientStateUnknown, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle"}},
		"not ready":        {func(_ *Delivery, h *fakeHerdr) { h.agents[0].Ready = &no }, ReasonRecipientStateUnknown, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle"}},
		"field has text":   {func(_ *Delivery, h *fakeHerdr) { h.screen = claudeTyped }, ReasonInputHasText, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle"}},
		"unknown screen":   {func(_ *Delivery, h *fakeHerdr) { h.screen = "user@host % ls\r\n" }, ReasonInputUnreadable, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle", InputScreenANSI: new("user@host % ls\r\n")}},
		"dialog": {func(_ *Delivery, h *fakeHerdr) {
			h.screen = "  ❯ No, exit\r\n    Yes\r\n\r\n  Enter to confirm · Esc to cancel"
		}, ReasonInputUnreadable, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle", InputScreenANSI: new("  ❯ No, exit\r\n    Yes\r\n\r\n  Enter to confirm · Esc to cancel")}},
		"codex screen in a claude pane": {func(_ *Delivery, h *fakeHerdr) { h.screen = codexEmpty }, ReasonInputUnreadable, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle", InputScreenANSI: new(codexEmpty)}},
		// A failed read is Herdr failing, not a field that cannot be read.
		"field not read": {func(_ *Delivery, h *fakeHerdr) { h.readErr = errors.New("herdr_source_unavailable") }, ReasonHerdrUnavailable, Attempt{Session: "claude:s1", Pane: "w1:p1", State: "idle"}},
		"no live session": {func(_ *Delivery, h *fakeHerdr) {
			h.agents = []agentwork.Observation{live("claude", "s2", "w1:p2", "idle")}
		}, ReasonRecipientNotRunning, Attempt{}},
		"no post with the name": {func(d *Delivery, _ *fakeHerdr) { d.Records = d.Records[1:] }, ReasonRecipientNotRegistered, Attempt{}},
		"two live sessions with the name": {func(d *Delivery, h *fakeHerdr) {
			h.agents = append(h.agents, live("codex", "t1", "w1:p2", "idle"))
			d.Records = append(d.Records, post("codex", "t1", recipientName))
		}, ReasonRecipientAmbiguous, Attempt{}},
		"session shown in two panes": {func(_ *Delivery, h *fakeHerdr) {
			h.agents = append(h.agents, live("claude", "s1", "w1:p2", "idle"))
		}, ReasonRecipientAmbiguous, Attempt{}},
		// The register changed after the message was stored in Project ply.
		"name also registered in another project": {func(d *Delivery, _ *fakeHerdr) {
			elsewhere := post("codex", "t7", recipientName)
			elsewhere.Project = "plyapp"
			d.Records = append(d.Records, elsewhere)
		}, ReasonRecipientProjectChanged, Attempt{}},
		"recipient moved to another project": {func(d *Delivery, _ *fakeHerdr) { d.Records[0].Project = "plyapp" }, ReasonRecipientProjectChanged, Attempt{}},
		"recipient without project":          {func(d *Delivery, _ *fakeHerdr) { d.Records[0].Project = "" }, ReasonRecipientProjectChanged, Attempt{}},
		"herdr does not answer":              {func(_ *Delivery, h *fakeHerdr) { h.listErr = errors.New("herdr_source_unavailable") }, ReasonHerdrUnavailable, Attempt{}},
		"herdr does not answer get":          {func(_ *Delivery, h *fakeHerdr) { h.getErr = errors.New("herdr_source_unavailable") }, ReasonHerdrUnavailable, Attempt{Session: "claude:s1", Pane: "w1:p1"}},
		"session changed in the pane": {func(_ *Delivery, h *fakeHerdr) {
			changed := live("claude", "s3", "w1:p1", "idle")
			h.getAs = &changed
		}, ReasonRecipientStateUnknown, Attempt{Session: "claude:s1", Pane: "w1:p1"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "idle")
			herdr.agents[0].Ready = &yes
			tc.change(&d, herdr)
			requireOutcome(t, deliver(t, d), OutcomeNotDelivered, tc.reason)
			if len(herdr.sent) != 0 {
				t.Fatalf("sent %q", herdr.sent)
			}
			// The result is logged when it is written: a field that cannot
			// be read is read again for fieldSettle first.
			written := now
			if tc.reason == ReasonInputUnreadable {
				written = now.Add(fieldSettle)
			}
			tc.logged.At, tc.logged.Outcome, tc.logged.Reason = written.UTC().Format(timeLayout), OutcomeNotDelivered, tc.reason
			requireLog(t, d, tc.logged)
		})
	}
}

// A field that cannot be read before sending is read again every fieldPoll
// for at most fieldSettle; the line is sent once it can be read, and the last
// screen read is logged when the delivery gives up.
func TestDeliverReadsAnUnreadableFieldAgainBeforeSending(t *testing.T) {
	const shell = "user@host % \r\n"
	t.Run("readable after a while", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		herdr.screen = shell
		herdr.afterFieldRead = func(h *fakeHerdr) { h.afterFieldRead = func(h *fakeHerdr) { h.screen = claudeEmpty } }
		var waited time.Duration
		sleep := d.Sleep
		d.Sleep = func(step time.Duration) { waited += step; sleep(step) }
		requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
		if want := []string{"wait w1:p1 " + messageLine}; !reflect.DeepEqual(herdr.sent, want) {
			t.Fatalf("sent %q", herdr.sent)
		}
		if waited != 2*fieldPoll {
			t.Fatalf("waited %v", waited)
		}
		requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeDelivered})
	})
	t.Run("unreadable all the time", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		herdr.screen = shell
		var waited time.Duration
		sleep := d.Sleep
		d.Sleep = func(step time.Duration) { waited += step; sleep(step) }
		requireOutcome(t, deliver(t, d), OutcomeNotDelivered, ReasonInputUnreadable)
		if len(herdr.sent) != 0 {
			t.Fatalf("sent %q", herdr.sent)
		}
		if waited < fieldSettle || waited > fieldSettle+fieldPoll {
			t.Fatalf("waited %v", waited)
		}
		if want := 1 + int(waited/fieldPoll); len(herdr.reads) != want {
			t.Fatalf("read the pane %d times, want %d", len(herdr.reads), want)
		}
		// The result is logged at the time it was written, after the wait.
		requireLog(t, d, Attempt{At: now.Add(waited).UTC().Format(timeLayout), Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeNotDelivered, Reason: ReasonInputUnreadable, InputScreenANSI: new(shell)})
	})
}

// Herdr seeing the agent working is not proof: the line is delivered only
// when the field no longer holds it.
func TestDeliverToAnIdleAgentReadsTheFieldAgainAfterSending(t *testing.T) {
	codexSent := pad + "\r\n\x1b[0m\x1b[1m\x1b[48;2;65;69;76m›\x1b[0m\x1b[48;2;65;69;76m " + messageLine + "\x1b[0m\r\n" + pad
	for name, tc := range map[string]struct {
		provider, empty string
		afterSend       []string
		outcome, reason string
		waited          bool
		wantScreen      *string
	}{
		"field empty":                 {"claude", claudeEmpty, []string{claudeEmpty}, OutcomeDelivered, "", false, nil},
		"codex field empty":           {"codex", codexEmpty, []string{codexEmpty}, OutcomeDelivered, "", false, nil},
		"only a suggestion":           {"claude", claudeEmpty, []string{claudeDim}, OutcomeDelivered, "", false, nil},
		"line leaves after a while":   {"claude", claudeEmpty, []string{claudeSent, claudeSent, claudeEmpty}, OutcomeDelivered, "", false, nil},
		"line stays in the field":     {"claude", claudeEmpty, []string{claudeSent}, OutcomeUnknown, ReasonInputStillHasMessage, true, new(claudeSent)},
		"line stays in a codex field": {"codex", codexEmpty, []string{codexSent}, OutcomeUnknown, ReasonInputStillHasMessage, true, nil},
		"field unreadable after":      {"claude", claudeEmpty, []string{"user@host % \r\n"}, OutcomeUnknown, ReasonInputUnreadable, true, new("user@host % \r\n")},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "idle")
			herdr.agents = []agentwork.Observation{live(tc.provider, "s1", "w1:p1", "idle")}
			d.Records = []agentregister.Record{post(tc.provider, "s1", recipientName)}
			herdr.screen, herdr.afterSend = tc.empty, tc.afterSend
			var waited time.Duration
			sleep := d.Sleep
			d.Sleep = func(step time.Duration) { waited += step; sleep(step) }
			requireOutcome(t, deliver(t, d), tc.outcome, tc.reason)
			if want := []string{"wait w1:p1 " + messageLine}; !reflect.DeepEqual(herdr.sent, want) {
				t.Fatalf("sent %q", herdr.sent)
			}
			// The wait is bounded and polls: it ends at the first empty field.
			if tc.waited && (waited < fieldSettle || waited > fieldSettle+fieldPoll) || !tc.waited && waited > 2*fieldPoll {
				t.Fatalf("waited %v", waited)
			}
			if want := 2 + int(waited/fieldPoll); len(herdr.reads) != want {
				t.Fatalf("read the pane %d times, want %d", len(herdr.reads), want)
			}
			// The outcome is logged at the time it was written, after the wait.
			requireLog(t, d, Attempt{At: now.Add(waited).UTC().Format(timeLayout), Session: tc.provider + ":s1", Pane: "w1:p1", State: "idle", Outcome: tc.outcome, Reason: tc.reason, InputScreenANSI: tc.wantScreen})
		})
	}
}

// A Herdr agent pane with the recipient's name, or the pane its post was
// registered from, whose session does not match the register, is named in the
// attempt; nothing is typed.
func TestDeliverNamesAPaneWithTheNameWhenTheSessionIsNotBound(t *testing.T) {
	unbound := live("claude", "s2", "w1:p2", "idle")
	unbound.Tab = "w1:t2"
	for name, tc := range map[string]struct {
		change func(*Delivery, *fakeHerdr)
		reason string
		logged Attempt
	}{
		"agent named like the recipient": {func(_ *Delivery, h *fakeHerdr) {
			named := unbound
			named.Name = recipientName
			h.agents = []agentwork.Observation{named}
		}, ReasonSessionNotBound, Attempt{Pane: "w1:p2"}},
		"agent without session in the registered pane": {func(d *Delivery, h *fakeHerdr) {
			bare := unbound
			bare.Session = ""
			h.agents = []agentwork.Observation{bare}
			d.Records[0].RegisteredPane = "w1:p2"
		}, ReasonSessionNotBound, Attempt{Pane: "w1:p2"}},
		"two panes with the name": {func(_ *Delivery, h *fakeHerdr) {
			named, other := unbound, live("codex", "", "w1:p3", "idle")
			named.Name, other.Name = recipientName, recipientName
			h.agents = []agentwork.Observation{named, other}
		}, ReasonSessionNotBound, Attempt{Pane: "w1:p2,w1:p3"}},
		"no pane with the name": {func(_ *Delivery, h *fakeHerdr) {
			h.agents = []agentwork.Observation{unbound}
		}, ReasonRecipientNotRunning, Attempt{}},
		"no agent at all": {func(_ *Delivery, h *fakeHerdr) { h.agents = nil }, ReasonRecipientNotRunning, Attempt{}},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "idle")
			tc.change(&d, herdr)
			requireOutcome(t, deliver(t, d), OutcomeNotDelivered, tc.reason)
			if len(herdr.sent) != 0 || len(herdr.reads) != 0 {
				t.Fatalf("sent %q, reads %v", herdr.sent, herdr.reads)
			}
			tc.logged.At, tc.logged.Outcome, tc.logged.Reason = "2026-12-07T19:30:00Z", OutcomeNotDelivered, tc.reason
			requireLog(t, d, tc.logged)
		})
	}
}

func TestDeliverRetriesWhenTheRegisteredPaneHasAnotherSession(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	d.Records[0].RegisteredPane = "w1:p1"
	herdr.agents[0].Session = "s2"
	got := deliver(t, d)
	if got.Reason != ReasonSessionNotBound || !got.Retry || got.Pane != "w1:p1" || len(herdr.sent) != 0 {
		t.Fatalf("result %+v, sent %q", got, herdr.sent)
	}
}

func TestDeliverSendsWhenTheFieldIsEmptyOrOnlyDim(t *testing.T) {
	for name, screen := range map[string]string{"empty": claudeEmpty, "suggestion": claudeDim} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "done")
			herdr.screen = screen
			requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
		})
	}
}

// A pane a human started has no interactive_ready in Herdr; only an explicit
// false stops the delivery.
func TestDeliverAcceptsAMissingInteractiveReady(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	if herdr.agents[0].Ready != nil {
		t.Fatal("fixture must leave Ready unset")
	}
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
}

func TestDeliverWritesUnknownBeforeItSends(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	herdr.beforeSend = func() {
		requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeUnknown, Reason: ReasonSending})
	}
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
}

func TestDeliverAgainSendsUntilDeliveredAndNeverAfter(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	herdr.waitErr = errors.New("herdr_source_unavailable")
	requireOutcome(t, deliver(t, d), OutcomeUnknown, ReasonWorkingNotObserved)
	herdr.screen = claudeTyped
	d.Now = func() time.Time { return now.Add(time.Minute) }
	requireOutcome(t, deliver(t, d), OutcomeNotDelivered, ReasonInputHasText)
	herdr.screen, herdr.waitErr = claudeEmpty, nil
	d.Now = func() time.Time { return now.Add(2 * time.Minute) }
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if len(herdr.sent) != 2 {
		t.Fatalf("sent %q", herdr.sent)
	}
	again := deliver(t, d)
	if again.Attempted || again.Outcome != OutcomeDelivered || again.At != "2026-12-07T19:32:00Z" || len(herdr.sent) != 2 {
		t.Fatalf("after delivered: %+v, sent %q", again, herdr.sent)
	}
	requireLog(t, d,
		Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved},
		Attempt{At: "2026-12-07T19:31:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText},
		Attempt{At: "2026-12-07T19:32:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeDelivered})
}

func TestTwoDeliveriesAtOnceSendOnce(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	var second Result
	herdr.beforeSend = func() {
		other := d
		other.Herdr = &fakeHerdr{agents: herdr.agents, screen: claudeEmpty}
		second = deliver(t, other)
		if sent := other.Herdr.(*fakeHerdr).sent; len(sent) != 0 {
			t.Errorf("second delivery sent %q", sent)
		}
	}
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	requireOutcome(t, second, OutcomeNotDelivered, ReasonDeliveryInProgress)
	if len(herdr.sent) != 1 {
		t.Fatalf("sent %q", herdr.sent)
	}
	requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeDelivered})
}

func TestDeliveryLeavesTheLifecycleUntouched(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	before, err := store.Lifecycle("ASSIGNMENT-1")
	if err != nil {
		t.Fatal(err)
	}
	herdr.screen = claudeTyped
	requireOutcome(t, deliver(t, d), OutcomeNotDelivered, ReasonInputHasText)
	herdr.screen = claudeEmpty
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if _, err := os.Stat(filepath.Join(d.Dir, ".lifecycle")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("lifecycle directory: %v", err)
	}
	// A take with the revision read before the attempts succeeds.
	taken, err := store.Take("ASSIGNMENT-1", before.Revision, "claude:s1")
	if err != nil || taken.State != assignment.StateTaken {
		t.Fatalf("take %+v, %v", taken, err)
	}
	// The delivery files are not Assignments.
	listed, err := store.ListAll(assignment.Filter{View: assignment.ViewAll})
	if err != nil || len(listed.Items) != 1 || len(listed.Invalid) != 0 {
		t.Fatalf("list %+v, %v", listed, err)
	}
}

func TestDeliverSendsOnlyAnAvailableMessage(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	herdr.screen = claudeTyped
	requireOutcome(t, deliver(t, d), OutcomeNotDelivered, ReasonInputHasText)
	herdr.screen = claudeEmpty
	if _, err := store.Take("ASSIGNMENT-1", 0, "claude:s1"); err != nil {
		t.Fatal(err)
	}
	got := deliver(t, d)
	if got.Attempted || got.State != assignment.StateTaken || got.Outcome != OutcomeNotDelivered || got.Reason != ReasonInputHasText || len(herdr.sent) != 0 {
		t.Fatalf("result %+v, sent %q", got, herdr.sent)
	}
}

func TestDeliverRefusesWhatIsNotAMessage(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	plain, err := store.Add("Vanlig", "text\n", []string{"ply"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for id, class := range map[string]string{plain.ID: assignment.ClassInvalidArguments, "ASSIGNMENT-9": assignment.ClassNotFound, "../x": assignment.ClassInvalidArguments} {
		_, err := d.Deliver(id)
		var e *assignment.Error
		if !errors.As(err, &e) || e.Class != class {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if len(herdr.sent) != 0 {
		t.Fatalf("sent %q", herdr.sent)
	}
}

func TestLogToleratesWhatALaterVersionWrites(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	if got, err := Log(d.Dir, "ASSIGNMENT-1"); err != nil || len(got) != 0 {
		t.Fatalf("no file: %+v, %v", got, err)
	}
	path := filepath.Join(d.Dir, ".delivery", "ASSIGNMENT-1.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	later := `{"attempts": [{"at": "2026-12-07T19:00:00Z", "outcome": "postponed", "reason": "new_reason", "extra": 1}], "more": true}`
	if err := os.WriteFile(path, []byte(later), 0o644); err != nil {
		t.Fatal(err)
	}
	requireLog(t, d, Attempt{At: "2026-12-07T19:00:00Z", Outcome: "postponed", Reason: "new_reason"})
	// An outcome this version does not know is not delivered: deliver sends.
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if len(herdr.sent) != 1 {
		t.Fatalf("sent %q", herdr.sent)
	}
}

func TestAnUnreadableLogFailsThatMessageAndSendsNothing(t *testing.T) {
	for name, contents := range map[string]string{"not JSON": "{", "no list": `{"attempts": "x"}`, "empty": "",
		"null": "null", "empty object": "{}", "null list": `{"attempts": null}`, "other keys only": `{"more": true}`, "a list": "[]",
		"null attempt": `{"attempts": [null]}`, "attempt without outcome": `{"attempts": [{"at": "2026-12-07T19:00:00Z"}]}`,
		"attempt without time": `{"attempts": [{"outcome": "delivered"}]}`, "data after the log": `{"attempts": []} {}`} {
		t.Run(name, func(t *testing.T) {
			d, herdr, store := fixture(t, "idle")
			path := filepath.Join(d.Dir, ".delivery", "ASSIGNMENT-1.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := d.Deliver("ASSIGNMENT-1")
			var e *assignment.Error
			if !errors.As(err, &e) || e.Class != ClassDeliveryInvalid || strings.Contains(err.Error(), d.Dir) || len(herdr.sent) != 0 {
				t.Fatalf("error %v, sent %q", err, herdr.sent)
			}
			if _, err := Log(d.Dir, "ASSIGNMENT-1"); !errors.As(err, &e) || e.Class != ClassDeliveryInvalid {
				t.Fatalf("log error %v", err)
			}
			if listed, err := store.ListAll(assignment.Filter{View: assignment.ViewAll}); err != nil || len(listed.Items) != 1 {
				t.Fatalf("list %+v, %v", listed, err)
			}
		})
	}
}

func TestRecipientComesFromThePostsWithTheName(t *testing.T) {
	planner := post("claude", "s1", recipientName)
	old := post("codex", "t0", recipientName)
	elsewhere := post("claude", "s2", recipientName)
	elsewhere.Project = "plyapp"
	homeless := post("claude", "s3", "homeless")
	homeless.Project, homeless.Repo = "", ""
	otherRepo := post("codex", "t4", recipientName)
	otherRepo.Repo = "ply"
	noRepo := post("codex", "t5", "norepo")
	noRepo.Repo = ""

	project, repo, err := Recipient([]agentregister.Record{planner, old, homeless}, recipientName)
	if err != nil || project != "ply" || repo != "ply-planner" {
		t.Fatalf("%q %q %v", project, repo, err)
	}
	// Posts that disagree on the repo, or have none, leave it to --repo.
	for _, records := range [][]agentregister.Record{{planner, otherRepo}, {noRepo}} {
		project, repo, err = Recipient(records, records[len(records)-1].Name)
		if err != nil || project != "ply" || repo != "" {
			t.Fatalf("%q %q %v", project, repo, err)
		}
	}
	for name, tc := range map[string]struct {
		records []agentregister.Record
		to      string
		class   string
	}{
		"unknown name":         {[]agentregister.Record{planner}, "nobody", ClassRecipientUnknown},
		"empty register":       {nil, recipientName, ClassRecipientUnknown},
		"several projects":     {[]agentregister.Record{planner, elsewhere}, recipientName, ClassRecipientProject},
		"post without project": {[]agentregister.Record{homeless}, "homeless", ClassRecipientProject},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Recipient(tc.records, tc.to)
			var e *assignment.Error
			if !errors.As(err, &e) || e.Class != tc.class {
				t.Fatalf("error %v", err)
			}
		})
	}
}

// A log replaced with null after a delivery is not an empty history.
func TestDeliverDoesNotSendAgainWhenTheLogLostItsEnvelope(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if err := os.WriteFile(filepath.Join(d.Dir, ".delivery", "ASSIGNMENT-1.json"), []byte("null"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := d.Deliver("ASSIGNMENT-1")
	var e *assignment.Error
	if !errors.As(err, &e) || e.Class != ClassDeliveryInvalid || len(herdr.sent) != 1 {
		t.Fatalf("error %v, sent %q", err, herdr.sent)
	}
}

func TestAnEmptyLogIsAValidHistoryWithoutAttempts(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	if err := os.MkdirAll(filepath.Join(d.Dir, ".delivery"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.Dir, ".delivery", "ASSIGNMENT-1.json"), []byte(`{"attempts": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if len(herdr.sent) != 1 {
		t.Fatalf("sent %q", herdr.sent)
	}
}

// Herdr can keep the session of a stopped agent O in the pane where a newer
// agent N registered (backlog 20261210-ee35fa46): the message to a name goes
// to the pane of the post that took it, never to the stopped one.
func TestDeliverFollowsThePostThatTookAPaneWhereHerdrShowsAnOlderSession(t *testing.T) {
	at := func(r agentregister.Record, pane, minute string) agentregister.Record {
		r.RegisteredPane, r.RegisteredAt = pane, "2026-12-07T19:"+minute+":00Z"
		return r
	}
	t.Run("new post has the name", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		herdr.agents = []agentwork.Observation{live("claude", "o", "w1:p1", "idle")}
		d.Records = []agentregister.Record{at(post("claude", "o", "ply-old"), "", "00"), at(post("claude", "n", recipientName), "w1:p1", "05")}
		requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
		if want := []string{"wait w1:p1 " + messageLine}; !reflect.DeepEqual(herdr.sent, want) {
			t.Fatalf("sent %q", herdr.sent)
		}
		requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:n", Pane: "w1:p1", State: "idle", Outcome: OutcomeDelivered})
	})
	t.Run("stopped post has the name", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		herdr.agents = []agentwork.Observation{live("claude", "o", "w1:p1", "idle")}
		d.Records = []agentregister.Record{at(post("claude", "o", recipientName), "", "00"), at(post("claude", "n", "ply-new"), "w1:p1", "05")}
		requireOutcome(t, deliver(t, d), OutcomeNotDelivered, ReasonRecipientNotRunning)
		if len(herdr.sent) != 0 {
			t.Fatalf("sent %q", herdr.sent)
		}
	})
}

func TestChoiceReplyCanonicalJSON(t *testing.T) {
	question := "Bruk <server> & \"frontend\"? \\u2028\u2028\u2029 slutt"
	choices := []string{"Ja, bruk server", "Nei, bruk frontend", "ja", "Ja"}
	first, err := ChoiceReply(question, choices)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ChoiceReply(question, choices)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("questions share an ID")
	}
	lines := strings.Split(first, "\n")
	if len(lines) != 3 || lines[0] != "PLYAPP_REPLY_V1" || lines[2] != "END_PLYAPP_REPLY_V1" {
		t.Fatalf("unexpected envelope %q", first)
	}
	want := `^\{"id":"[a-z][a-z0-9-]{0,31}","question":` +
		regexp.QuoteMeta(`"Bruk <server> & \"frontend\"? \\u2028`+"\u2028\u2029"+` slutt","options":["Ja, bruk server","Nei, bruk frontend","ja","Ja"]}`) + "$"
	if !regexp.MustCompile(want).MatchString(lines[1]) {
		t.Fatalf("unexpected canonical JSON %q", lines[1])
	}
}

func TestChoiceReplyUTF8ByteLimit(t *testing.T) {
	question := strings.Repeat("😀", 240)
	choices := []string{strings.Repeat("😀", 120), "b"}
	reply, err := ChoiceReply(question, choices)
	if err != nil {
		t.Fatal(err)
	}
	choices[1] = strings.Repeat("b", 1600-len(reply)+1)
	reply, err = ChoiceReply(question, choices)
	if err != nil || len(reply) != 1600 {
		t.Fatalf("reply at limit: length %d, error %v", len(reply), err)
	}
	choices[1] += "b"
	if _, err := ChoiceReply(question, choices); err == nil || !strings.Contains(err.Error(), "1600 UTF-8 bytes") {
		t.Fatalf("reply above limit: %v", err)
	}
}

// resumeCall is one question to Resume: the post it was asked to start, the
// message and the line.
type resumeCall struct {
	post     agentregister.Record
	id, line string
}

// closedFixture is fixture with the recipient closed by Ply when it was done:
// Herdr shows no agent, its post carries the mark and it has no definition.
// Resume records what it is asked and answers with start.
func closedFixture(t *testing.T, start func() (Resumed, error)) (Delivery, *fakeHerdr, *[]resumeCall) {
	t.Helper()
	d, herdr, _ := fixture(t, "idle")
	herdr.agents = nil
	d.Records[0].RegisteredAt, d.Records[0].ResumeWorkspace = "2026-12-07T19:00:00Z", "w1"
	d.Defined = func(string) (bool, error) { return false, nil }
	calls := &[]resumeCall{}
	d.Resume = func(post agentregister.Record, id, line string) (func() (Resumed, error), string) {
		*calls = append(*calls, resumeCall{post, id, line})
		return start, ""
	}
	return d, herdr, calls
}

func TestDeliverToAClosedRecipientStartsItsSessionWithTheLine(t *testing.T) {
	started := 0
	var d Delivery
	d, herdr, calls := closedFixture(t, func() (Resumed, error) {
		started++
		// The attempt stands as unknown while the session starts.
		requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Outcome: OutcomeUnknown, Reason: ReasonSending})
		return Resumed{Session: "claude:s1", Pane: "w1:p7", State: "working"}, nil
	})
	got := deliver(t, d)
	requireOutcome(t, got, OutcomeDelivered, "")
	if got.Retry || started != 1 || len(herdr.sent) != 0 {
		t.Fatalf("result %+v after %d starts, sent %q", got, started, herdr.sent)
	}
	if want := []resumeCall{{d.Records[0], "ASSIGNMENT-1", messageLine}}; !reflect.DeepEqual(*calls, want) {
		t.Fatalf("resume asked %+v, want %+v", *calls, want)
	}
	requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p7", State: "working", Outcome: OutcomeDelivered})
	// A delivered message is never started for again.
	if again := deliver(t, d); again.Attempted || started != 1 {
		t.Fatalf("after delivered: %+v, %d starts", again, started)
	}
}

// Only the newest post with the name says whether the recipient is one Ply
// closed: a post without the mark, a newer post without it, or a definition,
// leaves the reasons as they were and asks for no start.
func TestDeliverStartsNoSessionUnlessTheNewestPostIsClosed(t *testing.T) {
	newer := func(marked bool) agentregister.Record {
		r := post("codex", "t2", recipientName)
		r.RegisteredAt = "2026-12-07T19:10:00Z"
		if marked {
			r.ResumeWorkspace = "w2"
		}
		return r
	}
	for name, tc := range map[string]struct {
		change func(*Delivery)
		reason string
	}{
		"no mark":                       {func(d *Delivery) { d.Records[0].ResumeWorkspace = "" }, ReasonRecipientGone},
		"a newer post without the mark": {func(d *Delivery) { d.Records = append(d.Records, newer(false)) }, ReasonRecipientGone},
		"a post of the same time without one": {func(d *Delivery) {
			r := newer(false)
			r.RegisteredAt = d.Records[0].RegisteredAt
			d.Records = append(d.Records, r)
		}, ReasonRecipientGone},
		"two marked posts of the same time": {func(d *Delivery) {
			r := newer(true)
			r.RegisteredAt = d.Records[0].RegisteredAt
			d.Records = append(d.Records, r)
		}, ReasonRecipientGone},
		"nothing that starts a session":  {func(d *Delivery) { d.Resume = nil }, ReasonRecipientGone},
		"the recipient has a definition": {func(d *Delivery) { d.Defined = func(string) (bool, error) { return true, nil } }, ReasonRecipientNotRunning},
		"definitions are not known":      {func(d *Delivery) { d.Defined = nil }, ReasonRecipientNotRunning},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, calls := closedFixture(t, func() (Resumed, error) {
				t.Error("started a session")
				return Resumed{}, nil
			})
			tc.change(&d)
			requireOutcome(t, deliver(t, d), OutcomeNotDelivered, tc.reason)
			if len(*calls) != 0 {
				t.Fatalf("resume asked %+v", *calls)
			}
			requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Outcome: OutcomeNotDelivered, Reason: tc.reason})
		})
	}
	t.Run("an older post without the mark", func(t *testing.T) {
		d, _, calls := closedFixture(t, func() (Resumed, error) { return Resumed{Session: "codex:t2", Pane: "w2:p3", State: "working"}, nil })
		d.Records = append(d.Records, newer(true))
		d.Records[0].ResumeWorkspace = ""
		requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
		if len(*calls) != 1 || (*calls)[0].post != d.Records[2] {
			t.Fatalf("resume asked %+v, want the newest post", *calls)
		}
	})
}

// Resume answers with a reason when the session cannot start: one that passes
// when a later attempt can start it, the lasting one when none can.
func TestDeliverToAClosedRecipientThatCannotStartNow(t *testing.T) {
	for _, tc := range []struct {
		reason string
		retry  bool
	}{{ReasonRecipientNotRunning, true}, {ReasonRecipientGone, false}} {
		t.Run(tc.reason, func(t *testing.T) {
			d, _, _ := closedFixture(t, nil)
			d.Resume = func(agentregister.Record, string, string) (func() (Resumed, error), string) { return nil, tc.reason }
			got := deliver(t, d)
			requireOutcome(t, got, OutcomeNotDelivered, tc.reason)
			if got.Retry != tc.retry {
				t.Fatalf("retry %v", got.Retry)
			}
			requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Outcome: OutcomeNotDelivered, Reason: tc.reason})
		})
	}
}

// A start that failed before the line was given to the tab sent nothing.
// After that the session may have got the line: the attempt is unknown. Either
// way the attempt keeps why the start failed and the pane of a tab it opened,
// so the sender finds the tab.
func TestDeliverToAClosedRecipientWhoseStartFails(t *testing.T) {
	for name, tc := range map[string]struct {
		err             error
		outcome, reason string
		logged          Attempt
	}{
		"before the line was given to the tab": {fmt.Errorf("%w: no shell", ErrNothingSent), OutcomeNotDelivered, ReasonRecipientGone,
			Attempt{Pane: "w1:p7", Error: "the tab did not get the line: no shell"}},
		"after the line was given to the tab": {errors.New("agent not observed"), OutcomeUnknown, ReasonWorkingNotObserved,
			Attempt{Pane: "w1:p7", Error: "agent not observed"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, _ := closedFixture(t, func() (Resumed, error) { return Resumed{Pane: "w1:p7"}, tc.err })
			got := deliver(t, d)
			requireOutcome(t, got, tc.outcome, tc.reason)
			if got.Retry {
				t.Fatal("a failed start is tried again by itself")
			}
			tc.logged.At, tc.logged.Outcome, tc.logged.Reason = "2026-12-07T19:30:00Z", tc.outcome, tc.reason
			requireLog(t, d, tc.logged)
		})
	}
}

// A session that started but was not shown working within the start's
// budget may stand at a dialog of its own with the line not taken.
func TestDeliverToAClosedRecipientNotShownWorkingIsUnknown(t *testing.T) {
	d, _, _ := closedFixture(t, func() (Resumed, error) { return Resumed{Session: "codex:t2", Pane: "w2:p3", State: "idle"}, nil })
	got := deliver(t, d)
	requireOutcome(t, got, OutcomeUnknown, ReasonWorkingNotObserved)
	requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "codex:t2", Pane: "w2:p3", State: "idle", Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved})
}

// A started session whose start ended uncertain has the message when the
// recipient has taken it, or taken it and marked it done: it is delivered.
// A take by another session leaves it unknown.
func TestDeliverToAClosedRecipientThatTookTheMessageIsDelivered(t *testing.T) {
	for _, c := range []struct {
		name, actor     string
		done            bool
		outcome, reason string
		state           assignment.State
	}{
		{"taken by the recipient", "claude:s1", false, OutcomeDelivered, "", assignment.StateTaken},
		{"done by the recipient", "claude:s1", true, OutcomeDelivered, "", assignment.StateDone},
		{"taken by another session", "claude:s9", false, OutcomeUnknown, ReasonWorkingNotObserved, assignment.StateTaken},
	} {
		t.Run(c.name, func(t *testing.T) {
			var d Delivery
			d, _, _ = closedFixture(t, func() (Resumed, error) {
				store := assignment.Open(d.Dir)
				taken, err := store.Take("ASSIGNMENT-1", 0, c.actor)
				if err != nil {
					t.Fatal(err)
				}
				if c.done {
					if _, err := store.Done("ASSIGNMENT-1", taken.Holder.Claim); err != nil {
						t.Fatal(err)
					}
				}
				return Resumed{Session: "claude:s1", Pane: "w1:p7", State: "idle"}, nil
			})
			got := deliver(t, d)
			requireOutcome(t, got, c.outcome, c.reason)
			if got.State != c.state || got.Retry {
				t.Fatalf("result %+v, want state %s without retry", got, c.state)
			}
		})
	}
}

// A message bound to a session (SessionRef) is delivered by an uncertain
// start only when that session took it, not another session registered
// with the recipient's name.
func TestDeliverOfABoundMessageCountsOnlyTheBoundSessionsTake(t *testing.T) {
	for _, c := range []struct {
		actor           string
		outcome, reason string
	}{
		{"claude:s1", OutcomeDelivered, ""},
		{"claude:s2", OutcomeUnknown, ReasonWorkingNotObserved},
	} {
		t.Run(c.actor, func(t *testing.T) {
			var d Delivery
			d, _, _ = closedFixture(t, func() (Resumed, error) {
				if _, err := assignment.Open(d.Dir).Take("ASSIGNMENT-2", 0, c.actor); err != nil {
					t.Fatal(err)
				}
				return Resumed{Pane: "w1:p7", State: "idle"}, nil
			})
			other := post("claude", "s2", recipientName)
			other.RegisteredAt = "2026-12-07T18:00:00Z"
			d.Records = append(d.Records, other)
			if _, err := assignment.Open(d.Dir).AddMessage("Bundet", "text\n", []string{"ply-planner"}, nil, recipientName, "ply:input-answer", SessionRef("claude:s1")); err != nil {
				t.Fatal(err)
			}
			got, err := d.Deliver("ASSIGNMENT-2")
			if err != nil {
				t.Fatal(err)
			}
			requireOutcome(t, got, c.outcome, c.reason)
		})
	}
}

// A start for a message bound to a session that Herdr shows as another
// session gave the line to that one: it is not delivered to the bound
// session, also when the other one works.
func TestDeliverOfABoundMessageStartedAsAnotherSessionIsNotDelivered(t *testing.T) {
	d, _, _ := closedFixture(t, func() (Resumed, error) {
		return Resumed{Session: "claude:s2", Pane: "w1:p7", State: "working"}, nil
	})
	if _, err := assignment.Open(d.Dir).AddMessage("Bundet", "text\n", []string{"ply-planner"}, nil, recipientName, "ply:input-answer", SessionRef("claude:s1")); err != nil {
		t.Fatal(err)
	}
	got, err := d.Deliver("ASSIGNMENT-2")
	if err != nil {
		t.Fatal(err)
	}
	requireOutcome(t, got, OutcomeUnknown, ReasonWorkingNotObserved)
	if got.State != assignment.StateAvailable || got.Attempt.Session != "claude:s2" {
		t.Fatalf("result %+v", got)
	}
}

func TestTwoDeliveriesToAClosedRecipientAtOnceStartOneSession(t *testing.T) {
	started := 0
	var d Delivery
	var second Result
	d, _, _ = closedFixture(t, func() (Resumed, error) {
		started++
		if started == 1 {
			second = deliver(t, d)
		}
		return Resumed{Session: "claude:s1", Pane: "w1:p7", State: "working"}, nil
	})
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	requireOutcome(t, second, OutcomeNotDelivered, ReasonDeliveryInProgress)
	if started != 1 {
		t.Fatalf("%d starts", started)
	}
}

func TestLockRecipientRefusesANameThatIsNotAnAgentName(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"../outside", "a/b", "", "Upper"} {
		if lock, err := LockRecipient(dir, name); err == nil {
			_ = lock.Release()
			t.Fatalf("LockRecipient(%q) took a lock", name)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "outside.lock")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a lock file was made outside the delivery directory: %v", err)
	}
}

// A message with a SessionRef is delivered only to that session, on every
// attempt: another live session with the name gets nothing, and only the
// bound session is started again when it was closed.
func TestDeliverToABoundSessionOnly(t *testing.T) {
	bound := func(t *testing.T, d Delivery, actor string) {
		t.Helper()
		store := assignment.Open(d.Dir)
		if _, err := store.AddMessage("Bundet", "text\n", []string{"ply-planner"}, nil, recipientName, "ply:input-answer", SessionRef(actor)); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("another live session with the name", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		bound(t, d, "claude:s0")
		d.Records = append(d.Records, post("claude", "s0", recipientName))
		got, err := d.Deliver("ASSIGNMENT-2")
		if err != nil || got.Outcome != OutcomeNotDelivered || got.Reason != ReasonRecipientNotRunning || len(herdr.sent) != 0 {
			t.Fatalf("result %+v %v, sent %q", got, err, herdr.sent)
		}
	})
	t.Run("the bound session is live", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		bound(t, d, "claude:s1")
		got, err := d.Deliver("ASSIGNMENT-2")
		if err != nil || got.Outcome != OutcomeDelivered || len(herdr.sent) != 1 {
			t.Fatalf("result %+v %v, sent %q", got, err, herdr.sent)
		}
	})
	// A newer session with the name took the bound session's pane while Herdr
	// still shows the old session ID there: Bind gives the pane to the newer
	// post, so the bound session does not run and nothing is sent.
	t.Run("a newer session took the pane", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		bound(t, d, "claude:s1")
		taker := post("claude", "s2", recipientName)
		d.Records[0].RegisteredPane, d.Records[0].RegisteredAt = "w1:p1", "2026-12-07T19:00:00Z"
		taker.RegisteredPane, taker.RegisteredAt = "w1:p1", "2026-12-07T19:05:00Z"
		d.Records = append(d.Records, taker)
		got, err := d.Deliver("ASSIGNMENT-2")
		if err != nil || got.Outcome != OutcomeNotDelivered || got.Reason != ReasonRecipientNotRunning || len(herdr.sent) != 0 {
			t.Fatalf("result %+v %v, sent %q", got, err, herdr.sent)
		}
	})
	t.Run("a closed newest post of another session", func(t *testing.T) {
		d, _, calls := closedFixture(t, func() (Resumed, error) {
			t.Error("started a session")
			return Resumed{}, nil
		})
		bound(t, d, "claude:s0")
		got, err := d.Deliver("ASSIGNMENT-2")
		if err != nil || got.Outcome != OutcomeNotDelivered || got.Reason != ReasonRecipientNotRegistered || len(*calls) != 0 {
			t.Fatalf("result %+v %v, resume asked %+v", got, err, *calls)
		}
	})
}

func TestFreshMessageToResumableDelegateGetsFortyEightHours(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		store := agentregister.OpenState(dir, time.Now)
		post, err := store.Put(agentregister.Record{Actor: "claude:s1", Name: "delegate", Role: agentregister.RoleDelegate, Project: "a", Provider: "claude", Cwd: dir, StartedBy: agentregister.StartedByPly})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetResume(post.Actor, "ws"); err != nil {
			t.Fatal(err)
		}
		empty := func() agentregister.Herdr { return agentregister.Herdr{Agents: []agentregister.LiveAgent{}} }
		if _, err := store.WithObservedAbsence(empty, true, func([]agentregister.Record) {}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(72 * time.Hour)
		messages := assignment.Open(filepath.Join(dir, "assignments"))
		message, err := messages.AddMessage("T", "x", []string{"r"}, nil, post.Name, "planner")
		if err != nil {
			t.Fatal(err)
		}
		clean := func(want int) {
			t.Helper()
			cutoff := time.Now().Add(-48 * time.Hour)
			_, err := store.WithObservedAbsence(empty, true, func(records []agentregister.Record) {
				recipients := map[string][]agentregister.Record{post.Name: records}
				removed, err := messages.RemoveExpired(cutoff, func(a assignment.Assignment) bool { return ExpiredRecipient(a, post.Project, recipients, cutoff) }, true)
				if err != nil || removed.Unanswered != want {
					t.Fatalf("clean at %s: removed %+v, want %d unanswered, error %v", time.Now(), removed, want, err)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if messages.Stored(message.ID) != (want == 0) {
				t.Fatalf("message stored after removing %d", want)
			}
		}
		clean(0)
		time.Sleep(48 * time.Hour)
		clean(0)
		time.Sleep(time.Nanosecond)
		clean(1)
	})
}
