package agentstart

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// startupDialog is a provider screen that blocks startup and that Ply answers
// itself. It matches the last non-empty trimmed lines of a pane read: the
// header lines, the options (one marked as selected) and the footer. A header
// line marked wrapped may continue over the lines below it.
type startupDialog struct {
	name     string
	provider string
	// source is the pane read source that shows the dialog.
	source   string
	header   func(cwd string) []headerLine
	options  []func(string) bool
	selected string
	footer   string
	// target is the option Ply selects; it may be reached from the option
	// above it with one down.
	target int
	record func(*Receipt)
}

// headerLine matches one header line. A wrapped line is a paragraph the
// provider wraps at the pane width: its first line matches and the lines up to
// the next header line are its continuation.
type headerLine struct {
	match   func(string) bool
	wrapped bool
}

func headerLines(matches ...func(string) bool) []headerLine {
	h := make([]headerLine, len(matches))
	for i, match := range matches {
		h[i] = headerLine{match: match}
	}
	return h
}

func equals(want string) func(string) bool {
	return func(line string) bool { return line == want }
}

func prefixed(want string) func(string) bool {
	return func(line string) bool { return strings.HasPrefix(line, want) }
}

var codexUpdateHeading = regexp.MustCompile(`^(✨ )?Update available · \d+\.\d+\.\d+ → \d+\.\d+\.\d+$`)

var startupDialogs = []startupDialog{
	// Claude's folder trust dialog, observed with Claude Code 2.1.309 and
	// 2.1.323. The question is matched by its first sentence; the rest is
	// advice, which 2.1.323 wraps at the pane width.
	{
		name: "Claude folder trust", provider: ProviderClaude, source: "recent-unwrapped",
		header: func(cwd string) []headerLine {
			h := headerLines(equals("Accessing workspace:"), equals(cwd),
				prefixed("Quick safety check: Is this a project you created or one you trust? "),
				equals("Claude Code'll be able to read, edit, and execute files here."), equals("Security guide"))
			h[2].wrapped = true
			return h
		},
		options:  []func(string) bool{equals("No, exit"), equals("Yes, I trust this folder")},
		selected: "❯ ", footer: "Enter to confirm · Esc to cancel", target: 1,
		record: func(r *Receipt) { r.FolderTrustAccepted = true },
	},
	// Codex's update prompt, observed with codex-cli 0.164.0. Skip leaves the
	// installed version and the saved settings unchanged; it is drawn on the
	// alternate screen.
	{
		name: "Codex update", provider: ProviderCodex, source: "visible",
		header: func(string) []headerLine {
			return headerLines(codexUpdateHeading.MatchString, equals("Release notes: https://github.com/openai/codex/releases/latest"))
		},
		options:  []func(string) bool{prefixed("1. Update now"), equals("2. Skip"), equals("3. Skip until next version")},
		selected: "› ", footer: "enter continue · esc skip", target: 1,
		record: func(r *Receipt) { r.CodexUpdateSkipped = true },
	},
}

// choice reads the pane and returns the selected option when its end is
// exactly this dialog for the requested cwd.
func (s *session) choice(d startupDialog) (int, bool) {
	screen, err := s.o.text(s.ctx, s.in.Herdr, []string{"pane", "read", s.r.Pane, "--source", d.source, "--lines", "60"})
	if err != nil {
		return 0, false
	}
	var lines []string
	for _, line := range strings.Split(screen, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	n := len(d.options) + 1
	if len(lines) < n || lines[len(lines)-1] != d.footer {
		return 0, false
	}
	if !headerEndsAt(lines[:len(lines)-n], d.header(s.in.Cwd)) {
		return 0, false
	}
	lines = lines[len(lines)-n:]
	selected := -1
	for i, match := range d.options {
		line := lines[i]
		if marked, ok := strings.CutPrefix(line, d.selected); ok {
			if selected >= 0 {
				return 0, false
			}
			selected, line = i, marked
		}
		if !match(line) {
			return 0, false
		}
	}
	return selected, selected >= 0
}

// headerEndsAt reports whether lines end with header. It matches upwards from
// the last line, so a wrapped header line can take the lines below it.
func headerEndsAt(lines []string, header []headerLine) bool {
	end := len(lines)
	for i := len(header) - 1; i >= 0; i-- {
		end--
		for header[i].wrapped && end > 0 && !header[i].match(lines[end]) {
			end--
		}
		if end < 0 || !header[i].match(lines[end]) {
			return false
		}
	}
	return true
}

// dialog returns the startup dialog the pane shows for this provider.
func (s *session) dialog() (startupDialog, int, bool) {
	for _, d := range startupDialogs {
		if d.provider != s.in.Provider {
			continue
		}
		if selected, ok := s.choice(d); ok && (selected == d.target || selected == d.target-1) {
			return d, selected, true
		}
	}
	return startupDialog{}, 0, false
}

// Codex displays the repository-root note only for some directories. The
// paragraphs between the directory, question and choices can wrap.
var codexFolderAccess = startupDialog{
	source: "visible",
	header: func(cwd string) []headerLine {
		h := headerLines(equals("Folder access"), equals(cwd), equals("Trust this folder?"), prefixed("Codex can read, edit, and run files here"))
		h[1].wrapped, h[3].wrapped = true, true
		return h
	},
	options:  []func(string) bool{equals("1. Trust and continue"), equals("2. Back to Agent Command Center")},
	selected: "› ", footer: "enter continue · esc back · ⌃c quit",
}

func (s *session) codexTrustPrompt() bool {
	if s.in.Provider != ProviderCodex {
		return false
	}
	_, ok := s.choice(codexFolderAccess)
	return ok
}

func (s *session) trustPromptError() error {
	return s.fail(StageAwaitReady, ClassTrustPrompt, false, errors.New("answer the folder trust prompt in the tab, then run again with --resume"))
}

// blockedOnDialog checks the reserved agent's identity before classifying
// its screen. Codex folder trust is left to the owner in the tab.
func (s *session) blockedOnDialog() (blocked, trust bool) {
	raw, err := s.o.call(s.ctx, s.in.Herdr, []string{"agent", "get", s.r.Pane})
	if err != nil {
		return false, false
	}
	var got struct {
		Agent agentView `json:"agent"`
	}
	if json.Unmarshal(raw, &got) != nil || s.identity(got.Agent) != nil || got.Agent.Status != "blocked" {
		return false, false
	}
	if s.codexTrustPrompt() {
		if got.Agent.Session != nil {
			s.r.Session = got.Agent.Session.Value
		}
		return true, true
	}
	_, _, ok := s.dialog()
	return ok, false
}

// answerDialog selects the target option once in each startup dialog Ply
// answers. Any other blocked screen is left to the human. The provider may
// redraw after the down key, so the selection is read until it shows the
// target or the deadline passes.
func (s *session) answerDialog(deadline time.Time) error {
	d, selected, ok := s.dialog()
	if !ok || s.answered[d.name] {
		return nil
	}
	if s.answered == nil {
		s.answered = map[string]bool{}
	}
	s.answered[d.name] = true
	if selected != d.target {
		if _, err := s.o.text(s.ctx, s.in.Herdr, []string{"pane", "send-keys", s.r.Pane, "down"}); err != nil {
			return s.fail(StageAwaitReady, ClassAgentResponse, false, err)
		}
		for {
			if selected, ok = s.choice(d); ok && selected == d.target {
				break
			}
			if !time.Now().Before(deadline) {
				return s.fail(StageAwaitReady, ClassNotReady, false, errors.New(d.name+" dialog did not select the intended option"))
			}
			select {
			case <-s.ctx.Done():
				return s.fail(StageAwaitReady, ClassNotReady, false, s.ctx.Err())
			case <-time.After(s.o.pause):
			}
		}
	}
	if _, err := s.o.text(s.ctx, s.in.Herdr, []string{"pane", "send-keys", s.r.Pane, "enter"}); err != nil {
		return s.fail(StageAwaitReady, ClassAgentResponse, false, err)
	}
	d.record(&s.r)
	return nil
}
