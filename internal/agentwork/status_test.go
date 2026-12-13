package agentwork

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProjectRegistrationsProtectsPrivateIdentity(t *testing.T) {
	complete := Observation{Identity: Identity{
		Provider: "codex", Session: "session-fixture", Workspace: "w", Tab: "t", Pane: "p", Terminal: "terminal-fixture",
	}}
	incomplete := complete
	incomplete.Session = ""
	incomplete.Pane = "q"
	invalid := complete
	invalid.Workspace = "invalid workspace"
	got, partial := ProjectRegistrations([]Observation{complete, incomplete, complete, invalid})
	if !partial || len(got) != 4 || got[0] == nil || got[1] == nil || got[2] != nil || got[3] != nil {
		t.Fatalf("unexpected registrations: %v (partial=%t)", got, partial)
	}
	for i, want := range []struct {
		ref   string
		state string
	}{{complete.Ref(), "unknown"}, {incomplete.Ref(), "disabled"}} {
		registration := got[i].Capabilities["register"]
		if got[i].AgentRef != want.ref || registration.Subject != (Subject{AgentRef: want.ref}) || registration.State != want.state {
			t.Errorf("registration %d: %+v", i, got[i])
		}
	}
	b, err := json.Marshal(got)
	if err != nil || strings.Contains(string(b), "session-fixture") || strings.Contains(string(b), "terminal-fixture") {
		t.Fatal("private identity leaked", err)
	}
}

func TestProjectRegistrationsReportsTruncation(t *testing.T) {
	one := Observation{Identity: Identity{
		Provider: "codex", Session: "session", Workspace: "w", Tab: "t", Pane: "p", Terminal: "terminal",
	}}
	agents := make([]Observation, 4097)
	agents[0] = one
	got, partial := ProjectRegistrations(agents)
	if !partial || len(got) != 4096 || got[0] == nil || got[0].AgentRef != one.Ref() {
		t.Fatalf("unexpected truncated projection: length=%d partial=%t", len(got), partial)
	}
}
