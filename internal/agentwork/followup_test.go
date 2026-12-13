package agentwork

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
)

func fixture(t *testing.T) (*Service, Draft, *atomic.Int32) {
	t.Helper()
	now := time.Date(2026, 10, 23, 13, 0, 0, 0, time.UTC)
	target := Identity{Provider: "codex", Session: "session-fixture", Workspace: "w-fixture", Tab: "tab-fixture", Pane: "pane-fixture", Terminal: "terminal-fixture"}
	calls := &atomic.Int32{}
	rt := &fakeRuntime{agents: []Observation{{Identity: target, Status: "idle", Ready: boolp(true)}}}
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	defineProjects(t, root, "project-fixture")
	s := &Service{Root: root, Now: func() time.Time { return now }, Runtime: rt, Records: noPosts, Native: func() NativeSnapshot {
		return NativeSnapshot{Available: true, VetoCoverageComplete: true, Vetoes: map[string]string{}}
	}, Send: func(Identity, string) error { calls.Add(1); return nil }}
	setTestPlyPATH(t)
	d := Draft{PublicationKey: "review/1", OwnerRef: "owner-fixture", MandateRef: "mandate-fixture", Registrar: Registrar{Kind: HumanRequested, ActorRef: "human-fixture"}, TargetRef: s.refOf(t, target.Pane), WaitKind: "review", WaitRef: "review-fixture", NextCheckAtUTC: now.Add(time.Minute).Format(time.RFC3339)}
	return s, d, calls
}

func setTestPlyPATH(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ply"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
}

// noPosts is an empty agent register.
func noPosts() ([]agentregister.Record, []agentregister.InvalidFile, error) { return nil, nil, nil }

// posts is an agent register holding records.
func posts(records ...agentregister.Record) func() ([]agentregister.Record, []agentregister.InvalidFile, error) {
	return func() ([]agentregister.Record, []agentregister.InvalidFile, error) { return records, nil, nil }
}

// sessionKey is the actor of the agent Herdr shows as i, the key of its native veto.
func (i Identity) sessionKey() string { return i.Provider + ":" + i.Session }

// refIn is the agent_ref the resolution gives the agent Herdr shows in pane.
func refIn(t *testing.T, records []agentregister.Record, agents []Observation, pane string) string {
	t.Helper()
	for _, r := range Recipients(records, agents) {
		for _, o := range r.Shown {
			if o.Pane == pane {
				return r.Ref
			}
		}
	}
	t.Fatalf("no agent_ref for pane %s", pane)
	return ""
}

// refOf is refIn for the register and Herdr of s.
func (s *Service) refOf(t *testing.T, pane string) string {
	t.Helper()
	records, _, e := s.Records()
	if e != nil {
		t.Fatal(e)
	}
	agents, e := s.Runtime.List()
	if e != nil {
		t.Fatal(e)
	}
	return refIn(t, records, agents, pane)
}

type fakeRuntime struct {
	agents []Observation
	err    error
	// got replaces what get shows for a pane.
	got map[string]Observation
}

func (f *fakeRuntime) List() ([]Observation, error) { return f.agents, f.err }
func (f *fakeRuntime) Get(i Identity) (Observation, error) {
	if o, ok := f.got[i.Pane]; ok {
		return o, nil
	}
	for _, a := range f.agents {
		if a.Identity == i {
			return a, nil
		}
	}
	return Observation{}, errors.New("missing")
}
func boolp(b bool) *bool { return &b }
func mutation(f Followup, id string) Mutation {
	return Mutation{RequestID: id, OwnerRef: f.OwnerRef, ExpectedRevision: f.Revision, Generation: f.Generation, TargetRef: f.TargetRef}
}
func TestFollowupCycleNoReplayAndExplicitRecheck(t *testing.T) {
	s, d, calls := fixture(t)
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	again, e := s.Register(s.onlyProject(), d)
	if e != nil || again.ID != f.ID {
		t.Fatal(again, e)
	}
	alias := d
	alias.PublicationKey = "alias"
	again, e = s.Register(s.onlyProject(), alias)
	if e != nil || again.ID != f.ID {
		t.Fatal("alias escaped canonical obligation", e)
	}
	changed := d
	changed.OwnerRef = "other"
	changed.PublicationKey = d.PublicationKey
	if _, e = s.Register(s.onlyProject(), changed); e == nil {
		t.Fatal("key takeover")
	}
	f, e = s.Dispatch(f.ID)
	if e != nil || f.Transport.State != "not_sent" || calls.Load() != 0 {
		t.Fatal(f, e)
	}
	f, e = s.Mutate(f.ID, "request", mutation(f, "explicit"))
	if e != nil {
		t.Fatal(e)
	}
	f, e = s.Dispatch(f.ID)
	if e != nil || f.Transport.State != "sent" || calls.Load() != 1 || f.Recheck != nil {
		t.Fatal(f, e)
	}
	f, e = s.Dispatch(f.ID)
	if e != nil || calls.Load() != 1 {
		t.Fatal("replayed", e)
	}
	m := mutation(f, "waiting")
	m.Outcome = "waiting"
	m.Done = "Checked actual sources"
	m.Next = "Wait for review"
	m.Blocker = "Review is pending"
	m.NextCheckAtUTC = s.Now().Add(time.Minute).Format(time.RFC3339)
	f, e = s.Mutate(f.ID, "recheck", m)
	if e != nil || f.Cycle != 2 || f.Recheck.Provenance != "agent_self_report" {
		t.Fatal(f, e)
	}
	if _, e = s.Mutate(f.ID, "cancel", m); e == nil {
		t.Fatal("request bytes reused for another operation")
	}
}
func TestFollowupConcurrentDispatchAndLostACK(t *testing.T) {
	s, d, calls := fixture(t)
	d.NextCheckAtUTC = s.Now().Format(time.RFC3339)
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	s.Send = func(Identity, string) error { calls.Add(1); return errors.New("lost ACK") }
	var wg sync.WaitGroup
	for n := 0; n < 12; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, e := s.Dispatch(f.ID); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	got, e := s.Show(f.ID)
	if e != nil || got.Transport.State != "unknown" || calls.Load() != 1 {
		t.Fatal(got, e, calls.Load())
	}
	alias := d
	alias.PublicationKey = "new-ui-id"
	got, e = s.Register(s.onlyProject(), alias)
	if e != nil {
		t.Fatal(e)
	}
	got, e = s.Dispatch(got.ID)
	if e != nil || calls.Load() != 1 {
		t.Fatal("unknown replayed", e)
	}
	restart := *s
	got, e = restart.Dispatch(got.ID)
	if e != nil || calls.Load() != 1 {
		t.Fatal("restart replayed", e)
	}
}
func TestFollowupVetoAndTargetRevalidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Service)
	}{
		{"working", func(s *Service) { s.Runtime.(*fakeRuntime).agents[0].Status = "working" }},
		{"not_ready", func(s *Service) { s.Runtime.(*fakeRuntime).agents[0].Ready = boolp(false) }},
		{"launch_pending", func(s *Service) { s.Runtime.(*fakeRuntime).agents[0].LaunchPending = true }},
		{"new_session", func(s *Service) { s.Runtime.(*fakeRuntime).agents[0].Session = "reused-pane" }},
		{"native_unknown", func(s *Service) { s.Native = func() NativeSnapshot { return NativeSnapshot{} } }},
		{"refusal", func(s *Service) {
			n := s.Native()
			n.Vetoes[s.Runtime.(*fakeRuntime).agents[0].sessionKey()] = "refusal"
			s.Native = func() NativeSnapshot { return n }
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, d, c := fixture(t)
			d.NextCheckAtUTC = s.Now().Format(time.RFC3339)
			f, e := s.Register(s.onlyProject(), d)
			if e != nil {
				t.Fatal(e)
			}
			tc.change(s)
			f, e = s.Dispatch(f.ID)
			if e != nil || c.Load() != 0 || f.Transport.State == "sent" {
				t.Fatal(f, e)
			}
		})
	}
}
func TestFollowupCrashClaimSurvivesAndCancelWins(t *testing.T) {
	s, d, c := fixture(t)
	d.NextCheckAtUTC = s.Now().Format(time.RFC3339)
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	s.Fault = func(stage string) error {
		if stage == "after_claim" {
			return errors.New("crash")
		}
		return nil
	}
	if _, e = s.Dispatch(f.ID); e == nil {
		t.Fatal("fault missed")
	}
	s.Fault = nil
	f, e = s.Dispatch(f.ID)
	if e != nil || f.Transport.State != "unknown" || c.Load() != 0 {
		t.Fatal(f, e)
	}
	f, e = s.Mutate(f.ID, "cancel", mutation(f, "cancel"))
	if e != nil {
		t.Fatal(e)
	}
	f, e = s.Dispatch(f.ID)
	if e != nil || f.State != "cancelled" || c.Load() != 0 {
		t.Fatal(f, e)
	}
}

func TestFollowupFaultBoundariesAndRecipientRevision(t *testing.T) {
	for _, stage := range []string{"before_claim", "after_claim", "after_input", "after_ack"} {
		t.Run(stage, func(t *testing.T) {
			s, d, c := fixture(t)
			d.NextCheckAtUTC = s.now()
			f, e := s.Register(s.onlyProject(), d)
			if e != nil {
				t.Fatal(e)
			}
			s.Fault = func(at string) error {
				if at == stage {
					return errors.New("fixture crash")
				}
				return nil
			}
			if _, e = s.Dispatch(f.ID); e == nil {
				t.Fatal("fault missing")
			}
			s.Fault = nil
			f, e = s.Dispatch(f.ID)
			if e != nil {
				t.Fatal(e)
			}
			if stage == "before_claim" {
				if c.Load() != 1 || f.Transport.State != "sent" {
					t.Fatal(f, c.Load())
				}
			} else {
				if f.Transport.State != "unknown" || c.Load() > 1 {
					t.Fatal(f, c.Load())
				}
			}
		})
	}
	s, d, c := fixture(t)
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	m := mutation(f, "cancel")
	m.OwnerRef = "other"
	if _, e = s.Mutate(f.ID, "cancel", m); e == nil {
		t.Fatal("owner bypass")
	}
	m = mutation(f, "cancel")
	f, e = s.Mutate(f.ID, "cancel", m)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = s.Mutate(f.ID, "recheck", m); e == nil {
		t.Fatal("operation takeover")
	}
	if _, e = s.Dispatch(f.ID); e != nil || c.Load() != 0 {
		t.Fatal(e)
	}
}
func TestFollowupLostMutationReplyAndNoTaskStatusCopy(t *testing.T) {
	s, d, _ := fixture(t)
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	m := mutation(f, "make-due")
	f, e = s.Mutate(f.ID, "request", m)
	if e != nil {
		t.Fatal(e)
	}
	same, e := s.RequestStatus(f.ID, m.RequestID)
	if e != nil || same.Revision != f.Revision {
		t.Fatal(same, e)
	}
	replayed, e := s.Mutate(f.ID, "request", m)
	if e != nil || replayed.Revision != f.Revision {
		t.Fatal(replayed, e)
	}
	db, e := s.read()
	if e != nil || db.Records[f.ID].Value.Work != nil {
		t.Fatal("native status copied to followup store")
	}
}
func TestFollowupUnboundSelfRegisteredRuntime(t *testing.T) {
	s, d, c := fixture(t)
	d.NextCheckAtUTC = s.now()
	d.Registrar = Registrar{Kind: AgentSelfRegistered, ActorRef: d.TargetRef}
	s.Native = func() NativeSnapshot {
		return NativeSnapshot{Available: true, VetoCoverageComplete: true, Vetoes: map[string]string{}}
	}
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	if f.Work != nil {
		t.Fatal("invented Task")
	}
	f, e = s.Dispatch(f.ID)
	if e != nil || f.Transport.State != "sent" || c.Load() != 1 {
		t.Fatal("unbound exact runtime cannot receive reminder", f, e)
	}
	for _, veto := range []string{"refusal", "unknown"} {
		t.Run(veto, func(t *testing.T) {
			s, d, c := fixture(t)
			d.NextCheckAtUTC = s.now()
			d.Registrar = Registrar{Kind: AgentSelfRegistered, ActorRef: d.TargetRef}
			identity := s.Runtime.(*fakeRuntime).agents[0].Identity
			n := NativeSnapshot{Available: true, VetoCoverageComplete: true, Vetoes: map[string]string{identity.sessionKey(): veto}}
			if veto == "unknown" {
				n.VetoCoverageComplete = false
			}
			s.Native = func() NativeSnapshot { return n }
			f, e := s.Register(s.onlyProject(), d)
			if e != nil {
				t.Fatal(e)
			}
			f, e = s.Dispatch(f.ID)
			if e != nil || c.Load() != 0 {
				t.Fatal(f, e)
			}
		})
	}
}

// R1 regression: unrelated historical diagnostics do not become this target's
// veto. Actual refusal or unidentifiable relevant coverage must still prevent input.
func TestFollowupTargetSpecificVetoCoverage(t *testing.T) {
	s, d, c := fixture(t)
	d.NextCheckAtUTC = s.now()
	d.Registrar = Registrar{Kind: AgentSelfRegistered, ActorRef: d.TargetRef}
	n := s.native()
	n.Partial = true
	n.VetoCoverageComplete = true
	n.Vetoes = map[string]string{"claude:old-target-b": "native_sources_unknown"}
	s.Native = func() NativeSnapshot { return n }
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	f, e = s.Dispatch(f.ID)
	if e != nil || c.Load() != 1 || f.Transport.State != "sent" {
		t.Fatal("unrelated B diagnostic vetoed A", f, e)
	}
}
func seedHistoricalRetarget(t *testing.T, s *Service, f Followup, next string) (Followup, Mutation) {
	t.Helper()
	m := mutation(f, "historical-retarget")
	m.TargetRef = next
	err := s.locked(func(db *database) error {
		r := db.Records[f.ID]
		f.Generation++
		f.Revision++
		f.TargetRef = next
		f.Work = nil
		r.Value = f
		r.TargetRefs = append(r.TargetRefs, next)
		r.Requests[m.RequestID] = operation{hash(struct {
			Op       string
			Mutation Mutation
		}{"retarget", m}), f}
		db.Records[f.ID] = r
		return s.save(db)
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, m
}

func TestFollowupHistoricalRetarget(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprint(unknown), func(t *testing.T) {
			s, d, calls := fixture(t)
			d.WaitKind, d.WaitRef, d.NextCheckAtUTC = "status", d.TargetRef, s.now()
			if unknown {
				s.Send = func(Identity, string) error { calls.Add(1); return errors.New("lost ACK") }
			}
			f, err := s.Register(s.onlyProject(), d)
			if err != nil {
				t.Fatal(err)
			}
			f, err = s.Dispatch(f.ID)
			if err != nil {
				t.Fatal(err)
			}
			originalTransport := f.Transport
			next := s.Runtime.(*fakeRuntime).agents[0]
			next.Session, next.Pane, next.Terminal = "historical-session", "historical-pane", "historical-terminal"
			s.Runtime.(*fakeRuntime).agents = append(s.Runtime.(*fakeRuntime).agents, next)
			nextRef := s.refOf(t, next.Pane)
			historical, m := seedHistoricalRetarget(t, s, f, nextRef)
			original, err := s.RequestStatus(f.ID, m.RequestID)
			if err != nil || original.Generation != 2 || original.TargetRef != nextRef {
				t.Fatal(original, err)
			}
			beforeDB, err := s.read()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.Mutate(f.ID, "retarget", mutation(historical, "new-while-waiting")); err == nil || err.Error() != "followup_unknown_operation" {
				t.Fatal("new retarget while waiting", err)
			}
			if _, err = s.Dispatch(f.ID); err != nil || calls.Load() != 1 {
				t.Fatal("historical consumed cycle replay", err, calls.Load())
			}
			afterDB, err := s.read()
			if err != nil || !reflect.DeepEqual(beforeDB, afterDB) {
				t.Fatal("historical waiting record changed", err)
			}
			_, err = s.Mutate(f.ID, "cancel", mutation(historical, "later-cancel"))
			if err != nil {
				t.Fatal(err)
			}
			snapshot := func() []byte {
				t.Helper()
				db, err := s.read()
				if err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(filepath.Join(s.dir(), "revisions", fmt.Sprintf("%012d.json", db.Sequence)))
				if err != nil {
					t.Fatal(err)
				}
				entries, err := os.ReadDir(filepath.Join(s.dir(), "revisions"))
				if err != nil || len(entries) != db.Sequence {
					t.Fatal(entries, err)
				}
				return b
			}
			before := snapshot()
			for _, mutation := range []Mutation{m, mutation(historical, "unknown-retarget")} {
				got, err := s.Mutate(f.ID, "retarget", mutation)
				if mutation.RequestID == m.RequestID {
					if err != nil || !reflect.DeepEqual(got, original) {
						t.Fatal("original replay", got, err)
					}
				} else if err == nil || err.Error() != "followup_unknown_operation" {
					t.Fatal("new retarget", err)
				}
			}
			changed := m
			changed.TargetRef = d.TargetRef
			if _, err := s.Mutate(f.ID, "retarget", changed); err == nil || err.Error() != "followup_request_conflict" {
				t.Fatal("request conflict", err)
			}
			got, err := s.RequestStatus(f.ID, m.RequestID)
			if err != nil || !reflect.DeepEqual(got, original) {
				t.Fatal(got, err)
			}
			shown, err := s.Show(f.ID)
			if err != nil || shown.Generation != 2 || shown.TargetRef != nextRef || !reflect.DeepEqual(shown.Transport, originalTransport) {
				t.Fatal(shown, err)
			}
			listed, err := s.List(false)
			if err != nil || len(listed.Items) != 1 || !reflect.DeepEqual(listed.Items[0], shown) {
				t.Fatal(listed, err)
			}
			for _, value := range []Followup{shown, original, listed.Items[0]} {
				if _, ok := value.Capabilities["retarget"]; ok {
					t.Fatal("retarget capability", value)
				}
			}
			if _, err = s.Dispatch(f.ID); err != nil || calls.Load() != 1 {
				t.Fatal("replayed dispatch", err, calls.Load())
			}
			d.PublicationKey, d.TargetRef, d.WaitRef = "alias-new-target", nextRef, nextRef
			if _, err = s.Register(s.onlyProject(), d); err == nil || err.Error() != "followup_status_target_already_registered" {
				t.Fatal("historical lineage", err)
			}
			if !bytes.Equal(before, snapshot()) {
				t.Fatal("historical read or rejected mutation wrote store")
			}
			db, err := s.read()
			if err != nil || len(db.Records[f.ID].TargetRefs) != 2 {
				t.Fatal(db, err)
			}
		})
	}
}

func TestFollowupStatusCancelRegisterNewTarget(t *testing.T) {
	s, d, calls := fixture(t)
	d.WaitKind, d.WaitRef, d.NextCheckAtUTC = "status", d.TargetRef, s.now()
	f, err := s.Register(s.onlyProject(), d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Mutate(f.ID, "cancel", mutation(f, "cancel-old-target")); err != nil {
		t.Fatal(err)
	}
	next := s.Runtime.(*fakeRuntime).agents[0]
	next.Session, next.Pane, next.Terminal = "new-session", "new-pane", "new-terminal"
	s.Runtime.(*fakeRuntime).agents = append(s.Runtime.(*fakeRuntime).agents, next)
	s.Native = func() NativeSnapshot {
		return NativeSnapshot{Available: true, VetoCoverageComplete: true, Vetoes: map[string]string{}}
	}
	s.Send = func(target Identity, _ string) error {
		if target != next.Identity {
			t.Fatal("wrong target", target)
		}
		calls.Add(1)
		return nil
	}
	nextRef := s.refOf(t, next.Pane)
	d.PublicationKey, d.TargetRef, d.WaitRef = "new-status-target", nextRef, nextRef
	replacement, err := s.Register(s.onlyProject(), d)
	if err != nil || replacement.ID == f.ID {
		t.Fatal(replacement, err)
	}
	for _, id := range []string{f.ID, replacement.ID, replacement.ID, f.ID} {
		if _, err = s.Dispatch(id); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	sent, err := s.Show(replacement.ID)
	if err != nil || sent.Transport.State != "sent" || sent.Transport.DispatchSubject.AgentRef != nextRef {
		t.Fatal(sent, err)
	}
}

// r001-f01: a fulfilled status answer closes only that cycle; a later explicit
// owner request can open a new control, with all prior send identity preserved.
func TestFollowupExplicitStatusRequestAfterFulfilled(t *testing.T) {
	s, d, c := fixture(t)
	d.WaitKind = "status"
	d.WaitRef = d.TargetRef
	d.NextCheckAtUTC = s.now()
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	f, e = s.Dispatch(f.ID)
	if e != nil {
		t.Fatal(e)
	}
	firstTransport := f.Transport
	done := mutation(f, "recipient-fulfilled")
	done.Outcome = "fulfilled"
	done.Summary = "Checked the actual sources"
	f, e = s.Mutate(f.ID, "recheck", done)
	if e != nil {
		t.Fatal(e)
	}
	// Register/read/dispatch are not an automatic rearm after fulfillment.
	again, e := s.Register(s.onlyProject(), d)
	if e != nil || again.State != "fulfilled" || again.Cycle != 1 {
		t.Fatal(again, e)
	}
	if _, e = s.Dispatch(f.ID); e != nil || c.Load() != 1 {
		t.Fatal("closed cycle auto-rearmed", e)
	}
	req := mutation(f, "explicit-second-status")
	f, e = s.Mutate(f.ID, "request", req)
	if e != nil {
		t.Fatal("legitimate new status control rejected", e)
	}
	if f.State != "waiting" || f.Cycle != 2 || f.Transport.State != "not_sent" || f.Transport.DispatchSubject != nil || f.Transport.CycleRef == firstTransport.CycleRef {
		t.Fatal(f)
	}
	raw, _ := json.Marshal(f)
	var wire map[string]any
	_ = json.Unmarshal(raw, &wire)
	history, ok := wire["history"].([]any)
	if !ok || len(history) != 1 {
		t.Fatal("previous cycle receipt missing", string(raw))
	}
	prior := history[0].(map[string]any)
	if prior["cycle"] != float64(1) || prior["transport"].(map[string]any)["cycle_ref"] != firstTransport.CycleRef || prior["recheck"].(map[string]any)["outcome"] != "fulfilled" {
		t.Fatal(prior)
	}
	replay, e := s.Mutate(f.ID, "request", req)
	if e != nil || replay.Cycle != 2 || replay.Revision != f.Revision {
		t.Fatal("lost new-cycle reply opened another cycle", replay, e)
	}
	if f.Work != nil {
		t.Fatal("native work joined", f.Work)
	}
	f, e = s.Dispatch(f.ID)
	if e != nil || f.Transport.State != "sent" || c.Load() != 2 {
		t.Fatal(f, e, c.Load())
	}
	if _, e = s.Dispatch(f.ID); e != nil || c.Load() != 2 {
		t.Fatal("consumed second cycle replayed", e, c.Load())
	}
}

// B (owner 12.12.2026, PLAN-387 D16): the owner's explicit request opens a new
// status cycle also after cancellation and after a consumed cycle without an
// answer. Dispatch alone never sends again, and other wait kinds keep the rule.
func TestFollowupExplicitStatusRequestOpensNewCycle(t *testing.T) {
	for _, state := range []string{"sent", "unknown", "cancelled", "cancelled_unsent", "rechecked_then_sent"} {
		for _, kind := range []string{"status", "review"} {
			t.Run(state+"/"+kind, func(t *testing.T) {
				s, d, c := fixture(t)
				if kind == "status" {
					d.WaitKind, d.WaitRef = "status", d.TargetRef
				}
				d.NextCheckAtUTC = s.now()
				if state == "unknown" {
					s.Send = func(Identity, string) error { c.Add(1); return errors.New("lost ACK") }
				}
				f, e := s.Register(s.onlyProject(), d)
				if e != nil {
					t.Fatal(e)
				}
				if state != "cancelled_unsent" {
					if f, e = s.Dispatch(f.ID); e != nil {
						t.Fatal(e)
					}
				}
				if state == "cancelled" || state == "cancelled_unsent" {
					if f, e = s.Mutate(f.ID, "cancel", mutation(f, "cancel")); e != nil {
						t.Fatal(e)
					}
				}
				cycle := 1
				if state == "rechecked_then_sent" {
					m := mutation(f, "recipient-waits")
					m.Outcome, m.Summary, m.NextCheckAtUTC = "waiting", "Waiting for review", s.now()
					if f, e = s.Mutate(f.ID, "recheck", m); e != nil {
						t.Fatal(e)
					}
					if f, e = s.Dispatch(f.ID); e != nil || f.Transport.State != "sent" {
						t.Fatal(f, e)
					}
					cycle = 2
				}
				sends := c.Load()
				if f, e = s.Dispatch(f.ID); e != nil || c.Load() != sends {
					t.Fatal("dispatch sent again by itself", e, c.Load())
				}
				if request := f.Capabilities["request"]; (request.State == "enabled") != (kind == "status") {
					t.Fatalf("request capability = %+v", request)
				}
				got, e := s.Mutate(f.ID, "request", mutation(f, "owner-asks-again"))
				if kind != "status" {
					shown, err := s.Show(f.ID)
					if e == nil || err != nil || shown.Cycle != cycle || len(shown.History) != cycle-1 {
						t.Fatal("other wait kind rearmed", shown, e, err)
					}
					return
				}
				if e != nil || got.State != "waiting" || got.Cycle != cycle+1 || got.Transport.State != "not_sent" || len(got.History) != cycle || got.History[cycle-1].Recheck != nil {
					t.Fatal("owner request opened no new status cycle", got, e)
				}
				if got, e = s.Dispatch(got.ID); e != nil || got.Transport.State == "not_sent" || c.Load() != sends+1 {
					t.Fatal("new cycle not sent", got, e, c.Load())
				}
			})
		}
	}
}

// planner is the register post of the planner of Project p and repo r that
// registered from pane.
func planner(actor, pane string) agentregister.Record {
	return agentregister.Record{Actor: actor, Name: "plan", Role: agentregister.RolePlanner, Project: "p", Repo: "r", Provider: "claude", RegisteredPane: pane, RegisteredAt: "2026-12-13T10:00:00Z"}
}

// idle is an idle Claude agent Herdr shows in pane without interactive_ready,
// as for an agent a human started.
func idle(session, pane string) Observation {
	return Observation{Identity: Identity{Provider: "claude", Session: session, Workspace: "w", Tab: "tab-" + pane, Pane: pane, Terminal: "terminal-" + pane}, Status: "idle"}
}

// statusTo registers a due status follow-up to the agent Herdr shows in pane
// and records where s sends.
func statusTo(t *testing.T, s *Service, pane string) (Followup, *[]Identity) {
	t.Helper()
	var sent []Identity
	s.Send = func(i Identity, _ string) error { sent = append(sent, i); return nil }
	ref := s.refOf(t, pane)
	f, e := s.Register(s.onlyProject(), Draft{PublicationKey: "status/" + pane, OwnerRef: "owner", MandateRef: "mandate", Registrar: Registrar{Kind: HumanRequested, ActorRef: "human"}, TargetRef: ref, WaitKind: "status", WaitRef: ref, NextCheckAtUTC: s.now()})
	if e != nil {
		t.Fatal(e)
	}
	return f, &sent
}

// Herdr is addressed with the session it shows in a stale pane; the native
// veto is that of the resolved row's actor (agentregister.Bind).
func TestFollowupDispatchToStalePaneUsesHerdrSession(t *testing.T) {
	shown := idle("old", "w:p1")
	other := func(change func(*Observation)) Observation {
		o := shown
		change(&o)
		return o
	}
	for _, tc := range []struct {
		name   string
		got    Observation
		vetoes map[string]string
		sends  int
		reason string
	}{
		{"herdr_session", shown, nil, 1, ""},
		{"other_session", idle("other", "w:p1"), nil, 0, "target_identity_unknown_or_changed"},
		{"other_pane", other(func(o *Observation) { o.Pane = "w:p9" }), nil, 0, "target_identity_unknown_or_changed"},
		{"other_provider", other(func(o *Observation) { o.Provider = "codex" }), nil, 0, "target_identity_unknown_or_changed"},
		{"other_tab", other(func(o *Observation) { o.Tab = "tab-moved" }), nil, 1, ""},
		{"veto_of_registered_actor", shown, map[string]string{"claude:new": "native_refusal"}, 0, "native_refusal"},
		{"veto_of_herdr_session", shown, map[string]string{"claude:old": "native_refusal"}, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := fixture(t)
			stale := planner("claude:new", "w:p1")
			stale.HerdrSessionAtRegister = "claude:old"
			rt := &fakeRuntime{agents: []Observation{shown}}
			s.Records, s.Runtime = posts(stale), rt
			vetoes := tc.vetoes
			if vetoes == nil {
				vetoes = map[string]string{}
			}
			s.Native = func() NativeSnapshot {
				return NativeSnapshot{Available: true, VetoCoverageComplete: true, Vetoes: vetoes}
			}
			f, sent := statusTo(t, s, "w:p1")
			rt.got = map[string]Observation{"w:p1": tc.got}
			f, e := s.Dispatch(f.ID)
			if e != nil || len(*sent) != tc.sends || tc.sends == 1 && (*sent)[0] != shown.Identity || tc.reason != "" && f.Transport.Reason != tc.reason {
				t.Fatalf("sent=%v transport=%+v err=%v", *sent, f.Transport, e)
			}
		})
	}
}

// A (owner 12.12.2026, PLAN-387 D16): only interactive_ready false stops a send.
func TestFollowupDispatchAcceptsMissingReadiness(t *testing.T) {
	s, d, c := fixture(t)
	d.NextCheckAtUTC = s.now()
	s.Runtime.(*fakeRuntime).agents[0].Ready = nil
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	if f, e = s.Dispatch(f.ID); e != nil || c.Load() != 1 || f.Transport.State != "sent" {
		t.Fatal("missing interactive_ready stopped the send", f, e)
	}
}

func TestFollowupDispatchNeedsExactlyOneRecipient(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		change       func(*Service, *fakeRuntime)
	}{
		{"two_panes", "agent_binding_ambiguous", func(_ *Service, rt *fakeRuntime) {
			rt.agents = append(rt.agents, idle("s1", "w:p2"))
		}},
		{"two_planners", "agent_target_unavailable", func(s *Service, rt *fakeRuntime) {
			s.Records = posts(planner("claude:s1", "w:p1"), planner("claude:s2", "w:p2"))
			rt.agents = append(rt.agents, idle("s2", "w:p2"))
		}},
		{"unknown_ref", "agent_target_unavailable", func(_ *Service, rt *fakeRuntime) { rt.agents = []Observation{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := fixture(t)
			rt := &fakeRuntime{agents: []Observation{idle("s1", "w:p1")}}
			s.Records, s.Runtime = posts(planner("claude:s1", "w:p1")), rt
			f, sent := statusTo(t, s, "w:p1")
			tc.change(s, rt)
			f, e := s.Dispatch(f.ID)
			if e != nil || len(*sent) != 0 || f.Transport.Reason != tc.reason {
				t.Fatalf("sent=%v transport=%+v err=%v", *sent, f.Transport, e)
			}
			again, e := s.Dispatch(f.ID)
			if e != nil || again.Revision != f.Revision {
				t.Fatal("reason written again", again, e)
			}
			if tc.name == "unknown_ref" {
				d := Draft{PublicationKey: "unknown", OwnerRef: "owner", MandateRef: "other", Registrar: Registrar{Kind: HumanRequested, ActorRef: "human"}, TargetRef: f.TargetRef, WaitKind: "status", WaitRef: f.TargetRef, NextCheckAtUTC: s.now()}
				if _, e := s.Register(s.onlyProject(), d); e == nil || e.Error() != "agent_target_unavailable" {
					t.Fatal("registered to an unknown agent_ref", e)
				}
			}
		})
	}
}

func TestFollowupGoneThenNewSessionSendsToTheNew(t *testing.T) {
	s, _, _ := fixture(t)
	rt := &fakeRuntime{agents: []Observation{idle("s1", "w:p1")}}
	s.Records, s.Runtime = posts(planner("claude:s1", "w:p1")), rt
	f, sent := statusTo(t, s, "w:p1")
	rt.agents = []Observation{}
	f, e := s.Dispatch(f.ID)
	if e != nil || len(*sent) != 0 || f.Transport.State != "not_sent" || f.Transport.Reason != "agent_target_unavailable" {
		t.Fatalf("gone planner: sent=%v transport=%+v err=%v", *sent, f.Transport, e)
	}
	next := planner("claude:s2", "w:p2")
	next.RegisteredAt = "2026-12-13T11:00:00Z"
	s.Records = posts(planner("claude:s1", "w:p1"), next)
	rt.agents = []Observation{idle("s2", "w:p2")}
	if f, e = s.Dispatch(f.ID); e != nil || len(*sent) != 1 || (*sent)[0].Pane != "w:p2" || f.Transport.State != "sent" {
		t.Fatalf("new planner session: sent=%v transport=%+v err=%v", *sent, f.Transport, e)
	}
	m := mutation(f, "new-session-answers")
	m.Outcome, m.Summary = "fulfilled", "Planning the next step"
	if f, e = s.Mutate(f.ID, "recheck", m); e != nil || f.State != "fulfilled" {
		t.Fatal("recheck from the new session refused", f, e)
	}
}

// A register post that cannot be read may be the agent that took the pane, so
// nothing is sent until the register is whole again.
func TestFollowupDispatchWaitsForAWholeRegister(t *testing.T) {
	for _, tc := range []struct {
		name        string
		broken      agentregister.Record
		sendsAfter  int
		reasonAfter string
	}{
		// B took A's pane; Herdr still shows A there.
		{"newer_post_in_the_pane", agentregister.Record{Actor: "claude:b", Name: "dev-b", Role: "developer", Provider: "claude", RegisteredPane: "w:p1", HerdrSessionAtRegister: "claude:a"}, 0, "agent_target_unavailable"},
		{"unrelated_post", agentregister.Record{Actor: "claude:c", Name: "dev-c", Role: "developer", Provider: "claude", RegisteredPane: "w:p9"}, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := fixture(t)
			dir := t.TempDir()
			clock := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
			store := agentregister.Open(dir, func() time.Time { return clock })
			put := func(r agentregister.Record) {
				t.Helper()
				r.Cwd, r.StartedBy = dir, agentregister.StartedByAgent
				if _, e := store.Put(r); e != nil {
					t.Fatal(e)
				}
			}
			put(agentregister.Record{Actor: "claude:a", Name: "dev-a", Role: "developer", Provider: "claude", RegisteredPane: "w:p1"})
			before, e := os.ReadDir(dir)
			if e != nil {
				t.Fatal(e)
			}
			s.Records, s.Runtime = store.List, &fakeRuntime{agents: []Observation{idle("a", "w:p1")}}
			f, sent := statusTo(t, s, "w:p1")
			clock = clock.Add(time.Hour)
			put(tc.broken)
			after, e := os.ReadDir(dir)
			if e != nil || len(after) != len(before)+1 {
				t.Fatal(after, e)
			}
			for _, entry := range after {
				if !slices.ContainsFunc(before, func(b os.DirEntry) bool { return b.Name() == entry.Name() }) {
					if e := os.WriteFile(filepath.Join(dir, entry.Name()), []byte("{"), 0o644); e != nil {
						t.Fatal(e)
					}
				}
			}
			if f, e = s.Dispatch(f.ID); e != nil || len(*sent) != 0 || f.Transport.State != "not_sent" || f.Transport.Reason != "agent_register_incomplete" {
				t.Fatalf("sent with an unreadable post: sent=%v transport=%+v err=%v", *sent, f.Transport, e)
			}
			put(tc.broken)
			if f, e = s.Dispatch(f.ID); e != nil || len(*sent) != tc.sendsAfter || tc.reasonAfter != "" && f.Transport.Reason != tc.reasonAfter {
				t.Fatalf("after the post was fixed: sent=%v transport=%+v err=%v", *sent, f.Transport, e)
			}
		})
	}
}
