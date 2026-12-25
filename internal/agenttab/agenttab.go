// Package agenttab is the status emoji Ply shows before an agent's name in
// Herdr's display agent of its pane: an emoji and one space chosen by the
// agent's role and the state of its status post. The table here is the only
// list of the emojis.
package agenttab

import (
	"sort"
	"strings"
)

// RolePlanner is the role with its own emojis; every other role is a
// developer.
const RolePlanner = "planner"

// emojis is the owner's table (ASSIGNMENT-1193) by planner and state; state
// "" is an agent without a valid status post (none, expired or removed). A
// planner and another role never share an emoji.
var emojis = map[bool]map[string]string{
	true: {
		"working":            "\u2699\uFE0F",
		"waiting_background": "📡",
		"needs_answer":       "\U0001F64B\u200D\u2642\uFE0F",
		"done":               "🏁",
		"":                   "🌱",
		"restart_ready":      "🚨",
		"failed":             "\u203C\uFE0F",
	},
	false: {
		"working":      "🤖",
		"done":         "✅",
		"needs_answer": "📣",
		"failed":       "❗",
	},
}

// Prefix is the emoji and space for role and state, or "" when the owner has
// chosen none.
func Prefix(role, state string) string {
	if emoji, found := emojis[role == RolePlanner][state]; found {
		return emoji + " "
	}
	return ""
}

// Legend is the table as one line of text for help: each role, then each
// state with its emoji, sorted; "no post" is an agent without a valid post.
func Legend() string {
	describe := func(planner bool) string {
		var states []string
		for state := range emojis[planner] {
			states = append(states, state)
		}
		sort.Strings(states)
		var parts []string
		for _, state := range states {
			name := state
			if name == "" {
				name = "no post"
			}
			parts = append(parts, name+" "+emojis[planner][state])
		}
		return strings.Join(parts, ", ")
	}
	return "role planner: " + describe(true) + "; any other role: " + describe(false)
}
