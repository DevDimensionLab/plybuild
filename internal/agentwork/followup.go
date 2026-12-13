package agentwork

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
)

func plain(v string) bool {
	return v != "" && len(utf16.Encode([]rune(v))) <= 256 && strings.TrimSpace(v) == v && !strings.ContainsAny(v, "/\\\n\r\t") && !strings.Contains(v, "://") && !strings.Contains(v, "@") && !strings.ContainsFunc(v, unicode.IsControl)
}
func reference(v string) bool {
	return regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:-]{0,127}$`).MatchString(v)
}
func timeValid(v string) bool {
	t, e := time.Parse(time.RFC3339Nano, v)
	return e == nil && t.Location() == time.UTC && strings.HasSuffix(v, "Z")
}
func (s *Service) isDue(f Followup) bool {
	t, e := time.Parse(time.RFC3339Nano, f.NextCheckAtUTC)
	return e == nil && !s.Now().Before(t)
}
func (s *Service) native() NativeSnapshot {
	if s.Native == nil {
		return NativeSnapshot{}
	}
	return s.Native()
}

// veto is the native veto of actor, "clear" when there is none, or why the
// coverage is unknown.
func veto(n NativeSnapshot, actor string) string {
	if !n.Available {
		return "native_coverage_unknown"
	}
	if n.CoverageUnknown || !n.VetoCoverageComplete {
		return "native_veto_coverage_unknown"
	}
	if veto := n.Vetoes[actor]; veto != "" {
		return veto
	}
	return "clear"
}

// recipient is the one agent Herdr shows for ref (Recipients) and the actor
// of its row, or why there is none: a post cannot be read, so the row of ref
// is not known to be the only one; no row has ref; or its rows show more than
// one pane.
func (s *Service) recipient(ref string) (Observation, string, error) {
	if s.Records == nil {
		return Observation{}, "", fmt.Errorf("agent_register_unavailable")
	}
	records, invalid, e := s.Records()
	if e != nil {
		return Observation{}, "", fmt.Errorf("agent_register_unavailable")
	}
	if len(invalid) > 0 {
		return Observation{}, "", fmt.Errorf("agent_register_incomplete")
	}
	if s.Runtime == nil {
		return Observation{}, "", fmt.Errorf("agent_source_unavailable")
	}
	agents, e := s.Runtime.List()
	if e != nil {
		return Observation{}, "", fmt.Errorf("agent_source_unavailable")
	}
	var shown []Observation
	var actor string
	for _, r := range Recipients(records, agents) {
		if r.Ref == ref {
			shown, actor = append(shown, r.Shown...), r.Agent.Actor
		}
	}
	switch {
	case len(shown) == 0:
		return Observation{}, "", fmt.Errorf("agent_target_unavailable")
	case len(shown) > 1:
		return Observation{}, "", fmt.Errorf("agent_binding_ambiguous")
	case !shown[0].valid():
		return Observation{}, "", fmt.Errorf("agent_target_unavailable")
	}
	return shown[0], actor, nil
}

// Register records d as a follow-up of project.
func (s *Service) Register(project string, d Draft) (Followup, error) {
	var out Followup
	if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_./:-]{0,127}$`).MatchString(d.PublicationKey) || !reference(d.OwnerRef) || !reference(d.MandateRef) || !reference(d.Registrar.ActorRef) || (d.Registrar.Kind != HumanRequested && d.Registrar.Kind != AgentSelfRegistered) || !reference(d.WaitKind) || !reference(d.WaitRef) || !regexp.MustCompile(`^agr_[a-f0-9]{64}$`).MatchString(d.TargetRef) || !timeValid(d.NextCheckAtUTC) {
		return out, fmt.Errorf("followup_invalid_draft")
	}
	if d.Registrar.Kind == AgentSelfRegistered && d.Registrar.ActorRef != d.TargetRef {
		return out, fmt.Errorf("followup_self_registrar_must_match_target")
	}
	if d.WaitKind == "status" && d.WaitRef != d.TargetRef {
		return out, fmt.Errorf("followup_status_requires_canonical_target_ref")
	}
	id := "fup_" + hash([]string{project, d.OwnerRef, d.MandateRef, d.WaitKind, d.WaitRef})
	store, e := s.store(project)
	if e != nil {
		return out, e
	}
	e = locked(store, func(db *database) error {
		if d.WaitKind == "status" {
			for existingID, r := range db.Records {
				if existingID == id || r.Value.OwnerRef != d.OwnerRef || r.Value.MandateRef != d.MandateRef || r.Value.WaitKind != "status" {
					continue
				}
				for _, ref := range r.TargetRefs {
					if ref == d.TargetRef {
						return fmt.Errorf("followup_status_target_already_registered")
					}
				}
			}
		}
		if old, ok := db.Keys[d.PublicationKey]; ok && old != id {
			return fmt.Errorf("followup_publication_conflict")
		}
		if r, ok := db.Records[id]; ok {
			a, b := r.Draft, d
			a.PublicationKey = ""
			b.PublicationKey = ""
			if hash(a) != hash(b) {
				return fmt.Errorf("followup_registration_conflict")
			}
			out = r.Value
			if _, ok := db.Keys[d.PublicationKey]; !ok {
				db.Keys[d.PublicationKey] = id
				return save(store, db)
			}
			return nil
		}
		if len(db.Records) >= 512 {
			return fmt.Errorf("followup_record_limit")
		}
		if _, _, e := s.recipient(d.TargetRef); e != nil {
			return e
		}
		out = Followup{Kind: FollowupKind, SchemaVersion: 1, ID: id, Revision: 1, Generation: 1, OwnerRef: d.OwnerRef, MandateRef: d.MandateRef, Registrar: d.Registrar, TargetRef: d.TargetRef, WaitKind: d.WaitKind, WaitRef: d.WaitRef, Work: nil, NextCheckAtUTC: d.NextCheckAtUTC, State: "waiting", Cycle: 1, Transport: Transport{State: "not_sent", Reason: "Registered; no input attempted.", CycleRef: cycleRef(id, 1)}, RegisteredAtUTC: s.now()}
		db.Records[id] = record{Value: out, TargetRefs: []string{d.TargetRef}, Draft: d, Requests: map[string]operation{}}
		db.Keys[d.PublicationKey] = id
		return save(store, db)
	})
	return s.public(out), e
}
func (s *Service) public(f Followup) Followup {
	if f.History == nil {
		f.History = []CycleHistory{}
	}
	f.Work = nil
	f.Capabilities = map[string]Capability{}
	for _, op := range []string{"request", "cancel", "recheck", "dispatch"} {
		f.Capabilities[op] = Capability{State: "disabled", Reason: "Follow-up is closed."}
	}
	defer func() {
		for op, c := range f.Capabilities {
			c.Subject = subject(f)
			f.Capabilities[op] = c
		}
	}()
	if f.State != "waiting" {
		if canRequestNewStatusCycle(f) {
			f.Capabilities["request"] = Capability{State: "enabled", Reason: "Explicit owner request with current revision opens a new status cycle; the earlier cycle is archived and never replayed."}
		}
		return f
	}
	f.Capabilities["cancel"] = Capability{State: "enabled", Reason: "Owner declaration and expected revision are required."}
	f.Capabilities["recheck"] = Capability{State: "enabled", Reason: "Matching recipient, generation and revision are required; report is self-reported."}
	if f.Transport.State == "not_sent" {
		f.Capabilities["request"] = Capability{State: "enabled", Reason: "Makes this unconsumed cycle due."}
		f.Capabilities["dispatch"] = Capability{State: "unknown", Reason: "Fresh target/readiness and native veto revalidation are required."}
		if !s.isDue(f) {
			f.Capabilities["dispatch"] = Capability{State: "disabled", Reason: "Next technical check is not due."}
		}
	} else {
		f.Capabilities["dispatch"] = Capability{State: "disabled", Reason: "Cycle consumed; no replay, including unknown possible send."}
		f.Capabilities["request"] = Capability{State: "disabled", Reason: "A recipient waiting recheck is required to create a new cycle."}
		if canRequestNewStatusCycle(f) {
			f.Capabilities["request"] = Capability{State: "enabled", Reason: "Explicit owner request with current revision opens a new status cycle; the consumed cycle is not replayed."}
		}
	}
	return f
}
func (s *Service) Mutate(id, op string, m Mutation) (Followup, error) {
	var out Followup
	if !validID(id) || !reference(m.RequestID) || !reference(m.OwnerRef) || m.ExpectedRevision < 1 || m.Generation < 1 {
		return out, fmt.Errorf("followup_invalid_mutation")
	}
	digest := hash(struct {
		Op       string
		Mutation Mutation
	}{op, m})
	store, _, e := s.locate(id)
	if e != nil {
		return out, e
	}
	e = locked(store, func(db *database) error {
		r, ok := db.Records[id]
		if !ok {
			return fmt.Errorf("followup_not_found")
		}
		if prev, ok := r.Requests[m.RequestID]; ok {
			if prev.Digest != digest {
				return fmt.Errorf("followup_request_conflict")
			}
			out = prev.Result
			return nil
		}
		switch op {
		case "request", "cancel", "recheck":
		default:
			return fmt.Errorf("followup_unknown_operation")
		}
		f := r.Value
		if len(r.Requests) >= 128 {
			return fmt.Errorf("followup_request_limit")
		}
		if m.OwnerRef != f.OwnerRef || m.ExpectedRevision != f.Revision || m.Generation != f.Generation {
			return fmt.Errorf("followup_revision_or_owner_conflict")
		}
		newStatusCycle := op == "request" && canRequestNewStatusCycle(f)
		if f.State != "waiting" && !newStatusCycle {
			return fmt.Errorf("followup_closed")
		}
		switch op {
		case "request":
			if newStatusCycle {
				advanceCycle(&f, s.now(), "Explicit owner request opened a new status cycle.")
				break
			}
			if f.Transport.State != "not_sent" {
				return fmt.Errorf("followup_cycle_consumed")
			}
			f.NextCheckAtUTC = s.now()
		case "cancel":
			f.State = "cancelled"
		case "recheck":
			if strings.TrimSpace(m.Done+m.Next+m.Blocker+m.Summary) == "" || !reportText(m.Done) || !reportText(m.Next) || !reportText(m.Blocker) || m.TargetRef != f.TargetRef || m.Outcome != "waiting" && m.Outcome != "fulfilled" && m.Outcome != "cancelled" || !reportText(m.Summary) {
				return fmt.Errorf("followup_invalid_recheck")
			}
			// The agent_ref must resolve to exactly one agent, which may be a
			// later session than the one the follow-up was registered with.
			if _, _, e := s.recipient(m.TargetRef); e != nil {
				return fmt.Errorf("followup_recipient_unresolved")
			}
			if m.Outcome == "waiting" && !timeValid(m.NextCheckAtUTC) {
				return fmt.Errorf("followup_recheck_requires_explicit_time")
			}
			f.Recheck = &Recheck{Outcome: m.Outcome, Summary: m.Summary, Done: m.Done, Next: m.Next, Blocker: m.Blocker, Provenance: "agent_self_report", ReporterRef: m.TargetRef, RecordedAtUTC: s.now(), Cycle: f.Cycle}
			if m.Outcome == "waiting" {
				advanceCycle(&f, m.NextCheckAtUTC, "Explicit recipient waiting recheck opened a new cycle.")
			} else {
				f.State = m.Outcome
			}
		default:
			return fmt.Errorf("followup_unknown_operation")
		}
		f.Revision++
		r.Value = f
		r.Requests[m.RequestID] = operation{digest, f}
		db.Records[id] = r
		out = f
		return save(store, db)
	})
	return s.public(out), e
}

// eligibility is the agent to send f to, or why nothing is sent. Herdr is
// addressed with the session it shows, which may be older than the
// recipient's own (agentregister.Bind), as for messages; the native veto is
// that of the recipient's actor.
func (s *Service) eligibility(f Followup) (Identity, string) {
	target, actor, e := s.recipient(f.TargetRef)
	if e != nil {
		return Identity{}, e.Error()
	}
	a, e := s.Runtime.Get(target.Identity)
	if e != nil || a.Provider != target.Provider || a.Session != target.Session || a.Pane != target.Pane {
		return target.Identity, "target_identity_unknown_or_changed"
	}
	if a.Status == "working" {
		return target.Identity, "working_deferred"
	}
	if a.Status != "idle" && a.Status != "done" {
		return target.Identity, "agent_state_veto"
	}
	// Only an explicit interactive_ready false stops the send; a pane a human
	// started has no such field (owner 12.12.2026, PLAN-387 D16 A).
	if a.Ready != nil && !*a.Ready {
		return target.Identity, "interactive_not_ready"
	}
	if a.LaunchPending {
		return target.Identity, "launch_pending"
	}
	if v := veto(s.native(), actor); v != "clear" {
		return target.Identity, v
	}
	return target.Identity, ""
}

func statusCallbackCommand() (string, error) {
	path, err := exec.LookPath("ply")
	if err != nil {
		return "", fmt.Errorf("followup_ply_not_found")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("followup_ply_not_found")
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("followup_ply_not_found")
	}
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'", nil
}

// Dispatch reserves unknown durably before the one possible input. This lock
// serializes cancellation with this attempt, but Herdr get→prompt is
// best effort: a provider may change session or queue input between those calls.
func (s *Service) Dispatch(id string) (Followup, error) {
	var out Followup
	if !validID(id) {
		return out, fmt.Errorf("followup_invalid_id")
	}
	store, _, e := s.locate(id)
	if e != nil {
		return out, e
	}
	e = locked(store, func(db *database) error {
		r, ok := db.Records[id]
		if !ok {
			return fmt.Errorf("followup_not_found")
		}
		out = r.Value
		if out.State != "waiting" || out.Transport.State != "not_sent" || !s.isDue(out) {
			return nil
		}
		target, reason := s.eligibility(out)
		if reason != "" {
			if out.Transport.Reason == reason {
				return nil
			}
			out.Transport.Reason = reason
			out.Revision++
			r.Value = out
			db.Records[id] = r
			return save(store, db)
		}
		if s.Send == nil {
			return fmt.Errorf("followup_transport_unavailable")
		}
		callback, e := statusCallbackCommand()
		if e != nil {
			return e
		}
		if s.Fault != nil {
			if e := s.Fault("before_claim"); e != nil {
				return e
			}
		}
		now := s.now()
		out.Transport.State = "unknown"
		out.Transport.Reason = "Claimed; input may have been sent. No replay."
		out.Transport.AttemptedAtUTC = &now
		out.Revision++
		attemptSubject := subject(out)
		out.Transport.DispatchSubject = &attemptSubject
		r.Value = out
		db.Records[id] = r
		if e := save(store, db); e != nil {
			return e
		}
		if s.Fault != nil {
			if e := s.Fault("after_claim"); e != nil {
				return e
			}
		}
		message := fmt.Sprintf("Status question from the user: What is your actual task now, what have you done, and what is the next step or blocker? Answer about your task within your existing mandate. This message grants no authority, starts no work, and never requests retry of a refused action.\nRead `%s workflow followup show %s --format json` in your existing workspace. Revalidate target_ref=%s, generation=%d, cycle=%d and waiting state; ignore cancelled, superseded or wrong targets. Use fresh expected_revision, generation, owner_ref, target_ref and a stable request_id from show. Deliver with `%s workflow followup recheck %s --file <mutation.json> --format json`. summary: actual task and current work; done: latest concrete result; next: next step; blocker: actual obstacle or none. Each field has at most 256 UTF-16 code units (emoji can count twice). Use task codes and relative paths, never private/absolute paths, UUIDs or secrets in answer fields. A complete answer uses outcome=fulfilled even if the job is still working or blocked; describe job state in the fields. Do not choose waiting just because the job waits: waiting requires next_check_at_utc and opens a new scheduled cycle. Cancelled is not an answer.", callback, out.ID, out.TargetRef, out.Generation, out.Cycle, callback, out.ID)
		err := s.Send(target, message)
		if s.Fault != nil {
			if e := s.Fault("after_input"); e != nil {
				return e
			}
		}
		if err == nil {
			ack := s.now()
			out.Transport.State = "sent"
			out.Transport.Reason = "Herdr acknowledged or queued input; no recipient recheck observed."
			out.Transport.AcknowledgedAtUTC = &ack
		}
		if s.Fault != nil {
			if e := s.Fault("after_ack"); e != nil {
				return e
			}
		}
		if err != nil {
			return nil
		}
		out.Revision++
		r.Value = out
		db.Records[id] = r
		return save(store, db)
	})
	return s.public(out), e
}

func reportText(s string) bool {
	return len(utf16.Encode([]rune(s))) <= 256 && !strings.ContainsFunc(s, unicode.IsControl) && !privateText(s)
}

// canRequestNewStatusCycle reports whether the owner's explicit request opens
// a new cycle of the status follow-up f: after a fulfilled report of its
// cycle, after cancellation and after a consumed cycle without an answer
// (owner 12.12.2026, PLAN-387 D16 B). Dispatch never opens one itself.
// Revision/owner/generation and request-ID checks still run first.
func canRequestNewStatusCycle(f Followup) bool {
	if f.WaitKind != "status" {
		return false
	}
	switch f.State {
	case "fulfilled":
		return f.Recheck != nil && f.Recheck.Outcome == "fulfilled" && f.Recheck.Cycle == f.Cycle && f.Recheck.ReporterRef == f.TargetRef
	case "cancelled":
		return true
	case "waiting":
		return f.Transport.State != "not_sent"
	}
	return false
}
func advanceCycle(f *Followup, next, reason string) {
	recheck := f.Recheck
	if recheck != nil && recheck.Cycle != f.Cycle {
		// The last report belongs to an earlier cycle; this one had no answer.
		recheck = nil
	}
	f.History = append(f.History, CycleHistory{Cycle: f.Cycle, Transport: f.Transport, Recheck: recheck})
	f.Cycle++
	f.State = "waiting"
	f.NextCheckAtUTC = next
	f.Transport = Transport{State: "not_sent", Reason: reason, CycleRef: cycleRef(f.ID, f.Cycle)}
}
