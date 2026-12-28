package assignment

import (
	"io/fs"
	"strings"
	"testing"
)

func TestReplyWithTitleRecoversAfterLifecycleWriteFails(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	original, err := s.AddMessage("Question", "Body", []string{"a-app"}, nil, "agent", "owner")
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, 0, "codex:session")
	failing := s
	failing.replace = func(path string, contents []byte, mode fs.FileMode) error {
		if path == s.recordPath(original.ID) {
			return fs.ErrPermission
		}
		return s.replace(path, contents, mode)
	}
	title := "An explicit title"
	stored, err := failing.Reply(original.ID, "codex:session", "agent", "Answer", &title)
	requireClass(t, err, ClassIOError)
	if stored.ID == "" || mustLifecycle(t, s, original.ID).State != StateTaken {
		t.Fatalf("after interrupted reply: %+v", stored)
	}
	otherTitle := "A different title"
	_, err = s.Reply(original.ID, "codex:session", "agent", "Answer", &otherTitle)
	requireClass(t, err, ClassConflict)
	reply, err := s.Reply(original.ID, "codex:session", "agent", "Answer", &title)
	if err != nil || reply.ID != stored.ID || reply.Title != title {
		t.Fatalf("retry: %+v, %v", reply, err)
	}
	items, err := s.ListAll(Filter{})
	if err != nil || len(items.Items) != 2 || mustLifecycle(t, s, original.ID).State != StateDone {
		t.Fatalf("after retry: %+v, %v", items, err)
	}
}

func TestReplyInAnotherStoreRecoversAfterLifecycleWriteFails(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	other, _ := testStore(t)
	mustAdd(t, other, "Already there")
	original, err := s.AddMessage("Question", "Body", []string{"b-app"}, nil, "agent", "sender")
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, 0, "codex:session")
	to := Destination{Store: other, Ref: "b:" + original.ID, Repos: []string{"a-app"}}
	failing := s
	failing.replace = func(path string, contents []byte, mode fs.FileMode) error {
		if path == s.recordPath(original.ID) {
			return fs.ErrPermission
		}
		return s.replace(path, contents, mode)
	}
	stored, err := failing.ReplyIn(to, original.ID, "codex:session", "agent", "Answer", nil)
	requireClass(t, err, ClassIOError)
	if stored.ID != "ASSIGNMENT-2" || mustLifecycle(t, s, original.ID).State != StateTaken {
		t.Fatalf("after interrupted reply: %+v", stored)
	}
	_, err = s.ReplyIn(to, original.ID, "codex:session", "agent", "Another answer", nil)
	requireClass(t, err, ClassConflict)
	reply, err := s.ReplyIn(to, original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || reply.ID != stored.ID || reply.To != "sender" || reply.Refs[0] != "b:"+original.ID || reply.Repos[0] != "a-app" {
		t.Fatalf("retry: %+v, %v", reply, err)
	}
	if read, err := other.Read(reply.ID); err != nil || read.Refs[0] != "b:"+original.ID {
		t.Fatalf("read back: %+v, %v", read, err)
	}
	items, err := s.ListAll(Filter{})
	if err != nil || len(items.Items) != 1 || mustLifecycle(t, s, original.ID).State != StateDone {
		t.Fatalf("after retry: %+v, %v", items, err)
	}
}

// A reply in another store without valid repos would be stored unreadable, so
// ReplyIn refuses it before it writes.
func TestReplyInAnotherStoreNeedsValidRepos(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	other, _ := testStore(t)
	original, err := s.AddMessage("Question", "Body", []string{"b-app"}, nil, "agent", "sender")
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, 0, "codex:session")
	for _, repos := range [][]string{nil, {"Not A Slug"}} {
		_, err := s.ReplyIn(Destination{Store: other, Ref: "b:" + original.ID, Repos: repos}, original.ID, "codex:session", "agent", "Answer", nil)
		requireClass(t, err, ClassInvalidArguments)
	}
	if items, err := other.ListAll(Filter{}); err != nil || len(items.Items) != 0 || mustLifecycle(t, s, original.ID).State != StateTaken {
		t.Fatalf("after refusal: %+v, %v", items, err)
	}
}

func TestReplyAfterDoneBySameSessionStoresOneReply(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	original, err := s.AddMessage("Question", "Body", []string{"a-app"}, nil, "agent", "owner")
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, 0, "codex:session")
	if _, err := s.DoneByHolder(original.ID, "codex:session"); err != nil {
		t.Fatal(err)
	}
	before := mustLifecycle(t, s, original.ID)
	_, err = s.Reply(original.ID, "codex:other", "other", "Answer", nil)
	requireClass(t, err, ClassConflict)
	reply, err := s.Reply(original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || reply.Text != "Answer" || reply.Refs[0] != original.ID {
		t.Fatalf("reply after done: %+v, %v", reply, err)
	}
	again, err := s.Reply(original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || again.ID != reply.ID {
		t.Fatalf("same reply again: %+v, %v", again, err)
	}
	_, err = s.Reply(original.ID, "codex:session", "agent", "Another answer", nil)
	if e := requireClass(t, err, ClassConflict); !strings.Contains(e.Detail, reply.ID) {
		t.Fatalf("conflict does not name %s: %v", reply.ID, err)
	}
	items, err := s.ListAll(Filter{})
	if err != nil || len(items.Items) != 2 || mustLifecycle(t, s, original.ID).Revision != before.Revision {
		t.Fatalf("after replies: %+v, %v", items, err)
	}
}

func TestReplyAfterReplyReturnsTheStoredReply(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	original, err := s.AddMessage("Question", "Body", []string{"a-app"}, nil, "agent", "owner")
	if err != nil {
		t.Fatal(err)
	}
	taken := mustTake(t, s, original.ID, 0, "codex:session")
	failing := s
	failing.replace = func(path string, contents []byte, mode fs.FileMode) error {
		if path == s.recordPath(original.ID) {
			return fs.ErrPermission
		}
		return s.replace(path, contents, mode)
	}
	stored, err := failing.Reply(original.ID, "codex:session", "agent", "Answer", nil)
	requireClass(t, err, ClassIOError)
	released, err := s.Release(original.ID, taken.Holder.Claim)
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, released.Revision, "codex:session")
	_, err = s.Reply(original.ID, "codex:session", "agent", "Another answer", nil)
	requireClass(t, err, ClassConflict)
	reply, err := s.Reply(original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || reply.ID != stored.ID || mustLifecycle(t, s, original.ID).State != StateDone {
		t.Fatalf("reply after new take: %+v, %v", reply, err)
	}
	mustDone(t, s, stored.ID, "sender")
	again, err := s.Reply(original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || again.ID != stored.ID {
		t.Fatalf("reply after reply: %+v, %v", again, err)
	}
	if items, err := s.ListAll(Filter{}); err != nil || len(items.Items) != 2 {
		t.Fatalf("after replies: %+v, %v", items, err)
	}
}

func TestReplyInAnotherStoreAfterDoneBySameSession(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	other, _ := testStore(t)
	original, err := s.AddMessage("Question", "Body", []string{"b-app"}, nil, "agent", "sender")
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, 0, "codex:session")
	if _, err := s.DoneByHolder(original.ID, "codex:session"); err != nil {
		t.Fatal(err)
	}
	before := mustLifecycle(t, s, original.ID)
	to := Destination{Store: other, Ref: "b:" + original.ID, Repos: []string{"a-app"}}
	reply, err := s.ReplyIn(to, original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || reply.Refs[0] != "b:"+original.ID {
		t.Fatalf("reply after done: %+v, %v", reply, err)
	}
	again, err := s.ReplyIn(to, original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || again.ID != reply.ID {
		t.Fatalf("same reply again: %+v, %v", again, err)
	}
	_, err = s.ReplyIn(to, original.ID, "codex:session", "agent", "Another answer", nil)
	if e := requireClass(t, err, ClassConflict); !strings.Contains(e.Detail, reply.ID) {
		t.Fatalf("conflict does not name %s: %v", reply.ID, err)
	}
	if items, err := other.ListAll(Filter{}); err != nil || len(items.Items) != 1 || mustLifecycle(t, s, original.ID).Revision != before.Revision {
		t.Fatalf("after replies: %+v, %v", items, err)
	}
}

func TestReplyInAnotherStoreSucceedsWhenSameClaimWasCompletedDuringWrite(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	other, _ := testStore(t)
	original, err := s.AddMessage("Question", "Body", []string{"b-app"}, nil, "agent", "sender")
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, 0, "codex:session")
	writing := other
	writing.replace = func(path string, contents []byte, mode fs.FileMode) error {
		if err := other.replace(path, contents, mode); err != nil {
			return err
		}
		_, err := s.DoneByHolder(original.ID, "codex:session")
		return err
	}
	to := Destination{Store: writing, Ref: "b:" + original.ID, Repos: []string{"a-app"}}
	reply, err := s.ReplyIn(to, original.ID, "codex:session", "agent", "Answer", nil)
	if err != nil || reply.Refs[0] != to.Ref || mustLifecycle(t, s, original.ID).Revision != 2 {
		t.Fatalf("reply while completing same claim: %+v, %v", reply, err)
	}
}
