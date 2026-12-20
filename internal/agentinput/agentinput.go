// Package agentinput reads the state of an agent's input field from a pane
// read with styles (`herdr pane read <pane> --ansi`), and the context use the
// status line below the field shows. It decides nothing about
// sending and knows nothing about Herdr state: a working agent is read like an
// idle one. A screen that is not recognised is unreadable, never empty.
package agentinput

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Reading is what the input field of an agent pane holds.
type Reading string

const (
	// Empty is a found field with no text, or with the provider's placeholder.
	Empty Reading = "empty"
	// Suggestion is a found field with only dim text the provider proposes.
	Suggestion Reading = "suggestion"
	// Typed is a found field with text.
	Typed Reading = "typed"
	// Dialog is a question or menu in place of the field.
	Dialog Reading = "dialog"
	// Unreadable is every screen that is not recognised.
	Unreadable Reading = "unreadable"
)

// Claude reads the input field of a Claude Code pane, observed with Claude
// Code 2.1.332 through Herdr 0.9.5. The field is the lines between the last two
// rules and starts with the prompt mark; a submitted prompt in the transcript
// has the mark but no rules. A prompt mark at the left edge below the box
// means two fields on one screen, which is not a layout this reads. A
// placeholder (`Try "…"`) and a suggestion are dim (SGR 2); grey text is not dim.
func Claude(screen string) Reading {
	lines, ok := cells(screen)
	if !ok {
		return Unreadable
	}
	if claudeDialog(lines) {
		return Dialog
	}
	closing := lastRule(lines)
	if closing < 0 {
		return Unreadable
	}
	opening := lastRule(lines[:closing])
	if opening < 0 {
		return Unreadable
	}
	field := lines[opening+1 : closing]
	if len(field) == 0 || !marked(field[0], '❯') || slices.ContainsFunc(lines[closing+1:], func(line []cell) bool { return marked(line, '❯') }) {
		return Unreadable
	}
	return read(slices.Concat(field...)[1:], func(dim string) bool {
		return strings.HasPrefix(dim, `Try "`) && strings.HasSuffix(dim, `"`)
	}, false)
}

// claudeDialog reports a Claude question in place of the prompt box, observed
// with the external imports question of Claude Code 2.1.332: options with one
// selected, and the confirm footer as the last line.
func claudeDialog(lines [][]cell) bool {
	for len(lines) > 0 && blank(lines[len(lines)-1]) {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 || !strings.HasPrefix(strings.TrimSpace(text(lines[len(lines)-1])), "Enter to confirm · Esc to ") {
		return false
	}
	return slices.ContainsFunc(lines, func(line []cell) bool {
		for len(line) > 0 && unicode.IsSpace(line[0].r) {
			line = line[1:]
		}
		return marked(line, '❯')
	})
}

// lastRule returns the last line that is a rule over the pane width.
func lastRule(lines [][]cell) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if len(lines[i]) >= 3 && !slices.ContainsFunc(lines[i], func(c cell) bool { return c.r != '─' }) {
			return i
		}
	}
	return -1
}

// Codex reads the input field of a Codex pane, observed with codex-cli 0.172.0
// through Herdr 0.9.5. The field is the composer: the last line with the prompt
// mark, not dim, inside a block with background colour that has a line above
// and below it, and no other prompt mark. A submitted prompt in the transcript
// has a dim mark and stands in a block of its own. The
// placeholder is dim (SGR 2) and may stand among the start-up sparkles, which
// have a foreground colour. No Codex dialog is recognised: the update menu is
// drawn on the alternate screen and reads as blank.
func Codex(screen string) Reading {
	lines, ok := cells(screen)
	if !ok {
		return Unreadable
	}
	at := -1
	for i, line := range lines {
		if marked(line, '›') {
			at = i
		}
	}
	if at < 1 || lines[at][0].dim || !filled(lines[at-1]) {
		return Unreadable
	}
	end := at
	for end < len(lines) && filled(lines[end]) {
		end++
	}
	start := at - 1
	for start > 0 && filled(lines[start-1]) {
		start--
	}
	marks := 0
	for _, line := range lines[start:end] {
		if marked(line, '›') {
			marks++
		}
	}
	if end < at+2 || marks != 1 {
		return Unreadable
	}
	return read(slices.Concat(lines[at:end]...)[1:], func(dim string) bool {
		return dim == "Ask Codex to do anything"
	}, true)
}

// CodexSubmitted reports whether a dim transcript prompt starts with mark.
// The active composer has a bright prompt mark.
func CodexSubmitted(screen, mark string) bool {
	lines, ok := cells(screen)
	mark = strings.TrimSpace(mark)
	if !ok || mark == "" {
		return false
	}
	for i, line := range lines {
		if !marked(line, '›') || !line[0].dim || !filled(line) {
			continue
		}
		want := mark
		for j, row := range lines[i:] {
			if j == 0 {
				row = row[1:]
			} else if !filled(row) || marked(row, '›') || blank(row) {
				break
			}
			part := strings.TrimSpace(text(row))
			if strings.HasPrefix(part, want) {
				return true
			}
			rest, matches := strings.CutPrefix(want, part)
			if !matches {
				break
			}
			want = strings.TrimPrefix(rest, " ")
		}
	}
	return false
}

var (
	claudeContext = regexp.MustCompile(`(?:^|\s)ctx (\d{1,3})%(?:\s|$)`)
	codexContext  = regexp.MustCompile(`(?:^|\s)Context (\d{1,3})% left(?:\s|$)`)
)

// ClaudeContext reads how much of its context a Claude Code pane uses, in
// percent, from «ctx <n>%» in the owner's status line below the field
// (~/.agents/claude/statusline.sh). The screen may be read with or without
// styles. «ctx –», a missing field and every other screen are unknown.
// Right after /compact Claude shows 0 until its next request (Claude Code
// 2.1.332, observed 10.12.2026).
func ClaudeContext(screen string) (int, bool) {
	lines, ok := cells(screen)
	if !ok {
		return 0, false
	}
	closing := lastRule(lines)
	if closing < 0 {
		return 0, false
	}
	return percent(lines[closing+1:], claudeContext)
}

// CodexContext reads how much of its context a Codex pane uses, in percent,
// as 100 less «Context <n>% left» in the status line below the composer
// (status_line "context-remaining" in ~/.codex/config.toml). While Codex
// compacts it shows 100% left for a while (codex-cli 0.172.0, observed
// 10.12.2026); the figure is right again once it is no longer working.
func CodexContext(screen string) (int, bool) {
	lines, ok := cells(screen)
	if !ok {
		return 0, false
	}
	at := -1
	for i, line := range lines {
		if marked(line, '›') {
			at = i
		}
	}
	if at < 0 {
		return 0, false
	}
	if left, ok := percent(lines[at+1:], codexContext); ok {
		return 100 - left, true
	}
	return 0, false
}

// percent is the number of the last match of pattern in lines, 0 to 100.
func percent(lines [][]cell, pattern *regexp.Regexp) (int, bool) {
	found, value := false, 0
	for _, line := range lines {
		for _, m := range pattern.FindAllStringSubmatch(text(line), -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n <= 100 {
				found, value = true, n
			} else {
				found = false
			}
		}
	}
	return value, found
}

// filled reports a line drawn with background colour over its whole width.
func filled(line []cell) bool {
	return len(line) > 0 && !slices.ContainsFunc(line, func(c cell) bool { return !c.bg })
}

// read classifies the field after the prompt mark. Dim text is the
// provider's own and makes the field sendable only when nothing else stands
// in it. With decorated, coloured cells after the dim text are decoration.
func read(field []cell, placeholder func(string) bool, decorated bool) Reading {
	var dim strings.Builder
	for _, c := range field {
		switch {
		case c.dim:
			dim.WriteRune(c.r)
		case unicode.IsSpace(c.r):
		case decorated && c.fg && dim.Len() > 0:
		default:
			return Typed
		}
	}
	if s := strings.TrimSpace(dim.String()); s != "" && !placeholder(s) {
		return Suggestion
	}
	return Empty
}

// marked reports a line that starts with the prompt mark at the left edge.
func marked(line []cell, mark rune) bool {
	return len(line) > 0 && line[0].r == mark && (len(line) == 1 || unicode.IsSpace(line[1].r))
}

func blank(line []cell) bool {
	return !slices.ContainsFunc(line, func(c cell) bool { return !unicode.IsSpace(c.r) })
}

func text(line []cell) string {
	var b strings.Builder
	for _, c := range line {
		b.WriteRune(c.r)
	}
	return b.String()
}

// cell is one character of a pane read with the style it is drawn in.
type cell struct {
	r           rune
	dim, fg, bg bool
}

var sgr = regexp.MustCompile(`^\x1b\[([0-9;]*)m`)

// cells splits a pane read into lines of styled cells. It accepts text, line
// ends and the SGR codes of set; any other control character or escape
// sequence makes the read unknown.
func cells(screen string) ([][]cell, bool) {
	if !utf8.ValidString(screen) {
		return nil, false
	}
	var lines [][]cell
	var line []cell
	var style cell
	for len(screen) > 0 {
		if m := sgr.FindStringSubmatch(screen); m != nil {
			if !style.set(m[1]) {
				return nil, false
			}
			screen = screen[len(m[0]):]
			continue
		}
		r, n := utf8.DecodeRuneInString(screen)
		screen = screen[n:]
		switch {
		case r == '\n':
			lines, line = append(lines, line), nil
		case r == '\r':
			if !strings.HasPrefix(screen, "\n") {
				return nil, false
			}
		case unicode.IsControl(r):
			return nil, false
		default:
			line = append(line, cell{r: r, dim: style.dim, fg: style.fg, bg: style.bg})
		}
	}
	return append(lines, line), true
}

// set applies the parameters of one SGR sequence to the style.
func (c *cell) set(params string) bool {
	codes := strings.Split(params, ";")
	for i := 0; i < len(codes); i++ {
		n := 0
		if codes[i] != "" {
			var err error
			if n, err = strconv.Atoi(codes[i]); err != nil {
				return false
			}
		}
		switch {
		case n == 0:
			*c = cell{}
		case n == 2:
			c.dim = true
		case n == 22:
			c.dim = false
		case n == 38 || n == 48:
			// Extended colour: 2;r;g;b or 5;n.
			switch {
			case i+4 < len(codes) && codes[i+1] == "2":
				i += 4
			case i+2 < len(codes) && codes[i+1] == "5":
				i += 2
			default:
				return false
			}
			c.fg, c.bg = c.fg || n == 38, c.bg || n == 48
		case n == 39:
			c.fg = false
		case n == 49:
			c.bg = false
		case n >= 30 && n <= 37, n >= 90 && n <= 97:
			c.fg = true
		case n >= 40 && n <= 47, n >= 100 && n <= 107:
			c.bg = true
		case n == 1, n == 3, n == 4, n == 23, n == 24:
		default:
			return false
		}
	}
	return true
}
