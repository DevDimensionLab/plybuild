package agentwork

// Registration projects the register capability from a single Herdr observation.
type Registration struct {
	AgentRef     string                `json:"agent_ref"`
	Capabilities map[string]Capability `json:"capabilities"`
}

// ProjectRegistrations projects the eligible rows of one Herdr reading.
// A nil entry means the observation at that index has no public agent_ref.
// partial reports incomplete identities, rejected references, duplicates or truncation.
func ProjectRegistrations(agents []Observation) (registrations []*Registration, partial bool) {
	const limit = 4096
	registrations = make([]*Registration, min(len(agents), limit))
	partial = len(agents) > limit
	seen := make(map[string]bool, len(registrations))
	for i, a := range agents[:len(registrations)] {
		if a.Provider != "codex" && a.Provider != "claude" {
			continue
		}
		if !reference(a.Pane) || !reference(a.Tab) || !reference(a.Workspace) {
			partial = true
			continue
		}
		ref := a.Ref()
		if seen[ref] {
			partial = true
			continue
		}
		seen[ref] = true
		valid := a.valid()
		partial = partial || !valid
		registrations[i] = projectRegistration(ref, valid)
	}
	return registrations, partial
}

func projectRegistration(ref string, valid bool) *Registration {
	register := Capability{
		State:   "unknown",
		Reason:  "Caller must supply authorized owner_ref, mandate_ref and explicit registrar provenance; target_ref is agent_ref.",
		Subject: Subject{AgentRef: ref},
	}
	if !valid {
		register.State = "disabled"
		register.Reason = "Complete stable execution identity is unavailable."
	}
	return &Registration{AgentRef: ref, Capabilities: map[string]Capability{"register": register}}
}
