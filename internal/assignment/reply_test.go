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
