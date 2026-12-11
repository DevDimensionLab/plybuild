// Package agenttab is the status prefix Ply sets in front of a Herdr tab
// label: an emoji and one space chosen by the agent's role and the state of
// its status post. The table here is the only list of the emojis; readers get
// the label without prefix from ply agent list (tab_name). A label is display
// only and never identifies an agent.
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

// known are the prefixes Split removes: each emoji of the table, also
// without its U+FE0F, followed by one space.
var known = func() []string {
	seen := map[string]bool{}
	for _, byState := range emojis {
		for _, emoji := range byState {
			seen[emoji+" "] = true
			seen[strings.TrimSuffix(emoji, "\uFE0F")+" "] = true
		}
	}
	var prefixes []string
	for prefix := range seen {
		prefixes = append(prefixes, prefix)
	}
	return prefixes
}()

// Prefix is the emoji and space for role and state, or "" when the owner has
// chosen none.
func Prefix(role, state string) string {
	if emoji, found := emojis[role == RolePlanner][state]; found {
		return emoji + " "
	}
	return ""
}

// Split separates a known prefix from the rest of label; prefix is "" when
// label starts with none. At most one known prefix can match, since each ends
// in a space and none is the start of another.
func Split(label string) (prefix, bare string) {
	for _, candidate := range known {
		if strings.HasPrefix(label, candidate) {
			return candidate, label[len(candidate):]
		}
	}
	return "", label
}

// Want is label with its known prefix replaced by prefix.
func Want(label, prefix string) string {
	_, bare := Split(label)
	return prefix + bare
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
