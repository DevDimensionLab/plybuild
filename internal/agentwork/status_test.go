package agentwork

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
)

func TestRecipientRegistrationProtectsPrivateIdentity(t *testing.T) {
	agents := []Observation{{Identity: Identity{
		Provider: "codex", Session: "session-fixture", Workspace: "w", Tab: "t", Pane: "p", Terminal: "terminal-fixture",
	}}}
	got := Recipients(nil, agents)
	if len(got) != 1 {
		t.Fatalf("recipients = %+v", got)
	}
	registration := got[0].Registration()
	register := registration.Capabilities["register"]
	if registration.AgentRef != got[0].Ref || register.State != "unknown" || register.Subject != (Subject{AgentRef: got[0].Ref}) {
		t.Errorf("registration = %+v", registration)
	}
	b, err := json.Marshal(registration)
	if err != nil || strings.Contains(string(b), "session-fixture") || strings.Contains(string(b), "terminal-fixture") {
		t.Fatal("private identity leaked", err)
	}
}

func TestRecipientsKeepThePlannerRefAcrossSessions(t *testing.T) {
	before := refIn(t, []agentregister.Record{planner("claude:s1", "w:p1")}, []Observation{idle("s1", "w:p1")}, "w:p1")
	next := planner("claude:s2", "w:p2")
	next.RegisteredAt = "2026-12-13T11:00:00Z"
	after := refIn(t, []agentregister.Record{planner("claude:s1", "w:p1"), next}, []Observation{idle("s2", "w:p2")}, "w:p2")
	if before != after || len(before) != 68 || !strings.HasPrefix(before, "agr_") {
		t.Fatalf("planner ref %s became %s after a new session in a new pane", before, after)
	}
}

func TestRecipientsGiveADelegateANewRefPerSession(t *testing.T) {
	delegate := func(actor string) agentregister.Record {
		return agentregister.Record{Actor: actor, Name: "dev", Role: "developer", Project: "p", Repo: "r", Provider: "claude", RegisteredPane: "w:p1"}
	}
	before := refIn(t, []agentregister.Record{delegate("claude:s1")}, []Observation{idle("s1", "w:p1")}, "w:p1")
	after := refIn(t, []agentregister.Record{delegate("claude:s1"), delegate("claude:s2")}, []Observation{idle("s2", "w:p1")}, "w:p1")
	if before == after {
		t.Fatalf("delegate kept ref %s after a new session", before)
	}
}
