package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/publication"
)

func storedReviewManifest(t *testing.T, v publication.View) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(v.Path, "review.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	return manifest
}

func TestPublicationPublishReviewLinksOptionSlidesToTheQuestion(t *testing.T) {
	question := []string{"--activity-id", "review", "--activity-title", "Review", "--text", "Godta?", "--reason", "Saken venter."}
	custom := []string{"--option", "a", "--label", "A", "--consequence", "A skjer.", "--option", "b", "--label", "B", "--consequence", "B skjer."}
	for _, tc := range []struct {
		name, manifest, want, refusal string
		slides, lines                 string
		options                       []string
		choices                       []string
	}{
		{name: "standard choices open the first slide", manifest: `{"format_version":2,"title":"Review"}`, want: `{"godta":[1]}`, choices: []string{"godta", "avvis", "annet"}},
		{name: "explicit godta and avvis open the first slide", manifest: `{"format_version":2,"title":"Review"}`, want: `{"godta":[1]}`, choices: []string{"avvis", "godta", "annet"},
			options: []string{"--option", "avvis", "--label", "Nei", "--consequence", "Stopp.", "--option", "godta", "--label", "Ja", "--consequence", "Videre."}},
		{name: "a slide after a list", slides: "- Eksempel\r\n  ```\r\n  kode\r\n---\r\n# Neste\r\n", manifest: `{"format_version":2,"title":"Review","option_slides":{"godta":[2]}}`,
			want: `{"godta":[2]}`, lines: "[[1,3],[5,5]]", choices: []string{"godta", "avvis", "annet"}},
		{name: "a separator inside a code block", slides: "<pre>\n```\n</pre>\n\n```\n---\n```\n", manifest: `{"format_version":2,"title":"Review","option_slides":{"avvis":[2]}}`,
			refusal: `publication_invalid_arguments: review.json option_slides for "avvis" names slide 2, but "slides.md" has 1 slide`},
		{name: "own choices keep the author's order", manifest: `{"format_version":2,"title":"Review","option_slides":{"b":[3,2]}}`, want: `{"b":[3,2]}`, choices: []string{"a", "b", "annet"}, options: custom},
		{name: "own choices without links", manifest: `{"format_version":2,"title":"Review"}`, choices: []string{"a", "b", "annet"}, options: custom},
		{name: "unknown choice", manifest: `{"format_version":2,"title":"Review","option_slides":{"c":[1]}}`, options: custom,
			refusal: `publication_invalid_arguments: review.json option_slides names choice "c", which the question does not have; its choices are a, b, annet`},
		{name: "slide beyond the package", manifest: `{"format_version":2,"title":"Review","option_slides":{"godta":[40]}}`,
			refusal: `publication_invalid_arguments: review.json option_slides for "godta" names slide 40, but "slides.md" has 3 slides`},
		{name: "slide of two choices", manifest: `{"format_version":2,"title":"Review","option_slides":{"a":[1],"b":[2,1]}}`, options: custom,
			refusal: `publication_invalid_arguments: review.json option_slides gives slide 1 to both "a" and "b"; a slide belongs to at most one choice`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registerSession(t, "", "review-publisher")
			root := createWorkspaceWithQuestionRepos(t)
			origin := filepath.Join(root, "a", "app")
			t.Chdir(origin)
			slides, lines := "A\n---\nB\n---\nC", tc.lines
			if tc.slides != "" {
				slides = tc.slides
			} else if tc.want != "" {
				lines = "[[1,1],[3,3],[5,5]]"
			}
			dir := producerDir(t, root, "review", map[string]string{"slides.md": slides, "review.json": tc.manifest})
			args := append([]string{"publish", "--project", "a", "--category", "review", "--dir", dir, "--entry", "slides.md", "--title", "Review", "--format", "json"}, question...)
			out, err := runPublication(t, origin, append(args, tc.options...)...)
			cards, listErr := humaninput.List(humaninput.SystemDependencies(), root, humaninput.ListQuery{ProjectID: "a"})
			if listErr != nil {
				t.Fatal(listErr)
			}
			if tc.refusal != "" {
				if err == nil || err.Error() != tc.refusal || out != "" {
					t.Fatalf("publish: %q, %v, want %q", out, err, tc.refusal)
				}
				if runs := listJSON(t, origin, "--project", "a", "--all"); len(runs.Items) != 0 || len(cards.Questions) != 0 {
					t.Fatalf("refusal left runs %+v and cards %+v", runs.Items, cards.Questions)
				}
				return
			}
			var published struct {
				publication.View
				QuestionID string `json:"question_id"`
			}
			if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
				t.Fatalf("publish: %s, %v", out, err)
			}
			q, err := humaninput.Show(humaninput.SystemDependencies(), root, published.QuestionID)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, option := range q.Options {
				ids = append(ids, option.ID)
			}
			if strings.Join(ids, ",") != strings.Join(tc.choices, ",") {
				t.Fatalf("question choices %v, want %v", ids, tc.choices)
			}
			manifest := storedReviewManifest(t, published.View)
			for field, want := range map[string]string{"option_slides": tc.want, "slide_lines": lines} {
				got, found := manifest[field]
				if found != (want != "") || found && string(got) != want {
					t.Fatalf("stored %s %s (found %t), want %s", field, got, found, want)
				}
			}
		})
	}
}

func TestWorkflowInputAskChecksTheOptionSlidesOfTheReview(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	const manifest = `{"format_version":2,"title":"Review","option_slides":{"x":[2]}}`
	dir := producerDir(t, root, "review", map[string]string{"slides.md": "A\n---\nB", "review.json": manifest})
	v := publishJSON(t, origin, "--category", "review", "--dir", dir, "--entry", "slides.md", "--title", "Review")
	key := publication.ReviewKey(v.Run)
	deps := humaninput.SystemDependencies()
	ask := []string{"ask", "--workspace", root, "--project", "a", "--publication", key, "--activity-id", "review", "--activity-title", "Review", "--text", "Velg?", "--reason", "Saken venter."}
	for _, tc := range []struct {
		name, detail string
		options      []string
	}{
		{"unknown choice", `review.json option_slides names choice "x", which the question does not have; its choices are a, b, annet`,
			[]string{"--option", "a", "--label", "A", "--consequence", "A skjer.", "--option", "b", "--label", "B", "--consequence", "B skjer."}},
		{"text question", `review.json option_slides names choice "x", which the question does not have; a text question has no choices`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := hiRun(t, deps, append(ask, tc.options...)...)
			var refusal *humaninput.Error
			if !errors.As(err, &refusal) || refusal.Code != humaninput.CodeInvalidArguments || refusal.Detail != tc.detail {
				t.Fatalf("ask: %s, %v, want %q", out, err, tc.detail)
			}
		})
	}
	cards, err := humaninput.List(deps, root, humaninput.ListQuery{ProjectID: "a"})
	if err != nil || len(cards.Questions) != 0 {
		t.Fatalf("refused ask left cards %+v, %v", cards.Questions, err)
	}
	if got, found := storedReviewManifest(t, v)["option_slides"]; !found || string(got) != `{"x":[2]}` {
		t.Fatalf("refused ask changed the package: %s", got)
	}
	out, err := hiRun(t, deps, append(ask, "--option", "x", "--label", "X", "--consequence", "X skjer.", "--option", "y", "--label", "Y", "--consequence", "Y skjer.")...)
	var q humaninput.Question
	if err != nil || json.Unmarshal(out, &q) != nil || q.PublicationKey != key {
		t.Fatalf("ask with the linked choice: %s, %v", out, err)
	}
}
