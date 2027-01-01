package agentmessage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
)

// transientReasons are the reasons Ply tries again after by itself.
var transientReasons = []string{ReasonDeliveryInProgress, ReasonHerdrUnavailable, ReasonRecipientNotRunning, ReasonRecipientAmbiguous,
	ReasonRecipientBlocked, ReasonRecipientStateUnknown, ReasonRecipientWorking, ReasonInputHasText, ReasonInputUnreadable, ReasonSessionNotBound}

// writeLog replaces the delivery log of id with attempts.
func writeLog(t *testing.T, d Delivery, id string, attempts ...Attempt) {
	t.Helper()
	contents, err := json.Marshal(map[string]any{"attempts": attempts})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(d.Dir, ".delivery", id+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, contents, 0o644); err != nil {
		t.Fatal(err)
	}
}

func addMessage(t *testing.T, store assignment.Store, to string) string {
	t.Helper()
	added, err := store.AddMessage("Neste", "text\n", []string{"ply-planner"}, nil, to, "plyapp-plan")
	if err != nil {
		t.Fatal(err)
	}
	return added.ID
}

func deliverPending(t *testing.T, d Delivery) []Pending {
	t.Helper()
	pending, err := d.DeliverPending(nil)
	if err != nil {
		t.Fatal(err)
	}
	return pending
}

func statusOf(t *testing.T, d Delivery, id string) Status {
	t.Helper()
	list, err := assignment.Open(d.Dir).ListAll(assignment.Filter{View: assignment.ViewAll})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		if item.ID == id {
			status, err := StatusOf(d.Dir, item)
			if err != nil {
				t.Fatal(err)
			}
			return status
		}
	}
	t.Fatalf("%s is not listed", id)
	return Status{}
}

const earlier = "2026-12-07T19:00:00Z"

func TestDeliverPendingTriesAgainAfterEveryReasonThatPasses(t *testing.T) {
	for _, reason := range transientReasons {
		t.Run(reason, func(t *testing.T) {
			d, herdr, _ := fixture(t, "idle")
			writeLog(t, d, "ASSIGNMENT-1", Attempt{At: earlier, Outcome: OutcomeNotDelivered, Reason: reason})
			if !Retries([]Attempt{{At: earlier, Outcome: OutcomeNotDelivered, Reason: reason}}) {
				t.Fatal("Retries is false")
			}
			want := []Pending{{ID: "ASSIGNMENT-1", To: recipientName, From: "plyapp-plan", Attempted: true, Outcome: OutcomeDelivered, Session: "claude:s1", Pane: "w1:p1"}}
			if got := deliverPending(t, d); !reflect.DeepEqual(got, want) || len(herdr.sent) != 1 {
				t.Fatalf("pending %+v, sent %q", got, herdr.sent)
			}
			requireLog(t, d, Attempt{At: earlier, Outcome: OutcomeNotDelivered, Reason: reason},
				Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeDelivered})
		})
	}
	t.Run("no attempt logged", func(t *testing.T) {
		d, herdr, _ := fixture(t, "idle")
		if got := deliverPending(t, d); len(got) != 1 || !got[0].Attempted || got[0].Outcome != OutcomeDelivered || len(herdr.sent) != 1 {
			t.Fatalf("pending %+v, sent %q", got, herdr.sent)
		}
	})
}

// A lasting reason needs the sender, an unknown message is repeated once,
// and what this version does not know is never sent by itself.
func TestDeliverPendingLeavesWhatDoesNotPassByItself(t *testing.T) {
	for name, attempts := range map[string][]Attempt{
		"delivered":                          {{Outcome: OutcomeDelivered}},
		"unknown after the repeat":           {{Outcome: OutcomeUnknown, Reason: ReasonNotInQueue}, {Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved, Repeat: true}},
		"unknown after a repeat that waited": {{Outcome: OutcomeUnknown, Reason: ReasonNotInQueue}, {Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText, Repeat: true}, {Outcome: OutcomeUnknown, Reason: ReasonInputStillHasMessage}},
		"unknown of a later version":         {{Outcome: OutcomeUnknown, Reason: "new_reason"}},
		"project changed":                    {{Outcome: OutcomeNotDelivered, Reason: ReasonRecipientProjectChanged}},
		"reason of a later version":          {{Outcome: OutcomeNotDelivered, Reason: "new_reason"}},
		"outcome of a later one":             {{Outcome: "postponed", Reason: ReasonInputHasText}},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "idle")
			for i := range attempts {
				attempts[i].At = earlier
			}
			writeLog(t, d, "ASSIGNMENT-1", attempts...)
			if got := deliverPending(t, d); len(got) != 0 || len(herdr.sent) != 0 || Retries(attempts) {
				t.Fatalf("pending %+v, sent %q", got, herdr.sent)
			}
			requireLog(t, d, attempts...)
		})
	}
	t.Run("taken, to owner and not a message", func(t *testing.T) {
		d, herdr, store := fixture(t, "idle")
		writeLog(t, d, "ASSIGNMENT-1", Attempt{At: earlier, Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText})
		if _, err := store.Take("ASSIGNMENT-1", 0, "claude:s1"); err != nil {
			t.Fatal(err)
		}
		addMessage(t, store, agentregister.OwnerName)
		if _, err := store.Add("Vanlig", "text\n", []string{"ply"}, nil); err != nil {
			t.Fatal(err)
		}
		if got := deliverPending(t, d); len(got) != 0 || len(herdr.sent) != 0 {
			t.Fatalf("pending %+v, sent %q", got, herdr.sent)
		}
	})
}

// The oldest message goes first. When one to a recipient is not delivered,
// the later ones to it wait for the next run; other recipients are tried.
func TestDeliverPendingKeepsTheOrderPerRecipient(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	second, toOther, third := addMessage(t, store, recipientName), addMessage(t, store, "other"), addMessage(t, store, recipientName)
	herdr.screen = claudeTyped
	want := []Pending{
		{ID: "ASSIGNMENT-1", To: recipientName, From: "plyapp-plan", Attempted: true, Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText, Retry: true, Session: "claude:s1", Pane: "w1:p1"},
		{ID: second, To: recipientName, From: "plyapp-plan", Outcome: OutcomeNone, Retry: true},
		{ID: toOther, To: "other", From: "plyapp-plan", Attempted: true, Outcome: OutcomeNotDelivered, Reason: ReasonRecipientNotRunning, Retry: true},
		{ID: third, To: recipientName, From: "plyapp-plan", Outcome: OutcomeNone, Retry: true},
	}
	if got := deliverPending(t, d); !reflect.DeepEqual(got, want) || len(herdr.sent) != 0 {
		t.Fatalf("pending %+v\nwant %+v, sent %q", got, want, herdr.sent)
	}
	// The field of the recipient was read for its first message only.
	if len(herdr.reads) != 1 {
		t.Fatalf("reads %v", herdr.reads)
	}
	if log, err := Log(d.Dir, second); err != nil || len(log) != 0 {
		t.Fatalf("log of a message that waited: %+v, %v", log, err)
	}

	herdr.screen = claudeEmpty
	got := deliverPending(t, d)
	for i, id := range []string{"ASSIGNMENT-1", second, toOther, third} {
		delivered := id != toOther
		if got[i].ID != id || !got[i].Attempted || (got[i].Outcome == OutcomeDelivered) != delivered || got[i].Retry == delivered {
			t.Fatalf("pending %+v", got)
		}
	}
	line := func(id string) string {
		return "wait w1:p1 plyapp-plan: message " + id + ": Neste. Run: ply assignment show " + id + " --project ply"
	}
	if want := []string{"wait w1:p1 " + messageLine, line(second), line(third)}; !reflect.DeepEqual(herdr.sent, want) {
		t.Fatalf("sent %q", herdr.sent)
	}
	if got := deliverPending(t, d); len(got) != 1 || got[0].ID != toOther {
		t.Fatalf("pending after delivery %+v", got)
	}
}

func TestDeliverPendingReportsTheAttemptAndWaitsWhenNoticeFails(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	second := addMessage(t, store, recipientName)
	herdr.agents = nil
	d.Defined = func(string) (bool, error) { return false, nil }
	noticeErr := errors.New("notice could not be stored")
	d.OnStopped = func(assignment.Assignment, Attempt) error { return noticeErr }
	got, err := d.DeliverPending(nil)
	if !errors.Is(err, noticeErr) || len(got) != 2 ||
		!got[0].Attempted || got[0].Reason != ReasonRecipientGone || got[0].Retry ||
		got[1].ID != second || got[1].Attempted || !got[1].Retry {
		t.Fatalf("pending %+v, error %v", got, err)
	}
}

// A run that ends like the last attempt adds no attempt: the log keeps when
// it was last checked. Deliver by hand always logs.
func TestDeliverPendingLogsARepeatedResultOnce(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	herdr.screen = claudeTyped
	at := func(minutes int) { d.Now = func() time.Time { return now.Add(time.Duration(minutes) * time.Minute) } }
	first := Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText}
	deliverPending(t, d)
	requireLog(t, d, first)
	if got, want := statusOf(t, d, "ASSIGNMENT-1"), (Status{Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText, At: first.At, LastCheckedAt: first.At, Attempts: 1, Retry: true}); got != want {
		t.Fatalf("status %+v", got)
	}

	at(15)
	if got := deliverPending(t, d); len(got) != 1 || !got[0].Attempted || got[0].Reason != ReasonInputHasText {
		t.Fatalf("pending %+v", got)
	}
	requireLog(t, d, first)
	if got := statusOf(t, d, "ASSIGNMENT-1"); got.At != first.At || got.LastCheckedAt != "2026-12-07T19:45:00Z" || got.Attempts != 1 {
		t.Fatalf("status %+v", got)
	}

	at(30)
	herdr.agents[0].Status = "blocked"
	deliverPending(t, d)
	blocked := Attempt{At: "2026-12-07T20:00:00Z", Session: "claude:s1", Pane: "w1:p1", State: "blocked", Outcome: OutcomeNotDelivered, Reason: ReasonRecipientBlocked}
	requireLog(t, d, first, blocked)
	if got := statusOf(t, d, "ASSIGNMENT-1"); got.At != blocked.At || got.LastCheckedAt != blocked.At || got.Attempts != 2 {
		t.Fatalf("status %+v", got)
	}

	at(31)
	requireOutcome(t, deliver(t, d), OutcomeNotDelivered, ReasonRecipientBlocked)
	again := blocked
	again.At = "2026-12-07T20:01:00Z"
	requireLog(t, d, first, blocked, again)
}

// A recipient without a post is a lasting reason: Ply does not try again by
// itself, also when an agent registers with the name later. The list, the
// run and deliver by hand agree.
func TestDeliverPendingNeverTriesARecipientWithoutAPostAgain(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	records := d.Records
	d.Records = records[1:]
	want := []Pending{{ID: "ASSIGNMENT-1", To: recipientName, From: "plyapp-plan", Attempted: true, Outcome: OutcomeNotDelivered, Reason: ReasonRecipientNotRegistered}}
	if got := deliverPending(t, d); !reflect.DeepEqual(got, want) {
		t.Fatalf("pending %+v", got)
	}
	d.Records = records
	if got := statusOf(t, d, "ASSIGNMENT-1"); got.Retry || got.Reason != ReasonRecipientNotRegistered {
		t.Fatalf("status %+v", got)
	}
	if got := deliverPending(t, d); len(got) != 0 || len(herdr.sent) != 0 {
		t.Fatalf("pending after the name registered %+v, sent %q", got, herdr.sent)
	}
	if got := deliver(t, d); got.Outcome != OutcomeDelivered || len(herdr.sent) != 1 {
		t.Fatalf("deliver by hand %+v, sent %q", got, herdr.sent)
	}
}

// The decision to try again is made under the recipient's lock, from the log
// as it stands there: a lasting reason and what is delivered are never sent by
// an automatic delivery, also the first one of a send that a run got ahead of,
// and what may have been sent is repeated only by DeliverPending.
func TestAnAutomaticDeliveryDecidesFromTheLogUnderTheLock(t *testing.T) {
	for name, last := range map[string]Attempt{
		"unknown":                  {Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved},
		"crashed while sending":    {Outcome: OutcomeUnknown, Reason: ReasonSending},
		"unknown after the repeat": {Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved, Repeat: true},
		"project changed":          {Outcome: OutcomeNotDelivered, Reason: ReasonRecipientProjectChanged},
		"not registered":           {Outcome: OutcomeNotDelivered, Reason: ReasonRecipientNotRegistered},
		"delivered":                {Outcome: OutcomeDelivered},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "idle")
			last.At = earlier
			writeLog(t, d, "ASSIGNMENT-1", last)
			got, err := d.DeliverWaiting("ASSIGNMENT-1")
			if err != nil || got.Attempted || got.Retry != Retries([]Attempt{last}) || got.Outcome != last.Outcome || got.Reason != last.Reason || len(herdr.sent) != 0 {
				t.Fatalf("result %+v, %v, sent %q", got, err, herdr.sent)
			}
			requireLog(t, d, last)
		})
	}
	for name, attempts := range map[string][]Attempt{
		"nothing logged":       nil,
		"a reason that passes": {{At: earlier, Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText}},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, _ := fixture(t, "idle")
			if attempts != nil {
				writeLog(t, d, "ASSIGNMENT-1", attempts...)
			}
			got, err := d.DeliverWaiting("ASSIGNMENT-1")
			if err != nil || !got.Attempted || got.Outcome != OutcomeDelivered || len(herdr.sent) != 1 {
				t.Fatalf("result %+v, %v, sent %q", got, err, herdr.sent)
			}
		})
	}
}

// Every attempt reads the register again: a post that changed while the run
// handled other messages decides the later ones, and a register that cannot
// be read fails the message without anything sent.
func TestDeliverPendingReadsTheRegisterForEachAttempt(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	second := addMessage(t, store, recipientName)
	renamed := []agentregister.Record{post("claude", "s1", "ply-renamed"), post("claude", "s0", recipientName)}
	reads := 0
	d.Register = func() ([]agentregister.Record, error) {
		reads++
		if reads == 1 {
			return d.Records, nil
		}
		return renamed, nil
	}
	got := deliverPending(t, d)
	if len(got) != 2 || got[0].Outcome != OutcomeDelivered || got[1].ID != second || got[1].Outcome != OutcomeNotDelivered || got[1].Reason != ReasonRecipientNotRunning {
		t.Fatalf("pending %+v", got)
	}
	if reads != 2 || len(herdr.sent) != 1 {
		t.Fatalf("%d register reads, sent %q", reads, herdr.sent)
	}

	d, herdr, _ = fixture(t, "idle")
	broken := &agentregister.Error{Class: agentregister.ClassIOError, Detail: "a post cannot be read"}
	d.Register = func() ([]agentregister.Record, error) { return nil, broken }
	pending, err := d.DeliverPending(nil)
	if !errors.Is(err, broken) || len(pending) != 0 || len(herdr.sent) != 0 {
		t.Fatalf("pending %+v, %v, sent %q", pending, err, herdr.sent)
	}
	if log, err := Log(d.Dir, "ASSIGNMENT-1"); err != nil || len(log) != 0 {
		t.Fatalf("log %+v, %v", log, err)
	}
}

// The caller hears of each delivery when it is made, before the next message
// is tried.
func TestDeliverPendingReportsEachDeliveryWhenItIsMade(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	second := addMessage(t, store, recipientName)
	var events []string
	_, err := d.DeliverPending(func(p Pending) {
		events = append(events, fmt.Sprintf("%s %s %s after %d sent", p.ID, p.Session, p.Pane, len(herdr.sent)))
	})
	if want := []string{"ASSIGNMENT-1 claude:s1 w1:p1 after 1 sent", second + " claude:s1 w1:p1 after 2 sent"}; err != nil || !reflect.DeepEqual(events, want) {
		t.Fatalf("events %q, %v", events, err)
	}
	// What is not delivered is not reported.
	d, herdr, _ = fixture(t, "idle")
	herdr.screen = claudeTyped
	if _, err := d.DeliverPending(func(p Pending) { t.Errorf("reported %+v", p) }); err != nil {
		t.Fatal(err)
	}
}

// One message whose log cannot be read fails the run after the others were
// tried.
func TestDeliverPendingTriesTheOthersWhenOneLogCannotBeRead(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	second := addMessage(t, store, recipientName)
	if err := os.MkdirAll(filepath.Join(d.Dir, ".delivery"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.Dir, ".delivery", "ASSIGNMENT-1.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := d.DeliverPending(nil)
	var e *assignment.Error
	if !errors.As(err, &e) || e.Class != ClassDeliveryInvalid {
		t.Fatalf("error %v", err)
	}
	if len(got) != 1 || got[0].ID != second || got[0].Outcome != OutcomeDelivered || len(herdr.sent) != 1 {
		t.Fatalf("pending %+v, sent %q", got, herdr.sent)
	}
}

func TestStatusOfAMessage(t *testing.T) {
	d, _, store := fixture(t, "idle")
	if got, want := statusOf(t, d, "ASSIGNMENT-1"), (Status{Outcome: OutcomeNone, Retry: true}); got != want {
		t.Fatalf("no attempt: %+v", got)
	}
	toOwner := addMessage(t, store, agentregister.OwnerName)
	if got := statusOf(t, d, toOwner); got.Outcome != OutcomeStoredForOwner || got.At == "" || got.Retry || got.Attempts != 0 {
		t.Fatalf("to owner: %+v", got)
	}
	for name, tc := range map[string]struct {
		last  Attempt
		retry bool
	}{
		"waits":     {Attempt{At: earlier, Outcome: OutcomeNotDelivered, Reason: ReasonRecipientBlocked}, true},
		"unknown":   {Attempt{At: earlier, Outcome: OutcomeUnknown, Reason: ReasonNotInQueue}, true},
		"repeated":  {Attempt{At: earlier, Outcome: OutcomeUnknown, Reason: ReasonNotInQueue, Repeat: true}, false},
		"delivered": {Attempt{At: earlier, Outcome: OutcomeDelivered}, false},
	} {
		writeLog(t, d, "ASSIGNMENT-1", Attempt{At: "2026-12-07T18:00:00Z", Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText}, tc.last)
		want := Status{Outcome: tc.last.Outcome, Reason: tc.last.Reason, At: earlier, LastCheckedAt: earlier, Attempts: 2, Retry: tc.retry}
		if got := statusOf(t, d, "ASSIGNMENT-1"); got != want {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	// Ply tries nothing for a message that is taken.
	writeLog(t, d, "ASSIGNMENT-1", Attempt{At: earlier, Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText})
	if _, err := store.Take("ASSIGNMENT-1", 0, "claude:s1"); err != nil {
		t.Fatal(err)
	}
	if got := statusOf(t, d, "ASSIGNMENT-1"); got.Retry || got.Outcome != OutcomeNotDelivered {
		t.Fatalf("taken: %+v", got)
	}
}

// Deliver says whether Ply tries again by itself.
func TestDeliverReportsWhetherPlyTriesAgain(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	herdr.screen = claudeTyped
	if got := deliver(t, d); !got.Retry {
		t.Fatalf("after input_has_text: %+v", got)
	}
	herdr.screen, herdr.waitErr = claudeEmpty, os.ErrDeadlineExceeded
	if got := deliver(t, d); !got.Retry || got.Outcome != OutcomeUnknown {
		t.Fatalf("after unknown: %+v", got)
	}
	if got := deliverPending(t, d); len(got) != 1 || got[0].Retry || got[0].Outcome != OutcomeUnknown {
		t.Fatalf("after the repeat: %+v", got)
	}
	herdr.waitErr = nil
	if got := deliver(t, d); got.Retry || got.Outcome != OutcomeDelivered {
		t.Fatalf("after delivered: %+v", got)
	}
}

// The outcome of an attempt is logged with the time it was written, so a
// reader that saw the attempt stand as unknown while the line was sent finds
// the final outcome later than what it saw.
func TestTheFinalOutcomeOfAnAttemptHasItsOwnTime(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	herdr.beforeSend = func() {
		requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeUnknown, Reason: ReasonSending})
		d.Sleep(5 * time.Second)
	}
	got := deliver(t, d)
	requireOutcome(t, got, OutcomeDelivered, "")
	if got.At != "2026-12-07T19:30:05Z" {
		t.Fatalf("result at %s", got.At)
	}
	requireLog(t, d, Attempt{At: "2026-12-07T19:30:05Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeDelivered})
	if got := statusOf(t, d, "ASSIGNMENT-1"); got.At != "2026-12-07T19:30:05Z" || got.Attempts != 1 {
		t.Fatalf("status %+v", got)
	}
}

// An automatic delivery that finds the recipient's lock held answers from the
// log: a message that already stands as repeated unknown, delivered or with
// a lasting reason is not said to be tried again. Only a message that still
// waits, also for its repeat, is in progress.
func TestAnAutomaticDeliveryAnswersFromTheLogWhenTheLockIsHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		logged          []Attempt
		outcome, reason string
		attempted       bool
		retry           bool
	}{
		"repeated":       {[]Attempt{{At: earlier, Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved, Repeat: true}}, OutcomeUnknown, ReasonWorkingNotObserved, false, false},
		"unknown":        {[]Attempt{{At: earlier, Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved}}, OutcomeNotDelivered, ReasonDeliveryInProgress, true, true},
		"delivered":      {[]Attempt{{At: earlier, Outcome: OutcomeDelivered}}, OutcomeDelivered, "", false, false},
		"lasting reason": {[]Attempt{{At: earlier, Outcome: OutcomeNotDelivered, Reason: ReasonRecipientProjectChanged}}, OutcomeNotDelivered, ReasonRecipientProjectChanged, false, false},
		"waits":          {[]Attempt{{At: earlier, Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText}}, OutcomeNotDelivered, ReasonDeliveryInProgress, true, true},
		"nothing logged": {nil, OutcomeNotDelivered, ReasonDeliveryInProgress, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			d, herdr, store := fixture(t, "idle")
			if tc.logged != nil {
				writeLog(t, d, "ASSIGNMENT-1", tc.logged...)
			}
			second := addMessage(t, store, recipientName)
			var got Result
			herdr.beforeSend = func() {
				// The delivery of the second message holds the recipient's lock.
				other := d
				other.Herdr = &fakeHerdr{agents: herdr.agents, screen: claudeEmpty}
				result, err := other.DeliverWaiting("ASSIGNMENT-1")
				if err != nil || len(other.Herdr.(*fakeHerdr).sent) != 0 {
					t.Errorf("under a held lock: %v, sent %q", err, other.Herdr.(*fakeHerdr).sent)
				}
				got = result
			}
			if result, err := d.Deliver(second); err != nil || result.Outcome != OutcomeDelivered {
				t.Fatalf("second message %+v, %v", result, err)
			}
			if got.Outcome != tc.outcome || got.Reason != tc.reason || got.Attempted != tc.attempted || got.Retry != tc.retry || got.State != assignment.StateAvailable {
				t.Fatalf("result %+v", got)
			}
			if log, err := Log(d.Dir, "ASSIGNMENT-1"); err != nil || !reflect.DeepEqual(log, tc.logged) {
				t.Fatalf("log %+v, %v", log, err)
			}
		})
	}
}

// An attempt that stops before anything is sent is also logged with the time
// its result was written, not the time it started: reading the field again
// took the time in between.
func TestAnAttemptThatSendsNothingIsLoggedWhenItsResultIsWritten(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	herdr.screen = "user@host % \r\n"
	got := deliver(t, d)
	requireOutcome(t, got, OutcomeNotDelivered, ReasonInputUnreadable)
	written := now.Add(fieldSettle).UTC().Format(timeLayout)
	if got.At != written || len(herdr.sent) != 0 {
		t.Fatalf("result at %s, want %s; sent %q", got.At, written, herdr.sent)
	}
	if got := statusOf(t, d, "ASSIGNMENT-1"); got.At != written || got.LastCheckedAt != written {
		t.Fatalf("status %+v, want at %s", got, written)
	}
	// A run that ends the same way keeps the attempt and moves last_checked_at
	// to the time its own result was written.
	clock := now.Add(15 * time.Minute)
	d.Now, d.Sleep = func() time.Time { return clock }, func(step time.Duration) { clock = clock.Add(step) }
	deliverPending(t, d)
	if got := statusOf(t, d, "ASSIGNMENT-1"); got.At != written || got.LastCheckedAt != "2026-12-07T19:45:02Z" || got.Attempts != 1 {
		t.Fatalf("status after the run %+v", got)
	}
}

func TestStatusOfAMessageRemovedWithItsLogIsNotFound(t *testing.T) {
	d, _, store := fixture(t, "idle")
	list, err := store.ListAll(assignment.Filter{})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("list %+v %v", list, err)
	}
	if err := os.Remove(filepath.Join(d.Dir, "ASSIGNMENT-1.json")); err != nil {
		t.Fatal(err)
	}
	_, err = StatusOf(d.Dir, list.Items[0])
	var notFound *assignment.Error
	if !errors.As(err, &notFound) || notFound.Class != assignment.ClassNotFound || notFound.Detail != "ASSIGNMENT-1" {
		t.Fatalf("status of a removed message: %v", err)
	}
}

func TestDeliverPendingDoesNotHoldANewMessageBehindOneBoundToAnotherSession(t *testing.T) {
	d, herdr, store := fixture(t, "idle")
	writeLog(t, d, "ASSIGNMENT-1", Attempt{At: "2026-12-31T18:00:00Z", Outcome: OutcomeDelivered})
	bound, err := store.AddMessage("Bundet", "text\n", []string{"ply-planner"}, nil, recipientName, "ply:input-answer", SessionRef("claude:s0"))
	if err != nil {
		t.Fatal(err)
	}
	d.Records = append(d.Records, post("claude", "s0", recipientName))
	unbound := addMessage(t, store, recipientName)
	got := deliverPending(t, d)
	if len(got) != 2 || got[0].ID != bound.ID || got[0].Outcome != OutcomeNotDelivered || got[1].ID != unbound || got[1].Outcome != OutcomeDelivered || len(herdr.sent) != 1 {
		t.Fatalf("pending %+v, sent %q", got, herdr.sent)
	}
}

// uncertainReasons are the reasons of an unknown attempt after which the line
// may or may not have reached the recipient.
var uncertainReasons = []string{ReasonSending, ReasonWorkingNotObserved, ReasonPromptFailed, ReasonNotInQueue, ReasonAlreadyOnScreen,
	ReasonInputMessageNotObserved, ReasonTabFailed, ReasonInputStillHasMessage, ReasonInputUnreadable}

// A message whose delivery is unknown and that its recipient has not taken
// is sent once more when the recipient is idle or done with an empty field
// (ASSIGNMENT-12902 waited three hours): at worst it gets the line twice.
func TestDeliverPendingRepeatsAnUnknownMessageOnceWhenTheRecipientIsFree(t *testing.T) {
	for _, reason := range uncertainReasons {
		for _, state := range []string{"idle", "done"} {
			t.Run(reason+" "+state, func(t *testing.T) {
				d, herdr, _ := fixture(t, state)
				unknown := Attempt{At: earlier, Session: "claude:s1", Pane: "w1:p1", State: "working", Outcome: OutcomeUnknown, Reason: reason}
				writeLog(t, d, "ASSIGNMENT-1", unknown)
				if got := statusOf(t, d, "ASSIGNMENT-1"); !got.Retry {
					t.Fatalf("status %+v", got)
				}
				want := []Pending{{ID: "ASSIGNMENT-1", To: recipientName, From: "plyapp-plan", Attempted: true, Outcome: OutcomeDelivered, Session: "claude:s1", Pane: "w1:p1"}}
				if got := deliverPending(t, d); !reflect.DeepEqual(got, want) || !reflect.DeepEqual(herdr.sent, []string{"wait w1:p1 " + messageLine}) {
					t.Fatalf("pending %+v, sent %q", got, herdr.sent)
				}
				requireLog(t, d, unknown, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: state, Outcome: OutcomeDelivered, Repeat: true})
			})
		}
	}
}

// A working recipient may be reading the line of the unknown attempt: the
// repeat waits, without an attempt, until the recipient is free.
func TestDeliverPendingRepeatsAnUnknownMessageOnlyAfterTheRecipientWorked(t *testing.T) {
	d, herdr, _ := fixture(t, "working")
	unknown := Attempt{At: earlier, Session: "claude:s1", Pane: "w1:p1", State: "working", Outcome: OutcomeUnknown, Reason: ReasonAlreadyOnScreen}
	writeLog(t, d, "ASSIGNMENT-1", unknown)
	if got := deliverPending(t, d); len(got) != 0 || len(herdr.sent) != 0 {
		t.Fatalf("pending %+v, sent %q", got, herdr.sent)
	}
	requireLog(t, d, unknown)
	if got := statusOf(t, d, "ASSIGNMENT-1"); !got.Retry || got.Reason != ReasonAlreadyOnScreen {
		t.Fatalf("status %+v", got)
	}
	herdr.agents[0].Status = "idle"
	if got := deliverPending(t, d); len(got) != 1 || got[0].Outcome != OutcomeDelivered || len(herdr.sent) != 1 {
		t.Fatalf("pending %+v, sent %q", got, herdr.sent)
	}
}

// Text in the field holds the repeat back like any first attempt; a repeat
// that ends unknown again gives up and tells the sender.
func TestDeliverPendingGivesUpAfterTheRepeat(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	unknown := Attempt{At: earlier, Session: "claude:s1", Pane: "w1:p1", State: "working", Outcome: OutcomeUnknown, Reason: ReasonNotInQueue}
	writeLog(t, d, "ASSIGNMENT-1", unknown)
	var told []Attempt
	d.OnStopped = func(_ assignment.Assignment, a Attempt) error { told = append(told, a); return nil }

	herdr.screen = claudeTyped
	if got := deliverPending(t, d); len(got) != 1 || got[0].Reason != ReasonInputHasText || !got[0].Retry || len(herdr.sent) != 0 {
		t.Fatalf("pending %+v, sent %q", got, herdr.sent)
	}
	waited := Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeNotDelivered, Reason: ReasonInputHasText, Repeat: true}
	requireLog(t, d, unknown, waited)

	herdr.screen, herdr.waitErr = claudeEmpty, errors.New("herdr_wait_timeout")
	if got := deliverPending(t, d); len(got) != 1 || got[0].Outcome != OutcomeUnknown || got[0].Retry || len(herdr.sent) != 1 {
		t.Fatalf("pending %+v, sent %q", got, herdr.sent)
	}
	if len(told) != 1 || told[0].Reason != ReasonWorkingNotObserved {
		t.Fatalf("sender told %+v", told)
	}
	if got := deliverPending(t, d); len(got) != 0 || len(herdr.sent) != 1 {
		t.Fatalf("pending after giving up %+v, sent %q", got, herdr.sent)
	}
}
