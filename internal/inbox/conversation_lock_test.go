package inbox

import (
	"fmt"
	"sync"
	"testing"
)

// v2 writes take the v1 lock, so a held lock makes either busy.
func TestConversationsShareTheLockWithV1AndReportBusy(t *testing.T) {
	root := storeRoot(t)
	c := newTestConversations(t, root, "owner-1")
	v1 := newTestStore(t, root, "owner-1")
	mustPutMessage(t, c, agentMessage(1, 1))
	c.lockTimeout, v1.lockTimeout = 0, 0

	unlock, err := v1.lock()
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.PutMessage(agentMessage(1, 2))
	expectClass(t, err, ClassBusy)
	_, err = c.FollowAdd(conversationID(1))
	expectClass(t, err, ClassBusy)
	unlock()

	unlock, err = c.lock()
	if err != nil {
		t.Fatal(err)
	}
	_, err = v1.Put(request(1))
	expectClass(t, err, ClassBusy)
	unlock()
	mustPutMessage(t, c, agentMessage(1, 2))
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
