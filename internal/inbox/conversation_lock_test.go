package inbox

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Writes of every owner take the lock on <root>/.lock, so a held lock makes
// them busy.
func TestConversationsShareTheLockAndReportBusy(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	other := newTestConversations(t, root, "owner-2")
	mustPutMessage(t, c, agentMessage(1, 1))
	c.lockTimeout, other.lockTimeout = 0, 0

	file, err := openLockFile(filepath.Join(root, ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	if locked, err := tryLock(file); err != nil || !locked {
		t.Fatalf("lock %v %v", locked, err)
	}
	_, err = c.PutMessage(agentMessage(1, 2))
	expectClass(t, err, ClassBusy)
	_, err = c.FollowAdd(conversationID(1))
	expectClass(t, err, ClassBusy)
	_ = unlockFile(file)
	_ = file.Close()

	unlock, err := c.lock()
	if err != nil {
		t.Fatal(err)
	}
	_, err = other.PutMessage(agentMessage(1, 1))
	expectClass(t, err, ClassBusy)
	unlock()
	mustPutMessage(t, c, agentMessage(1, 2))
}

// A write waits for the lock up to its timeout, 2 s by default, and is then a
// retryable busy; the lock freed before the timeout lets it through. The
// bubble's clock is fake, so nothing waits for real.
func TestWritesWaitForTheLockUntilTheTimeout(t *testing.T) {
	if defaultLockTimeout != 2*time.Second {
		t.Fatalf("lock timeout %v", defaultLockTimeout)
	}
	root := storeRoot(t)
	synctest.Test(t, func(t *testing.T) {
		c := newTestConversations(t, root, "owner-1")
		mustPutMessage(t, c, agentMessage(1, 1))
		holder := newTestConversations(t, root, "owner-2")
		unlock, err := holder.lock()
		if err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		_, err = c.PutMessage(agentMessage(1, 2))
		if busy := expectClass(t, err, ClassBusy); !busy.Retryable() || time.Since(started) < defaultLockTimeout {
			t.Fatalf("busy %v after %v", busy, time.Since(started))
		}
		go func() {
			time.Sleep(time.Second)
			unlock()
		}()
		started = time.Now()
		mustPutMessage(t, c, agentMessage(1, 2))
		if waited := time.Since(started); waited < time.Second || waited >= defaultLockTimeout {
			t.Fatalf("put after %v, want it to wait for the freed lock", waited)
		}
	})
}

// Writers in parallel, each with its own store as separate processes would
// have, all get their writes stored and logged once.
func TestParallelWritersAreAllStoredAndLogged(t *testing.T) {
	root := storeRoot(t)
	const writers, each = 8, 10
	var wait sync.WaitGroup
	failures := make(chan error, writers*each)
	for w := 0; w < writers; w++ {
		wait.Add(1)
		go func(w int) {
			defer wait.Done()
			c, err := OpenConversations(root, "ply", "owner-1")
			if err != nil {
				failures <- err
				return
			}
			c.lockTimeout = 1 << 62 // never busy: the test waits for state, not time
			for i := 0; i < each; i++ {
				if _, err := c.PutMessage(agentMessage(w, w*100+i)); err != nil {
					failures <- fmt.Errorf("writer %d message %d: %w", w, i, err)
				}
			}
		}(w)
	}
	wait.Wait()
	close(failures)
	for err := range failures {
		t.Error(err)
	}
	c := newTestConversations(t, root, "owner-1")
	seen, total := map[string]bool{}, 0
	cursor := ""
	for {
		page := mustChanges(t, c, cursor, 500)
		if len(page.Invalid) != 0 {
			t.Fatalf("invalid lines %+v", page.Invalid)
		}
		total += len(page.Changes)
		for _, change := range page.Changes {
			seen[change.Message.ConversationID+"/"+change.Message.MessageID] = true
		}
		cursor = page.NextCursor
		if !page.More {
			break
		}
	}
	if len(seen) != writers*each || total != writers*each {
		t.Fatalf("%d messages in %d log lines, want %d once each", len(seen), total, writers*each)
	}
}
