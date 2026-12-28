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
	stored, err := failing.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer", Title: &title})
	requireClass(t, err, ClassIOError)
	if stored.ID == "" || mustLifecycle(t, s, original.ID).State != StateTaken {
		t.Fatalf("after interrupted reply: %+v", stored)
	}
	reply, err := s.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer", Title: &title})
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
	stored, err := failing.ReplyIn(to, original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	requireClass(t, err, ClassIOError)
	if stored.ID != "ASSIGNMENT-2" || mustLifecycle(t, s, original.ID).State != StateTaken {
		t.Fatalf("after interrupted reply: %+v", stored)
	}
	reply, err := s.ReplyIn(to, original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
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
		_, err := s.ReplyIn(Destination{Store: other, Ref: "b:" + original.ID, Repos: repos}, original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
		requireClass(t, err, ClassInvalidArguments)
	}
	if items, err := other.ListAll(Filter{}); err != nil || len(items.Items) != 0 || mustLifecycle(t, s, original.ID).State != StateTaken {
		t.Fatalf("after refusal: %+v, %v", items, err)
	}
}

func TestReplyAfterDoneWithDifferentTitleStoresAnotherReply(t *testing.T) {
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
	_, err = s.Reply(original.ID, "codex:other", "other", ReplyContent{Text: "Answer"})
	requireClass(t, err, ClassConflict)
	reply, err := s.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	if err != nil || reply.Text != "Answer" || reply.Refs[0] != original.ID {
		t.Fatalf("reply after done: %+v, %v", reply, err)
	}
	title := "Another title"
	followUp, err := s.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer", Title: &title})
	if err != nil || followUp.ID == reply.ID || followUp.Title != title || followUp.Refs[0] != original.ID {
		t.Fatalf("follow-up: %+v, %v", followUp, err)
	}
	again, err := s.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer", Title: &title})
	if err != nil || again.ID != followUp.ID {
		t.Fatalf("same reply again: %+v, %v", again, err)
	}
	items, err := s.ListAll(Filter{})
	if err != nil || len(items.Items) != 3 || mustLifecycle(t, s, original.ID).Revision != before.Revision {
		t.Fatalf("after replies: %+v, %v", items, err)
	}
}

func TestReplyRetryAfterNewTakeReturnsTheStoredReply(t *testing.T) {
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
	stored, err := failing.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	requireClass(t, err, ClassIOError)
	released, err := s.Release(original.ID, taken.Holder.Claim)
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, original.ID, released.Revision, "codex:session")
	reply, err := s.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	if err != nil || reply.ID != stored.ID || mustLifecycle(t, s, original.ID).State != StateDone {
		t.Fatalf("reply after new take: %+v, %v", reply, err)
	}
	again, err := s.Reply(original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	if err != nil || again.ID != stored.ID {
		t.Fatalf("reply after reply: %+v, %v", again, err)
	}
	if items, err := s.ListAll(Filter{}); err != nil || len(items.Items) != 2 {
		t.Fatalf("after replies: %+v, %v", items, err)
	}
}

func TestReplyInAnotherStoreOnlyReusesTheLatestReply(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	other, _ := lifecycleStore(t, 8)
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
	reply, err := s.ReplyIn(to, original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	if err != nil || reply.Refs[0] != "b:"+original.ID {
		t.Fatalf("reply after done: %+v, %v", reply, err)
	}
	followUp, err := s.ReplyIn(to, original.ID, "codex:session", "agent", ReplyContent{Text: "Another answer"})
	if err != nil || followUp.ID == reply.ID || followUp.Text != "Another answer" || followUp.Refs[0] != to.Ref {
		t.Fatalf("follow-up: %+v, %v", followUp, err)
	}
	repeated, err := s.ReplyIn(to, original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	if err != nil || repeated.ID == reply.ID || repeated.ID == followUp.ID || repeated.Refs[0] != to.Ref {
		t.Fatalf("repeat after a different reply: %+v, %v", repeated, err)
	}
	again, err := s.ReplyIn(to, original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	if err != nil || again.ID != repeated.ID {
		t.Fatalf("same reply again: %+v, %v", again, err)
	}
	if items, err := other.ListAll(Filter{}); err != nil || len(items.Items) != 11 || mustLifecycle(t, s, original.ID).Revision != before.Revision {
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
	reply, err := s.ReplyIn(to, original.ID, "codex:session", "agent", ReplyContent{Text: "Answer"})
	if err != nil || reply.Refs[0] != to.Ref || mustLifecycle(t, s, original.ID).Revision != 2 {
		t.Fatalf("reply while completing same claim: %+v, %v", reply, err)
	}
}
