package humaninput

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestChoiceQuestionEndsWithOtherOption(t *testing.T) {
	f := newFixture(t)
	draft := f.choice("other/stored")
	q := f.ask(draft)
	want := append(append([]Option{}, draft.Options...), Option{ID: "annet", Label: "Annet", Consequence: "Du skriver hva du mener; agenten leser kommentaren."})
	if !slices.Equal(q.Options, want) {
		t.Fatalf("published options = %+v, want %+v", q.Options, want)
	}
	shown, err := Show(f.d, f.root, q.QuestionID)
	if err != nil || !slices.Equal(shown.Options, want) {
		t.Fatalf("shown options = %+v, %v", shown.Options, err)
	}
	if again := f.ask(draft); again.QuestionSHA256 != q.QuestionSHA256 {
		t.Fatal("asking the same draft again must find the same question")
	}
	if text := f.ask(f.text("other/text")); len(text.Options) != 0 {
		t.Fatalf("a text question got options: %+v", text.Options)
	}
}

func TestFiveOwnOptionsFillTheQuestion(t *testing.T) {
	f := newFixture(t)
	q := f.choice("other/five")
	q.Options = append(q.Options, sevenMore()[:3]...)
	if got := f.ask(q); len(got.Options) != 6 || got.Options[5].ID != "annet" {
		t.Fatalf("options = %+v", got.Options)
	}
}

func TestSixOwnOptionsSayPlyAddsOther(t *testing.T) {
	f := newFixture(t)
	q := f.choice("other/six")
	q.Options = append(q.Options, sevenMore()[:4]...)
	_, err := AskDraft(f.d, f.root, q)
	wantCode(t, err, CodeInvalidDraft)
	if !strings.Contains(err.Error(), "«Annet»") || !strings.Contains(err.Error(), "2 to 5") {
		t.Fatalf("error does not explain the built-in choice: %v", err)
	}
}

func TestReservedOtherOptionIsRefused(t *testing.T) {
	f := newFixture(t)
	cases := map[string]func(*QuestionDraft){
		"id":    func(q *QuestionDraft) { q.Options[0].ID = "annet" },
		"label": func(q *QuestionDraft) { q.Options[1].Label = "Annet" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			q := f.choice("other/reserved")
			q.Options = append([]Option{}, q.Options...)
			change(&q)
			_, err := AskDraft(f.d, f.root, q)
			wantCode(t, err, CodeInvalidArguments)
			if _, err := os.Lstat(f.store("ply").dir()); !os.IsNotExist(err) {
				t.Fatal("a rejected draft created the store")
			}
		})
	}
}

func TestOtherAnswerNeedsText(t *testing.T) {
	f := newFixture(t)
	q := f.ask(f.choice("other/answer"))
	before := snapshot(t, f.root)
	_, err := PreviewAnswer(f.d, f.root, q.QuestionID, "request-other-empty", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("annet")})
	wantCode(t, err, CodeInvalidAnswer)
	sameSnapshot(t, before, snapshot(t, f.root))

	text := "Ingen av delene; skriv en kort README-lenke."
	p := f.preview(q.QuestionID, "request-other-text", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("annet"), Text: &text})
	if _, err := Apply(f.d, f.root, p.Request); err != nil {
		t.Fatal(err)
	}
	shown, err := Show(f.d, f.root, q.QuestionID)
	if err != nil || shown.Answer == nil || *shown.Answer.OptionID != "annet" || shown.Answer.Text == nil || *shown.Answer.Text != text {
		t.Fatalf("answer = %+v, %v", shown.Answer, err)
	}
}

// storeLegacy rewrites the stored question q as Ply stored it before it added
// «Annet», with these options.
func storeLegacy(t *testing.T, f *hiFixture, q Question, options []Option) {
	t.Helper()
	s, err := locate(f.root, q.QuestionID)
	if err != nil {
		t.Fatal(err)
	}
	path := questionPath(s, q.QuestionID)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record questionRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	record.Options = options
	record.QuestionSHA256 = questionDigest(record)
	record.RecordSHA256 = questionProof(record)
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, canonical(record), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestQuestionStoredWithoutOtherStaysAsItIs(t *testing.T) {
	cases := map[string][]Option{
		// Six options of its own, one of them the agent's own «Annet».
		"six with own annet": append([]Option{{ID: "short", Label: "Short version", Consequence: "One page."}, {ID: "full", Label: "Full version", Consequence: "All sections."}, {ID: "annet", Label: "Annet", Consequence: "Agentens eget valg."}}, sevenMore()[:3]...),
		// Two options, the last one written exactly like the built-in choice.
		"two ending like other": {{ID: "short", Label: "Short version", Consequence: "One page."}, OtherOption},
	}
	for name, options := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			q := f.ask(f.choice("other/legacy"))
			storeLegacy(t, f, q, options)
			before := snapshot(t, f.root)
			shown, err := Show(f.d, f.root, q.QuestionID)
			if err != nil || !slices.Equal(shown.Options, options) {
				t.Fatalf("legacy question = %+v, %v", shown.Options, err)
			}
			sameSnapshot(t, before, snapshot(t, f.root))
		})
	}
}

func TestOwnAnnetOptionIsAnsweredWithoutText(t *testing.T) {
	f := newFixture(t)
	q := f.ask(f.choice("other/own-annet"))
	storeLegacy(t, f, q, []Option{{ID: "short", Label: "Short version", Consequence: "One page."}, {ID: "annet", Label: "Annet", Consequence: "Agentens eget valg."}})
	p := f.preview(q.QuestionID, "request-own-annet", AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("annet")})
	if s, err := Apply(f.d, f.root, p.Request); err != nil || s.State != StatusRecorded {
		t.Fatalf("apply: %+v %v", s, err)
	}
}

func TestStoredOtherAnswerWithoutTextStillReads(t *testing.T) {
	f := newFixture(t)
	q := f.ask(f.choice("other/stored-answer"))
	// An answer recorded without text, as the store may hold it.
	request := AnswerRequest{Kind: RequestKind, SchemaVersion: SchemaVersion, Mode: Mode, Purpose: PurposeAnswer, Workspace: f.root, QuestionID: q.QuestionID, QuestionSHA256: q.QuestionSHA256, Scope: q.Scope, RequestID: "request-stored-other", Answer: AnswerValue{AnswerKind: AnswerChoice, OptionID: ptr("annet")}}
	request.BindingSHA256 = bindingOf(request)
	s, err := locate(f.root, q.QuestionID)
	if err != nil {
		t.Fatal(err)
	}
	path := answerPath(s, q.QuestionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	question, err := readQuestionRecord(s, q.QuestionID)
	mustDo(t, err)
	record := answerRecord{EvidenceSHA256: answerEvidence(question.WorkspaceID, q.QuestionSHA256, RequestSHA256(request)), Request: request, RequestSHA256: digestOf(request), RecordedAtUTC: q.CreatedAtUTC}
	if err := os.WriteFile(path, canonical(record), 0o600); err != nil {
		t.Fatal(err)
	}
	shown, err := Show(f.d, f.root, q.QuestionID)
	if err != nil || shown.Answer == nil || *shown.Answer.OptionID != "annet" || shown.Answer.Text != nil {
		t.Fatalf("stored answer = %+v, %v", shown.Answer, err)
	}
}
