package delivery

import (
	"errors"
	"testing"
)

func TestAcceptReadsTheRepositoryAfterItGotItsTurnAndKeepsTheTurnUntilItIsRecorded(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.onTurn = func() { f.head = commitFile(t, f.epic, "late.txt", "committed while accept waited\n") }
	rec, err := f.accept(t, "hiq_1")
	if err != nil {
		t.Fatal(err)
	}
	if rec.ApprovedOID != f.head || f.turns != 1 || f.left != 1 || !f.recordedWhenLeft {
		t.Fatalf("record %+v after %d turns, left %d times, recorded when left %v", rec, f.turns, f.left, f.recordedWhenLeft)
	}
}

func TestAcceptUnderMandateStopsWhenTheEpicMovedWhileItWaited(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	started := f.head
	var late string
	f.onTurn = func() { late = commitFile(t, f.epic, "late.txt", "committed while accept waited\n") }
	_, err := f.accept(t, "")
	requireStateError(t, err, started, late, "--mandate")
	f.requireUnchanged(t, f.base)
	if f.integrations != 0 {
		t.Fatal("a commit the mandate did not start with was integrated")
	}
}

func TestAcceptContinuesFromASquashRecordedWhileItWaited(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	var squash string
	f.onTurn = func() {
		var err error
		if squash, err = f.ports(t).Integrate("refs/heads/main", f.base, f.head, "Integrated by the accept ahead"); err != nil {
			t.Fatal(err)
		}
	}
	rec, err := f.accept(t, "hiq_1")
	if err != nil || rec.IntegratedOID != squash || f.integrations != 1 || run(t, f.remote, "rev-parse", "main") != squash {
		t.Fatalf("record %+v, %v after %d integrations; want the squash %s", rec, err, f.integrations, squash)
	}
}

func TestAcceptWithoutATurnChangesNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.turnErr = errors.New("the queue cannot be read")
	if _, err := f.accept(t, ""); !errors.Is(err, f.turnErr) {
		t.Fatalf("error %v, want the turn's", err)
	}
	f.requireUnchanged(t, f.base)
	if f.integrations != 0 || f.left != 0 {
		t.Fatalf("integrated %d times, left %d times", f.integrations, f.left)
	}
}
