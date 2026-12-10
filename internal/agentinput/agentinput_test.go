package agentinput

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures are trimmed pane reads (`herdr pane read <pane> --ansi`, Herdr
// 0.9.5) from Claude Code 2.1.332 and codex-cli 0.172.0. The Herdr state of
// the pane is part of the name; the reading is the same in every state.
func TestFixtures(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		read    func(string) Reading
		want    Reading
	}{
		{"claude-dialog", Claude, Dialog},
		{"claude-idle-placeholder", Claude, Empty},
		{"claude-idle-typed", Claude, Typed},
		{"claude-done-empty", Claude, Empty},
		{"claude-done-suggestion", Claude, Suggestion},
		{"claude-done-typed", Claude, Typed},
		// The submitted prompt above the working line starts with the prompt
		// mark too, but is not the field.
		{"claude-working-empty", Claude, Empty},
		{"claude-working-typed", Claude, Typed},
		// A queued message stands above the box; the field holds a dim hint.
		{"claude-working-queued", Claude, Suggestion},
		// The update menu is drawn on the alternate screen: the read is blank.
		{"codex-update-menu", Codex, Unreadable},
		// The placeholder is drawn over the start-up sparkles.
		{"codex-idle-placeholder", Codex, Empty},
		{"codex-idle-typed", Codex, Typed},
		{"codex-working-empty", Codex, Empty},
		{"codex-working-typed", Codex, Typed},
		{"codex-working-queued", Codex, Empty},
		// The earlier prompt `kø-tekst` stands in the transcript above the field.
		{"codex-done-empty", Codex, Empty},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.fixture+".ansi"))
			if err != nil {
				t.Fatal(err)
			}
			if got := tc.read(string(raw)); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

const (
	claudeRule = "\x1b[0m\x1b[38;2;136;136;136m" + "────────────────────" + "\x1b[0m"
	codexPad   = "\x1b[0m\x1b[48;2;65;69;76m                    \x1b[0m"
)

func screen(lines ...string) string { return strings.Join(lines, "\r\n") }

func TestUnknownScreensAreUnreadable(t *testing.T) {
	for name, in := range map[string]string{
		"empty input":   "",
		"blank lines":   " \r\n \r\n ",
		"garbage":       "\x00\x01\xff\xfe binary \x1b",
		"shell prompt":  "user@host dir % ls\r\nfile.txt\r\nuser@host dir % ",
		"no prompt box": screen("  Some answer.", "", "  Haiku 5.5 · ~/dir · ctx 5%"),
		// A cursor movement means the read is not a plain styled screen.
		"other escape": screen(claudeRule, "❯ \x1b[2K", claudeRule),
		// An SGR code the recognizer does not know could hide or mark text.
		"unknown style": screen(claudeRule, "❯ \x1b[8mhemmelig\x1b[0m", claudeRule),
	} {
		t.Run(name, func(t *testing.T) {
			if got := Claude(in); got != Unreadable {
				t.Errorf("Claude: got %q, want %q", got, Unreadable)
			}
			if got := Codex(in); got != Unreadable {
				t.Errorf("Codex: got %q, want %q", got, Unreadable)
			}
		})
	}
}

func TestClaudeFieldIsOnlyThePromptBox(t *testing.T) {
	for name, tc := range map[string]struct {
		in   string
		want Reading
	}{
		"prompt mark without rules": {screen("  Ferdig.", "", "❯ ", "  Haiku 5.5"), Unreadable},
		"one rule only":             {screen(claudeRule, "❯ ", "  Haiku 5.5"), Unreadable},
		"box without prompt mark":   {screen(claudeRule, "! ls", claudeRule), Unreadable},
		"empty box":                 {screen(claudeRule, claudeRule), Unreadable},
		"submitted prompt alone": {screen(
			"\x1b[0m\x1b[38;2;153;153;153m\x1b[48;2;55;55;55m❯ \x1b[0m\x1b[48;2;55;55;55mhei\x1b[0m", "", "  Svar."), Unreadable},
		"text on a second line": {screen(claudeRule, "❯ ", "  linje to", claudeRule), Typed},
		"typed then dim completion": {screen(claudeRule,
			"❯ git st\x1b[0m\x1b[2matus\x1b[0m", claudeRule), Typed},
		"dim then typed": {screen(claudeRule,
			"❯ \x1b[0m\x1b[2mforslag\x1b[0m x", claudeRule), Typed},
		"grey is not dim": {screen(claudeRule,
			"❯ \x1b[0m\x1b[38;2;153;153;153mgrå tekst\x1b[0m", claudeRule), Typed},
		"dim ends with 22": {screen(claudeRule,
			"❯ \x1b[2mdempet\x1b[22m skrevet", claudeRule), Typed},
		// Two fields on one screen: which one is live is not known.
		"prompt mark after the box":       {screen(claudeRule, "❯\u00a0", claudeRule, "  Haiku 5.5", "❯\u00a0my unsent text"), Unreadable},
		"empty prompt mark after the box": {screen(claudeRule, "❯\u00a0", claudeRule, "❯\u00a0"), Unreadable},
		"indented mark after the box":     {screen(claudeRule, "❯\u00a0", claudeRule, "  ❯ valg i en meny"), Empty},
		// A dialog replaces the prompt box; a footer below a box is not one.
		"dialog footer without options": {screen("  Spørsmål?", "", "  Enter to confirm · Esc to cancel"), Unreadable},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Claude(tc.in); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodexFieldIsOnlyTheComposer(t *testing.T) {
	composer := func(text string) string {
		return "\x1b[0m\x1b[1m\x1b[48;2;65;69;76m›\x1b[0m\x1b[48;2;65;69;76m " + text + "\x1b[0m"
	}
	dim := func(text string) string {
		return "\x1b[0m\x1b[2m\x1b[48;2;65;69;76m" + text + "\x1b[0m\x1b[48;2;65;69;76m"
	}
	sparkle := "\x1b[0m\x1b[38;2;133;135;140m\x1b[48;2;65;69;76m⠈\x1b[0m\x1b[48;2;65;69;76m"
	for name, tc := range map[string]struct {
		in   string
		want Reading
	}{
		"empty composer":    {screen(codexPad, composer("   "), codexPad), Empty},
		"other dim text":    {screen(codexPad, composer(dim("Explain this codebase")+"  "), codexPad), Suggestion},
		"prompt mark alone": {screen("", composer("hei"), ""), Unreadable},
		"no background":     {screen(" ", "› hei", " "), Unreadable},
		// A submitted prompt in the transcript has a dim mark.
		"submitted prompt only": {screen(codexPad,
			"\x1b[0m\x1b[1m\x1b[2m\x1b[48;2;74;77;84m› \x1b[0m\x1b[48;2;74;77;84mkø-tekst   \x1b[0m", codexPad, " ", "  svar"), Unreadable},
		"text on a second line": {screen(codexPad, composer("   "), "\x1b[0m\x1b[48;2;65;69;76m  linje to   \x1b[0m", codexPad), Typed},
		// Two prompt marks in one block: which one is the field is not known.
		"typed line above an empty mark": {screen(codexPad, composer("unsent text"), composer("   "), codexPad), Unreadable},
		"two empty marks":                {screen(codexPad, composer("   "), codexPad, composer("   "), codexPad), Unreadable},
		"mark of an earlier block":       {screen(codexPad, composer("eldre"), codexPad, " ", codexPad, composer("   "), codexPad), Empty},
		// Sparkles are only decoration beside the placeholder.
		"coloured text without placeholder": {screen(codexPad, composer(sparkle+"  "), codexPad), Typed},
		"placeholder then typed":            {screen(codexPad, composer(dim("Ask Codex to do anything")+" x "), codexPad), Typed},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Codex(tc.in); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// The context use is read from the status line of the same fixtures. Claude
// shows «ctx <n>%» or «ctx –» when it has no figure; Codex «Context <n>% left».
func TestContextFixtures(t *testing.T) {
	for _, tc := range []struct {
		fixture string
		read    func(string) (int, bool)
		want    int
		ok      bool
	}{
		{"claude-working-empty", ClaudeContext, 5, true},
		{"claude-done-typed", ClaudeContext, 5, true},
		{"claude-done-empty", ClaudeContext, 0, false},
		{"claude-dialog", ClaudeContext, 0, false},
		{"codex-done-empty", CodexContext, 6, true},
		{"codex-idle-placeholder", CodexContext, 0, true},
		{"codex-update-menu", CodexContext, 0, false},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.fixture+".ansi"))
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := tc.read(string(raw)); got != tc.want || ok != tc.ok {
				t.Fatalf("got %d %t, want %d %t", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// Only the status line below the field counts: the same words in the
// transcript above it are not the agent's context.
func TestContextIsReadBelowTheField(t *testing.T) {
	for _, tc := range []struct {
		name   string
		screen string
		read   func(string) (int, bool)
		want   int
		ok     bool
	}{
		{"claude status line", screen("● svar", claudeRule, "❯ ", claudeRule, "  Opus 5.5 · ~/work · ctx 42%"), ClaudeContext, 42, true},
		{"claude plain read", screen("● svar", "────────────────────", "❯ ", "────────────────────", "  Opus 5.5 · ~/work · ctx 0%", "  ⏵⏵ auto mode on"), ClaudeContext, 0, true},
		{"claude transcript only", screen("● ctx 50% sto i svaret", claudeRule, "❯ ", claudeRule, "  Opus 5.5 · ~/work"), ClaudeContext, 0, false},
		{"claude no field", screen("● ctx 50%"), ClaudeContext, 0, false},
		{"claude over 100", screen(claudeRule, "❯ ", claudeRule, "  ctx 101%"), ClaudeContext, 0, false},
		{"claude in a word", screen(claudeRule, "❯ ", claudeRule, "  xctx 12%"), ClaudeContext, 0, false},
		{"codex status line", screen("› tidligere spørsmål", "", codexPad, "› Ask Codex to do anything", codexPad, "", "  Context 88% left · GPT · ~/work"), CodexContext, 12, true},
		{"codex transcript only", screen("  Context 88% left", codexPad, "› Ask Codex to do anything", codexPad, "", "  GPT · ~/work"), CodexContext, 0, false},
		{"codex unknown control", screen(codexPad, "› x", codexPad, "\x07  Context 88% left"), CodexContext, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := tc.read(tc.screen); got != tc.want || ok != tc.ok {
				t.Fatalf("got %d %t, want %d %t", got, ok, tc.want, tc.ok)
			}
		})
	}
}
