package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// hiBundle is absolute because fixtures change the working directory.
var hiBundle = func() string {
	p, err := filepath.Abs("../schemas/workflow-human-input-v1")
	if err != nil {
		panic(err)
	}
	return p
}()

// hiWorkspace creates a physical workspace with project ply (repo ply) at root,
// which must be a new directory in the test's own temporary directory.
func hiWorkspace(t *testing.T, root string) (humaninput.Dependencies, string) {
	t.Helper()
	repo := filepath.Join(root, "ply", "main")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.name", "HI01"}, {"config", "user.email", "hi01@example.invalid"}, {"commit", "--allow-empty", "-m", "base"}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	old, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(old) })
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	w := taskwork.SystemDependencies()
	if _, err := workspace.Init(w.Dependencies); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.AddProject(w.Dependencies, workspace.ProjectAddInput{ProjectID: "ply", Name: "Ply", Wrapper: filepath.Join(root, "ply"), Repos: []workspace.RepoInput{{RepoID: "ply", Path: repo}}}); err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 10, 18, 18, 0, 0, 0, time.UTC)
	return humaninput.Dependencies{Workspace: w, Now: func() time.Time { clock = clock.Add(time.Second); return clock }, Poll: time.Millisecond}, repo
}

// hiRun executes one public command in process and returns stdout and error.
// hiStoreDirs are the human-input stores of the Projects of root, by ID.
func hiStoreDirs(t *testing.T, root string) map[workspace.ProjectID]string {
	t.Helper()
	works, err := workspace.DefinedWork(root)
	if err != nil {
		t.Fatal(err)
	}
	out := map[workspace.ProjectID]string{}
	for _, work := range works {
		out[work.Project] = work.HumanInput()
	}
	return out
}

func hiStampFactTimes(t *testing.T, d humaninput.Dependencies, root string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		q, err := humaninput.Show(d, root, id)
		if err != nil {
			t.Fatal(err)
		}
		times := map[string]string{"questions": q.CreatedAtUTC}
		if q.Answer != nil {
			times["answers"] = q.Answer.RecordedAtUTC
		}
		if q.Receipt != nil {
			times["receipts"] = q.Receipt.ReportedAtUTC
		}
		if q.Continuation != nil {
			times["continuations"] = q.Continuation.ReportedAtUTC
		}
		if q.Withdrawal != nil {
			times["withdrawals"] = q.Withdrawal.WithdrawnAtUTC
		}
		for kind, at := range times {
			when, err := time.Parse(time.RFC3339Nano, at)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filepath.Join(hiStoreDirs(t, root)[workspace.ProjectID(q.Scope.ProjectID)], kind, id+".json"), when, when); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// noAnswerMessage sends no message to the session that asked.
func noAnswerMessage(io.Writer, string, humaninput.Question) (string, error) { return "", nil }

// noQuestionDisplay syncs no display.
func noQuestionDisplay(io.Writer, string, humaninput.Question) {}

func hiRun(t *testing.T, d humaninput.Dependencies, args ...string) (json.RawMessage, error) {
	t.Helper()
	return hiRunWith(t, d, noQuestionDisplay, args...)
}

func hiRunWith(t *testing.T, d humaninput.Dependencies, display questionDisplay, args ...string) (json.RawMessage, error) {
	t.Helper()
	c := newWorkflowInputCommand(d, display, noAnswerMessage)
	var out, errout bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errout)
	c.SetArgs(args)
	c.SilenceErrors = true
	_, err := c.ExecuteC()
	return json.RawMessage(bytes.TrimSpace(out.Bytes())), err
}

func hiPublishReview(t *testing.T, root, projectID string) string {
	t.Helper()
	return publication.ReviewKey(hiPublishReviewRun(t, root, projectID))
}

// hiPublishReviewRun publishes a review package and returns its run as
// publish gives it.
func hiPublishReviewRun(t *testing.T, root, projectID string) string {
	t.Helper()
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), workspace.ProjectID(projectID))
	if err != nil {
		t.Fatal(err)
	}
	store, err := openProjectPublications(project, root, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	dir := producerDir(t, root, "human-input-review", map[string]string{"review.json": `{"format_version":2,"title":"Review"}`})
	review, err := store.Publish(publication.Request{Project: projectID, Category: publication.ReviewCategory, Dir: dir, Entry: "review.json", Title: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	return review.Run
}

func hiField(t *testing.T, raw json.RawMessage, path ...string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("not JSON: %s", raw)
	}
	for _, p := range path {
		v = v.(map[string]any)[p]
	}
	s, _ := v.(string)
	return s
}

type hiExample struct {
	Name       string          `json:"name"`
	Definition string          `json:"definition"`
	Command    *string         `json:"command"`
	Exit       *int            `json:"exit"`
	Value      json.RawMessage `json:"value"`
}

type hiExamples struct {
	Status           string      `json:"status"`
	Schema           string      `json:"schema"`
	Workspace        string      `json:"workspace"`
	Valid            []hiExample `json:"valid"`
	SchemaInvalid    []hiExample `json:"schema_invalid"`
	CanonicalVectors []struct {
		Name          string `json:"name"`
		CanonicalUTF8 string `json:"canonical_utf8"`
		RequestSHA256 string `json:"request_sha256"`
	} `json:"canonical_request_vectors"`
}

// hiJourney drives the actual commands through every public result and
// returns them as labeled examples.
func hiJourney(t *testing.T, d humaninput.Dependencies, root, repo string) []hiExample {
	t.Helper()
	var out []hiExample
	add := func(name, def string, args []string, raw json.RawMessage, err error) json.RawMessage {
		exit := 0
		if err != nil {
			exit = 1
		}
		line := "ply workflow input " + strings.Join(args, " ")
		line = strings.ReplaceAll(line, root, "$WORKSPACE")
		out = append(out, hiExample{name, def, &line, &exit, raw})
		return raw
	}
	run := func(name, def string, args ...string) json.RawMessage {
		raw, err := hiRun(t, d, args...)
		if len(raw) == 0 {
			t.Fatalf("%s printed nothing: %v", name, err)
		}
		return add(name, def, args, raw, err)
	}
	file := func(name string, v any) string {
		p := filepath.Join(root, "inputs", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		b, ok := v.([]byte)
		if !ok {
			b, _ = json.Marshal(v)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ws := []string{"--workspace", root}
	choiceDraft := humaninput.QuestionDraft{Kind: humaninput.DraftKind, SchemaVersion: 1, PublicationKey: hiPublishReview(t, root, "ply"), ProjectID: "ply", RepoID: ptrTo("ply"), TaskID: nil, ActivityID: "conversation/docs-export", ActivityTitle: "Document the export format", Provider: "claude", SessionID: ptrTo("3087ad01-0000-4000-8000-000000000001"), OriginCWD: repo, Text: "Which README section should this task write?", Reason: "The goal leaves the scope of the README change open.", AnswerKind: humaninput.AnswerChoice, Options: []humaninput.Option{{ID: "short", Label: "Short usage note", Consequence: "One paragraph under Usage."}, {ID: "full", Label: "Full reference", Consequence: "A new section with every flag."}}}
	textDraft := choiceDraft
	textDraft.PublicationKey, textDraft.AnswerKind, textDraft.Options, textDraft.Text, textDraft.SessionID = hiPublishReview(t, root, "ply"), humaninput.AnswerText, []humaninput.Option{}, "What exact heading should the new section use?", nil
	textDraft.Provider = "codex"
	out = append(out, hiExample{"draft-choice", "question_draft", nil, nil, mustRaw(t, choiceDraft)}, hiExample{"draft-text", "question_draft", nil, nil, mustRaw(t, textDraft)})
	choice := run("ask-choice-waiting", "question", append([]string{"ask", "--file", file("choice.json", choiceDraft)}, ws...)...)
	cid := hiField(t, choice, "question_id")
	run("ask-choice-idempotent-replay", "question", append([]string{"ask", "--file", file("choice.json", choiceDraft)}, ws...)...)
	text := run("ask-text-waiting", "question", append([]string{"ask", "--file", file("text.json", textDraft)}, ws...)...)
	tid := hiField(t, text, "question_id")
	changed := choiceDraft
	changed.Text = "Which README section should this task write now?"
	run("error-publication-conflict", "error", append([]string{"ask", "--file", file("changed.json", changed)}, ws...)...)
	since := hiField(t, choice, "created_at_utc")
	hiStampFactTimes(t, d, root, cid, tid)
	run("list-first-page", "list", append([]string{"list", "--project", "ply", "--changed-since", since, "--limit", "1"}, ws...)...)
	page := out[len(out)-1].Value
	run("list-last-page", "list", append([]string{"list", "--project", "ply", "--changed-since", since, "--limit", "1", "--cursor", hiField(t, page, "next_cursor")}, ws...)...)
	run("wait-timeout-still-waiting", "wait", append([]string{"wait", cid, "--timeout-seconds", "1"}, ws...)...)
	run("status-not-recorded", "status", append([]string{"answer", "status", "app-choice-0001", "--question-id", cid}, ws...)...)
	run("error-invalid-answer-option", "error", append([]string{"answer", "preview", cid, "--request-id", "app-choice-0001", "--option-id", "medium"}, ws...)...)
	pc := run("preview-choice", "preview", append([]string{"answer", "preview", cid, "--request-id", "app-choice-0001", "--option-id", "full"}, ws...)...)
	var preview humaninput.Preview
	if err := json.Unmarshal(pc, &preview); err != nil {
		t.Fatal(err)
	}
	out = append(out, hiExample{"request-choice", "request", nil, nil, mustRaw(t, preview.Request)})
	other := run("preview-choice-competing", "preview", append([]string{"answer", "preview", cid, "--request-id", "app-choice-0002", "--option-id", "short"}, ws...)...)
	var competing humaninput.Preview
	_ = json.Unmarshal(other, &competing)
	run("apply-recorded", "status", "answer", "apply", "--workspace", root, "--file", file("request-choice.json", preview.Request))
	run("apply-replay-recorded", "status", "answer", "apply", "--workspace", root, "--file", file("request-choice.json", preview.Request))
	run("apply-other-winner", "status", "answer", "apply", "--workspace", root, "--file", file("request-competing.json", competing.Request))
	conflict := preview.Request
	conflict.Answer.OptionID = ptrTo("short")
	conflict.BindingSHA256 = bindingFor(t, conflict)
	run("apply-workspace-mismatch-not-recorded", "status", "answer", "apply", "--workspace", filepath.Join(root, "ply"), "--file", file("request-choice.json", preview.Request))
	run("apply-same-id-other-bytes", "status", "answer", "apply", "--workspace", root, "--file", file("request-conflict.json", conflict))
	run("status-recorded", "status", append([]string{"answer", "status", "app-choice-0001", "--question-id", cid}, ws...)...)
	run("status-other-winner", "status", append([]string{"answer", "status", "app-choice-0002", "--question-id", cid}, ws...)...)
	run("error-already-answered", "error", append([]string{"answer", "preview", cid, "--request-id", "app-choice-0003", "--option-id", "short"}, ws...)...)
	run("wait-answered", "wait", append([]string{"wait", cid, "--timeout-seconds", "1"}, ws...)...)
	sha := preview.RequestSHA256
	run("acknowledge-received", "question", append([]string{"acknowledge", cid, "--request-id", "app-choice-0001", "--request-sha256", sha}, ws...)...)
	run("continue-reported", "question", append([]string{"continue", cid, "--request-id", "app-choice-0001", "--request-sha256", sha, "--summary", "Wrote the full reference section into README.md."}, ws...)...)
	exact := "Export format\r\n  (v1) \n"
	tp := run("preview-text-exact", "preview", append([]string{"answer", "preview", tid, "--request-id", "app-text-0001", "--text-file", file("answer.txt", []byte(exact))}, ws...)...)
	var tpreview humaninput.Preview
	_ = json.Unmarshal(tp, &tpreview)
	out = append(out, hiExample{"request-text", "request", nil, nil, mustRaw(t, tpreview.Request)})
	// The maximal text answer: 4000 codepoints and 16000 UTF-8 bytes.
	run("preview-text-4000-codepoints-16000-bytes-boundary", "preview", append([]string{"answer", "preview", tid, "--request-id", "app-text-max-0001", "--text-file", file("answer-max.txt", []byte(strings.Repeat("\U0001F600", 4000)))}, ws...)...)
	run("error-invalid-answer-blank-text", "error", append([]string{"answer", "preview", tid, "--request-id", "app-text-0002", "--text-file", file("blank.txt", []byte(" \n\t"))}, ws...)...)
	run("apply-text-recorded", "status", "answer", "apply", "--workspace", root, "--file", file("request-text.json", tpreview.Request))
	run("show-text-answered", "question", append([]string{"show", tid}, ws...)...)
	run("continue-without-receipt", "question", append([]string{"continue", tid, "--request-id", "app-text-0001", "--request-sha256", tpreview.RequestSHA256, "--summary", "Used the exact text answer."}, ws...)...)
	gone := choiceDraft
	gone.PublicationKey = hiPublishReview(t, root, "ply")
	gq := run("ask-to-withdraw", "question", append([]string{"ask", "--file", file("gone.json", gone)}, ws...)...)
	gid := hiField(t, gq, "question_id")
	gp := run("preview-before-withdrawal", "preview", append([]string{"answer", "preview", gid, "--request-id", "app-gone-0001", "--option-id", "short"}, ws...)...)
	var gpreview humaninput.Preview
	_ = json.Unmarshal(gp, &gpreview)
	run("withdraw", "question", append([]string{"withdraw", gid, "--reason", "The goal already answers this."}, ws...)...)
	run("apply-after-withdrawal-not-recorded", "status", "answer", "apply", "--workspace", root, "--file", file("request-gone.json", gpreview.Request))
	run("wait-withdrawn", "wait", append([]string{"wait", gid, "--timeout-seconds", "1"}, ws...)...)
	run("list-all-states", "list", append([]string{"list", "--project", "ply"}, ws...)...)
	missing := "hiq_" + strings.Repeat("0", 32)
	run("status-unavailable", "status", append([]string{"answer", "status", "app-none-0001", "--question-id", missing}, ws...)...)
	run("error-not-found", "error", append([]string{"show", missing}, ws...)...)
	// Damaged stored state is reported, never repaired.
	answer := filepath.Join(hiStoreDirs(t, root)["ply"], "answers", tid+".json")
	if err := os.WriteFile(answer, []byte(`{"truncated":`), 0o600); err != nil {
		t.Fatal(err)
	}
	run("status-unknown", "status", append([]string{"answer", "status", "app-text-0001", "--question-id", tid}, ws...)...)
	run("error-state-invalid", "error", append([]string{"show", tid}, ws...)...)
	return out
}

func ptrTo(s string) *string { return &s }
func mustRaw(t *testing.T, v any) json.RawMessage {
	b, err := humaninput.Encode(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func bindingFor(t *testing.T, r humaninput.AnswerRequest) string {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(mustRaw(t, r), &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "binding_sha256")
	return "sha256:" + sha256Hex(mustRaw(t, m))
}
func sha256Hex(b []byte) string { x := sha256.Sum256(b); return hex.EncodeToString(x[:]) }

func hiSchemaInvalid(t *testing.T, valid []hiExample) []hiExample {
	t.Helper()
	pick := func(name string) map[string]any {
		for _, e := range valid {
			if e.Name == name {
				m := map[string]any{}
				_ = json.Unmarshal(e.Value, &m)
				return m
			}
		}
		t.Fatalf("no example %s", name)
		return nil
	}
	var out []hiExample
	mut := func(name, def, from string, change func(map[string]any)) {
		m := pick(from)
		change(m)
		out = append(out, hiExample{name, def, nil, nil, mustRaw(t, m)})
	}
	mut("question-unknown-field", "question", "ask-choice-waiting", func(m map[string]any) { m["task_title"] = "invented" })
	mut("question-missing-nullable", "question", "ask-choice-waiting", func(m map[string]any) { delete(m, "answer") })
	mut("question-waiting-agent-actor", "question", "ask-choice-waiting", func(m map[string]any) { m["next_action"].(map[string]any)["actor"] = "agent" })
	mut("status-recorded-without-winner", "status", "status-recorded", func(m map[string]any) { m["winner"] = nil })
	mut("status-unknown-with-digest", "status", "status-unknown", func(m map[string]any) { m["request_sha256"] = "sha256:" + strings.Repeat("a", 64) })
	mut("request-missing-binding", "request", "request-choice", func(m map[string]any) { delete(m, "binding_sha256") })
	mut("request-old-purpose", "request", "request-choice", func(m map[string]any) { m["purpose"] = "product_answer_v1" })
	mut("request-text-with-option", "request", "request-text", func(m map[string]any) { m["answer"].(map[string]any)["option_id"] = "short" })
	// JSON Schema maxLength counts codepoints: 4000 is the text limit; the
	// 16000 UTF-8 byte cap is native-only.
	mut("request-text-4001-codepoints", "request", "request-text", func(m map[string]any) {
		m["answer"].(map[string]any)["text"] = strings.Repeat("a", 4001)
	})
	mut("draft-one-option", "question_draft", "draft-choice", func(m map[string]any) { m["options"] = m["options"].([]any)[:1] })
	mut("draft-text-with-options", "question_draft", "draft-text", func(m map[string]any) { m["options"] = pick("draft-choice")["options"] })
	mut("list-limit-21", "list", "list-all-states", func(m map[string]any) { m["limit"] = 21 })
	mut("wait-unknown-outcome", "wait", "wait-answered", func(m map[string]any) { m["outcome"] = "timed_out" })
	return out
}

// TestHI07WriteContractExamples regenerates examples.json from the actual
// commands. It runs only with HI01_WRITE_EXAMPLES=1; the locked digests in
// TestHI07ContractBundleIsLockedAndMatchesActualOutput must then be updated.
func TestHI07WriteContractExamples(t *testing.T) {
	if os.Getenv("HI01_WRITE_EXAMPLES") != "1" {
		t.Skip("set HI01_WRITE_EXAMPLES=1 to regenerate the bundle examples")
	}
	root := "/private/tmp/hi01-example-workspace"
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	d, repo := hiWorkspace(t, root)
	valid := hiJourney(t, d, root, repo)
	var boundary humaninput.Preview
	for _, e := range valid {
		if e.Name == "preview-text-4000-codepoints-16000-bytes-boundary" {
			if err := json.Unmarshal(e.Value, &boundary); err != nil {
				t.Fatal(err)
			}
		}
	}
	if text := *boundary.Request.Answer.Text; utf8.RuneCountInString(text) != 4000 || len(text) != 16000 {
		t.Fatalf("boundary text has %d codepoints and %d bytes", utf8.RuneCountInString(text), len(text))
	}
	valid = append(valid, hiExample{"request-text-4000-codepoints-16000-bytes-boundary", "request", nil, nil, mustRaw(t, boundary.Request)})
	ex := hiExamples{Status: "Generated from the actual ply workflow input commands with a fixed clock; the workspace path is a fixture, not a registered workspace.", Schema: "workflow-human-input-v1.schema.json", Workspace: root, Valid: valid, SchemaInvalid: hiSchemaInvalid(t, valid)}
	for _, name := range []string{"request-choice", "request-text"} {
		for _, e := range valid {
			if e.Name == name {
				var r humaninput.AnswerRequest
				_ = json.Unmarshal(e.Value, &r)
				canonical := mustRaw(t, r)
				ex.CanonicalVectors = append(ex.CanonicalVectors, struct {
					Name          string `json:"name"`
					CanonicalUTF8 string `json:"canonical_utf8"`
					RequestSHA256 string `json:"request_sha256"`
				}{name, string(canonical), "sha256:" + sha256Hex(canonical)})
			}
		}
	}
	if errs := hiDigestErrors(t, ex); len(errs) != 0 {
		t.Fatalf("generated examples carry wrong digests:\n%s", strings.Join(errs, "\n"))
	}
	hiValidate(t, ex.Valid, true)
	hiValidate(t, ex.SchemaInvalid, false)
	b, err := json.MarshalIndent(ex, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hiBundle, "examples.json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hiValidate(t *testing.T, items []hiExample, wantValid bool) {
	t.Helper()
	body, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(sl01Python(t), "-I", "-B", "-c", `import json,sys,jsonschema
s=json.load(open(sys.argv[1])); items=json.load(sys.stdin); want=sys.argv[2]=='1'
for item in items:
  sub={'$schema':s['$schema'],'$defs':s['$defs'],'$ref':'#/$defs/'+item['definition']}
  errors=list(jsonschema.Draft202012Validator(sub,format_checker=jsonschema.FormatChecker()).iter_errors(item['value']))
  whole=list(jsonschema.Draft202012Validator(s).iter_errors(item['value']))
  if want and (errors or whole): raise SystemExit(item['name']+': '+str(errors[:1] or whole[:1]))
  if not want and not errors: raise SystemExit(item['name']+' unexpectedly valid')
print(len(items),'checked')
`, filepath.Join(hiBundle, "workflow-human-input-v1.schema.json"), map[bool]string{true: "1", false: "0"}[wantValid])
	c.Stdin = bytes.NewReader(body)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("schema validation: %v %s", err, out)
	}
}

// HI07: the bundle bytes are locked, its examples validate as labeled, and a
// fresh journey through the actual commands produces only schema-valid output
// of the same definitions.
func TestHI07ContractBundleIsLockedAndMatchesActualOutput(t *testing.T) {
	locked := map[string]string{
		"README.md":                           "217dacde8de6f8bc5084058f8f8780e99a13538ba4d7ff5e92c2ba0d2f030803",
		"workflow-human-input-v1.schema.json": "d37cf996f578c30c981271f1baac711b318ec29d56ef31159140742ca80dcffa",
		"examples.json":                       "5d4b8e02e02a64d65f8989b5493cf6ea39b1b0fe5ddc51a5570abeb4659c034a",
	}
	for name, want := range locked {
		b, err := os.ReadFile(filepath.Join(hiBundle, name))
		if err != nil {
			t.Fatal(err)
		}
		if got := sha256Hex(b); got != want {
			t.Errorf("%s bytes changed: sha256 %s; update the lock only with a reviewed contract change", name, got)
		}
	}
	raw, err := os.ReadFile(filepath.Join(hiBundle, "examples.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ex hiExamples
	if err := json.Unmarshal(raw, &ex); err != nil {
		t.Fatal(err)
	}
	for _, v := range ex.CanonicalVectors {
		var r humaninput.AnswerRequest
		if err := json.Unmarshal([]byte(v.CanonicalUTF8), &r); err != nil {
			t.Fatal(err)
		}
		if string(mustRaw(t, r)) != v.CanonicalUTF8 || "sha256:"+sha256Hex([]byte(v.CanonicalUTF8)) != v.RequestSHA256 || humaninput.RequestSHA256(r) != v.RequestSHA256 {
			t.Fatalf("canonical vector %s differs from native canonicalization", v.Name)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	all := hiJourney(t, d, root, repo)
	var fresh []hiExample
	for _, e := range all {
		if e.Command != nil {
			fresh = append(fresh, e)
		}
	}
	var observed []hiExample
	for _, e := range ex.Valid {
		if e.Command != nil {
			observed = append(observed, e)
		}
	}
	if len(fresh) != len(observed) {
		t.Fatalf("journey has %d results, examples %d", len(fresh), len(observed))
	}
	for i := range fresh {
		if fresh[i].Name != observed[i].Name || fresh[i].Definition != observed[i].Definition || *fresh[i].Exit != *observed[i].Exit {
			t.Fatalf("example %s no longer matches the actual journey", observed[i].Name)
		}
	}
	// Schema validation needs an external Python; the Go checks above always run.
	if os.Getenv("PLY_SL01_SCHEMA_PYTHON") == "" && os.Getenv("PLY_MR05_SCHEMA_PYTHON") == "" {
		t.Skip("schema validation needs PLY_SL01_SCHEMA_PYTHON (a Python with jsonschema)")
	}
	hiValidate(t, ex.Valid, true)
	hiValidate(t, ex.SchemaInvalid, false)
	hiValidate(t, all, true)
}

// hiDigestErrors checks the RFC8785 digests a strict consumer recomputes:
// every request's binding_sha256, every preview's request_sha256, every
// request_sha256 reported for a known request_id and every canonical vector.
func hiDigestErrors(t *testing.T, ex hiExamples) []string {
	t.Helper()
	var errs []string
	known := map[string]string{}
	digest := func(v any) string { return "sha256:" + sha256Hex(mustRaw(t, v)) }
	request := func(name string, r map[string]any) string {
		unbound := map[string]any{}
		for k, v := range r {
			if k != "binding_sha256" {
				unbound[k] = v
			}
		}
		if got := digest(unbound); r["binding_sha256"] != got {
			errs = append(errs, name+": binding_sha256 "+r["binding_sha256"].(string)+" != "+got)
		}
		sha := digest(r)
		id := r["request_id"].(string)
		if prior, ok := known[id]; ok && prior != sha {
			errs = append(errs, name+": request_id "+id+" names two requests")
		}
		known[id] = sha
		return sha
	}
	values := map[string]map[string]any{}
	for _, e := range ex.Valid {
		m := map[string]any{}
		if err := json.Unmarshal(e.Value, &m); err != nil {
			t.Fatal(err)
		}
		values[e.Name] = m
		switch e.Definition {
		case "request":
			request(e.Name, m)
		case "preview":
			if sha := request(e.Name, m["request"].(map[string]any)); m["request_sha256"] != sha {
				errs = append(errs, e.Name+": request_sha256 does not match its request")
			}
		}
	}
	var reported func(name string, v any)
	reported = func(name string, v any) {
		switch x := v.(type) {
		case map[string]any:
			if id, ok := x["request_id"].(string); ok {
				if sha, ok := x["request_sha256"].(string); ok && known[id] != "" && sha != known[id] {
					errs = append(errs, name+": request_sha256 for "+id+" does not match its request")
				}
			}
			for _, y := range x {
				reported(name, y)
			}
		case []any:
			for _, y := range x {
				reported(name, y)
			}
		}
	}
	for _, e := range ex.Valid {
		reported(e.Name, values[e.Name])
	}
	for _, v := range ex.CanonicalVectors {
		m, ok := values[v.Name]
		if !ok || string(mustRaw(t, m)) != v.CanonicalUTF8 || digest(m) != v.RequestSHA256 {
			errs = append(errs, "canonical vector "+v.Name+" does not match its valid request")
		}
	}
	return errs
}

// HI01A: schema validity is not enough; a strict consumer recomputes every
// digest of a declared-valid request and must accept them all.
func TestHI07ValidRequestExamplesCarryNativeDigests(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(hiBundle, "examples.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ex hiExamples
	if err := json.Unmarshal(raw, &ex); err != nil {
		t.Fatal(err)
	}
	if errs := hiDigestErrors(t, ex); len(errs) != 0 {
		t.Fatalf("declared-valid examples carry wrong digests:\n%s", strings.Join(errs, "\n"))
	}
	// The delivered HI01 counterexample: request-text with other text and a
	// stale binding stays schema-valid, but must be rejected here.
	for i, e := range ex.Valid {
		if e.Name == "request-text-4000-codepoints-16000-bytes-boundary" {
			m := map[string]any{}
			_ = json.Unmarshal(e.Value, &m)
			m["answer"].(map[string]any)["text"] = "Export format"
			stale := ex
			stale.Valid = append(append([]hiExample{}, ex.Valid[:i]...), hiExample{e.Name, e.Definition, nil, nil, mustRaw(t, m)})
			if errs := hiDigestErrors(t, stale); len(errs) == 0 {
				t.Fatal("a stale binding_sha256 was accepted")
			}
			return
		}
	}
	t.Fatal("no maximal text request example")
}

// Argument errors print nothing on stdout; semantic refusals print one result.
func TestHI07ArgumentErrorsPrintNoResult(t *testing.T) {
	root, err := os.MkdirTemp("", "hi01-args.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	d, _ := hiWorkspace(t, root)
	id := "hiq_" + strings.Repeat("0", 32)
	for _, args := range [][]string{
		{"show", "bad-id", "--workspace", root},
		{"show", id},
		{"show", id, "--workspace", "relative"},
		{"list", "--workspace", root},
		{"list", "--workspace", root, "--project", "ply", "--limit", "0"},
		{"list", "--workspace", root, "--project", "ply", "--changed-since", "yesterday"},
		{"list", "--workspace", root, "--project", "ply", "--changed-since", "2026-10-18T18:00:00+24:00"},
		{"list", "--workspace", root, "--project", "ply", "--changed-since="},
		{"wait", id, "--workspace", root, "--timeout-seconds", "601"},
		{"wait", id, "--workspace", root},
		{"answer", "preview", id, "--workspace", root, "--request-id", "app-0000001"},
		{"answer", "status", "app-0000001", "--workspace", root},
		{"continue", id, "--workspace", root, "--request-id", "app-0000001", "--request-sha256", "sha256:" + strings.Repeat("a", 64)},
		{"ask", "--workspace", root},
		{"ask", "--workspace", root, "--file", filepath.Join(root, "draft.json"), "--text", ""},
		{"continue", id, "--request-id", "app-0000001", "--summary", "Used the answer."},
		{"acknowledge", id, "--request-id=", "--request-sha256="},
		{"answer", "apply"},
		{"answer", "apply", "--file", filepath.Join(root, "request.json")},
		{"unknown"},
	} {
		out, err := hiRun(t, d, args...)
		if err == nil || len(out) != 0 || !strings.HasPrefix(err.Error(), humaninput.CodeInvalidArguments) {
			t.Fatalf("%v: out=%s err=%v", args, out, err)
		}
	}
	for _, dir := range hiStoreDirs(t, root) {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("argument errors created human-input state")
		}
	}
}

func TestWorkflowInputAskRequiresReviewPublicationKey(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	t.Chdir(repo)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "3087ad01-0000-4000-8000-000000000001")
	for _, key := range []string{"other/package", "review/", "review/run/extra"} {
		t.Run(key, func(t *testing.T) {
			_, err := hiRun(t, d, "ask", "--publication", key, "--activity-id", "export",
				"--activity-title", "Export", "--text", "Which format?", "--reason", "Choose a format.")
			if err == nil || !strings.Contains(err.Error(), "review/<run>") {
				t.Errorf("ask with --publication: %v", err)
			}
			draft := humaninput.QuestionDraft{
				Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, PublicationKey: key,
				ProjectID: "ply", ActivityID: "export", ActivityTitle: "Export",
				Provider: "codex", OriginCWD: repo, Text: "Which format?", Reason: "Choose a format.",
				AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{},
			}
			file := filepath.Join(t.TempDir(), "question.json")
			if err := os.WriteFile(file, mustRaw(t, draft), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = hiRun(t, d, "ask", "--workspace", root, "--file", file)
			if err == nil || !strings.Contains(err.Error(), "review/<run>") {
				t.Errorf("ask with --file: %v", err)
			}
		})
	}
}

func TestWorkflowInputAskTakesTheRunAsPublishGivesIt(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	t.Chdir(repo)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "3087ad01-0000-4000-8000-000000000001")
	check := func(how, run string, raw []byte, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("ask with %s: %v", how, err)
		}
		var q humaninput.Question
		if err := json.Unmarshal(raw, &q); err != nil {
			t.Fatal(err)
		}
		if q.PublicationKey != publication.ReviewKey(run) {
			t.Fatalf("ask with %s: publication_key %q, want %q", how, q.PublicationKey, publication.ReviewKey(run))
		}
	}
	run := hiPublishReviewRun(t, root, "ply")
	if run == strings.ToLower(run) {
		t.Fatalf("run %s has no upper-case letters", run)
	}
	raw, err := hiRun(t, d, "ask", "--publication", "review/"+run, "--activity-id", "export",
		"--activity-title", "Export", "--text", "Which format?", "--reason", "Choose a format.", "--format", "json")
	check("--publication", run, raw, err)
	run = hiPublishReviewRun(t, root, "ply")
	draft := humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, PublicationKey: "review/" + run,
		ProjectID: "ply", ActivityID: "export", ActivityTitle: "Export",
		Provider: "codex", OriginCWD: repo, Text: "Which format?", Reason: "Choose a format.",
		AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{},
	}
	file := filepath.Join(t.TempDir(), "question.json")
	if err := os.WriteFile(file, mustRaw(t, draft), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err = hiRun(t, d, "ask", "--workspace", root, "--file", file)
	check("--file", run, raw, err)
}

func TestWorkflowInputAskPublishesFromFlagsAndSession(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	worktree := filepath.Join(root, "export-worktree")
	if out, err := exec.Command("git", "-C", repo, "worktree", "add", "-b", "export", worktree).CombinedOutput(); err != nil {
		t.Fatalf("add worktree: %v %s", err, out)
	}
	head, err := exec.Command("git", "-C", worktree, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.AdoptEpic(d.Workspace, taskwork.EpicAdoptInput{
		EpicID: "export", Title: "Export", ProjectID: "ply", RepoID: "ply", Worktree: worktree,
		Ref: "refs/heads/export", ExpectedOID: strings.TrimSpace(string(head)),
	}); err != nil {
		t.Fatal(err)
	}
	origin := filepath.Join(worktree, "docs")
	if err := os.Mkdir(origin, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(origin)
	project, err := workspace.ResolveDefinedProject(d.Workspace.Dependencies, "ply")
	if err != nil {
		t.Fatal(err)
	}
	backlogDir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	item, err := backlog.Open(backlogDir).Add("Document the export", "Pick a section", "planner")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "3087ad01-0000-4000-8000-000000000001")
	args := []string{
		"ask", "--publication", hiPublishReview(t, root, "ply"), "--activity-id", "export",
		"--activity-title", "Document export", "--text", "Which section should we write?",
		"--reason", "The report needs an export section.",
		"--option", "short", "--label", "Short note, with example", "--consequence", "One paragraph.",
		"--option", "full", "--label", "Full reference", "--consequence", "One section.",
		"--backlog-item", item.ID,
	}
	out, err := hiRun(t, d, append(args, "--format", "text")...)
	if err != nil {
		t.Fatal(err)
	}
	id, ok := strings.CutPrefix(string(out), "question_id ")
	if !ok || !strings.HasPrefix(id, "hiq_") {
		t.Fatalf("ask text output = %q", out)
	}
	raw, err := hiRun(t, d, append(args, "--format", "json")...)
	if err != nil {
		t.Fatal(err)
	}
	var question humaninput.Question
	if err := json.Unmarshal(raw, &question); err != nil {
		t.Fatal(err)
	}
	if question.QuestionID != id || question.Workspace != root ||
		question.Scope.ProjectID != "ply" || question.Scope.RepoID == nil || *question.Scope.RepoID != "ply" ||
		question.Source.OriginCWD != origin || question.Source.Provider != "codex" ||
		question.Source.SessionID == nil || *question.Source.SessionID != os.Getenv("CODEX_THREAD_ID") {
		t.Fatalf("unexpected question context: %s", raw)
	}
	want := []humaninput.Option{
		{ID: "short", Label: "Short note, with example", Consequence: "One paragraph."},
		{ID: "full", Label: "Full reference", Consequence: "One section."},
		{ID: "annet", Label: "Annet", Consequence: "Du skriver hva du mener; agenten leser kommentaren."},
	}
	if !slices.Equal(question.Options, want) || question.State != humaninput.StateWaiting ||
		!slices.Equal(question.BacklogItems, []string{item.ID}) {
		t.Fatalf("unexpected published question: %s", raw)
	}
}

func createWorkspaceWithQuestionRepos(t *testing.T) string {
	t.Helper()
	root := createAssignmentWorkspace(t)
	for _, path := range []string{"a/app", "a/lib", "b/app"} {
		loopGit(t, filepath.Join(root, filepath.FromSlash(path)), "init", "-b", "main")
	}
	return root
}

func TestWorkflowInputAskSelectsExplicitProjectAndRepository(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	registerSession(t, "", "ask-with-scope")
	d := humaninput.SystemDependencies()
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	args := []string{"ask", "--publication", hiPublishReview(t, root, "a"), "--activity-id", "review",
		"--activity-title", "Review", "--text", "Which draft?", "--reason", "There are two drafts."}
	raw, err := hiRun(t, d, append(args, "--project", "a", "--repo", "a-lib")...)
	var q humaninput.Question
	if err != nil || json.Unmarshal(raw, &q) != nil || q.Scope.ProjectID != "a" ||
		q.Scope.RepoID == nil || *q.Scope.RepoID != "a-lib" || q.Source.OriginCWD != origin {
		t.Fatalf("explicit ask: %s, %v", raw, err)
	}
	if _, err := hiRun(t, d, append(args, "--project", "b", "--repo", "b-app")...); err == nil ||
		!strings.HasPrefix(err.Error(), humaninput.CodeScopeInvalid+":") {
		t.Fatalf("ask from outside selected project: %v", err)
	}
	t.Chdir(root)
	raw, err = hiRun(t, d, append(args, "--repo", "a-lib")...)
	var projectErr *workspace.ProjectError
	if len(raw) != 0 || !errors.As(err, &projectErr) || projectErr.Class != workspace.ErrorProjectInvalidArguments {
		t.Fatalf("ask without a project from outside all wrappers: %s, %v", raw, err)
	}
}

func TestWorkflowInputReportsUseRecordedAnswer(t *testing.T) {
	for _, operation := range []string{"acknowledge", "continue"} {
		t.Run(operation, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			d, repo := hiWorkspace(t, root)
			t.Chdir(repo)
			q, err := humaninput.AskDraft(d, root, humaninput.QuestionDraft{
				Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion,
				PublicationKey: "review/export", ProjectID: "ply", ActivityID: "export",
				ActivityTitle: "Document export", Provider: "codex", OriginCWD: repo,
				Text: "What should the section be called?", Reason: "The section needs a name.",
				AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{},
			})
			if err != nil {
				t.Fatal(err)
			}
			p, err := humaninput.PreviewAnswer(d, root, q.QuestionID, "answer-export", humaninput.AnswerValue{
				AnswerKind: humaninput.AnswerText, Text: ptrTo("Export formats"),
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := humaninput.Apply(d, root, p.Request); err != nil {
				t.Fatal(err)
			}
			args := []string{operation, q.QuestionID}
			want := humaninput.StateReceived
			if operation == "continue" {
				args = append(args, "--summary", "Named the section Export formats.")
				want = humaninput.StateContinued
			}
			for range 2 {
				out, err := hiRun(t, d, args...)
				if err != nil {
					t.Fatal(err)
				}
				if hiField(t, out, "state") != want || hiField(t, out, "receipt", "request_id") != p.Request.RequestID ||
					hiField(t, out, "receipt", "request_sha256") != p.RequestSHA256 {
					t.Fatalf("%s reported unexpected state: %s", operation, out)
				}
			}
		})
	}
}

func TestWorkflowInputListChangedSince(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	cutoff := time.Date(2026, 10, 18, 18, 0, 0, 0, time.UTC)
	clock := cutoff
	d.Now = func() time.Time { return clock }
	draft := humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, ProjectID: "ply",
		ActivityID: "docs-export", ActivityTitle: "Document the export format", Provider: "codex",
		OriginCWD: repo, Text: "What heading should we use?", Reason: "The heading is open.",
		AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{},
	}
	asks := func(key string, at time.Time) string {
		t.Helper()
		clock, draft.PublicationKey = at, key
		q, err := humaninput.AskDraft(d, root, draft)
		if err != nil {
			t.Fatal(err)
		}
		return q.QuestionID
	}
	before := asks("before", cutoff.Add(-time.Nanosecond))
	equal := asks("equal", cutoff)
	after := asks("after", cutoff.Add(time.Nanosecond))
	withdrawn := asks("withdrawn", clock)
	if _, err := humaninput.Withdraw(d, root, withdrawn, "Resolved."); err != nil {
		t.Fatal(err)
	}
	if equal > after {
		equal, after = after, equal
	}
	hiStampFactTimes(t, d, root, before, equal, after, withdrawn)
	since := "2026-10-18T20:00:00+02:00"
	args := []string{"list", "--workspace", root, "--project", "ply", "--state", humaninput.StateWaiting, "--limit", "1", "--changed-since", since}
	checkPage := func(args []string, id string, hasMore bool) humaninput.ListResult {
		t.Helper()
		raw, err := hiRun(t, d, args...)
		if err != nil {
			t.Fatal(err)
		}
		var page humaninput.ListResult
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		if hiField(t, raw, "changed_since") != since || len(page.Questions) != 1 || page.Questions[0].QuestionID != id || page.HasMore != hasMore || page.Complete == hasMore {
			t.Fatalf("unexpected page: %s", raw)
		}
		return page
	}
	page := checkPage(args, equal, true)
	if page.NextCursor == nil || *page.NextCursor != equal {
		t.Fatalf("unexpected cursor: %+v", page)
	}
	checkPage(append(args, "--cursor", *page.NextCursor), after, false)
}

func TestWorkflowInputChoiceCommentRoundTrip(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	run := func(args ...string) (json.RawMessage, error) {
		t.Helper()
		return hiRun(t, d, append(args, "--workspace", root)...)
	}
	read := func(dst any, args ...string) json.RawMessage {
		t.Helper()
		raw, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	file := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	draft := humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion,
		ProjectID: "ply", ActivityID: "review/colors", ActivityTitle: "Review colors",
		OriginCWD: repo, Provider: "codex", Reason: "The review needs a decision.",
		PublicationKey: hiPublishReview(t, root, "ply"), Text: "Use these colors?", AnswerKind: humaninput.AnswerChoice,
		Options: []humaninput.Option{
			{ID: "accept", Label: "Accept", Consequence: "Use these colors."},
			{ID: "revise", Label: "Revise", Consequence: "Change the colors."},
		},
	}
	var choice, question humaninput.Question
	read(&choice, "ask", "--file", file("choice.json", mustRaw(t, draft)))
	draft.PublicationKey, draft.AnswerKind, draft.Options = hiPublishReview(t, root, "ply"), humaninput.AnswerText, []humaninput.Option{}
	read(&question, "ask", "--file", file("text.json", mustRaw(t, draft)))
	const requestID = "app-comment-0001"
	option := []string{"answer", "preview", choice.QuestionID, "--request-id", requestID, "--option-id", "accept"}
	var without, with humaninput.Preview
	read(&without, option...)
	if without.Request.Answer.Text != nil {
		t.Fatalf("choice without a comment has text: %+v", without.Request.Answer)
	}
	exact := "  Lys blå\r\n  og grønn 💬\n"
	commentFile := file("comment.txt", []byte(exact))
	raw := read(&with, append(option, "--text-file", commentFile)...)
	value := with.Request.Answer
	if value.AnswerKind != humaninput.AnswerChoice || value.OptionID == nil || *value.OptionID != "accept" || value.Text == nil || *value.Text != exact {
		t.Fatalf("preview lost the choice or comment: %s", raw)
	}
	if with.RequestSHA256 == without.RequestSHA256 || with.RequestSHA256 != humaninput.RequestSHA256(with.Request) {
		t.Fatalf("preview digest does not cover the comment: %s", raw)
	}
	for _, tc := range []struct{ name, text string }{
		{"blank", " \n\t　"},
		{"too-many-codepoints", strings.Repeat("a", 4001)},
		{"too-many-bytes", strings.Repeat("😀", 4000) + "a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := run(append(option, "--text-file", file(tc.name+".txt", []byte(tc.text)))...)
			if err == nil || hiField(t, raw, "code") != humaninput.CodeInvalidAnswer {
				t.Fatalf("invalid comment: out=%s err=%v", raw, err)
			}
		})
	}
	raw, err = run("answer", "preview", question.QuestionID, "--request-id", requestID, "--option-id", "accept", "--text-file", commentFile)
	if err == nil || hiField(t, raw, "code") != humaninput.CodeInvalidAnswer {
		t.Fatalf("option on a text question: out=%s err=%v", raw, err)
	}
	check := func(a *humaninput.Answer) {
		t.Helper()
		if a == nil || a.RequestSHA256 != with.RequestSHA256 || a.AnswerKind != value.AnswerKind ||
			a.OptionID == nil || *a.OptionID != *value.OptionID || a.Text == nil || *a.Text != exact {
			t.Fatalf("recorded answer lost the comment or its binding: %+v", a)
		}
	}
	var applied, status humaninput.AnswerStatus
	read(&applied, "answer", "apply", "--file", file("request.json", mustRaw(t, with.Request)))
	read(&status, "answer", "status", requestID, "--question-id", choice.QuestionID)
	for _, result := range []humaninput.AnswerStatus{applied, status} {
		if result.State != humaninput.StatusRecorded || result.Question == nil {
			t.Fatalf("expected recorded status: %+v", result)
		}
		check(result.Question.Answer)
	}
	var shown humaninput.Question
	read(&shown, "show", choice.QuestionID)
	check(shown.Answer)
	var waited humaninput.WaitResult
	read(&waited, "wait", choice.QuestionID, "--timeout-seconds", "1")
	check(waited.Question.Answer)

	if os.Getenv("PLY_SL01_SCHEMA_PYTHON") != "" || os.Getenv("PLY_MR05_SCHEMA_PYTHON") != "" {
		hiValidate(t, []hiExample{
			{Name: "choice without comment", Definition: "request", Value: mustRaw(t, without.Request)},
			{Name: "choice with comment", Definition: "request", Value: mustRaw(t, with.Request)},
		}, true)
		with.Request.Answer.Text = ptrTo(strings.Repeat("a", 4001))
		hiValidate(t, []hiExample{
			{Name: "choice comment over limit", Definition: "request", Value: mustRaw(t, with.Request)},
		}, false)
	}
}

func TestAnswerRequestsBacklogWake(t *testing.T) {
	root := newAssignmentWorkspace(t)
	id := addBacklogItem(t, "b-plan", backlog.StatusOpen)
	q := askAgentQuestion(t, root, "b", "claude", "asker", id)
	d := humaninput.SystemDependencies()
	answer := "JSON"
	p, err := humaninput.PreviewAnswer(d, root, q.QuestionID, "answer-wake", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: &answer})
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(p.Request)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(file, body, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"a", "b"} {
		if out, err := executeLoop(t, wakeJobInput, "job", "add", "--project", project); err != nil {
			t.Fatalf("add: %s, %v", out, err)
		}
	}
	if out, err := hiRun(t, d, "answer", "apply", "--workspace", root, "--file", file); err != nil || hiField(t, out, "state") != humaninput.StatusRecorded {
		t.Fatalf("record answer: %s, %v", out, err)
	}
	assertWakeRequested(t, "a", false)
	assertWakeRequested(t, "b", true)

	if out, err := executeLoop(t, "", "job", "remove", "wake", "--project", "b"); err != nil {
		t.Fatalf("remove: %s, %v", out, err)
	}
	if out, err := executeLoop(t, wakeJobInput, "job", "add", "--project", "b"); err != nil {
		t.Fatalf("add: %s, %v", out, err)
	}
	if out, err := hiRun(t, d, "answer", "apply", "--workspace", root, "--file", file); err != nil || hiField(t, out, "state") != humaninput.StatusRecorded {
		t.Fatalf("repeat answer: %s, %v", out, err)
	}
	assertWakeRequested(t, "b", false)
}

func TestAnswerMessagesTheAgentThatAsked(t *testing.T) {
	for _, scenario := range []string{"running", "restarted", "not running", "not registered", "blocked", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			root, herdr := messageWorld(t)
			asker := messageRecipientID
			switch scenario {
			case "not running":
				herdr.agents = nil
				defineMessageTestAgent(t, root, "b", "b-app", "b-plan")
			case "not registered":
				asker = "unknown-session"
			case "blocked":
				herdr.agents[0].Status = "blocked"
			case "unknown":
				herdr.promptErr = errors.New("lost reply")
			}
			id := addBacklogItem(t, "b-plan", backlog.StatusOpen)
			q := askAgentQuestion(t, root, "b", "claude", asker, id)
			recipient := asker
			if scenario == "restarted" {
				recipient = "restarted-session"
				registerPost(t, agentregister.Record{Actor: "claude:" + recipient, Name: "b-plan", Project: "b", Repo: "b-app", Cwd: filepath.Join(root, "b", "app")})
				started := herdrAgent("claude", recipient, "w1:p3", "w1:t3", root)
				started.Status = "idle"
				herdr.agents = []agentwork.Observation{started}
			}
			d := humaninput.SystemDependencies()
			answer := "JSON"
			p, err := humaninput.PreviewAnswer(d, root, q.QuestionID, "answer-message", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: &answer})
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(p.Request)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "request.json")
			if err := os.WriteFile(file, body, 0o600); err != nil {
				t.Fatal(err)
			}
			if out, err := executeLoop(t, wakeJobInput, "job", "add", "--project", "b"); err != nil {
				t.Fatalf("add: %s, %v", out, err)
			}
			messages := messageDependencies(herdr, workspace.SystemDependenciesAt(root))
			c := newWorkflowInputCommand(d, noQuestionDisplay, messages.messageAsker)
			var out, stderr bytes.Buffer
			c.SetOut(&out)
			c.SetErr(&stderr)
			c.SetArgs([]string{"answer", "apply", "--workspace", root, "--file", file})
			c.SilenceErrors = true
			if _, err := c.ExecuteC(); err != nil || hiField(t, out.Bytes(), "state") != humaninput.StatusRecorded {
				t.Fatalf("record answer: %s, %v", out.String(), err)
			}
			project, err := resolveAssignmentProject(workspace.SystemDependenciesAt(root), "b")
			if err != nil {
				t.Fatal(err)
			}
			dir, err := project.Data().Assignments()
			if err != nil {
				t.Fatal(err)
			}
			store := assignment.Open(dir)
			list, err := store.ListAll(assignment.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "blocked", "not running":
				if len(list.Items) != 1 || len(herdr.sent) != 0 || stderr.Len() != 0 {
					t.Fatalf("messages = %+v, sent = %q, stderr = %q", list.Items, herdr.sent, stderr.String())
				}
				attempts, err := agentmessage.Log(dir, list.Items[0].ID)
				if err != nil || len(attempts) != 1 || !agentmessage.Retries(attempts) {
					t.Fatalf("delivery attempts = %+v, err = %v, want a pending message", attempts, err)
				}
				assertWakeRequested(t, "b", false)
				return
			case "unknown":
				lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
				if len(list.Items) != 1 || len(lines) != 1 || !strings.Contains(lines[0], list.Items[0].ID) || !strings.Contains(lines[0], "unknown") {
					t.Fatalf("messages = %+v, stderr = %q, want one line naming the message and its outcome", list.Items, stderr.String())
				}
				assertWakeRequested(t, "b", true)
				return
			case "not registered":
				if len(list.Items) != 0 || len(herdr.sent) != 0 {
					t.Fatalf("messages = %+v, sent = %q, want none", list.Items, herdr.sent)
				}
				if lines := strings.Split(strings.TrimSpace(stderr.String()), "\n"); len(lines) != 1 || !strings.HasPrefix(lines[0], "warning: ") {
					t.Fatalf("stderr = %q, want one warning line", stderr.String())
				}
				assertWakeRequested(t, "b", true)
				return
			}
			if len(list.Items) != 1 {
				t.Fatalf("messages = %+v, want one; stderr %q", list.Items, stderr.String())
			}
			attempts, err := agentmessage.Log(dir, list.Items[0].ID)
			if err != nil || len(attempts) != 1 || attempts[0].Session != "claude:"+recipient || attempts[0].Outcome != agentmessage.OutcomeDelivered {
				t.Fatalf("delivery attempts = %+v, err = %v, want delivery to %s", attempts, err, recipient)
			}
			message, err := store.Read(list.Items[0].ID)
			if err != nil {
				t.Fatal(err)
			}
			if message.To != "b-plan" || message.From != "ply:input-answer" || !slices.Equal(message.Refs, []string{q.QuestionID}) ||
				!strings.Contains(message.Title, q.QuestionID) || !strings.Contains(message.Text, q.QuestionID) || !strings.Contains(message.Text, "JSON") {
				t.Fatalf("message = %+v", message)
			}
			if len(herdr.sent) != 1 {
				t.Fatalf("sent = %q, want one delivery", herdr.sent)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q", stderr.String())
			}
			assertWakeRequested(t, "b", false)
		})
	}
}

func TestAnswerMessageNamesTheChosenOptionAndTheComment(t *testing.T) {
	option, comment := "full", "Men kort."
	q := humaninput.Question{QuestionID: "hiq_1", Text: "Hvor mye?", AnswerKind: humaninput.AnswerChoice,
		Options: []humaninput.Option{{ID: "full", Label: "Alt"}, humaninput.OtherOption},
		Answer:  &humaninput.Answer{AnswerKind: humaninput.AnswerChoice, OptionID: &option, Text: &comment}}
	title, text := answerMessage(q, "/ws")
	if title != "Avklaringen hiq_1 er besvart" {
		t.Errorf("title = %q", title)
	}
	for _, want := range []string{"«Hvor mye?»", "Valg: full (Alt)", "Kommentar: Men kort.", "ply workflow input show hiq_1 --workspace /ws --format json"} {
		if !strings.Contains(text, want) {
			t.Errorf("text %q lacks %q", text, want)
		}
	}
}

// Asking, answering and withdrawing a question sync the display of the
// session that asked it, in the question's workspace; a repeated ask or
// withdraw that changes nothing does not.
func TestWorkflowInputQuestionEventsSyncTheDisplayOfTheAsker(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	t.Chdir(repo)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "3087ad01-0000-4000-8000-000000000001")
	type event struct{ root, question, state, actor string }
	var events []event
	display := func(_ io.Writer, at string, q humaninput.Question) {
		events = append(events, event{at, q.QuestionID, q.State, q.Source.Provider + ":" + *q.Source.SessionID})
	}
	run := func(args ...string) json.RawMessage {
		t.Helper()
		out, err := hiRunWith(t, d, display, args...)
		if err != nil {
			t.Fatalf("%v: %s %v", args, out, err)
		}
		return out
	}
	ask := func(key string) string {
		return hiField(t, run("ask", "--publication", key, "--activity-id", "review", "--activity-title", "Review", "--text", "Which format?", "--reason", "Choose a format."), "question_id")
	}
	withdrawnKey := hiPublishReview(t, root, "ply")
	withdrawn := ask(withdrawnKey)
	ask(withdrawnKey)
	run("withdraw", withdrawn, "--workspace", root, "--reason", "Not needed.")
	run("withdraw", withdrawn, "--workspace", root, "--reason", "Not needed.")
	answered := ask(hiPublishReview(t, root, "ply"))
	answer := "JSON"
	preview, err := humaninput.PreviewAnswer(d, root, answered, "answer-display", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: &answer})
	if err != nil {
		t.Fatal(err)
	}
	request := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(request, mustRaw(t, preview.Request), 0o600); err != nil {
		t.Fatal(err)
	}
	run("answer", "apply", "--workspace", root, "--file", request)
	actor := "codex:3087ad01-0000-4000-8000-000000000001"
	want := []event{
		{root, withdrawn, humaninput.StateWaiting, actor},
		{root, withdrawn, humaninput.StateWithdrawn, actor},
		{root, answered, humaninput.StateWaiting, actor},
		{root, answered, humaninput.StateAnswered, actor},
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events %+v, want %+v", events, want)
	}
}

func TestWorkflowInputPlanLinksFollowUnansweredQuestions(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	t.Chdir(repo)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "3087ad01-0000-4000-8000-000000000001")
	if _, err := runPlan(t, repo, planV1Snapshot, "add", "--actor", "planner", "--reason", "Selected"); err != nil {
		t.Fatal(err)
	}
	ask := func(key string, refs ...string) (json.RawMessage, error) {
		args := []string{"ask", "--publication", key, "--activity-id", "review", "--activity-title", "Review", "--text", "Which format?", "--reason", "Choose a format."}
		for _, ref := range refs {
			args = append(args, "--plan", ref)
		}
		return hiRun(t, d, args...)
	}
	first, err := ask(hiPublishReview(t, root, "ply"), "PLAN-1")
	if err != nil {
		t.Fatal(err)
	}
	direct := hiField(t, first, "question_id")
	linkedKey := hiPublishReview(t, root, "ply")
	second, err := ask(linkedKey, "PLAN-1/review", "PLAN-1/spec")
	if err != nil {
		t.Fatal(err)
	}
	review := hiField(t, second, "question_id")
	shown, err := hiRun(t, d, "show", review, "--workspace", root)
	var q struct{ Plans []string }
	if err != nil || json.Unmarshal(shown, &q) != nil || !slices.Equal(q.Plans, []string{"PLAN-1/review", "PLAN-1/spec"}) {
		t.Fatalf("stored links: %s, %v", shown, err)
	}
	if _, err := ask(linkedKey, "PLAN-1"); err == nil || !strings.Contains(err.Error(), humaninput.CodePublicationConflict) {
		t.Fatalf("changed links on replay: %v", err)
	}
	invalidKey := hiPublishReview(t, root, "ply")
	for _, ref := range []string{"PLAN-2", "PLAN-1/unknown", "PLAN-1/"} {
		if _, err := ask(invalidKey, ref); err == nil {
			t.Fatalf("accepted %q", ref)
		}
	}
	type waiting struct {
		NeedsHuman bool     `json:"needs_human"`
		Questions  []string `json:"waiting_questions"`
	}
	check := func(all, step []string) {
		t.Helper()
		out, err := runPlan(t, repo, "", "show", "PLAN-1", "--format", "json")
		var view struct {
			waiting
			Revision      int
			StepQuestions map[string][]string `json:"step_waiting_questions"`
			Plan          json.RawMessage
		}
		if err != nil || json.Unmarshal([]byte(out), &view) != nil || view.Revision != 1 || view.Questions == nil || !slices.Equal(view.Questions, all) || view.NeedsHuman != (len(all) > 0) {
			t.Fatalf("show: %s %v", out, err)
		}
		if view.StepQuestions == nil || strings.Contains(string(view.Plan), "waiting_questions") {
			t.Fatalf("invalid projection: %s", out)
		}
		wantSteps := 0
		if len(step) != 0 {
			wantSteps = 2
		}
		if len(view.StepQuestions) != wantSteps || !slices.Equal(view.StepQuestions["review"], step) || !slices.Equal(view.StepQuestions["spec"], step) {
			t.Fatalf("step questions: %v", view.StepQuestions)
		}
		out, err = runPlan(t, repo, "", "list", "--format", "json")
		var list struct{ Items []waiting }
		if err != nil || json.Unmarshal([]byte(out), &list) != nil || len(list.Items) != 1 || list.Items[0].Questions == nil || !slices.Equal(list.Items[0].Questions, all) || list.Items[0].NeedsHuman != view.NeedsHuman {
			t.Fatalf("list: %s %v", out, err)
		}
	}
	both := []string{direct, review}
	slices.Sort(both)
	check(both, []string{review})
	p, err := humaninput.PreviewAnswer(d, root, direct, "answer-direct", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: ptrTo("Short")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := humaninput.Apply(d, root, p.Request); err != nil {
		t.Fatal(err)
	}
	check([]string{review}, []string{review})
	if _, err := humaninput.Withdraw(d, root, review, "Resolved."); err != nil {
		t.Fatal(err)
	}
	check([]string{}, []string{})

	// Publishing the same key again reads the original card even if a linked step was removed.
	snapshot := strings.Replace(planV1Snapshot, `"id":"review"`, `"id":"verify"`, 1)
	if _, err := runPlan(t, repo, snapshot, "update", "PLAN-1", "--revision", "1", "--actor", "planner", "--reason", "Review renamed"); err != nil {
		t.Fatal(err)
	}
	replay, err := ask(linkedKey, "PLAN-1/review", "PLAN-1/spec")
	if err != nil || hiField(t, replay, "question_id") != review || hiField(t, replay, "state") != humaninput.StateWithdrawn {
		t.Fatalf("replay after step removal: %s, %v", replay, err)
	}

	t.Run("plan show reports a broken waiting card and not a broken answered one", func(t *testing.T) {
		brokenKey := hiPublishReview(t, root, "ply")
		answer := filepath.Join(hiStoreDirs(t, root)["ply"], "answers", direct+".json")
		if err := os.WriteFile(answer, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		asked, err := ask(brokenKey, "PLAN-1")
		if err != nil {
			t.Fatal(err)
		}
		broken := hiField(t, asked, "question_id")
		if err := os.WriteFile(filepath.Join(hiStoreDirs(t, root)["ply"], "questions", broken+".json"), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := runPlan(t, repo, "", "show", "PLAN-1", "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		var result struct{ Invalid []plan.InvalidFile }
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Invalid) != 1 || result.Invalid[0].File != "questions/"+broken+".json" || result.Invalid[0].Error == "" {
			t.Fatalf("expected only the waiting card %s in invalid, got %+v", broken, result.Invalid)
		}
	})
}

func TestWorkflowInputListRefusesUnknownAndRepeatedProjects(t *testing.T) {
	root := newAssignmentWorkspace(t)
	d := humaninput.Dependencies{Workspace: taskwork.SystemDependencies()}
	for _, id := range []string{"b", "unknown"} {
		out, err := hiRun(t, d, "list", "--workspace", root, "--project", id, "--project", "b")
		if err == nil || len(out) != 0 || !strings.Contains(err.Error(), id) {
			t.Fatalf("project %q: output %s, error %v", id, out, err)
		}
	}
}

func TestWorkflowInputListOfSeveralProjectsKeepsRowsAndPageCursors(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	d := humaninput.SystemDependencies()
	for _, id := range []string{"a", "b"} {
		repo := id + "-app"
		for _, activity := range []string{"first", "second"} {
			_, err := humaninput.AskDraft(d, root, humaninput.QuestionDraft{
				Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, ProjectID: id, RepoID: &repo,
				OriginCWD: filepath.Join(root, id, "app"), PublicationKey: activity, ActivityID: activity,
				ActivityTitle: "Review", Provider: "codex", Text: "Which draft?", Reason: "There are two drafts.",
				AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{},
			})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	args := []string{"list", "--workspace", root, "--limit", "1"}
	raw, err := hiRun(t, d, append(args, "--project", "b", "--project", "a")...)
	var batch struct {
		Projects    []string              `json:"projects"`
		Questions   []humaninput.Question `json:"questions"`
		NextCursors map[string]string     `json:"next_cursors"`
		Complete    bool                  `json:"complete"`
	}
	if err != nil || json.Unmarshal(raw, &batch) != nil || len(batch.Questions) != 2 ||
		!slices.Equal(batch.Projects, []string{"b", "a"}) || batch.Complete {
		t.Fatalf("combined list: %s, %v", raw, err)
	}
	for i, id := range batch.Projects {
		raw, err := hiRun(t, d, append(args, "--project", id)...)
		var single humaninput.ListResult
		if err != nil || json.Unmarshal(raw, &single) != nil || len(single.Questions) != 1 ||
			single.NextCursor == nil || batch.NextCursors[id] != *single.NextCursor ||
			!reflect.DeepEqual(batch.Questions[i], single.Questions[0]) {
			t.Fatalf("combined row %d differs from %s: %s, %v", i, id, raw, err)
		}
		raw, err = hiRun(t, d, append(args, "--project", id, "--cursor", batch.NextCursors[id])...)
		var next humaninput.ListResult
		if err != nil || json.Unmarshal(raw, &next) != nil || len(next.Questions) != 1 || !next.Complete ||
			next.Questions[0].QuestionID == single.Questions[0].QuestionID {
			t.Fatalf("next page of %s: %s, %v", id, raw, err)
		}
	}
}

func TestWorkflowInputCombinedListIsolatesAnUnreadableProject(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	d := humaninput.SystemDependencies()
	repo := "a-app"
	_, err := humaninput.AskDraft(d, root, humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, ProjectID: "a", RepoID: &repo,
		OriginCWD: filepath.Join(root, "a", "app"), PublicationKey: "review", ActivityID: "review",
		ActivityTitle: "Review", Provider: "codex", Text: "Which draft?", Reason: "There are two drafts.",
		AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{},
	})
	if err != nil {
		t.Fatal(err)
	}
	blockProjectRegister(t, root, filepath.Join("work", "human-input", "v1", "questions"))
	out, err := hiRun(t, d, "list", "--workspace", root, "--project", "a", "--project", "b")
	assertProjectOutcomes(t, string(out), "questions", err)
}

func TestAnswerPreviewWithQueuePutsTheCardsItemsInTheQueueOnApply(t *testing.T) {
	root := newAssignmentWorkspace(t)
	item := addBacklogItem(t, "b-plan", backlog.StatusOpen)
	gitInit(t, filepath.Join(root, "b/app"))
	session := "asker"
	d := humaninput.SystemDependencies()
	q, err := humaninput.AskDraft(d, root, humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion,
		PublicationKey: "queue-choice", ActivityID: "queue", ActivityTitle: "Queue",
		ProjectID: "b", Provider: "claude", SessionID: &session, OriginCWD: filepath.Join(root, "b"),
		Text: "Godta skissen?", Reason: "Skissen trenger et svar.", AnswerKind: humaninput.AnswerChoice,
		Options:      []humaninput.Option{{ID: "godta", Label: "Godta", Consequence: "Ja."}, {ID: humaninput.RejectOptionID, Label: "Avvis", Consequence: "Nei."}},
		BacklogItems: []string{item},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := hiRun(t, d, "answer", "preview", q.QuestionID, "--workspace", root, "--request-id", "answer-queue", "--option-id", "godta", "--queue")
	if err != nil {
		t.Fatalf("preview: %s %v", raw, err)
	}
	var preview humaninput.Preview
	if err := json.Unmarshal(raw, &preview); err != nil || !slices.Equal(preview.Request.QueueItems, []string{item}) {
		t.Fatalf("preview: %s %v", raw, err)
	}
	file := filepath.Join(t.TempDir(), "request.json")
	if err := os.WriteFile(file, mustRaw(t, preview.Request), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err = hiRun(t, d, "answer", "apply", "--workspace", root, "--file", file)
	var status humaninput.AnswerStatus
	if err != nil || json.Unmarshal(raw, &status) != nil || status.State != humaninput.StatusRecorded || !slices.Equal(status.Question.Answer.QueuedItems, []string{item}) {
		t.Fatalf("apply: %s %v", raw, err)
	}
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	if stored, err := backlog.Open(dir).Read(item); err != nil || stored.QueueRank == "" {
		t.Fatalf("item after apply: %+v %v", stored, err)
	}
}

func TestAnswerMessageNamesTheQueuedItems(t *testing.T) {
	option := "godta"
	q := humaninput.Question{QuestionID: "hiq_1", Text: "Godta?", AnswerKind: humaninput.AnswerChoice,
		Options: []humaninput.Option{{ID: "godta", Label: "Godta"}, humaninput.OtherOption},
		Answer:  &humaninput.Answer{AnswerKind: humaninput.AnswerChoice, OptionID: &option, QueuedItems: []string{"20261231-aaaaaaaa", "20261231-bbbbbbbb"}}}
	if _, text := answerMessage(q, "/ws"); !strings.Contains(text, "Lagt i køen: 20261231-aaaaaaaa, 20261231-bbbbbbbb\n") {
		t.Fatalf("text %q", text)
	}
}
