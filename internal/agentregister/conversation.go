package agentregister

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// RolePlanner is the role whose single live post in a (project, repo) owns
// that repo's planner conversation.
const RolePlanner = "planner"

const conversationDerivation = "ply-conversation-v1"

// conversationID is conv_ and the first 16 bytes of SHA-256, as hex, over the
// derivation prefix and parts joined by NUL.
func conversationID(parts ...string) string {
	digest := sha256.Sum256([]byte(strings.Join(append([]string{conversationDerivation}, parts...), "\x00")))
	return "conv_" + hex.EncodeToString(digest[:16])
}

// plannerConversationID is the conversation of the single live planner post of
// project and repo; it survives a restart with a new actor.
func plannerConversationID(project, repo string) string {
	return conversationID(RolePlanner, project, repo)
}

// actorConversationID is the conversation of every other agent with a session.
func actorConversationID(actor string) string { return conversationID("actor", actor) }

// plannerKey is the (project, repo) of a planner post, or "" when r is no
// planner post or lacks project or repo.
func plannerKey(r Record) string {
	if r.Role != RolePlanner || r.Project == "" || r.Repo == "" {
		return ""
	}
	return r.Project + "\x00" + r.Repo
}
