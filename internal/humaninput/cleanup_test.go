package humaninput

import (
	"errors"
	"os"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestReadersSkipQuestionRemovedAfterEnumeration(t *testing.T) {
	f := newFixture(t)
	q := f.ask(f.choice("vanished"))
	st := store{workspace.ProjectWork{Workspace: f.root, Project: "ply", Dir: f.workDir("ply")}}
	inv, err := openQuestionInventory(st)
	if err != nil {
		t.Fatal(err)
	}
	defer inv.close()
	r, err := inv.record(q.QuestionID)
	if err != nil {
		t.Fatal(err)
	}
	err = eachLinkedQuestion(st.work, func(current questionInventory) ([]string, error) {
		ids, err := current.ids()
		if err == nil {
			err = os.Remove(questionPath(st, q.QuestionID))
		}
		return ids, err
	}, hasBacklogItems, func(Question) error { t.Fatal("visited deleted question"); return nil })
	if err != nil {
		t.Error(err)
	}
	if _, problem := waitingPlanRefs(inv, inv.entries[0], q.QuestionID); problem != "" {
		t.Error(problem)
	}
	_, err = viewRecord(st, r)
	wantCode(t, err, CodeNotFound)
}

func TestCleanFinishesInterruptedRemovalBeforeAKeyIsReused(t *testing.T) {
	f := newFixture(t)
	work, err := workspace.DefinedProjectWork(f.root, "ply")
	if err != nil {
		t.Fatal(err)
	}
	draft := f.choice("reuse")
	q := f.ask(draft)
	f.answer(q.QuestionID, "first-request", "full")
	if _, err := Continue(f.d, f.root, q.QuestionID, "", "", "Used."); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(questionPath(store{work}, q.QuestionID)); err != nil {
		t.Fatal(err)
	}
	if _, err := AskDraft(f.d, f.root, draft); codeOf(err) != CodeStateInvalid {
		t.Fatalf("ask during interrupted clean: %v", err)
	}
	if count, err := RemoveExpired(work, f.now, true, nil); err != nil || count != 0 {
		t.Fatalf("finish interrupted clean: %d %v", count, err)
	}
	reused := f.ask(draft)
	if reused.Answer != nil || reused.Receipt != nil || reused.Continuation != nil || reused.State != StateWaiting {
		t.Fatalf("republished question: %+v", reused)
	}
}

func TestCleanKeepsQuestionIfItsWaitCannotBeSaved(t *testing.T) {
	f := newFixture(t)
	draft := f.choice("backlog/period")
	draft.BacklogItems = []string{f.backlogItem("ply")}
	q := f.ask(draft)
	f.answer(q.QuestionID, "answer-period", "short")
	work, err := workspace.DefinedProjectWork(f.root, "ply")
	if err != nil {
		t.Fatal(err)
	}
	failure := errors.New("backlog unavailable")
	cutoff := f.now.Add(time.Hour)
	for _, apply := range []bool{false, true} {
		count, err := RemoveExpired(work, cutoff, apply, func(string, backlog.Period) error { return failure })
		if !errors.Is(err, failure) || count != 0 {
			t.Fatalf("apply %v: %d %v", apply, count, err)
		}
	}
	shown, err := Show(f.d, f.root, q.QuestionID)
	if err != nil || shown.State != StateAnswered {
		t.Fatalf("after failed transfer: %+v %v", shown, err)
	}
}
