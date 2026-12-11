package agenttab

import (
	"strings"
	"testing"
)

const (
	hand      = "\U0001F64B\u200D\u2642\uFE0F"
	handBare  = "\U0001F64B\u200D\u2642"
	gear      = "\u2699\uFE0F"
	gearBare  = "\u2699"
	bangs     = "\u203C\uFE0F"
	bangsBare = "\u203C"
)

// The owner's table (ASSIGNMENT-1193): role planner or any other role, by the
// state of the agent's valid status post ("" when it has none).
func TestPrefixFollowsTheOwnersTable(t *testing.T) {
	for _, c := range []struct{ role, state, want string }{
		{"planner", "working", gear + " "},
		{"planner", "waiting_background", "📡 "},
		{"planner", "needs_answer", hand + " "},
		{"planner", "done", "🏁 "},
		{"planner", "", "🌱 "},
		{"planner", "restart_ready", "🚨 "},
		{"planner", "failed", bangs + " "},
		{"developer", "working", "🤖 "},
		{"developer", "done", "✅ "},
		{"developer", "needs_answer", "📣 "},
		{"developer", "failed", "❗ "},
		{"", "working", "🤖 "},
		{"advisor", "done", "✅ "},
	} {
		if got := Prefix(c.role, c.state); got != c.want {
			t.Errorf("Prefix(%q, %q) = %q, want %q", c.role, c.state, got, c.want)
		}
	}
}

// States the owner has not chosen get no prefix.
func TestPrefixIsEmptyForStatesWithoutAChoice(t *testing.T) {
	for _, c := range []struct{ role, state string }{
		{"developer", "waiting_background"},
		{"developer", ""},
		{"developer", "restart_ready"},
		{"planner", "unknown_state"},
	} {
		if got := Prefix(c.role, c.state); got != "" {
			t.Errorf("Prefix(%q, %q) = %q, want none", c.role, c.state, got)
		}
	}
}

// The owner's rule: a planner and a developer never share an emoji, also not
// when one is written without U+FE0F.
func TestPlannerAndOtherRolesNeverShareAnEmoji(t *testing.T) {
	planner := map[string]string{}
	for state, emoji := range emojis[true] {
		planner[strings.TrimSuffix(emoji, "\uFE0F")] = state
	}
	for state, emoji := range emojis[false] {
		if plannerState, shared := planner[strings.TrimSuffix(emoji, "\uFE0F")]; shared {
			t.Errorf("%s is planner %q and other role %q", emoji, plannerState, state)
		}
	}
}

// Emojis Herdr shows with U+FE0F are written with it.
func TestEmojisAreWrittenWithVariationSelector(t *testing.T) {
	for _, c := range []struct {
		state string
		want  []rune
	}{
		{"needs_answer", []rune{0x1F64B, 0x200D, 0x2642, 0xFE0F, ' '}},
		{"working", []rune{0x2699, 0xFE0F, ' '}},
		{"failed", []rune{0x203C, 0xFE0F, ' '}},
	} {
		if got := []rune(Prefix("planner", c.state)); string(got) != string(c.want) {
			t.Errorf("%s %U, want %U", c.state, got, c.want)
		}
	}
}

func TestSplitRemovesEveryKnownPrefixAndKeepsTheName(t *testing.T) {
	for _, c := range []struct{ label, prefix, bare string }{
		{hand + " ply-planner", hand + " ", "ply-planner"},
		{handBare + " ply-planner", handBare + " ", "ply-planner"},
		{gear + " plan", gear + " ", "plan"},
		{gearBare + " plan", gearBare + " ", "plan"},
		{bangs + " plan", bangs + " ", "plan"},
		{bangsBare + " plan", bangsBare + " ", "plan"},
		{"📡 plan", "📡 ", "plan"},
		{"🌱 plan", "🌱 ", "plan"},
		{"🏁 plan", "🏁 ", "plan"},
		{"🚨 plan", "🚨 ", "plan"},
		{"🤖 dev", "🤖 ", "dev"},
		{"✅ dev", "✅ ", "dev"},
		{"📣 dev", "📣 ", "dev"},
		{"❗ dev", "❗ ", "dev"},
		{"🧭 plan", "", "🧭 plan"},
		{"my tab", "", "my tab"},
		{"", "", ""},
		{"🤖dev", "", "🤖dev"},
		{"🎉 party", "", "🎉 party"},
		{"🤖 ✅ dev", "🤖 ", "✅ dev"},
		{"\U0001F64B ply", "", "\U0001F64B ply"},
	} {
		prefix, bare := Split(c.label)
		if prefix != c.prefix || bare != c.bare {
			t.Errorf("Split(%q) = %q, %q; want %q, %q", c.label, prefix, bare, c.prefix, c.bare)
		}
	}
}

func TestWantReplacesOnlyAKnownPrefix(t *testing.T) {
	for _, c := range []struct{ label, prefix, want string }{
		{"ply-planner", gear + " ", gear + " ply-planner"},
		{gear + " ply-planner", hand + " ", hand + " ply-planner"},
		{handBare + " ply-planner", hand + " ", hand + " ply-planner"},
		{"🤖 renamed by human", "✅ ", "✅ renamed by human"},
		{"✅ dev", "", "dev"},
		{"dev", "", "dev"},
		{"🎉 party", "🤖 ", "🤖 🎉 party"},
		{"🤖 dev", "🤖 ", "🤖 dev"},
	} {
		if got := Want(c.label, c.prefix); got != c.want {
			t.Errorf("Want(%q, %q) = %q, want %q", c.label, c.prefix, got, c.want)
		}
	}
}

func TestLegendListsTheTableByRole(t *testing.T) {
	want := "role planner: no post 🌱, done 🏁, failed " + bangs + ", needs_answer " + hand + ", restart_ready 🚨, " +
		"waiting_background 📡, working " + gear + "; any other role: done ✅, failed ❗, needs_answer 📣, working 🤖"
	if got := Legend(); got != want {
		t.Fatalf("Legend() = %q, want %q", got, want)
	}
}
