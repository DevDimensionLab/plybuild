package backlog

import (
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"slices"
	"sync"
	"testing"
)

type queueFixture struct {
	store      Store
	s1, s2, s3 string
}

func newQueueFixture(t *testing.T) queueFixture {
	t.Helper()
	store := testStore(t)
	store.random = rand.Reader
	add := func(title, agent string) string {
		t.Helper()
		item, err := store.Add(title, "Work", agent)
		if err != nil {
			t.Fatal(err)
		}
		return item.ID
	}
	return queueFixture{store: store, s1: add("s1", "a"), s2: add("s2", "a"), s3: add("s3", "b")}
}

func (f queueFixture) queue(t *testing.T, waiting, inWork map[string]bool) []QueueEntry {
	t.Helper()
	queue, err := f.store.Queue(func() (map[string]bool, map[string]bool, error) { return waiting, inWork, nil })
	if err != nil || len(queue.Invalid) != 0 {
		t.Fatalf("queue: %+v %v", queue, err)
	}
	return queue.Items
}

func (f queueFixture) order(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, entry := range f.queue(t, nil, nil) {
		ids = append(ids, entry.ID)
	}
	return ids
}

func (f queueFixture) add(t *testing.T, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := f.store.QueueAdd(id); err != nil {
			t.Fatal(err)
		}
	}
}

func TestQueueKeepsTheOwnersOrderAndGivesEachAgentItsNextItem(t *testing.T) {
	f := newQueueFixture(t)
	if got := f.queue(t, nil, nil); len(got) != 0 {
		t.Fatalf("queue before any add = %+v", got)
	}
	f.add(t, f.s2, f.s3, f.s1)
	if _, err := f.store.QueueMove(f.s1, f.s2, false); err != nil {
		t.Fatal(err)
	}
	want := []QueueEntry{{ID: f.s1, Agent: "a", Next: true, Startable: true}, {ID: f.s2, Agent: "a"}, {ID: f.s3, Agent: "b", Next: true, Startable: true}}
	if got := f.queue(t, nil, nil); !slices.Equal(got, want) {
		t.Fatalf("queue = %+v, want %+v", got, want)
	}
	if _, err := f.store.QueueMove(f.s1, f.s3, true); err != nil {
		t.Fatal(err)
	}
	if got, want := f.order(t), []string{f.s2, f.s3, f.s1}; !slices.Equal(got, want) {
		t.Fatalf("after move --after = %v, want %v", got, want)
	}
	if _, err := f.store.QueueRemove(f.s3); err != nil {
		t.Fatal(err)
	}
	want = []QueueEntry{{ID: f.s2, Agent: "a", Next: true, Startable: true}, {ID: f.s1, Agent: "a"}}
	if got := f.queue(t, nil, nil); !slices.Equal(got, want) {
		t.Fatalf("after remove = %+v, want %+v", got, want)
	}
}

func TestQueueAddOfAQueuedItemKeepsItsPlace(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2, f.s1)
	if got, want := f.order(t), []string{f.s1, f.s2}; !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
}

func TestQueueSkipsWaitingItemsAndHidesItemsInWorkWithoutMovingThem(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2, f.s3)
	want := []QueueEntry{{ID: f.s2, Agent: "a", Next: true, Startable: true}, {ID: f.s3, Agent: "b", Next: true, Startable: true}}
	if got := f.queue(t, nil, map[string]bool{f.s1: true}); !slices.Equal(got, want) {
		t.Fatalf("with s1 in work = %+v, want %+v", got, want)
	}
	want = []QueueEntry{{ID: f.s1, Agent: "a"}, {ID: f.s2, Agent: "a", Next: true, Startable: true}, {ID: f.s3, Agent: "b", Next: true, Startable: true}}
	if got := f.queue(t, map[string]bool{f.s1: true}, nil); !slices.Equal(got, want) {
		t.Fatalf("with s1 waiting on the owner = %+v, want %+v", got, want)
	}
	if _, err := f.store.SetWait(f.s1, "", f.s3); err != nil {
		t.Fatal(err)
	}
	if got := f.queue(t, nil, nil); !slices.Equal(got, want) {
		t.Fatalf("with s1 waiting on s3 = %+v, want %+v", got, want)
	}
	if _, err := f.store.SetWait(f.s1, "", ""); err != nil {
		t.Fatal(err)
	}
	if got, want := f.order(t), []string{f.s1, f.s2, f.s3}; !slices.Equal(got, want) {
		t.Fatalf("order after the wait and the work = %v, want %v", got, want)
	}
}

func TestQueueLetsAnItemInWorkThatWaitsOnTheOwnerStandAsideForTheNext(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2, f.s3)
	waiting, inWork := map[string]bool{f.s1: true}, map[string]bool{f.s1: true}
	queue, err := f.store.Queue(func() (map[string]bool, map[string]bool, error) { return waiting, inWork, nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []QueueEntry{{ID: f.s1, Agent: "a"}, {ID: f.s2, Agent: "a", Next: true, Startable: true}, {ID: f.s3, Agent: "b", Next: true, Startable: true}}
	if !slices.Equal(queue.Items, want) || len(queue.InWork) != 0 || queue.Full("a") {
		t.Fatalf("queue = %+v, in work %+v; want %+v and a not in work", queue.Items, queue.InWork, want)
	}
}

func TestQueueLetsAnAgentWithOneItemInWorkStartAnyFreeItemAndNoThird(t *testing.T) {
	f := newQueueFixture(t)
	add := func(title string) string {
		t.Helper()
		item, err := f.store.Add(title, "Work", "a")
		if err != nil {
			t.Fatal(err)
		}
		return item.ID
	}
	s4, s5 := add("s4"), add("s5")
	f.add(t, f.s1, f.s2, f.s3, s4, s5)
	if _, err := f.store.SetWait(s5, "", f.s3); err != nil {
		t.Fatal(err)
	}
	read := func(waiting, inWork map[string]bool) Queue {
		t.Helper()
		queue, err := f.store.Queue(func() (map[string]bool, map[string]bool, error) { return waiting, inWork, nil })
		if err != nil {
			t.Fatal(err)
		}
		return queue
	}

	queue := read(nil, nil)
	want := []QueueEntry{{ID: f.s1, Agent: "a", Next: true, Startable: true}, {ID: f.s2, Agent: "a"}, {ID: f.s3, Agent: "b", Next: true, Startable: true}, {ID: s4, Agent: "a"}, {ID: s5, Agent: "a"}}
	if !slices.Equal(queue.Items, want) || len(queue.InWork) != 0 || queue.Startable("a", f.s2) || !queue.Startable("a", f.s1) {
		t.Fatalf("with nothing in work = %+v, in work %+v; want %+v", queue.Items, queue.InWork, want)
	}

	queue = read(map[string]bool{f.s2: true}, map[string]bool{f.s1: true})
	want = []QueueEntry{{ID: f.s2, Agent: "a"}, {ID: f.s3, Agent: "b", Next: true, Startable: true}, {ID: s4, Agent: "a", Next: true, Startable: true}, {ID: s5, Agent: "a"}}
	if !slices.Equal(queue.Items, want) || !slices.Equal(queue.InWork, []QueueInWork{{ID: f.s1, Agent: "a"}}) || queue.Full("a") {
		t.Fatalf("with s1 in work and s2 waiting = %+v, in work %+v; want %+v", queue.Items, queue.InWork, want)
	}
	if _, err := f.store.SetWait(s5, "", ""); err != nil {
		t.Fatal(err)
	}
	queue = read(nil, map[string]bool{f.s1: true})
	want = []QueueEntry{{ID: f.s2, Agent: "a", Next: true, Startable: true}, {ID: f.s3, Agent: "b", Next: true, Startable: true}, {ID: s4, Agent: "a", Startable: true}, {ID: s5, Agent: "a", Startable: true}}
	if !slices.Equal(queue.Items, want) || !queue.Startable("a", s5) || queue.Startable("b", s5) {
		t.Fatalf("with s1 in work = %+v; want %+v", queue.Items, want)
	}

	queue = read(nil, map[string]bool{f.s1: true, s4: true})
	want = []QueueEntry{{ID: f.s2, Agent: "a"}, {ID: f.s3, Agent: "b", Next: true, Startable: true}, {ID: s5, Agent: "a"}}
	if !slices.Equal(queue.Items, want) || !slices.Equal(queue.InWork, []QueueInWork{{ID: f.s1, Agent: "a"}, {ID: s4, Agent: "a"}}) || !queue.Full("a") || queue.Full("b") {
		t.Fatalf("with s1 and s4 in work = %+v, in work %+v; want %+v", queue.Items, queue.InWork, want)
	}
	if _, found := queue.Next("a"); found {
		t.Fatal("an agent with two items in work has a next item")
	}
}

func TestQueueKeepsThePlaceWhenTheAgentChanges(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2, f.s3)
	if _, err := f.store.SetAgent(f.s1, "b"); err != nil {
		t.Fatal(err)
	}
	want := []QueueEntry{{ID: f.s1, Agent: "b", Next: true, Startable: true}, {ID: f.s2, Agent: "a", Next: true, Startable: true}, {ID: f.s3, Agent: "b"}}
	if got := f.queue(t, nil, nil); !slices.Equal(got, want) {
		t.Fatalf("queue = %+v, want %+v", got, want)
	}
}

func TestClosingAnItemTakesItOutOfTheQueueAndReopeningDoesNotPutItBack(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2)
	closed, err := f.store.SetStatus(f.s1, StatusDone)
	if err != nil || closed.QueueRank != "" {
		t.Fatalf("closed item: rank %q, %v", closed.QueueRank, err)
	}
	if got, want := f.order(t), []string{f.s2}; !slices.Equal(got, want) {
		t.Fatalf("after close = %v, want %v", got, want)
	}
	if _, err := f.store.SetStatus(f.s1, StatusOpen); err != nil {
		t.Fatal(err)
	}
	if got, want := f.order(t), []string{f.s2}; !slices.Equal(got, want) {
		t.Fatalf("after reopen = %v, want %v", got, want)
	}
	f.add(t, f.s1)
	if got, want := f.order(t), []string{f.s2, f.s1}; !slices.Equal(got, want) {
		t.Fatalf("after a new add = %v, want %v", got, want)
	}
}

func TestQueueRefusesAnEditThatNoLongerFitsTheQueue(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2)
	if _, err := f.store.SetStatus(f.s3, StatusDone); err != nil {
		t.Fatal(err)
	}
	_, err := f.store.QueueAdd(f.s3)
	requireClass(t, err, ClassQueueConflict)
	if _, err := f.store.SetStatus(f.s3, StatusOpen); err != nil {
		t.Fatal(err)
	}
	_, err = f.store.QueueMove(f.s3, f.s1, false)
	requireClass(t, err, ClassQueueConflict)
	_, err = f.store.QueueMove(f.s1, f.s3, true)
	requireClass(t, err, ClassQueueConflict)
	_, err = f.store.QueueMove(f.s1, f.s1, true)
	requireClass(t, err, ClassInvalidArguments)
	_, err = f.store.QueueAdd("20260101-00000000")
	requireClass(t, err, ClassItemNotFound)
	if got, want := f.order(t), []string{f.s1, f.s2}; !slices.Equal(got, want) {
		t.Fatalf("order after refused edits = %v, want %v", got, want)
	}
}

func TestRepeatedMovesBetweenTheSameNeighboursNeverCollide(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2, f.s3)
	for range 60 {
		if _, err := f.store.QueueMove(f.s3, f.s2, false); err != nil {
			t.Fatal(err)
		}
		if got, want := f.order(t), []string{f.s1, f.s3, f.s2}; !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
		if _, err := f.store.QueueMove(f.s2, f.s3, false); err != nil {
			t.Fatal(err)
		}
		if got, want := f.order(t), []string{f.s1, f.s2, f.s3}; !slices.Equal(got, want) {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
	ranks := map[string]bool{}
	for _, id := range []string{f.s1, f.s2, f.s3} {
		item, err := f.store.Read(id)
		if err != nil || item.QueueRank == "" || ranks[item.QueueRank] {
			t.Fatalf("rank of %s = %q, %v; seen %v", id, item.QueueRank, err, ranks)
		}
		ranks[item.QueueRank] = true
	}
}

func TestAMoveToThePlaceTheItemHasWritesNothing(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2, f.s3)
	writes := 0
	store := f.store.WithItemWritten(func(Item) { writes++ })
	if _, err := store.QueueMove(f.s1, f.s2, false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueMove(f.s3, f.s2, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.QueueAdd(f.s2); err != nil {
		t.Fatal(err)
	}
	if writes != 0 {
		t.Fatalf("%d writes", writes)
	}
}

func TestAFailedWriteLeavesTheQueueAsItWas(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s1, f.s2, f.s3)
	failing := f.store
	failing.replace = func(string, []byte, fs.FileMode) error { return errors.New("disk full") }
	for name, edit := range map[string]func(Store) error{
		"move":   func(s Store) error { _, err := s.QueueMove(f.s3, f.s1, false); return err },
		"remove": func(s Store) error { _, err := s.QueueRemove(f.s2); return err },
		"close":  func(s Store) error { _, err := s.SetStatus(f.s1, StatusDone); return err },
	} {
		requireClass(t, edit(failing), ClassIOError)
		if got, want := f.order(t), []string{f.s1, f.s2, f.s3}; !slices.Equal(got, want) {
			t.Fatalf("order after failed %s = %v, want %v", name, got, want)
		}
		item, err := f.store.Read(f.s1)
		if err != nil || item.Status != StatusOpen {
			t.Fatalf("s1 after failed %s: %+v %v", name, item, err)
		}
	}
	if _, err := f.store.QueueMove(f.s3, f.s1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetStatus(f.s1, StatusDone); err != nil {
		t.Fatal(err)
	}
	if got, want := f.order(t), []string{f.s3, f.s2}; !slices.Equal(got, want) {
		t.Fatalf("order after the repeated edits = %v, want %v", got, want)
	}
}

func TestConcurrentQueueEditsGiveEveryItemItsOwnPlace(t *testing.T) {
	store := testStore(t)
	store.random = rand.Reader
	var ids []string
	for range 12 {
		item, err := store.Add("Item", "Work", "a")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, item.ID)
	}
	if _, err := store.QueueAdd(ids[0]); err != nil {
		t.Fatal(err)
	}
	var edits sync.WaitGroup
	errs := make([]error, len(ids))
	for i, id := range ids[1:] {
		edits.Go(func() {
			if _, errs[i] = store.QueueAdd(id); errs[i] == nil && i%2 == 0 {
				_, errs[i] = store.QueueMove(id, ids[0], false)
			}
		})
	}
	edits.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	queue, err := store.Queue(nil)
	if err != nil || len(queue.Items) != len(ids) {
		t.Fatalf("queue has %d of %d items, %v", len(queue.Items), len(ids), err)
	}
	ranks, next := map[string]bool{}, 0
	for _, entry := range queue.Items {
		item, err := store.Read(entry.ID)
		if err != nil || ranks[item.QueueRank] {
			t.Fatalf("rank %q of %s is taken, %v", item.QueueRank, entry.ID, err)
		}
		ranks[item.QueueRank] = true
		if entry.Next {
			next++
		}
	}
	if next != 1 {
		t.Fatalf("%d next items for one agent", next)
	}
}

func TestAnItemFileWithAnUnreadableQueueRankIsInvalid(t *testing.T) {
	f := newQueueFixture(t)
	item, err := f.store.QueueAdd(f.s1)
	if err != nil {
		t.Fatal(err)
	}
	for _, rank := range []string{"1e3", "1/0", "abc", "1.5"} {
		item.QueueRank = rank
		if err := f.store.write(item); err != nil {
			t.Fatal(err)
		}
		_, err := f.store.Read(f.s1)
		requireClass(t, err, ClassItemInvalid)
		queue, err := f.store.Queue(nil)
		if err != nil || len(queue.Items) != 0 || len(queue.Invalid) != 1 {
			t.Fatalf("queue with rank %q: %+v %v", rank, queue, err)
		}
	}
}

func TestQueueOfAMissingBacklogIsEmptyAndCreatesNothing(t *testing.T) {
	store := testStore(t)
	queue, err := store.Queue(nil)
	if err != nil || queue.Items == nil || queue.Invalid == nil || len(queue.Items)+len(queue.Invalid) != 0 {
		t.Fatalf("queue: %+v %v", queue, err)
	}
	if _, err := os.Stat(store.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("backlog directory after the read: %v", err)
	}
}

func TestQueueAddIfOpenPlacesAnOpenItemLastAndSkipsDoneAndMissingItems(t *testing.T) {
	f := newQueueFixture(t)
	f.add(t, f.s2)
	done, err := f.store.Add("done", "Work", "a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SetStatus(done.ID, StatusDone); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{f.s3, done.ID, "20261231-00000000", f.s2, f.s1} {
		if err := f.store.QueueAddIfOpen(id); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if got := f.order(t); !slices.Equal(got, []string{f.s2, f.s3, f.s1}) {
		t.Fatalf("order = %v", got)
	}
	if item, err := f.store.Read(done.ID); err != nil || item.QueueRank != "" {
		t.Fatalf("done item: %+v %v", item, err)
	}
}
