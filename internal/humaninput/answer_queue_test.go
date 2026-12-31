package humaninput

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
)

func (f *hiFixture) backlogStore(project string) backlog.Store {
	f.t.Helper()
	dir, err := projectdata.For(project, filepath.Join(f.root, project)).Backlog()
	if err != nil {
		f.t.Fatal(err)
	}
	return backlog.Open(dir)
}

func (f *hiFixture) rank(id string) string {
	f.t.Helper()
	item, err := f.backlogStore("ply").Read(id)
	if err != nil {
		f.t.Fatal(err)
	}
	return item.QueueRank
}

func (f *hiFixture) queueOrder() []string {
	f.t.Helper()
	queue, err := f.backlogStore("ply").Queue(nil)
	if err != nil {
		f.t.Fatal(err)
	}
	var ids []string
	for _, entry := range queue.Items {
		ids = append(ids, entry.ID)
	}
	return ids
}

type queueCard struct {
	unplaced, placed, done, before string
	question                       Question
}

func (f *hiFixture) queueCard(key string, options ...Option) queueCard {
	f.t.Helper()
	c := queueCard{before: f.backlogItem("ply"), unplaced: f.backlogItem("ply"), placed: f.backlogItem("ply"), done: f.backlogItem("ply")}
	store := f.backlogStore("ply")
	for _, id := range []string{c.before, c.placed} {
		if _, err := store.QueueAdd(id); err != nil {
			f.t.Fatal(err)
		}
	}
	if _, err := store.SetStatus(c.done, backlog.StatusDone); err != nil {
		f.t.Fatal(err)
	}
	draft := f.choice(key)
	if len(options) != 0 {
		draft.Options = options
	}
	draft.BacklogItems = []string{c.unplaced, c.placed, c.done}
	c.question = f.ask(draft)
	return c
}

func (f *hiFixture) queuePreview(id, request string, v AnswerValue) Preview {
	f.t.Helper()
	out, err := PreviewAnswerWithQueue(f.d, f.root, id, request, v)
	if err != nil {
		f.t.Fatalf("preview: %v", err)
	}
	return out
}

func canonicalSHA256(t *testing.T, v map[string]any) string {
	t.Helper()
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func TestQueuedAnswerPutsTheCardsOpenItemsWithoutPlaceLastInTheQueue(t *testing.T) {
	f := newFixture(t)
	c := f.queueCard("queue/one")
	placedRank := f.rank(c.placed)
	q := c.question
	p := f.queuePreview(q.QuestionID, "request-queue-1", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")})
	want := map[string]any{
		"kind": RequestKind, "schema_version": 1, "mode": Mode, "purpose": PurposeAnswer, "workspace": f.root,
		"question_id": q.QuestionID, "question_sha256": q.QuestionSHA256,
		"scope":      map[string]any{"project_id": "ply", "repo_id": nil, "task_id": nil, "activity_id": q.Scope.ActivityID, "activity_title": q.Scope.ActivityTitle},
		"request_id": "request-queue-1", "answer": map[string]any{"answer_kind": AnswerChoice, "option_id": "short", "text": nil},
		"queue_items": []any{c.unplaced},
	}
	want["binding_sha256"] = canonicalSHA256(t, want)
	var got map[string]any
	if err := json.Unmarshal(mustJSON(t, p.Request), &got); err != nil {
		t.Fatal(err)
	}
	if canonicalSHA256(t, got) != canonicalSHA256(t, want) {
		t.Fatalf("request = %s\nwant %v", mustJSON(t, p.Request), want)
	}
	if p.RequestSHA256 != canonicalSHA256(t, want) {
		t.Fatalf("request_sha256 = %s", p.RequestSHA256)
	}
	if f.rank(c.unplaced) != "" {
		t.Fatalf("preview changed the queue")
	}
	s, err := Apply(f.d, f.root, p.Request)
	if err != nil || s.State != StatusRecorded {
		t.Fatalf("apply: %+v %v", s, err)
	}
	if a := s.Question.Answer; !slices.Equal(a.QueuedItems, []string{c.unplaced}) || a.QueuePending {
		t.Fatalf("answer = %+v", a)
	}
	if got := f.queueOrder(); !slices.Equal(got, []string{c.before, c.placed, c.unplaced}) {
		t.Fatalf("queue = %v", got)
	}
	if f.rank(c.placed) != placedRank || f.rank(c.done) != "" {
		t.Fatalf("placed rank %q, done rank %q", f.rank(c.placed), f.rank(c.done))
	}
	shown, err := Show(f.d, f.root, q.QuestionID)
	if err != nil || !slices.Equal(shown.Answer.QueuedItems, []string{c.unplaced}) || shown.Answer.QueuePending {
		t.Fatalf("show: %+v %v", shown.Answer, err)
	}
	b, err := Encode(shown)
	if err != nil || !strings.Contains(string(b), `"queue_pending":false,"queued_items":["`+c.unplaced+`"]`) {
		t.Fatalf("encoded: %s %v", b, err)
	}
}

func TestQueuedItemsLeaveOutItemsClosedBeforeTheAnswerIsStored(t *testing.T) {
	f := newFixture(t)
	c := f.queueCard("queue/closed")
	p := f.queuePreview(c.question.QuestionID, "request-closed-1", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")})
	if _, err := f.backlogStore("ply").SetStatus(c.unplaced, backlog.StatusDone); err != nil {
		t.Fatal(err)
	}
	s, err := Apply(f.d, f.root, p.Request)
	if err != nil || s.State != StatusRecorded || len(s.Question.Answer.QueuedItems) != 0 || s.Question.Answer.QueuePending {
		t.Fatalf("apply: %+v %v", s, err)
	}
	if f.rank(c.unplaced) != "" {
		t.Fatalf("a closed item was placed")
	}
}

func TestReplayOfACompletedQueuedAnswerLeavesTheQueue(t *testing.T) {
	f := newFixture(t)
	c := f.queueCard("queue/replay")
	p := f.queuePreview(c.question.QuestionID, "request-replay-1", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")})
	if s, err := Apply(f.d, f.root, p.Request); err != nil || s.State != StatusRecorded {
		t.Fatalf("apply: %+v %v", s, err)
	}
	if _, err := f.backlogStore("ply").QueueRemove(c.unplaced); err != nil {
		t.Fatal(err)
	}
	s, err := Apply(f.d, f.root, p.Request)
	if err != nil || s.State != StatusRecorded || !slices.Equal(s.Question.Answer.QueuedItems, []string{c.unplaced}) {
		t.Fatalf("replay: %+v %v", s, err)
	}
	if f.rank(c.unplaced) != "" {
		t.Fatalf("replay put %s back in the queue", c.unplaced)
	}
}

func TestAnswerWithoutQueueKeepsItsRequestDigestAndLeavesTheQueue(t *testing.T) {
	f := newFixture(t)
	c := f.queueCard("queue/none")
	p := f.preview(c.question.QuestionID, "request-queue-2", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")})
	if b := mustJSON(t, p.Request); strings.Contains(string(b), "queue_items") {
		t.Fatalf("request without queue: %s", b)
	}
	s, err := Apply(f.d, f.root, p.Request)
	if err != nil || s.State != StatusRecorded {
		t.Fatalf("apply: %+v %v", s, err)
	}
	if b := mustJSON(t, s.Question.Answer); !strings.Contains(string(b), `"queued_items":[]`) {
		t.Fatalf("answer: %s", b)
	}
	if f.rank(c.unplaced) != "" {
		t.Fatalf("an answer without queue placed %s", c.unplaced)
	}
}

func TestQueueIsIgnoredForRejectOtherAndTextAnswers(t *testing.T) {
	f := newFixture(t)
	reject := f.queueCard("queue/reject", Option{ID: "godta", Label: "Godta", Consequence: "Ja."}, Option{ID: RejectOptionID, Label: "Avvis", Consequence: "Nei."})
	other := f.queueCard("queue/other")
	text := f.text("queue/text")
	text.BacklogItems = []string{f.backlogItem("ply")}
	textQuestion := f.ask(text)
	for _, tc := range []struct {
		name string
		id   string
		v    AnswerValue
	}{
		{"reject", reject.question.QuestionID, AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr(RejectOptionID)}},
		{"other", other.question.QuestionID, AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr(OtherOption.ID), Text: ptr("Noe annet.")}},
		{"text", textQuestion.QuestionID, AnswerValue{AnswerKind: AnswerText, Text: ptr("Heading")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := f.queuePreview(tc.id, "request-ignored-"+tc.name, tc.v)
			if p.Request.QueueItems != nil {
				t.Fatalf("queue_items = %v", p.Request.QueueItems)
			}
			s, err := Apply(f.d, f.root, p.Request)
			if err != nil || s.State != StatusRecorded || len(s.Question.Answer.QueuedItems) != 0 {
				t.Fatalf("apply: %+v %v", s, err)
			}
		})
	}
	if f.rank(reject.unplaced) != "" || f.rank(other.unplaced) != "" || f.rank(text.BacklogItems[0]) != "" {
		t.Fatalf("an ignored queue choice placed an item")
	}
}

func TestApplyRefusesQueueItemsThePreviewCouldNotHaveShown(t *testing.T) {
	f := newFixture(t)
	reject := f.queueCard("queue/refuse-reject", Option{ID: "godta", Label: "Godta", Consequence: "Ja."}, Option{ID: RejectOptionID, Label: "Avvis", Consequence: "Nei."})
	c := f.queueCard("queue/refuse")
	foreign := f.backlogItem("ply")
	for _, tc := range []struct {
		name  string
		id    string
		v     AnswerValue
		items []string
		code  string
	}{
		{"not on the card", c.question.QuestionID, AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")}, []string{foreign}, CodeRequestMismatch},
		{"twice", c.question.QuestionID, AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")}, []string{c.unplaced, c.unplaced}, CodeInvalidRequest},
		{"reject", reject.question.QuestionID, AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr(RejectOptionID)}, []string{reject.unplaced}, CodeRequestMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := f.preview(tc.id, "request-refused-"+strings.ReplaceAll(tc.name, " ", "-"), tc.v).Request
			r.QueueItems = tc.items
			r.BindingSHA256 = bindingOf(r)
			before := snapshot(t, f.root)
			s, err := Apply(f.d, f.root, r)
			wantCode(t, err, tc.code)
			if s.State != StatusNotRecorded {
				t.Fatalf("status: %+v", s)
			}
			sameSnapshot(t, before, snapshot(t, f.root))
		})
	}
}

func failingAt(d Dependencies, point string) Dependencies {
	d.Fault = func(at string) error {
		if at == point {
			return errors.New("interrupted at " + point)
		}
		return nil
	}
	return d
}

func TestAnswerStoredBeforeTheQueueWriteIsFinishedByTheSameRequest(t *testing.T) {
	f := newFixture(t)
	c := f.queueCard("queue/interrupted", Option{ID: "godta", Label: "Godta", Consequence: "Ja."}, Option{ID: RejectOptionID, Label: "Avvis", Consequence: "Nei."})
	p := f.queuePreview(c.question.QuestionID, "request-queue-3", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("godta")})
	recorded := 0
	interrupted := failingAt(f.d, "before_queue_write "+c.unplaced)
	interrupted.AnswerRecorded = func(Question) { recorded++ }
	s, err := Apply(interrupted, f.root, p.Request)
	if err == nil || s.State != StatusRecorded || !s.Question.Answer.QueuePending || !slices.Equal(s.Question.Answer.QueuedItems, []string{c.unplaced}) {
		t.Fatalf("interrupted apply: %+v %v", s, err)
	}
	if !slices.ContainsFunc(s.Reasons, func(r Reason) bool { return r.Code == CodeQueueIncomplete }) {
		t.Fatalf("reasons = %+v", s.Reasons)
	}
	if f.rank(c.unplaced) != "" || recorded != 0 {
		t.Fatalf("after interruption: rank %q, recorded %d", f.rank(c.unplaced), recorded)
	}
	if shown, err := Show(f.d, f.root, c.question.QuestionID); err != nil || !shown.Answer.QueuePending {
		t.Fatalf("show: %+v %v", shown.Answer, err)
	}
	reject := p.Request
	reject.RequestID, reject.QueueItems, reject.Answer = "request-reject-3", nil, AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr(RejectOptionID)}
	reject.BindingSHA256 = bindingOf(reject)
	if s, err := Apply(f.d, f.root, reject); codeOf(err) != CodeAlreadyAnswered || s.State != StatusOtherWinner {
		t.Fatalf("later answer: %+v %v", s, err)
	}
	finishing := f.d
	finishing.AnswerRecorded = func(Question) { recorded++ }
	s, err = Apply(finishing, f.root, p.Request)
	if err != nil || s.State != StatusRecorded || s.Question.Answer.QueuePending || len(s.Reasons) != 0 {
		t.Fatalf("finishing apply: %+v %v", s, err)
	}
	if f.rank(c.unplaced) == "" || recorded != 1 {
		t.Fatalf("after finishing: rank %q, recorded %d", f.rank(c.unplaced), recorded)
	}
}

func TestQueueWriteFailingOnALaterItemIsFinishedByTheNextApply(t *testing.T) {
	f := newFixture(t)
	first, second := f.backlogItem("ply"), f.backlogItem("ply")
	draft := f.choice("queue/second-fails")
	draft.BacklogItems = []string{first, second}
	q := f.ask(draft)
	p := f.queuePreview(q.QuestionID, "request-second-1", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")})
	if s, err := Apply(failingAt(f.d, "before_queue_write "+second), f.root, p.Request); err == nil || !s.Question.Answer.QueuePending {
		t.Fatalf("failing apply: %+v %v", s, err)
	}
	firstRank := f.rank(first)
	if firstRank == "" || f.rank(second) != "" {
		t.Fatalf("after failure: %q %q", firstRank, f.rank(second))
	}
	s, err := Apply(f.d, f.root, p.Request)
	if err != nil || s.Question.Answer.QueuePending || !slices.Equal(s.Question.Answer.QueuedItems, []string{first, second}) {
		t.Fatalf("finishing apply: %+v %v", s, err)
	}
	if f.rank(first) != firstRank || f.rank(second) == "" {
		t.Fatalf("after finishing: %q %q", f.rank(first), f.rank(second))
	}
	if got := f.queueOrder(); !slices.Equal(got, []string{first, second}) {
		t.Fatalf("queue = %v", got)
	}
}

func TestAnswerRequestWithAnEmptyQueueItemsListIsRefused(t *testing.T) {
	f := newFixture(t)
	c := f.queueCard("queue/empty-list")
	p := f.preview(c.question.QuestionID, "request-empty-1", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")})
	var fields map[string]any
	if err := json.Unmarshal(mustJSON(t, p.Request), &fields); err != nil {
		t.Fatal(err)
	}
	fields["queue_items"] = []any{}
	delete(fields, "binding_sha256")
	fields["binding_sha256"] = canonicalSHA256(t, fields)
	file := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(file, mustJSON(t, fields), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadAnswerRequest(file)
	wantCode(t, err, CodeInvalidRequest)
}

func TestUnreadableQueueItemRefusesTheAnswerBeforeAnythingIsStored(t *testing.T) {
	f := newFixture(t)
	c := f.queueCard("queue/unreadable")
	p := f.queuePreview(c.question.QuestionID, "request-unreadable-1", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("short")})
	dir, err := projectdata.For("ply", filepath.Join(f.root, "ply")).Backlog()
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, c.unplaced+".json")
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) })
	s, err := Apply(f.d, f.root, p.Request)
	wantCode(t, err, CodeStateInvalid)
	if s.State != StatusNotRecorded || len(s.Reasons) != 1 || s.Reasons[0].Code != CodeStateInvalid {
		t.Fatalf("status: %+v", s)
	}
}
