package workflownotification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const syntheticSecret = "https://hooks.slack.com/services/TSYNTHETIC/BSYNTHETIC/fixtureOnly"

type fixture struct {
	root    string
	request Request
	route   Route
	input   Input
	deps    Dependencies
	posts   int
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, e := json.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(path, b, 0600); e != nil {
		t.Fatal(e)
	}
}
func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	f := &fixture{root: root}
	work := filepath.Join(root, "worktree")
	if e = os.Mkdir(work, 0700); e != nil {
		t.Fatal(e)
	}
	origin := filepath.Join(root, "ply", "planning")
	if e = os.MkdirAll(origin, 0700); e != nil {
		t.Fatal(e)
	}
	// The agent's local return stays private in its worktree.
	if e = os.WriteFile(filepath.Join(work, "return.json"), []byte(`{"private":"PRIVATE_SOURCE_SENTINEL"}`), 0600); e != nil {
		t.Fatal(e)
	}
	f.request = Request{Kind: "ply.workflow.notification-request", SchemaVersion: documentlessSchema, Route: "fixture", Source: Source{Kind: "external", Activity: "notification/tests", Run: "run-1", Worktree: work},
		Event:        &Event{ID: "event-1", Type: "agent_finished", OccurredAt: "2026-10-04T14:00:00Z", Phase: "after_start"},
		Public:       Public{TaskTitle: "Varsler", Summary: "Ferdig.", NextAction: "No action required.", NextActor: "coordinator", Status: "done"},
		Presentation: &Presentation{Provider: "claude", OriginCWD: origin, ContextRoot: root, Context: "ply/planning", Timezone: "Europe/Oslo", LocalOccurredAt: "2026-10-04T16:00:00+02:00"}}
	f.request.Sender.ActorClaim = "fixture-only"
	f.route = Route{"ply.workflow.notification-route", 1, "fixture", "slack_incoming_webhook", "#fixture", "FIXTURE_WEBHOOK", filepath.Join(root, "state")}
	f.input = Input{Operation: "send", File: filepath.Join(root, "request.json"), Route: filepath.Join(root, "route.json")}
	f.save(t)
	f.deps = Dependencies{Getwd: func() (string, error) { return work, nil }, Now: func() time.Time { return time.Date(2026, 10, 3, 19, 0, 0, 0, time.UTC) }, LookupEnv: func(string) (string, bool) { return syntheticSecret, true }, Transport: func(context.Context, string, []byte) Observation {
		f.posts++
		return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
	}}
	return f
}
func (f *fixture) save(t *testing.T) {
	writeJSON(t, f.input.File, f.request)
	writeJSON(t, f.input.Route, f.route)
}
func (f *fixture) preview(t *testing.T) Preview {
	t.Helper()
	v, e := Execute(f.deps, f.input)
	if e != nil {
		t.Fatalf("preview: %v (%+v)", e, v)
	}
	return v.(Preview)
}
func (f *fixture) apply(t *testing.T, p Preview) (any, error) {
	t.Helper()
	in := f.input
	in.Apply = true
	in.Confirm = *p.Confirmation
	return Execute(f.deps, in)
}
func exitOf(e error) int {
	if e == nil {
		return 0
	}
	var v *Error
	if errors.As(e, &v) {
		return v.Exit
	}
	return 1
}
func stateBytes(t *testing.T, f *fixture) []byte {
	t.Helper()
	b, e := os.ReadFile(filepath.Join(f.route.StateRoot, "state.json"))
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func localReturn(f *fixture) string { return filepath.Join(f.request.Source.Worktree, "return.json") }
func TestAgentEventJourneyPreservesLocalReturn(t *testing.T) {
	f := newFixture(t)
	f.input.Route = "../route.json"
	f.input.File = "../request.json"
	before, e := os.ReadFile(localReturn(f))
	if e != nil {
		t.Fatal(e)
	}
	p := f.preview(t)
	if _, e = os.Stat(f.route.StateRoot); !os.IsNotExist(e) {
		t.Fatal("preview wrote state")
	}
	v, e := f.apply(t, p)
	if e != nil {
		t.Fatal(e)
	}
	r := v.(Result)
	if r.State != "transport_acknowledged" || r.Knowledge != "reported" || r.NextAction != f.request.Public.NextAction || f.posts != 1 {
		t.Fatalf("bad result %+v", r)
	}
	stored := stateBytes(t, f)
	var state struct {
		Records map[string]map[string]json.RawMessage `json:"records"`
	}
	if e = json.Unmarshal(stored, &state); e != nil {
		t.Fatal(e)
	}
	if _, exists := state.Records[p.ID]["request"]; exists {
		t.Fatal("stored a second request representation")
	}
	var requestBytes []byte
	if e = json.Unmarshal(state.Records[p.ID]["request_bytes"], &requestBytes); e != nil || Digest(requestBytes) != r.RequestSHA {
		t.Fatal("stored request bytes changed", e)
	}
	for _, s := range []string{syntheticSecret, "PRIVATE_SOURCE_SENTINEL"} {
		if bytes.Contains(stored, []byte(s)) {
			t.Fatal("private source or credential leaked")
		}
	}
	for _, operation := range []string{"send", "show"} {
		in := f.input
		if operation == "show" {
			in.Operation = "show"
			in.ID = p.ID
		}
		if _, e = Execute(f.deps, in); e != nil {
			t.Fatal(e)
		}
	}
	if !bytes.Equal(stored, stateBytes(t, f)) {
		t.Fatal("read changed state")
	}
	after, _ := os.ReadFile(localReturn(f))
	if !bytes.Equal(before, after) {
		t.Fatal("local return changed")
	}
	v, e = f.apply(t, p)
	if e != nil || v.(Result).State != "transport_acknowledged" || f.posts != 1 {
		t.Fatal("duplicate dispatched")
	}
}

func TestStoredNotificationShowAndListExposeSummary(t *testing.T) {
	f := newFixture(t)
	preview := f.preview(t)
	if _, err := f.apply(t, preview); err != nil {
		t.Fatal(err)
	}
	show, err := Execute(f.deps, Input{Operation: "show", ID: preview.ID, Route: f.input.Route})
	if err != nil || show.(Result).Summary == nil || *show.(Result).Summary != "Ferdig." {
		t.Fatalf("show summary=%v, error=%v", show.(Result).Summary, err)
	}
	listed, err := Execute(f.deps, Input{Operation: "list", Route: f.input.Route})
	if err != nil {
		t.Fatal(err)
	}
	if summary := listed.(ListResult).Items[0].Summary; summary == nil || *summary != "Ferdig." {
		t.Fatalf("list summary=%v", summary)
	}
	listJSON, err := json.Marshal(listed)
	if err != nil || !bytes.Contains(listJSON, []byte(`"summary":"Ferdig."`)) {
		t.Fatalf("list JSON lacks summary: %s (%v)", listJSON, err)
	}
	encoded, err := json.Marshal(show)
	if err != nil || !bytes.Contains(encoded, []byte(`"summary":"Ferdig."`)) {
		t.Fatalf("show JSON lacks summary: %s (%v)", encoded, err)
	}

	completed := "2026-10-04T14:00:01Z"
	legacy := &record{Request: Request{Public: Public{TaskTitle: "Older notification"}}, Attempts: []Attempt{{State: "transport_acknowledged", ReservedAt: "2026-10-04T14:00:00Z", CompletedAt: &completed}}}
	legacyResult := result("legacy-id", legacy, "unknown")
	legacyList, err := listRecords(&database{Records: map[string]*record{"legacy-id": legacy}}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for _, output := range []any{legacyResult, legacyList.(ListResult).Items[0]} {
		encoded, err := json.Marshal(output)
		if err != nil || !bytes.Contains(encoded, []byte(`"summary":null`)) {
			t.Fatalf("missing summary is not null: %s (%v)", encoded, err)
		}
	}
}

func TestStrictInputAndPathBoundaries(t *testing.T) {
	for _, variant := range []string{"duplicate", "nested-unknown", "invalid-utf8", "surrogate", "float", "null-schema", "bool-schema", "oversize", "source-duplicate", "request-symlink", "parent-symlink", "state-symlink", "state-permissions", "missing-worktree", "missing-state-parent", "credential-in-actor", "webhook-in-channel", "mention", "source-worktree-symlink"} {
		t.Run(variant, func(t *testing.T) {
			f := newFixture(t)
			switch variant {
			case "duplicate":
				b, _ := os.ReadFile(f.input.File)
				b = bytes.Replace(b, []byte(`"schema_version":4`), []byte(`"schema_version":4,"schema_version":4`), 1)
				os.WriteFile(f.input.File, b, 0600)
			case "nested-unknown":
				b, _ := os.ReadFile(f.input.File)
				b = bytes.Replace(b, []byte(`"actor_claim":`), []byte(`"unexpected":true,"actor_claim":`), 1)
				os.WriteFile(f.input.File, b, 0600)
			case "invalid-utf8":
				b, _ := os.ReadFile(f.input.File)
				b = append(b, 0xff)
				os.WriteFile(f.input.File, b, 0600)
			case "surrogate":
				b, _ := os.ReadFile(f.input.File)
				b = bytes.Replace(b, []byte(`"Varsler"`), []byte(`"\ud800"`), 1)
				os.WriteFile(f.input.File, b, 0600)
			case "float", "bool-schema", "null-schema":
				b, _ := os.ReadFile(f.input.File)
				value := map[string]string{"float": "4.0", "bool-schema": "true", "null-schema": "null"}[variant]
				b = bytes.Replace(b, []byte(`"schema_version":4`), []byte(`"schema_version":`+value), 1)
				os.WriteFile(f.input.File, b, 0600)
			case "oversize":
				b, _ := os.ReadFile(f.input.File)
				b = append(b, bytes.Repeat([]byte(" "), 64<<10)...)
				os.WriteFile(f.input.File, b, 0600)
			case "source-duplicate":
				b, _ := os.ReadFile(f.input.File)
				b = bytes.Replace(b, []byte(`"run":"run-1"`), []byte(`"run":"run-1","run":"run-1"`), 1)
				os.WriteFile(f.input.File, b, 0600)
			case "request-symlink":
				p := f.input.File
				os.Rename(p, p+"-real")
				os.Symlink(p+"-real", p)
			case "parent-symlink":
				p := filepath.Join(f.root, "alias")
				os.Symlink(f.root, p)
				f.input.File = filepath.Join(p, "request.json")
			case "state-symlink":
				os.Mkdir(filepath.Join(f.root, "actual-state"), 0700)
				os.Symlink(filepath.Join(f.root, "actual-state"), f.route.StateRoot)
			case "state-permissions":
				os.Mkdir(f.route.StateRoot, 0755)
				os.Chmod(f.route.StateRoot, 0755)
			case "missing-worktree":
				os.RemoveAll(f.request.Source.Worktree)
			case "missing-state-parent":
				f.route.StateRoot = filepath.Join(f.root, "absent", "state")
				f.save(t)
			case "credential-in-actor":
				f.request.Sender.ActorClaim = syntheticSecret
				f.save(t)
			case "webhook-in-channel":
				f.route.ChannelLabel = syntheticSecret
				f.save(t)
			case "mention":
				f.request.Public.TaskTitle = "Notify @HeRe"
				f.save(t)
			case "source-worktree-symlink":
				p := filepath.Join(f.root, "alias-worktree")
				os.Symlink(f.request.Source.Worktree, p)
				f.request.Source.Worktree = p
				f.save(t)
			}
			if _, e := Execute(f.deps, f.input); e == nil {
				t.Fatal("invalid input accepted")
			}
			if f.posts != 0 {
				t.Fatal("validation dispatched")
			}
		})
	}
}
func TestCredentialURLBoundary(t *testing.T) {
	for _, s := range []string{"http://hooks.slack.com/services/A/B/C", "https://hooks.slack.com:443/services/A/B/C", "https://user@hooks.slack.com/services/A/B/C", "https://hooks.slack.com/services/A/B/C?x=1", "https://hooks.slack.com/services/A/B/C#x", "https://hooks.slack.com/services/A/B/%43", "https://other.test/services/A/B/C", "https://hooks.slack.com/services/A/B/C?", "https://hooks.slack.com/services/A/B/C#"} {
		if credential(s) {
			t.Errorf("invalid credential accepted")
		}
	}
}
func TestSourceDriftAfterReservationReturnsBoundResult(t *testing.T) {
	f := newFixture(t)
	p := f.preview(t)
	f.apply(t, p)
	f.request.Public.Summary = "Endret."
	f.save(t)
	v, e := f.apply(t, p)
	if exitOf(e) != 4 {
		t.Fatal(e)
	}
	r, ok := v.(Result)
	if !ok || r.State != "transport_acknowledged" || r.Freshness != "changed" || f.posts != 1 {
		t.Fatalf("misreported previous attempt: %+v", v)
	}
}
func TestMissingCorruptStateAndUnknownID(t *testing.T) {
	f := newFixture(t)
	in := f.input
	in.Operation = "show"
	in.ID = "ntf_" + strings.Repeat("0", 64)
	if _, e := Execute(f.deps, in); exitOf(e) != 4 {
		t.Fatal(e)
	}
	p := f.preview(t)
	f.apply(t, p)
	path := filepath.Join(f.route.StateRoot, "state.json")
	os.WriteFile(path, []byte("{broken"), 0600)
	if _, e := f.apply(t, p); exitOf(e) != 1 {
		t.Fatalf("corrupt state: %v", e)
	}
	if f.posts != 1 {
		t.Fatal("corrupt state resent")
	}
}
func TestReservationAndReceiptFilesystemFailure(t *testing.T) {
	for _, point := range []string{"before_reservation", "receipt_commit"} {
		t.Run(point, func(t *testing.T) {
			f := newFixture(t)
			p := f.preview(t)
			f.deps.Fault = func(stage string) error {
				if stage == point {
					return os.Chmod(f.route.StateRoot, 0500)
				}
				return nil
			}
			v, e := f.apply(t, p)
			os.Chmod(f.route.StateRoot, 0700)
			if e == nil {
				t.Fatal("write failure reported success")
			}
			if point == "before_reservation" && f.posts != 0 {
				t.Fatal("failed reservation dispatched")
			}
			if point == "receipt_commit" {
				r := v.(Result)
				if r.Forwarding.State != "unknown" || r.Persistence != "reservation_only" || f.posts != 1 {
					t.Fatalf("wrong uncertain outcome %+v", r)
				}
				in := f.input
				in.Operation = "show"
				in.ID = p.ID
				v, e = Execute(f.deps, in)
				if e != nil || v.(Result).Forwarding.State != "unknown" {
					t.Fatal("restart did not preserve uncertainty")
				}
			}
		})
	}
}
func TestNotificationProcessHelper(t *testing.T) {
	config := os.Getenv("PLY_NOTIFICATION_PROCESS_FIXTURE")
	if config == "" {
		return
	}
	var in Input
	if json.Unmarshal([]byte(config), &in) != nil {
		os.Exit(80)
	}
	d := SystemDependencies()
	d.LookupEnv = func(string) (string, bool) { return syntheticSecret, true }
	d.Now = func() time.Time { return time.Date(2026, 10, 3, 19, 0, 0, 0, time.UTC) }
	d.Transport = func(context.Context, string, []byte) Observation {
		f, e := os.OpenFile(os.Getenv("PLY_NOTIFICATION_POST_LOG"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if e != nil {
			os.Exit(81)
		}
		f.Write([]byte("post\n"))
		f.Sync()
		f.Close()
		return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
	}
	d.Fault = func(point string) error {
		if point == os.Getenv("PLY_NOTIFICATION_CRASH_POINT") {
			os.Exit(83)
		}
		return nil
	}
	_, e := Execute(d, in)
	if e != nil {
		fmt.Fprintln(os.Stderr, e.Error())
	}
	os.Exit(exitOf(e))
}
func process(t *testing.T, f *fixture, p Preview, crash string) *exec.Cmd {
	t.Helper()
	in := f.input
	in.Apply = true
	in.Confirm = *p.Confirmation
	b, _ := json.Marshal(in)
	c := exec.Command(os.Args[0], "-test.run=^TestNotificationProcessHelper$")
	c.Env = append(os.Environ(), "PLY_NOTIFICATION_PROCESS_FIXTURE="+string(b), "PLY_NOTIFICATION_CRASH_POINT="+crash, "PLY_NOTIFICATION_POST_LOG="+filepath.Join(f.root, "posts"))
	return c
}
func TestConcurrentProcessesReserveOneAttempt(t *testing.T) {
	f := newFixture(t)
	p := f.preview(t)
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			output, e := process(t, f, p, "").CombinedOutput()
			if len(output) > 0 {
				t.Log(string(output))
			}
			if e == nil {
				codes <- 0
			} else {
				codes <- e.(*exec.ExitError).ExitCode()
			}
		}()
	}
	wg.Wait()
	close(codes)
	success := false
	for code := range codes {
		if code != 0 && code != 4 {
			t.Fatalf("exit %d", code)
		}
		success = success || code == 0
	}
	if !success {
		t.Fatal("no successful process")
	}
	b, _ := os.ReadFile(filepath.Join(f.root, "posts"))
	if string(b) != "post\n" {
		t.Fatal("concurrent dispatch count", string(b))
	}
}
func TestActualProcessDeathBoundaries(t *testing.T) {
	for _, stage := range []string{"before_reservation", "after_reservation", "after_transport"} {
		t.Run(stage, func(t *testing.T) {
			f := newFixture(t)
			p := f.preview(t)
			e := process(t, f, p, stage).Run()
			if e == nil || e.(*exec.ExitError).ExitCode() != 83 {
				t.Fatal(e)
			}
			in := f.input
			in.Operation = "show"
			in.ID = p.ID
			v, e := Execute(f.deps, in)
			if stage == "before_reservation" {
				if exitOf(e) != 4 {
					t.Fatal(e)
				}
				return
			}
			if e != nil || v.(Result).Forwarding.State != "unknown" {
				t.Fatal("crash appeared retryable", v, e)
			}
			v, e = f.apply(t, p)
			if e != nil || v.(Result).Forwarding.State != "unknown" || f.posts != 0 {
				t.Fatal("crash resend", v, e)
			}
			log, _ := os.ReadFile(filepath.Join(f.root, "posts"))
			want := ""
			if stage == "after_transport" {
				want = "post\n"
			}
			if string(log) != want {
				t.Fatal("wrong crash dispatch count")
			}
		})
	}
}

func TestCorruptPriorStateNeverClaimsNotAttempted(t *testing.T) {
	f := newFixture(t)
	p := f.preview(t)
	f.apply(t, p)
	os.WriteFile(filepath.Join(f.route.StateRoot, "state.json"), []byte("{broken"), 0600)
	value, e := f.apply(t, p)
	if e == nil {
		t.Fatal("corrupt state accepted")
	}
	b, _ := json.Marshal(value)
	var out map[string]any
	json.Unmarshal(b, &out)
	if out["state"] == "not_attempted" || out["kind"] != "ply.workflow.notification" {
		t.Fatal("a prior attempt may exist; false absence claim", string(b))
	}
}
func TestSourceChangeAfterReservationNeverDispatches(t *testing.T) {
	f := newFixture(t)
	p := f.preview(t)
	f.deps.Fault = func(point string) error {
		if point == "after_reservation" {
			f.request.Public.Summary = "Endret før sending."
			f.save(t)
		}
		return nil
	}
	value, e := f.apply(t, p)
	if e == nil || f.posts != 0 {
		t.Fatal("changed source dispatched", value, e)
	}
	if value.(Result).Forwarding.State != "unknown" {
		t.Fatal("reservation must remain uncertain")
	}
}
func TestRecordCorruptionFailsClosed(t *testing.T) {
	f := newFixture(t)
	p := f.preview(t)
	f.apply(t, p)
	path := filepath.Join(f.route.StateRoot, "state.json")
	b := stateBytes(t, f)
	b = bytes.Replace(b, []byte(`"state":"transport_acknowledged"`), []byte(`"state":"rejected"`), 1)
	os.WriteFile(path, b, 0600)
	in := f.input
	in.Operation = "retry"
	in.ID = p.ID
	if _, e := Execute(f.deps, in); e == nil {
		t.Fatal("corrupt acknowledgement became retryable")
	}
}

func TestDeletedStateDoesNotEraseRootBinding(t *testing.T) {
	f := newFixture(t)
	p := f.preview(t)
	f.apply(t, p)
	os.Remove(filepath.Join(f.route.StateRoot, "state.json"))
	if _, e := f.apply(t, p); e == nil || f.posts != 1 {
		t.Fatal("missing state silently allowed resend")
	}
}
func TestStateRootReplacementAfterReservationNeverDispatches(t *testing.T) {
	f := newFixture(t)
	p := f.preview(t)
	f.deps.Fault = func(stage string) error {
		if stage == "after_reservation" {
			if e := os.Rename(f.route.StateRoot, f.route.StateRoot+"-original"); e != nil {
				return e
			}
			return os.Mkdir(f.route.StateRoot, 0700)
		}
		return nil
	}
	value, e := f.apply(t, p)
	if e == nil || f.posts != 0 || value.(Result).Forwarding.State != "unknown" {
		t.Fatal("root swap dispatched")
	}
}
func TestDocumentationFixturePassesRealValidator(t *testing.T) {
	f := newFixture(t)
	base := filepath.Join("..", "..", "test", "fixtures", "notification-docs")
	for _, name := range []string{"route.json", "request.json"} {
		b, e := os.ReadFile(filepath.Join(base, name))
		if e != nil {
			t.Fatal(e)
		}
		b = bytes.ReplaceAll(b, []byte("/private/tmp/ply-notification-example"), []byte(f.root))
		if e = os.WriteFile(filepath.Join(f.root, name), b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	f.input.Route = filepath.Join(f.root, "route.json")
	f.input.File = filepath.Join(f.root, "request.json")
	p := f.preview(t)
	if _, e := f.apply(t, p); e != nil {
		t.Fatal(e)
	}
}

func TestNotificationShowPreservesSessionSender(t *testing.T) {
	for _, sender := range []*Sender{nil, {Name: "planner", Actor: "codex:session"}} {
		f := newFixture(t)
		f.deps.Sender = func() (*Sender, error) { return sender, nil }
		p := f.preview(t)
		if _, err := f.apply(t, p); err != nil {
			t.Fatal(err)
		}
		f.deps.Sender = func() (*Sender, error) { t.Fatal("readback looked up current sender"); return nil, nil }
		out, err := Execute(f.deps, Input{Operation: "show", ID: p.ID, Route: f.input.Route})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(out)
		value, _ := json.Marshal(sender)
		field := append([]byte(`"sender":`), value...)
		if !bytes.Contains(b, field) || !bytes.Contains(stateBytes(t, f), field) {
			t.Fatalf("missing sender %s in record or show", value)
		}
	}
}

func TestNotificationListReadsStoredEventsWithoutCredentials(t *testing.T) {
	f := newFixture(t)
	for i := 1; i <= 2; i++ {
		f.request.Event.ID = fmt.Sprintf("event-%d", i)
		f.request.Public.TaskTitle = fmt.Sprintf("Title %d", i)
		f.deps.Now = func() time.Time { return time.Date(2026, 10, i, 12, 0, 0, 0, time.UTC) }
		f.save(t)
		if _, err := f.apply(t, f.preview(t)); err != nil {
			t.Fatal(err)
		}
	}
	before := stateBytes(t, f)
	f.deps.LookupEnv = func(string) (string, bool) { t.Fatal("list read credentials"); return "", false }
	for _, tc := range []struct {
		since string
		count int
	}{{"", 2}, {"2026-10-01T14:00:00+02:00", 1}, {"2026-10-02T12:00:00Z", 0}} {
		in := Input{Operation: "list", Route: f.input.Route}
		if tc.since != "" {
			in.Since, _ = time.Parse(time.RFC3339, tc.since)
		}
		out, err := Execute(f.deps, in)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(out)
		var list struct {
			Items []struct {
				ID, Time, Status, Title string
				Sender                  *Sender
			}
		}
		if err := json.Unmarshal(b, &list); err != nil || len(list.Items) != tc.count {
			t.Fatalf("%s: %v", b, err)
		}
		if len(list.Items) > 0 {
			first := list.Items[0]
			if first.ID == "" || first.Title != "Title 2" || first.Status != "done" || first.Time != "2026-10-02T12:00:00Z" || first.Sender != nil {
				t.Fatal(first)
			}
		}
	}
	if !bytes.Equal(before, stateBytes(t, f)) || f.posts != 2 {
		t.Fatal("list changed the store or sent a notification")
	}
}

func TestNotificationStoredWithoutConfiguredRoute(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", f.root)
	f.request.Route = "ply-log"
	writeJSON(t, f.input.File, f.request)
	f.input.Route = ""
	f.deps.LookupEnv = func(string) (string, bool) {
		t.Fatal("local storage looked up a credential")
		return "", false
	}
	preview := f.preview(t)
	stateRoot := filepath.Join(f.root, ".local", "state", "ply", "agent-notifications", "ply-log")
	if preview.StateRoot != stateRoot {
		t.Fatalf("state root %q", preview.StateRoot)
	}
	if _, err := os.Stat(filepath.Dir(stateRoot)); !os.IsNotExist(err) {
		t.Fatalf("preview created state directories: %v", err)
	}
	first, err := f.apply(t, preview)
	if err != nil || first.(Result).State != "stored" {
		t.Fatalf("local apply: %+v, %v", first, err)
	}
	want, _ := json.Marshal(first)
	if !bytes.Contains(want, []byte(`"forwarding":{"state":"not_configured","reason":null}`)) {
		t.Fatal(string(want))
	}
	duplicate, err := f.apply(t, preview)
	if err != nil || !reflect.DeepEqual(first, duplicate) {
		t.Fatalf("duplicate: %+v, %v", duplicate, err)
	}
	show, err := Execute(f.deps, Input{Operation: "show", ID: preview.ID})
	if err != nil || !reflect.DeepEqual(first, show) {
		t.Fatalf("show: %+v, %v", show, err)
	}
	list, err := Execute(f.deps, Input{Operation: "list"})
	encoded, _ := json.Marshal(list)
	if err != nil || !bytes.Contains(encoded, []byte(`"state":"stored"`)) || !bytes.Contains(encoded, []byte(`"forwarding_state":"not_configured"`)) || f.posts != 0 {
		t.Fatalf("list: %s, %v, posts=%d", encoded, err, f.posts)
	}
	if _, err := Execute(f.deps, Input{Operation: "retry", ID: preview.ID}); exitOf(err) != 4 {
		t.Fatalf("local retry: %v", err)
	}
	dir := filepath.Join(f.root, ".config", "ply", "notifications", "ply-log")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f.route.Name, f.route.StateRoot = "ply-log", stateRoot
	writeJSON(t, filepath.Join(dir, "route.json"), f.route)
	if _, err := Execute(f.deps, Input{Operation: "list"}); exitOf(err) != 4 || ErrorOutput(err).Reasons[0].Code != "route_changed" {
		t.Fatalf("list after route replacement: %v", err)
	}
}

func TestExplicitMissingNotificationRoute(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", f.root)
	f.input.Route = filepath.Join(f.root, "missing.json")
	if _, err := Execute(f.deps, f.input); exitOf(err) != 2 || f.posts != 0 {
		t.Fatalf("missing explicit route: %v, posts=%d", err, f.posts)
	}
}

func TestRejectedNotificationIsStoredAndCanRetry(t *testing.T) {
	f := newFixture(t)
	f.deps.Transport = func(context.Context, string, []byte) Observation {
		f.posts++
		return Observation{Status: 403, Body: []byte("action_prohibited"), Dispatch: "started"}
	}
	p := f.preview(t)
	out, err := f.apply(t, p)
	encoded, _ := json.Marshal(out)
	if err != nil || out.(Result).State != "stored" || !bytes.Contains(encoded, []byte(`"forwarding":{"state":"rejected","reason":"action_prohibited"}`)) {
		t.Fatalf("rejection: %s, %v", encoded, err)
	}
	show, err := Execute(f.deps, Input{Operation: "show", ID: p.ID, Route: f.input.Route})
	if err != nil || !reflect.DeepEqual(out, show) {
		t.Fatalf("show: %+v, %v", show, err)
	}
	list, err := Execute(f.deps, Input{Operation: "list", Route: f.input.Route})
	encoded, _ = json.Marshal(list)
	if err != nil || !bytes.Contains(encoded, []byte(`"forwarding_state":"rejected"`)) {
		t.Fatalf("list: %s, %v", encoded, err)
	}
	f.input.Operation, f.input.ID = "retry", p.ID
	out, err = f.apply(t, f.preview(t))
	if err != nil || len(out.(Result).Attempts) != 2 || f.posts != 2 {
		t.Fatalf("retry: %+v, %v", out, err)
	}
}

func TestConfiguredRouteRejectsSelectedCredential(t *testing.T) {
	// Isolate the exact-credential check from the independent webhook URL pattern.
	// This test runs serially and restores the package pattern before parallel tests resume.
	original := webhookText
	t.Cleanup(func() { webhookText = original })
	webhookText = regexp.MustCompile("different-synthetic-webhook")

	for _, operation := range []string{"send", "quota alert"} {
		t.Run(operation, func(t *testing.T) {
			f := newFixture(t)
			f.route.ChannelLabel = syntheticSecret
			f.save(t)
			var err error
			if operation == "send" {
				_, err = Execute(f.deps, f.input)
			} else {
				alert := QuotaAlert{ReserveID: "reserve-1", EventID: "reserve-1-6h", Title: "Kvotereserve", Summary: "6h igjen", NextAction: "Bruk kvoten."}
				_, err = SendQuotaAlert(f.deps, f.input.Route, alert)
				bindings, globErr := filepath.Glob(filepath.Join(f.root, "notification-events", "*", "binding.json"))
				if globErr != nil || len(bindings) != 0 {
					t.Error("quota alert bound the rejected route")
				}
			}
			if exitOf(err) != 2 || ErrorOutput(err).Reasons[0].Code != "invalid_input" || f.posts != 0 {
				t.Errorf("expected invalid_input before dispatch, got exit %d and %d posts", exitOf(err), f.posts)
			}
		})
	}
}

// A send compacts records whose last attempt is more than 30 days old to
// their identity and final state, except a reservation without receipt, and
// the state stays readable.
func TestSendCompactsRecordsOlderThan30Days(t *testing.T) {
	f := newFixture(t)
	start := time.Date(2026, 10, 3, 19, 0, 0, 0, time.UTC)
	now := start
	f.deps.Now = func() time.Time { return now }
	send := func(event string, fault string) string {
		t.Helper()
		f.request.Event.ID = event
		f.save(t)
		p := f.preview(t)
		f.deps.Fault = func(point string) error {
			if point == fault {
				return errors.New("fault")
			}
			return nil
		}
		_, e := f.apply(t, p)
		f.deps.Fault = nil
		if fault == "" && e != nil {
			t.Fatal(e)
		}
		return p.ID
	}
	old := send("event-old", "")
	reserved := send("event-reserved", "after_reservation")
	now = start.Add(30*24*time.Hour - time.Second)
	recent := send("event-recent", "")
	now = start.Add(30*24*time.Hour + time.Second)
	current := send("event-current", "")
	dir, e := stateDirectory(f.route.StateRoot, false)
	if e != nil {
		t.Fatal(e)
	}
	defer dir.Close()
	db, e := readDatabase(dir)
	if e != nil {
		t.Fatal(e)
	}
	if db.Records[old] != nil || db.Expired[old] == nil || db.Expired[old].State != "transport_acknowledged" {
		t.Fatal("record older than 30 days kept whole or forgotten")
	}
	if db.Expired[reserved] != nil {
		t.Fatal("reservation without receipt compacted")
	}
	for _, id := range []string{reserved, recent, current} {
		if db.Records[id] == nil {
			t.Fatalf("record %s dropped", id)
		}
	}
}
