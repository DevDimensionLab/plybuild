package agentwork

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
)

// Registration projects the register capability of one agent_ref.
type Registration struct {
	AgentRef     string                `json:"agent_ref"`
	Capabilities map[string]Capability `json:"capabilities"`
}

// agentRefDerivation is the fixed prefix of every agent_ref digest.
const agentRefDerivation = "ply-agent-ref-v1"

// AgentRef is the public agent_ref of a conversation as agentregister.Merge
// gives it: agr_ and SHA-256, as hex, over a fixed prefix, NUL and the
// conversation ID. A planner keeps it over a restart; other agents get a new
// one per session.
func AgentRef(conversationID string) string {
	digest := sha256.Sum256([]byte(agentRefDerivation + "\x00" + conversationID))
	return "agr_" + hex.EncodeToString(digest[:])
}

// Recipient is one agent row with a conversation and a pane: the row as
// agentregister.Merge gives it, its agent_ref and every agent Herdr shows for
// it, lowest pane first. For a row with herdr_session_stale that is the pane
// where Herdr shows an older session (agentregister.Bind).
type Recipient struct {
	Agent agentregister.Agent
	Ref   string
	Shown []Observation
}

// Registration is the register capability of r: unknown, since the
// registration itself decides.
func (r Recipient) Registration() *Registration {
	return &Registration{AgentRef: r.Ref, Capabilities: map[string]Capability{"register": {
		State:   "unknown",
		Reason:  "Caller must supply authorized owner_ref, mandate_ref and explicit registrar provenance; target_ref is agent_ref.",
		Subject: Subject{AgentRef: r.Ref},
	}}}
}

// Recipients is the one resolution from the register posts and one Herdr
// reading to agent_ref and pane, used by ply agent list and the follow-ups.
// A row without a conversation or without a pane has no recipient.
func Recipients(records []agentregister.Record, agents []Observation) []Recipient {
	live := make([]agentregister.LiveAgent, len(agents))
	for i, a := range agents {
		live[i] = agentregister.LiveAgent{Provider: a.Provider, Session: a.Session, State: a.Status, Pane: a.Pane, Tab: a.Tab, ForegroundCwd: a.ForegroundCwd}
	}
	bound := agentregister.Bind(records, live)
	recipients := []Recipient{}
	for _, agent := range agentregister.Merge(records, agentregister.Herdr{Agents: live}, nil, nil) {
		if agent.ConversationID == "" || agent.Observed.Pane == "" {
			continue
		}
		binding, registered := bound[agent.Actor]
		indexes := binding.Indexes
		if !registered {
			// An agent without a post is shown in every pane with its session.
			for i, a := range live {
				if a.Provider+":"+a.Session == agent.Actor {
					indexes = append(indexes, i)
				}
			}
			sort.SliceStable(indexes, func(i, j int) bool { return live[indexes[i]].Pane < live[indexes[j]].Pane })
		}
		recipient := Recipient{Agent: agent, Ref: AgentRef(agent.ConversationID)}
		for _, i := range indexes {
			recipient.Shown = append(recipient.Shown, agents[i])
		}
		recipients = append(recipients, recipient)
	}
	return recipients
}
