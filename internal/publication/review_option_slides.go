package publication

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	gmtext "github.com/yuin/goldmark/text"
)

const (
	optionSlidesField = "option_slides"
	slideLinesField   = "slide_lines"
	slidesEntry       = "slides.md"
)

var slideNumber = regexp.MustCompile(`^[1-9][0-9]*$`)

// slideLines is one slide: its first and last line with content, counted
// from 1 and inclusive, in the slide file as stored.
type slideLines [2]int

// reviewSlideFile names the file a review reader shows as slides: slides.md
// when the package has one, otherwise the entry.
func reviewSlideFile(entry string, has func(string) bool) string {
	if has(slidesEntry) {
		return slidesEntry
	}
	return entry
}

// splitSlides splits like the review reader: a line that is exactly --- and
// not inside a code block at the top level of the CommonMark document
// separates slides, and slides that are blank after trimming are left out.
// Text that is not UTF-8 has no slides.
func splitSlides(text []byte) []slideLines {
	slides := []slideLines{}
	if !utf8.Valid(text) {
		return slides
	}
	code := topLevelCodeLines(text)
	lines := strings.Split(string(text), "\n")
	var slide slideLines
	for i, line := range lines {
		if i < len(lines)-1 {
			line = strings.TrimSuffix(line, "\r")
		}
		if line == "---" && !code[i] {
			if slide[0] != 0 {
				slides = append(slides, slide)
			}
			slide = slideLines{}
			continue
		}
		if strings.IndexFunc(line, func(r rune) bool { return !isJSWhitespace(r) }) >= 0 {
			if slide[0] == 0 {
				slide[0] = i + 1
			}
			slide[1] = i + 1
		}
	}
	if slide[0] != 0 {
		slides = append(slides, slide)
	}
	return slides
}

// topLevelCodeLines are the line numbers, counted from 0, of the code blocks
// that are children of the document, as the review reader takes them from
// the CommonMark parser: CR, LF and CRLF each end a line there, while the
// reader applies the numbers to the file split on LF and CRLF. A fenced
// block spans its fences, or runs to the last line without a closing fence.
func topLevelCodeLines(text []byte) map[int]bool {
	// goldmark ends lines only at LF, so it parses a copy with each lone CR
	// as LF; the offsets stay those of text.
	parsed := slices.Clone(text)
	starts := []int{0}
	for i, b := range text {
		if b == '\r' && (i+1 == len(text) || text[i+1] != '\n') {
			parsed[i] = '\n'
		}
		if parsed[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	lineOf := func(offset int) int {
		return sort.Search(len(starts), func(i int) bool { return starts[i] > offset }) - 1
	}
	code := make(map[int]bool)
	document := goldmark.DefaultParser().Parse(gmtext.NewReader(parsed))
	for block := document.FirstChild(); block != nil; block = block.NextSibling() {
		segments := block.Lines()
		var first, last int
		switch block.Kind() {
		case ast.KindFencedCodeBlock:
			first, last = lineOf(block.Pos()), lineOf(block.Pos())
			if segments.Len() > 0 {
				last = lineOf(segments.At(segments.Len() - 1).Start)
			}
			if last+1 < len(starts) && starts[last+1] < len(text) {
				last++
			} else {
				last = len(starts) - 1
			}
		case ast.KindCodeBlock:
			first, last = lineOf(segments.At(0).Start), lineOf(segments.At(segments.Len()-1).Start)
		default:
			continue
		}
		for line := first; line <= last; line++ {
			code[line] = true
		}
	}
	return code
}

// isJSWhitespace is the set String.prototype.trim removes.
func isJSWhitespace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', '\u00a0', '\u1680', '\u2028', '\u2029', '\u202f', '\u205f', '\u3000', '\ufeff':
		return true
	}
	return r >= '\u2000' && r <= '\u200a'
}

func slideCount(n int) string {
	if n == 1 {
		return "1 slide"
	}
	return fmt.Sprintf("%d slides", n)
}

// checkOptionSlides validates option_slides against the shown slides and,
// when the run gets a question, its stored choices.
func checkOptionSlides(raw json.RawMessage, source string, slides int, options []string, asked bool) error {
	var links map[string]json.RawMessage
	if json.Unmarshal(raw, &links) != nil || links == nil {
		return invalid(reviewManifest + " option_slides must be an object from choice ID to a non-empty list of slide numbers")
	}
	if asked {
		if err := checkOptionSlideChoices(links, options); err != nil {
			return err
		}
	}
	owner := make(map[string]string)
	for _, choice := range slices.Sorted(maps.Keys(links)) {
		var numbers []json.RawMessage
		if json.Unmarshal(links[choice], &numbers) != nil || len(numbers) == 0 {
			return invalid(fmt.Sprintf("%s option_slides for %q must be a non-empty list of slide numbers", reviewManifest, choice))
		}
		listed := make(map[string]bool)
		for _, number := range numbers {
			n := string(number)
			if !slideNumber.MatchString(n) {
				return invalid(fmt.Sprintf("%s option_slides for %q must list positive whole slide numbers, counted from 1", reviewManifest, choice))
			}
			if listed[n] {
				return invalid(fmt.Sprintf("%s option_slides for %q lists slide %s twice", reviewManifest, choice, n))
			}
			listed[n] = true
			if value, err := strconv.Atoi(n); err != nil || value > slides {
				return invalid(fmt.Sprintf("%s option_slides for %q names slide %s, but %q has %s", reviewManifest, choice, n, source, slideCount(slides)))
			}
			if other, taken := owner[n]; taken {
				return invalid(fmt.Sprintf("%s option_slides gives slide %s to both %q and %q; a slide belongs to at most one choice", reviewManifest, n, other, choice))
			}
			owner[n] = choice
		}
	}
	return nil
}

func checkOptionSlideChoices(links map[string]json.RawMessage, options []string) error {
	for _, choice := range slices.Sorted(maps.Keys(links)) {
		if slices.Contains(options, choice) {
			continue
		}
		if len(options) == 0 {
			return invalid(fmt.Sprintf("%s option_slides names choice %q, which the question does not have; a text question has no choices", reviewManifest, choice))
		}
		return invalid(fmt.Sprintf("%s option_slides names choice %q, which the question does not have; its choices are %s", reviewManifest, choice, strings.Join(options, ", ")))
	}
	return nil
}

// CheckOptionSlides refuses a question whose choices do not include every
// choice the stored review links to slides, and links beyond its stored
// slide_lines. A run without links passes; one stored without slide_lines
// is checked only for its choices.
func (review View) CheckOptionSlides(options []string) error {
	raw, err := os.ReadFile(filepath.Join(review.Path, reviewManifest))
	if err != nil {
		return ioError("read "+reviewManifest, err)
	}
	var manifest map[string]json.RawMessage
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return invalid(reviewManifest + " must contain a valid JSON object")
	}
	value, found := manifest[optionSlidesField]
	if !found {
		return nil
	}
	if stored, found := manifest[slideLinesField]; found {
		var slides []slideLines
		if err := json.Unmarshal(stored, &slides); err != nil {
			return invalid(reviewManifest + " slide_lines must be a list of line intervals")
		}
		source := reviewSlideFile(review.Entry, func(name string) bool {
			return slices.ContainsFunc(review.Files, func(f File) bool { return f.Name == name })
		})
		return checkOptionSlides(value, source, len(slides), options, true)
	}
	var links map[string]json.RawMessage
	if json.Unmarshal(value, &links) != nil {
		return invalid(reviewManifest + " option_slides must be an object from choice ID to a non-empty list of slide numbers")
	}
	return checkOptionSlideChoices(links, options)
}
