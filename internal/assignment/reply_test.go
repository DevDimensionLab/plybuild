package assignment

import (
	"io/fs"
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
	items, err := s.List()
	if err != nil || len(items.Items) != 2 || mustLifecycle(t, s, original.ID).State != StateDone {
		t.Fatalf("after retry: %+v, %v", items, err)
	}
}

// A reply stored in another Project's store is found again by its ref and take
// revision when the done event failed, so a retry stores it once.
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
	items, err := s.List()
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
	if items, err := other.List(); err != nil || len(items.Items) != 0 || mustLifecycle(t, s, original.ID).State != StateTaken {
		t.Fatalf("after refusal: %+v, %v", items, err)
	}
}
