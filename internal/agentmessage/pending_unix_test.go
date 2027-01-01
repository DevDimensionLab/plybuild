//go:build unix

package agentmessage

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
)

// A run reads a message's log before it has the recipient's lock. Another
// delivery that ends unknown in that gap is not repeated by that run: the run
// reads the log again under the lock, and only a later run repeats it. The run's first read is held on a FIFO, so
// the order is fixed without a clock: it gets the old, empty log only after
// the other delivery has written unknown.
func TestDeliverPendingDoesNotRepeatAnUnknownDeliveryMadeBetweenItsReadAndTheLock(t *testing.T) {
	d, herdr, _ := fixture(t, "idle")
	log := logPath(d.Dir, "ASSIGNMENT-1")
	if err := os.MkdirAll(d.Dir+"/.delivery", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(log, 0o644); err != nil {
		t.Fatal(err)
	}
	type run struct {
		pending []Pending
		err     error
	}
	done := make(chan run, 1)
	go func() {
		pending, err := d.DeliverPending(nil)
		done <- run{pending, err}
	}()
	// Opening the FIFO for writing returns when the run has opened it to read.
	// A run that ends without reading the log would leave the writer waiting,
	// so the test waits for whichever comes first and then frees the writer by
	// opening the FIFO to read without blocking.
	type opened struct {
		file *os.File
		err  error
	}
	writer := make(chan opened, 1)
	go func() {
		file, err := os.OpenFile(log, os.O_WRONLY, 0)
		writer <- opened{file, err}
	}()
	var old *os.File
	select {
	case w := <-writer:
		if w.err != nil {
			t.Fatal(w.err)
		}
		old = w.file
	case early := <-done:
		reader, err := os.OpenFile(log, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		if w := <-writer; w.file != nil {
			_ = w.file.Close()
		}
		_ = reader.Close()
		t.Fatalf("the run ended without reading the log: %+v, %v", early.pending, early.err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	other := d
	otherHerdr := &fakeHerdr{agents: herdr.agents, screen: claudeEmpty, waitErr: errors.New("herdr_source_unavailable")}
	other.Herdr = otherHerdr
	requireOutcome(t, deliver(t, other), OutcomeUnknown, ReasonWorkingNotObserved)

	if _, err := old.WriteString(`{"attempts": []}`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	result := <-done
	if result.err != nil || len(result.pending) != 0 {
		t.Fatalf("run %+v, %v", result.pending, result.err)
	}
	submissions := 0
	for _, sent := range append(otherHerdr.sent, herdr.sent...) {
		if strings.Contains(sent, "ASSIGNMENT-1") {
			submissions++
		}
	}
	if submissions != 1 {
		t.Fatalf("%d submissions, want 1: by hand %q, by the run %q", submissions, otherHerdr.sent, herdr.sent)
	}
	requireLog(t, d, Attempt{At: "2026-12-07T19:30:00Z", Session: "claude:s1", Pane: "w1:p1", State: "idle", Outcome: OutcomeUnknown, Reason: ReasonWorkingNotObserved})
}
