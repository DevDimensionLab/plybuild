package humaninput

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// backlogItem adds one open item to project's backlog and returns its ID.
func (f *hiFixture) backlogItem(project string) string {
	f.t.Helper()
	dir, err := projectdata.For(project, filepath.Join(f.root, project)).Backlog()
	if err != nil {
		f.t.Fatal(err)
	}
	item, err := backlog.Open(dir).Add("Item", "Work", "ply-plan")
	if err != nil {
		f.t.Fatal(err)
	}
	return item.ID
}

func TestAskStoresAndShowsBacklogItems(t *testing.T) {
	f := newFixture(t)
	first, second := f.backlogItem("ply"), f.backlogItem("ply")
	draft := f.choice("linked/one")
	draft.BacklogItems = []string{second, first}
	q := f.ask(draft)
	if !slices.Equal(q.BacklogItems, []string{second, first}) {
		t.Fatalf("ask: %+v", q.BacklogItems)
	}
	shown, err := Show(f.d, f.root, q.QuestionID)
	if err != nil || !slices.Equal(shown.BacklogItems, []string{second, first}) {
		t.Fatalf("show: %+v %v", shown.BacklogItems, err)
	}
	b, err := Encode(shown)
	if err != nil || !strings.Contains(string(b), `"backlog_items":["`+second+`","`+first+`"]`) {
		t.Fatalf("encoded: %s %v", b, err)
	}
	if again := f.ask(draft); again.QuestionID != q.QuestionID || again.QuestionSHA256 != q.QuestionSHA256 {
		t.Fatalf("replay: %+v", again)
	}
	changed := draft
	changed.BacklogItems = []string{first}
	_, err = AskDraft(f.d, f.root, changed)
	wantCode(t, err, CodePublicationConflict)
}

func TestQuestionWithoutBacklogItemsKeepsItsDigestAndShowsAnEmptyList(t *testing.T) {
	f := newFixture(t)
	q := f.ask(f.choice("unlinked/one"))
	ws, err := workspace.ObserveWorkspaceRoot(f.d.Workspace.Files, f.root)
	mustDo(t, err)
	before := digestOf(struct {
		Purpose        string   `json:"purpose"`
		Workspace      string   `json:"workspace"`
		QuestionID     string   `json:"question_id"`
		PublicationKey string   `json:"publication_key"`
		Scope          Scope    `json:"scope"`
		Text           string   `json:"text"`
		Reason         string   `json:"reason"`
		AnswerKind     string   `json:"answer_kind"`
		Options        []Option `json:"options"`
	}{"human_input_question_v1", ws.ID, q.QuestionID, q.PublicationKey, q.Scope, q.Text, q.Reason, q.AnswerKind, q.Options})
	if q.QuestionSHA256 != before {
		t.Fatalf("digest changed for a question without backlog items: %s != %s", q.QuestionSHA256, before)
	}
	b, err := Encode(q)
	if err != nil || !strings.Contains(string(b), `"backlog_items":[]`) {
		t.Fatalf("encoded: %s %v", b, err)
	}
	stored, err := os.ReadFile(questionPath(store{workspace.ProjectWork{Workspace: f.root, Project: "ply", Dir: f.workDir("ply")}}, q.QuestionID))
	if err != nil || strings.Contains(string(stored), "backlog_items") {
		t.Fatalf("stored record: %s %v", stored, err)
	}
}

func (f *hiFixture) workDir(project string) string {
	f.t.Helper()
	dir, err := projectdata.For(project, filepath.Join(f.root, project)).Work()
	if err != nil {
		f.t.Fatal(err)
	}
	return dir
}

func TestAskRefusesInvalidBacklogItemsBeforeAnyStoreIsCreated(t *testing.T) {
	f := newFixture(t)
	known := f.backlogItem("ply")
	foreign := f.backlogItem("other")
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("20261218-%08x", i)
	}
	for _, tc := range []struct {
		name  string
		items []string
		code  string
	}{
		{"unknown", []string{known, "20261218-9f916047"}, CodeScopeInvalid},
		{"other project", []string{foreign}, CodeScopeInvalid},
		{"duplicate", []string{known, known}, CodeInvalidDraft},
		{"malformed", []string{"PLAN-1"}, CodeInvalidDraft},
		{"too many", tooMany, CodeInvalidDraft},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := snapshot(t, f.root)
			draft := f.choice("invalid/" + strings.ReplaceAll(tc.name, " ", "-"))
			draft.BacklogItems = tc.items
			_, err := AskDraft(f.d, f.root, draft)
			wantCode(t, err, tc.code)
			sameSnapshot(t, before, snapshot(t, f.root))
		})
	}
}

func TestReadDraftAcceptsBacklogItems(t *testing.T) {
	f := newFixture(t)
	id := f.backlogItem("ply")
	draft := f.text("linked/read")
	draft.BacklogItems = []string{id}
	path := filepath.Join(f.root, "draft.json")
	if err := os.WriteFile(path, mustJSON(t, draft), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := ReadDraft(path)
	if err != nil || !slices.Equal(read.BacklogItems, []string{id}) {
		t.Fatalf("read: %+v %v", read, err)
	}
}

func TestWaitingBacklogItemsCountsOnlyUnansweredQuestions(t *testing.T) {
	f := newFixture(t)
	waiting, answered, withdrawn := f.backlogItem("ply"), f.backlogItem("ply"), f.backlogItem("ply")
	ask := func(key, item string) Question {
		draft := f.choice(key)
		draft.BacklogItems = []string{item}
		return f.ask(draft)
	}
	ask("linked/waiting", waiting)
	f.answer(ask("linked/answered", answered).QuestionID, "request-linked-1", "short")
	if _, err := Withdraw(f.d, f.root, ask("linked/withdrawn", withdrawn).QuestionID, "Not needed."); err != nil {
		t.Fatal(err)
	}
	items, err := WaitingBacklogItems(workspace.ProjectWork{Workspace: f.root, Project: "ply", Dir: f.workDir("ply")})
	if err != nil || len(items) != 1 || !items[waiting] {
		t.Fatalf("waiting items: %v %v", items, err)
	}
}

// The backlog asks on every list, so only waiting questions are read: a broken
// answered one cannot hide which items wait, and a broken waiting one fails.
func TestWaitingBacklogItemsReadsOnlyWaitingQuestions(t *testing.T) {
	f := newFixture(t)
	waiting := f.backlogItem("ply")
	linked := f.choice("linked/waiting")
	linked.BacklogItems = []string{waiting}
	f.ask(linked)
	f.answer(f.ask(f.choice("unlinked/answered")).QuestionID, "request-unlinked-1", "short")
	unlinked := f.ask(f.choice("unlinked/broken"))
	work := workspace.ProjectWork{Workspace: f.root, Project: "ply", Dir: f.workDir("ply")}
	if err := os.WriteFile(answerPath(store{work}, unlinked.QuestionID), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Show(f.d, f.root, unlinked.QuestionID); err == nil {
		t.Fatal("the broken answer was not noticed by show")
	}
	items, err := WaitingBacklogItems(work)
	if err != nil || len(items) != 1 || !items[waiting] {
		t.Fatalf("waiting items: %v %v", items, err)
	}
	answered := f.choice("linked/answered-broken")
	answered.BacklogItems = []string{f.backlogItem("ply")}
	answeredID := f.ask(answered).QuestionID
	f.answer(answeredID, "request-linked-2", "short")
	if err := os.WriteFile(answerPath(store{work}, answeredID), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if items, err := WaitingBacklogItems(work); err != nil || len(items) != 1 || !items[waiting] {
		t.Fatalf("a broken answered question hid the waiting items: %v %v", items, err)
	}
	broken := f.choice("linked/waiting-broken")
	broken.BacklogItems = []string{f.backlogItem("ply")}
	if err := os.WriteFile(questionPath(store{work}, f.ask(broken).QuestionID), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if items, err := WaitingBacklogItems(work); err == nil {
		t.Fatalf("a broken waiting question with items gave %v", items)
	}
}

func TestReadDraftAcceptsPlanLinks(t *testing.T) {
	f := newFixture(t)
	draft := f.text("linked/plan")
	draft.Plans = []string{"PLAN-2", "PLAN-1/review"}
	path := filepath.Join(f.root, "draft.json")
	if err := os.WriteFile(path, mustJSON(t, draft), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := ReadDraft(path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(read.Plans, draft.Plans) {
		t.Fatal("missing links in draft")
	}
}

func TestDraftPlanLinksMustBeUniqueAndAtMost32(t *testing.T) {
	f := newFixture(t)
	draft := f.text("linked/plans")
	for i := 1; i <= 32; i++ {
		draft.Plans = append(draft.Plans, fmt.Sprintf("PLAN-%d", i))
	}
	if err := validateDraft(draft); err != nil {
		t.Fatal(err)
	}
	for name, refs := range map[string][]string{"too many": append(draft.Plans, "PLAN-33"), "duplicate": {"PLAN-1/review", "PLAN-1/review"}} {
		t.Run(name, func(t *testing.T) {
			draft.Plans = refs
			wantCode(t, validateDraft(draft), CodeInvalidDraft)
		})
	}
}

func TestWaitingIndexesRejectSymlinkedQuestionDirectory(t *testing.T) {
	f := newFixture(t)
	f.ask(f.choice("inventory/symlink"))
	st := f.store("ply")
	dir := filepath.Join(st.dir(), "questions")
	mustDo(t, os.Rename(dir, dir+".moved"))
	mustDo(t, os.Symlink(dir+".moved", dir))
	if items, err := WaitingBacklogItems(st.work); err == nil || items != nil {
		t.Fatalf("backlog index = %v, %v; want inventory error", items, err)
	}
	if items, invalid := WaitingPlanQuestions(st.work); items != nil || len(invalid) != 1 || invalid[0].File != "questions" {
		t.Fatalf("plan index = %v, %v; want inventory error", items, invalid)
	}
}
