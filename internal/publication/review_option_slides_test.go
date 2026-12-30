package publication

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// slideTexts reads the slides as the review reader shows them: the lines of
// each interval, split like String.split(/\r?\n/), joined and trimmed.
func slideTexts(text string, slides []slideLines) []string {
	lines := strings.Split(text, "\n")
	for i := range len(lines) - 1 {
		lines[i] = strings.TrimSuffix(lines[i], "\r")
	}
	texts := []string{}
	for _, slide := range slides {
		texts = append(texts, strings.TrimFunc(strings.Join(lines[slide[0]-1:slide[1]], "\n"), isJSWhitespace))
	}
	return texts
}

func TestReviewSlidesAreSplitLikeTheReviewReader(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		want       []string
	}{
		{"no separator", "# A", []string{"# A"}},
		{"blank", " \n\t\n", []string{}},
		{"only separators and blanks", "---\n\n---\n", []string{}},
		{"two slides", "A\n---\nB", []string{"A", "B"}},
		{"CRLF", "A\r\n---\r\nB\r\n---\r\nC", []string{"A", "B", "C"}},
		{"empty parts", "---\nA\n---\n---\nB\n---", []string{"A", "B"}},
		{"separator right under text", "A\nB\n---\nC", []string{"A\nB", "C"}},
		{"indented separator", "A\n ---\nB", []string{"A\n ---\nB"}},
		{"trailing space", "A\n--- \nB", []string{"A\n--- \nB"}},
		{"longer rule", "A\n----\nB", []string{"A\n----\nB"}},
		{"backtick fence", "A\n```\n---\n```\nB", []string{"A\n```\n---\n```\nB"}},
		{"tilde fence", "A\n~~~md\n---\n~~~\n---\nB", []string{"A\n~~~md\n---\n~~~", "B"}},
		{"longer closing fence", "A\n```\n---\n`````\n---\nB", []string{"A\n```\n---\n`````", "B"}},
		{"shorter closing fence", "A\n````\n```\n---\n````\n---\nB", []string{"A\n````\n```\n---\n````", "B"}},
		{"other fence char does not close", "A\n```\n~~~\n---\n```\n---\nB", []string{"A\n```\n~~~\n---\n```", "B"}},
		{"closing fence with info is content", "A\n```\n```js\n---\n```\nB", []string{"A\n```\n```js\n---\n```\nB"}},
		{"unclosed fence", "A\n```\n---\nB", []string{"A\n```\n---\nB"}},
		{"indented fence", "A\n   ```\n---\n   ```\n---\nB", []string{"A\n   ```\n---\n   ```", "B"}},
		{"four spaces is no fence", "A\n\n    ```\n---\nB", []string{"A\n\n    ```", "B"}},
		{"backtick in info is no fence", "A\n``` a`b\n---\nB", []string{"A\n``` a`b", "B"}},
		{"tilde info may hold backticks", "A\n~~~ a`b\n---\n~~~\nB", []string{"A\n~~~ a`b\n---\n~~~\nB"}},
		{"trim like JavaScript", "\ufeff\u00a0\n---\nA", []string{"A"}},
		{"lone CR before a fence", "A\rB\n```\n---\n```\n---\nZ", []string{"A\rB\n```\n---\n```\n---\nZ"}},
		{"lone CR after a fence", "A\n```\n---\n```\n---\nZ\rY\n---\nW", []string{"A\n```\n---\n```", "Z\rY", "W"}},
		{"unclosed fence after CRLF", "A\r\n```\nx\n\n", []string{"A\n```\nx"}},
		{"unclosed fence after a lone CR", "A\rB\n```\nx\n\n\n---\nZ", []string{"A\rB\n```\nx\n\n\n---\nZ"}},
		{"indented code after a lone CR", "A\rB\n\n    code\n\n\n---\nZ", []string{"A\rB\n\n    code", "Z"}},
		{"empty fence after a lone CR", "A\rB\n```\n```\n---\nZ", []string{"A\rB\n```\n```\n---\nZ"}},
		{"two lone CRs", "A\rB\rC\n```\n---\n```\nx\n---\nZ\n---\nY", []string{"A\rB\rC\n```", "```\nx\n---\nZ", "Y"}},
		{"CRLF fence", "A\r\n```\r\n---\r\n```\r\n---\r\nZ", []string{"A\n```\n---\n```", "Z"}},
		{"fence inside an HTML block", "<pre>\n```\n</pre>\n\n```\n---\n```\n", []string{"<pre>\n```\n</pre>\n\n```\n---\n```"}},
		{"fence inside a list item", "- Eksempel\n  ```\n  kode\n---\n# Neste\n", []string{"- Eksempel\n  ```\n  kode", "# Neste"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := slideTexts(tc.text, splitSlides([]byte(tc.text))); !slices.Equal(got, tc.want) {
				t.Fatalf("slides of %q = %q, want %q", tc.text, got, tc.want)
			}
		})
	}
}

func TestReviewSlideLinesAreOneBasedAndInclusive(t *testing.T) {
	for text, want := range map[string][]slideLines{
		"A\r\n---\r\nB\r\n---\r\nC":                 {{1, 1}, {3, 3}, {5, 5}},
		"\n# A\n\ntext\n\n---\n\n---\nB\nC\n":       {{2, 4}, {9, 10}},
		"- Eksempel\n  ```\n  kode\n---\n# Neste\n": {{1, 3}, {5, 5}},
		"<pre>\n```\n</pre>\n\n```\n---\n```\n":     {{1, 7}},
	} {
		if got := splitSlides([]byte(text)); !slices.Equal(got, want) {
			t.Errorf("slide lines of %q = %v, want %v", text, got, want)
		}
	}
}

func optionSlidesSource(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, contents := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPublishRejectsInvalidOptionSlidesBeforeCreatingStore(t *testing.T) {
	const slides = "A\n---\nB"
	choices := []string{"a", "b", "annet"}
	for _, tc := range []struct {
		name, slides, optionSlides, detail string
		options                            []string
	}{
		{name: "list", optionSlides: `[1]`, detail: "review.json option_slides must be an object from choice ID to a non-empty list of slide numbers"},
		{name: "null", optionSlides: `null`, detail: "review.json option_slides must be an object from choice ID to a non-empty list of slide numbers"},
		{name: "empty list", optionSlides: `{"a":[]}`, detail: `review.json option_slides for "a" must be a non-empty list of slide numbers`},
		{name: "null list", optionSlides: `{"a":null}`, detail: `review.json option_slides for "a" must be a non-empty list of slide numbers`},
		{name: "zero", optionSlides: `{"a":[0]}`, detail: `review.json option_slides for "a" must list positive whole slide numbers, counted from 1`},
		{name: "negative", optionSlides: `{"a":[-1]}`, detail: `review.json option_slides for "a" must list positive whole slide numbers, counted from 1`},
		{name: "fraction", optionSlides: `{"a":[1.5]}`, detail: `review.json option_slides for "a" must list positive whole slide numbers, counted from 1`},
		{name: "string", optionSlides: `{"a":["1"]}`, detail: `review.json option_slides for "a" must list positive whole slide numbers, counted from 1`},
		{name: "repeated in list", optionSlides: `{"a":[1,1]}`, detail: `review.json option_slides for "a" lists slide 1 twice`},
		{name: "two choices", optionSlides: `{"a":[1],"b":[2,1]}`, detail: `review.json option_slides gives slide 1 to both "a" and "b"; a slide belongs to at most one choice`},
		{name: "beyond the slides", optionSlides: `{"a":[40]}`, detail: `review.json option_slides for "a" names slide 40, but "slides.md" has 2 slides`},
		{name: "no slides", slides: "---\n \n---", optionSlides: `{"a":[1]}`, detail: `review.json option_slides for "a" names slide 1, but "slides.md" has 0 slides`},
		{name: "beyond a code block after a lone CR", slides: "A\rB\n```\n---\n```\n---\nZ", optionSlides: `{"a":[2]}`, detail: `review.json option_slides for "a" names slide 2, but "slides.md" has 1 slide`},
		{name: "beyond a code block", slides: "<pre>\n```\n</pre>\n\n```\n---\n```\n", optionSlides: `{"a":[2]}`, detail: `review.json option_slides for "a" names slide 2, but "slides.md" has 1 slide`},
		{name: "slide lines from the author", optionSlides: `{"a":[1]},"slide_lines":[[1,1]]`, detail: "review.json slide_lines is written by Ply; leave it out"},
		{name: "unknown choice", optionSlides: `{"c":[1]}`, options: choices, detail: `review.json option_slides names choice "c", which the question does not have; its choices are a, b, annet`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text := slides
			if tc.slides != "" {
				text = tc.slides
			}
			dir := optionSlidesSource(t, map[string]string{
				"slides.md":   text,
				"review.json": `{"format_version":2,"title":"Review","option_slides":` + tc.optionSlides + `}`,
			})
			root := filepath.Join(t.TempDir(), "publications")
			run, err := Open(root).Publish(Request{Project: "a", Category: ReviewCategory, Dir: dir, Entry: "slides.md", Title: "Review", QuestionOptions: tc.options})
			if err == nil || err.Error() != ClassInvalidArguments+": "+tc.detail || run.Run != "" {
				t.Fatalf("publish run = %q, error = %v, want %q", run.Run, err, tc.detail)
			}
			if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal created the publication store or it cannot be checked: %v", err)
			}
		})
	}
}

func storedReviewField(t *testing.T, v View, field string) (json.RawMessage, bool) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(v.Path, reviewManifest))
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	value, found := manifest[field]
	return value, found
}

func TestPublishStoresOptionSlidesWithTheirSlideLines(t *testing.T) {
	const threeSlides = "A\n---\nB\n---\nC"
	const threeLines = "[[1,1],[3,3],[5,5]]"
	for _, tc := range []struct {
		name         string
		files        map[string]string
		entry        string
		options      []string
		first        string
		links, lines string
	}{
		{name: "author's links in order", files: map[string]string{"slides.md": threeSlides, "review.json": `{"format_version":2,"title":"Review","option_slides":{"b":[3,2]}}`},
			options: []string{"a", "b", "annet"}, links: `{"b":[3,2]}`, lines: threeLines},
		{name: "unchecked choices without a question", files: map[string]string{"slides.md": threeSlides, "review.json": `{"format_version":2,"title":"Review","option_slides":{"x":[1]}}`},
			links: `{"x":[1]}`, lines: threeLines},
		{name: "Annet may have slides", files: map[string]string{"slides.md": threeSlides, "review.json": `{"format_version":2,"title":"Review","option_slides":{"annet":[2]}}`},
			options: []string{"a", "b", "annet"}, links: `{"annet":[2]}`, lines: threeLines},
		{name: "slides.md before the entry", files: map[string]string{"slides.md": threeSlides, "details.md": "D", "review.json": `{"format_version":2,"title":"Review","option_slides":{"a":[3]}}`},
			entry: "details.md", links: `{"a":[3]}`, lines: threeLines},
		{name: "the entry without slides.md", files: map[string]string{"show.md": threeSlides, "review.json": `{"format_version":2,"title":"Review","option_slides":{"a":[3]}}`},
			entry: "show.md", links: `{"a":[3]}`, lines: threeLines},
		{name: "a slide after a list", files: map[string]string{"slides.md": "- Eksempel\n  ```\n  kode\n---\n# Neste\n", "review.json": `{"format_version":2,"title":"Review","option_slides":{"godta":[2]}}`},
			options: []string{"godta", "avvis", "annet"}, first: "godta", links: `{"godta":[2]}`, lines: "[[1,3],[5,5]]"},
		{name: "approval opens the first slide", files: map[string]string{"slides.md": threeSlides, "review.json": `{"format_version":2,"title":"Review"}`},
			options: []string{"godta", "avvis", "annet"}, first: "godta", links: `{"godta":[1]}`, lines: threeLines},
		{name: "the author's empty links win", files: map[string]string{"slides.md": threeSlides, "review.json": `{"format_version":2,"title":"Review","option_slides":{}}`},
			options: []string{"godta", "avvis", "annet"}, first: "godta", links: `{}`, lines: threeLines},
		{name: "no first slide without slides", files: map[string]string{"slides.md": "---\n", "review.json": `{"format_version":2,"title":"Review"}`},
			options: []string{"godta", "avvis", "annet"}, first: "godta"},
		{name: "a text entry is the stored manifest", files: map[string]string{"review.json": "{\n  \"format_version\": 2,\n\n  \"title\": \"Review\"\n}\n"},
			entry: "review.json", options: []string{"godta", "avvis", "annet"}, first: "godta", links: `{"godta":[1]}`, lines: "[[1,1]]"},
		{name: "no links", files: map[string]string{"slides.md": threeSlides, "review.json": `{"format_version":2,"title":"Review"}`},
			options: []string{"a", "b", "annet"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := optionSlidesSource(t, tc.files)
			entry := tc.entry
			if entry == "" {
				entry = "slides.md"
			}
			v, err := Open(filepath.Join(t.TempDir(), "publications")).Publish(Request{Project: "a", Category: ReviewCategory, Dir: dir, Entry: entry, Title: "Review", QuestionOptions: tc.options, FirstSlideOption: tc.first})
			if err != nil {
				t.Fatal(err)
			}
			for field, want := range map[string]string{"option_slides": tc.links, "slide_lines": tc.lines} {
				got, found := storedReviewField(t, v, field)
				if found != (want != "") || found && string(got) != want {
					t.Fatalf("stored %s = %s (found %t), want %s", field, got, found, want)
				}
			}
			stored, err := os.ReadFile(filepath.Join(v.Path, reviewManifest))
			if err != nil {
				t.Fatal(err)
			}
			if tc.lines == "" && string(stored) != tc.files[reviewManifest] {
				t.Fatalf("stored review.json %s, want the source unchanged", stored)
			}
			for _, file := range v.Files {
				if file.Name == reviewManifest && (file.Size != int64(len(stored)) || file.SHA256 != fmt.Sprintf("%x", sha256.Sum256(stored))) {
					t.Fatalf("publication.json lists %+v for the stored review.json", file)
				}
			}
			shownName := entry
			if _, ok := tc.files["slides.md"]; ok {
				shownName = "slides.md"
			}
			shown, err := os.ReadFile(filepath.Join(v.Path, shownName))
			if err != nil {
				t.Fatal(err)
			}
			if lines, _ := storedReviewField(t, v, "slide_lines"); tc.lines != "" {
				var stored []slideLines
				if err := json.Unmarshal(lines, &stored); err != nil || !slices.Equal(stored, splitSlides(shown)) {
					t.Fatalf("slide_lines %s do not split the stored %s: %v", lines, shownName, err)
				}
			}
			for name, contents := range tc.files {
				if source, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(source) != contents {
					t.Fatalf("source %s %q, %v", name, source, err)
				}
			}
		})
	}
}

func TestReviewChecksOptionSlidesAgainstStoredSlideLines(t *testing.T) {
	review := View{Path: t.TempDir()}
	if err := os.WriteFile(filepath.Join(review.Path, reviewManifest), []byte(`{"format_version":2,"title":"Review","option_slides":{"x":[2]},"slide_lines":[[1,3]]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	review.Entry = "slides.md"
	const detail = `review.json option_slides for "x" names slide 2, but "slides.md" has 1 slide`
	if err := review.CheckOptionSlides([]string{"x", "annet"}); err == nil || err.Error() != ClassInvalidArguments+": "+detail {
		t.Fatalf("check against stored slide lines: %v, want %q", err, detail)
	}
}

func TestReviewOptionSlidesNamesOnlyStoredChoices(t *testing.T) {
	dir := optionSlidesSource(t, map[string]string{"slides.md": "A\n---\nB", "review.json": `{"format_version":2,"title":"Review","option_slides":{"x":[1],"y":[2]}}`})
	root := filepath.Join(t.TempDir(), "publications")
	s := Open(root)
	v, err := s.Publish(Request{Project: "a", Category: ReviewCategory, Dir: dir, Entry: "slides.md", Title: "Review"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		options []string
		detail  string
	}{
		{"all choices", []string{"x", "y", "annet"}, ""},
		{"unknown choice", []string{"x", "annet"}, `review.json option_slides names choice "y", which the question does not have; its choices are x, annet`},
		{"text question", nil, `review.json option_slides names choice "x", which the question does not have; a text question has no choices`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			err := s.WithReview("a", ReviewKey(v.Run), func(review View) error {
				if err := review.CheckOptionSlides(tc.options); err != nil {
					return err
				}
				called = true
				return nil
			})
			if tc.detail == "" && (err != nil || !called) || tc.detail != "" && (err == nil || err.Error() != ClassInvalidArguments+": "+tc.detail || called) {
				t.Fatalf("check %v: called %t, %v, want %q", tc.options, called, err, tc.detail)
			}
		})
	}
}
