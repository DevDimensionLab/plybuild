package agentmessage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
)

const (
	codexCtx90Left = codexEmpty + "\r\n\r\n  Context 90% left · GPT · ~/work"
	codexCtx95Left = "› Ask Codex to do anything\n\n  Context 95% left · GPT · ~/work\n"
)

func intp(n int) *int { return &n }

// compactFixture is ply-planner as the Claude session s1 in pane w1:p1, idle
// with an empty field at 10% context; after /compact Herdr shows it working
// and then done at 0%.
func compactFixture(t *testing.T) (Compaction, *fakeHerdr) {
	t.Helper()
	root := t.TempDir()
	herdr := &fakeHerdr{agents: []agentwork.Observation{live("claude", "s1", "w1:p1", "idle")}, screen: claudeEmpty, after: claudeEmpty, states: []string{"working", "working", "done"}}
	clock := now
	c := Compaction{Dir: filepath.Join(root, "agent-compact"), Register: agentregister.Open(filepath.Join(root, "agents"), func() time.Time { return clock }), RequestedBy: "plyloop-plan", Delivery: Delivery{
		Dir: filepath.Join(root, "assignments"), Project: "ply", Records: []agentregister.Record{post("claude", "s1", recipientName), post("claude", "s9", "other")},
		Herdr: herdr, Now: func() time.Time { return clock }, Sleep: func(d time.Duration) { clock = clock.Add(d) },
	}}
	setCompactContext(t, c, "s1", intp(10))
	herdr.compactDone = func() { setCompactContext(t, c, "s1", intp(0)) }
	return c, herdr
}

func setCompactContext(t *testing.T, c Compaction, session string, percent *int) {
	t.Helper()
	if err := c.Register.RecordClaudeContext(session, percent, c.Delivery.Now()); err != nil {
		t.Fatal(err)
	}
}

func compact(t *testing.T, c Compaction) CompactAttempt {
	t.Helper()
	got, err := c.Compact(recipientName)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func requireCompactLog(t *testing.T, c Compaction, want ...CompactAttempt) {
	t.Helper()
	got, invalid, err := CompactLog(c.Dir, recipientName)
	if want == nil {
		want = []CompactAttempt{}
	}
	if err != nil || len(invalid) != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("log %+v, %v, %v\nwant %+v", got, invalid, err, want)
	}
}

func TestCompactAnIdleClaudeLogsLowerContext(t *testing.T) {
	c, herdr := compactFixture(t)
	got := compact(t, c)
	want := CompactAttempt{At: "2026-12-07T19:30:00Z", FinishedAt: "2026-12-07T19:30:04Z", RequestedBy: "plyloop-plan", Name: recipientName, Provider: "claude", Session: "s1", Pane: "w1:p1", State: "idle",
		ContextBefore: intp(10), ContextAfter: intp(0), Outcome: OutcomeCompacted}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
	if want := []string{"wait w1:p1 /compact"}; !reflect.DeepEqual(herdr.sent, want) {
		t.Fatalf("sent %q", herdr.sent)
	}
	requireCompactLog(t, c, want)
}

func TestCompactADoneCodexReadsContextLeft(t *testing.T) {
	c, herdr := compactFixture(t)
	herdr.agents = []agentwork.Observation{live("codex", "t1", "w2:p4", "done")}
	herdr.screen, herdr.after = codexCtx90Left, codexCtx95Left
	c.Delivery.Records = []agentregister.Record{post("codex", "t1", recipientName)}
	c.RequestedBy, c.LoopRunID = "loop:compact-evening", "abcdefghijklmnopqrstuvwxyz"
	got := compact(t, c)
	want := CompactAttempt{At: "2026-12-07T19:30:00Z", FinishedAt: "2026-12-07T19:30:04Z", RequestedBy: "loop:compact-evening", LoopRunID: "abcdefghijklmnopqrstuvwxyz", Name: recipientName, Provider: "codex", Session: "t1", Pane: "w2:p4", State: "done",
		ContextBefore: intp(10), ContextAfter: intp(5), Outcome: OutcomeCompacted}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(herdr.sent, []string{"wait w2:p4 /compact"}) {
		t.Fatalf("got %+v, sent %q", got, herdr.sent)
	}
	requireCompactLog(t, c, want)
}

func TestCompactRefusesWithoutSending(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Compaction, *fakeHerdr)
		reason string
		want   CompactAttempt
	}{
		"working claude": {func(_ *Compaction, h *fakeHerdr) { h.agents[0].Status = "working" }, ReasonRecipientWorking,
			CompactAttempt{Provider: "claude", Session: "s1", Pane: "w1:p1", State: "working"}},
		"working codex": {func(c *Compaction, h *fakeHerdr) {
			h.agents = []agentwork.Observation{live("codex", "t1", "w1:p1", "working")}
			c.Delivery.Records = []agentregister.Record{post("codex", "t1", recipientName)}
		}, ReasonRecipientWorking, CompactAttempt{Provider: "codex", Session: "t1", Pane: "w1:p1", State: "working"}},
		"text in the field": {func(_ *Compaction, h *fakeHerdr) { h.screen = claudeTyped }, ReasonInputHasText,
			CompactAttempt{Provider: "claude", Session: "s1", Pane: "w1:p1", State: "idle"}},
		"blocked": {func(_ *Compaction, h *fakeHerdr) { h.agents[0].Status = "blocked" }, ReasonRecipientBlocked,
			CompactAttempt{Provider: "claude", Session: "s1", Pane: "w1:p1", State: "blocked"}},
		"refused by herdr": {func(_ *Compaction, h *fakeHerdr) { h.waitErr = agentwork.ErrAgentBlocked }, ReasonRecipientBlocked,
			CompactAttempt{Provider: "claude", Session: "s1", Pane: "w1:p1", State: "idle", ContextBefore: intp(10)}},
		"not running":       {func(_ *Compaction, h *fakeHerdr) { h.agents = nil }, ReasonRecipientNotRunning, CompactAttempt{}},
		"herdr unavailable": {func(_ *Compaction, h *fakeHerdr) { h.listErr = errors.New("down") }, ReasonHerdrUnavailable, CompactAttempt{}},
	} {
		t.Run(name, func(t *testing.T) {
			c, herdr := compactFixture(t)
			tc.change(&c, herdr)
			want := tc.want
			want.At, want.FinishedAt, want.RequestedBy, want.Name, want.Outcome, want.Reason = "2026-12-07T19:30:00Z", "2026-12-07T19:30:00Z", "plyloop-plan", recipientName, OutcomeNotCompacted, tc.reason
			if got := compact(t, c); !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v\nwant %+v", got, want)
			}
			if name != "refused by herdr" && len(herdr.sent) != 0 {
				t.Fatalf("sent %q", herdr.sent)
			}
			requireCompactLog(t, c, want)
		})
	}
}

func TestCompactWithoutProofIsUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(Compaction, *fakeHerdr)
		reason   string
		after    *int
		finished string
	}{
		"context not reduced":   {func(c Compaction, h *fakeHerdr) { h.compactDone = func() { setCompactContext(t, c, "s1", intp(10)) } }, ReasonContextNotReduced, intp(10), "2026-12-07T19:30:06Z"},
		"context unreadable":    {func(_ Compaction, h *fakeHerdr) { h.compactDone = nil }, ReasonContextUnreadable, nil, "2026-12-07T19:30:06Z"},
		"before unreadable":     {func(c Compaction, _ *fakeHerdr) { setCompactContext(t, c, "s1", nil) }, ReasonContextUnreadable, intp(0), "2026-12-07T19:30:04Z"},
		"working not observed":  {func(_ Compaction, h *fakeHerdr) { h.waitErr = errors.New("herdr_source_unavailable") }, ReasonWorkingNotObserved, nil, "2026-12-07T19:30:00Z"},
		"still working":         {func(_ Compaction, h *fakeHerdr) { h.states = []string{"working"} }, ReasonTimeout, nil, "2026-12-07T19:40:00Z"},
		"blocked while working": {func(_ Compaction, h *fakeHerdr) { h.states = []string{"working", "blocked"} }, ReasonRecipientBlocked, nil, "2026-12-07T19:30:02Z"},
		"field kept the line":   {func(_ Compaction, h *fakeHerdr) { h.afterSend = []string{rule + "\r\n❯ /compact\r\n" + rule} }, ReasonInputStillHasMessage, nil, "2026-12-07T19:30:02Z"},
	} {
		t.Run(name, func(t *testing.T) {
			c, herdr := compactFixture(t)
			tc.change(c, herdr)
			got := compact(t, c)
			if got.Outcome != OutcomeUnknown || got.Reason != tc.reason || !reflect.DeepEqual(got.ContextAfter, tc.after) || got.FinishedAt != tc.finished {
				t.Fatalf("got %+v", got)
			}
			if len(herdr.sent) != 1 {
				t.Fatalf("sent %q", herdr.sent)
			}
			requireCompactLog(t, c, got)
		})
	}
}

func TestCompactWritesUnknownBeforeItSends(t *testing.T) {
	c, herdr := compactFixture(t)
	herdr.beforeSend = func() {
		requireCompactLog(t, c, CompactAttempt{At: "2026-12-07T19:30:00Z", RequestedBy: "plyloop-plan", Name: recipientName, Provider: "claude", Session: "s1", Pane: "w1:p1", State: "idle",
			ContextBefore: intp(10), Outcome: OutcomeUnknown, Reason: ReasonSending})
	}
	if got := compact(t, c); got.Outcome != OutcomeCompacted {
		t.Fatalf("got %+v", got)
	}
}

func TestCompactAppendsEveryAttempt(t *testing.T) {
	c, herdr := compactFixture(t)
	herdr.agents[0].Status = "working"
	first := compact(t, c)
	herdr.agents[0].Status = "idle"
	second := compact(t, c)
	if first.Reason != ReasonRecipientWorking || second.Outcome != OutcomeCompacted {
		t.Fatalf("first %+v, second %+v", first, second)
	}
	requireCompactLog(t, c, first, second)
}

// A delivery and a compaction to the same name take the same lock: the one
// that waits sends nothing and logs nothing.
func TestCompactWhileADeliveryRunsSendsNothing(t *testing.T) {
	c, herdr := compactFixture(t)
	d, deliveryHerdr, _ := fixture(t, "idle")
	c.Delivery.Dir = d.Dir
	var during CompactAttempt
	deliveryHerdr.beforeSend = func() { during = compact(t, c) }
	requireOutcome(t, deliver(t, d), OutcomeDelivered, "")
	if during.Outcome != OutcomeNotCompacted || during.Reason != ReasonDeliveryInProgress || len(herdr.sent) != 0 {
		t.Fatalf("during %+v, sent %q", during, herdr.sent)
	}
	requireCompactLog(t, c)
}

func TestCompactLogListsUnreadableFilesAndKeepsUnknownValues(t *testing.T) {
	dir := t.TempDir()
	for name, contents := range map[string]string{
		"a.json":     `{"attempts":[{"at":"2026-12-07T19:31:00Z","name":"a","requested_by":"x","outcome":"later","reason":"new","extra":1}]}`,
		"b.json":     `{"attempts":[{"at":"2026-12-07T19:30:00Z","name":"b","requested_by":"x","outcome":"compacted"}]}`,
		"bad.json":   `{"attempts":`,
		"empty.json": `{}`,
		"no-at.json": `{"attempts":[{"name":"c","outcome":"compacted"}]}`,
		"notes.txt":  `ignored`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, invalid, err := CompactLog(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "b" || got[1].Outcome != "later" || got[1].Reason != "new" {
		t.Fatalf("got %+v", got)
	}
	if want := []string{"bad.json", "empty.json", "no-at.json"}; len(invalid) != 3 || invalid[0].File != want[0] || invalid[1].File != want[1] || invalid[2].File != want[2] {
		t.Fatalf("invalid %+v", invalid)
	}
	one, invalid, err := CompactLog(dir, "a")
	if err != nil || len(one) != 1 || len(invalid) != 0 {
		t.Fatalf("one %+v, %+v, %v", one, invalid, err)
	}
	none, invalid, err := CompactLog(filepath.Join(dir, "missing"), "")
	if err != nil || len(none) != 0 || len(invalid) != 0 {
		t.Fatalf("missing %+v, %+v, %v", none, invalid, err)
	}
}

// An unreadable log of the name fails the compaction before anything is sent.
func TestAnUnreadableCompactLogSendsNothing(t *testing.T) {
	c, herdr := compactFixture(t)
	if err := os.MkdirAll(c.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.Dir, recipientName+".json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Compact(recipientName); err == nil || len(herdr.sent) != 0 {
		t.Fatalf("err %v, sent %q", err, herdr.sent)
	}
}

// Herdr has no guard at the moment of typing, so Ply reads the pane once more
// right before /compact: when the session, terminal, state or field changed
// after the first checks, nothing is typed.
func TestCompactChecksThePaneAgainRightBeforeTyping(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*fakeHerdr)
		reason string
	}{
		"starts working":   {func(h *fakeHerdr) { h.agents[0].Status = "working" }, ReasonRecipientWorking},
		"gets blocked":     {func(h *fakeHerdr) { h.agents[0].Status = "blocked" }, ReasonRecipientBlocked},
		"state unknown":    {func(h *fakeHerdr) { h.agents[0].Status = "unknown" }, ReasonRecipientStateUnknown},
		"new session":      {func(h *fakeHerdr) { h.agents[0].Session = "s2" }, ReasonRecipientChanged},
		"new terminal":     {func(h *fakeHerdr) { h.agents[0].Terminal = "term-2" }, ReasonRecipientChanged},
		"text typed":       {func(h *fakeHerdr) { h.screen = claudeTyped }, ReasonInputHasText},
		"field unreadable": {func(h *fakeHerdr) { h.screen = "user@host % " }, ReasonInputUnreadable},
		"herdr gone":       {func(h *fakeHerdr) { h.getErr = errors.New("down") }, ReasonHerdrUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			c, herdr := compactFixture(t)
			herdr.afterFieldRead = tc.change
			got := compact(t, c)
			want := CompactAttempt{At: "2026-12-07T19:30:00Z", FinishedAt: "2026-12-07T19:30:00Z", RequestedBy: "plyloop-plan", Name: recipientName, Provider: "claude", Session: "s1", Pane: "w1:p1", State: "idle",
				ContextBefore: intp(10), Outcome: OutcomeNotCompacted, Reason: tc.reason}
			if !reflect.DeepEqual(got, want) || len(herdr.sent) != 0 {
				t.Fatalf("got %+v, sent %q", got, herdr.sent)
			}
			requireCompactLog(t, c, want)
		})
	}
}

// The context after is read only between two Herdr reads that show the same
// session and terminal idle or done: Codex shows «Context 100% left» while it
// compacts, and a pane that got another agent shows that agent's context.
func TestCompactReadsTheContextAfterOnlyFromTheSameFinishedAgent(t *testing.T) {
	for name, tc := range map[string]struct {
		states []string
		change func(*fakeHerdr)
		reason string
		finish string
	}{
		"working again while read":  {[]string{"working", "done", "working"}, nil, ReasonRecipientWorking, "2026-12-07T19:30:02Z"},
		"new session while read":    {[]string{"working", "done"}, func(h *fakeHerdr) { h.agents[0].Session = "t2" }, ReasonRecipientChanged, "2026-12-07T19:30:02Z"},
		"new terminal while read":   {[]string{"working", "done"}, func(h *fakeHerdr) { h.agents[0].Terminal = "term-2" }, ReasonRecipientChanged, "2026-12-07T19:30:02Z"},
		"new session while working": {[]string{"working"}, nil, ReasonRecipientChanged, "2026-12-07T19:30:00Z"},
	} {
		t.Run(name, func(t *testing.T) {
			c, herdr := compactFixture(t)
			herdr.agents = []agentwork.Observation{live("codex", "t1", "w2:p4", "done")}
			herdr.screen, herdr.after = codexCtx90Left, "› Ask Codex to do anything\n\n  Context 100% left · GPT · ~/work\n"
			c.Delivery.Records = []agentregister.Record{post("codex", "t1", recipientName)}
			herdr.states, herdr.afterPlainRead = tc.states, tc.change
			if name == "new session while working" {
				herdr.beforeSend = func() { herdr.agents[0].Session = "t2" }
			}
			got := compact(t, c)
			if got.Outcome != OutcomeUnknown || got.Reason != tc.reason || got.ContextAfter != nil || got.FinishedAt != tc.finish || len(herdr.sent) != 1 {
				t.Fatalf("got %+v, sent %q", got, herdr.sent)
			}
			requireCompactLog(t, c, got)
		})
	}
}

// A name is checked with the register's rule before any file is looked up,
// and only regular files in the directory are logs: a link is listed as
// invalid, whether it is read by name or with the rest.
func TestCompactLogReadsOnlyRegularFilesOfValidNames(t *testing.T) {
	root := t.TempDir()
	dir, sibling := filepath.Join(root, "agent-compact"), filepath.Join(root, "other")
	for _, d := range []string{dir, sibling} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	log := `{"attempts":[{"at":"2026-12-07T19:30:00Z","name":"x","requested_by":"y","outcome":"compacted"}]}`
	for _, path := range []string{filepath.Join(sibling, "x.json"), filepath.Join(dir, "a.json")} {
		if err := os.WriteFile(path, []byte(log), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(sibling, "x.json"), filepath.Join(dir, "link.json")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../other/x", "A", "-a", "a/b", "a.json"} {
		if got, invalid, err := CompactLog(dir, name); err == nil || len(got) != 0 || len(invalid) != 0 {
			t.Fatalf("%q: %+v, %+v, %v", name, got, invalid, err)
		}
	}
	got, invalid, err := CompactLog(dir, "link")
	if err != nil || len(got) != 0 || len(invalid) != 1 || invalid[0].File != "link.json" {
		t.Fatalf("link by name: %+v, %+v, %v", got, invalid, err)
	}
	got, invalid, err = CompactLog(dir, "")
	if err != nil || len(got) != 1 || len(invalid) != 1 || invalid[0].File != "link.json" {
		t.Fatalf("all: %+v, %+v, %v", got, invalid, err)
	}
	c, herdr := compactFixture(t)
	c.Dir = dir
	c.Delivery.Records = []agentregister.Record{post("claude", "s1", "link")}
	if _, err := c.Compact("link"); err == nil || len(herdr.sent) != 0 {
		t.Fatalf("compact through a link: %v, sent %q", err, herdr.sent)
	}
}

// Herdr can keep the session of a stopped agent in the pane where the
// recipient registered (backlog 20261210-ee35fa46): the log names the
// recipient's own session, as the message log does.
func TestCompactLogsTheSessionOfThePostThatTookThePane(t *testing.T) {
	c, herdr := compactFixture(t)
	herdr.agents = []agentwork.Observation{live("claude", "o", "w1:p1", "idle")}
	old, taken := post("claude", "o", "ply-old"), post("claude", "n", recipientName)
	old.RegisteredAt = "2026-12-07T19:00:00Z"
	taken.RegisteredPane, taken.RegisteredAt = "w1:p1", "2026-12-07T19:05:00Z"
	c.Delivery.Records = []agentregister.Record{old, taken}
	setCompactContext(t, c, "n", intp(35))
	setCompactContext(t, c, "o", intp(72))
	herdr.compactDone = func() { setCompactContext(t, c, "n", intp(0)) }
	got := compact(t, c)
	if got.Outcome != OutcomeCompacted || got.Provider != "claude" || got.Session != "n" || got.Pane != "w1:p1" || !reflect.DeepEqual(got.ContextBefore, intp(35)) {
		t.Fatalf("attempt %+v", got)
	}
}

func TestRenameCompactLogMovesTheAttemptsUnderTheNewNameOnce(t *testing.T) {
	root := t.TempDir()
	dir, deliveries := filepath.Join(root, "agent-compact"), filepath.Join(root, "assignments")
	old := `{"attempts":[{"at":"2026-12-20T19:00:00Z","name":"a","requested_by":"x","outcome":"compacted","context_before":40},{"at":"2026-12-24T19:00:00Z","name":"a","requested_by":"x","outcome":"not_compacted"}]}`
	for name, contents := range map[string]string{
		"a.json": old,
		"b.json": `{"attempts":[{"at":"2026-12-22T19:00:00Z","name":"b","requested_by":"y","outcome":"compacted"}]}`,
	} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := []CompactAttempt{
		{At: "2026-12-20T19:00:00Z", Name: "b", RequestedBy: "x", Outcome: "compacted", ContextBefore: intp(40)},
		{At: "2026-12-22T19:00:00Z", Name: "b", RequestedBy: "y", Outcome: "compacted"},
		{At: "2026-12-24T19:00:00Z", Name: "b", RequestedBy: "x", Outcome: "not_compacted"},
	}
	for range 2 {
		moved, err := RenameCompactLog(dir, deliveries, "a", "b")
		if err != nil || moved != 2 {
			t.Fatalf("moved %d, %v", moved, err)
		}
		if got, invalid, err := CompactLog(dir, ""); err != nil || len(invalid) != 0 || !reflect.DeepEqual(got, want) {
			t.Fatalf("log %+v, %v, %v\nwant %+v", got, invalid, err, want)
		}
		if _, err := os.Lstat(filepath.Join(dir, "a.json")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the old log is left: %v", err)
		}
		// A rename that stopped after writing the new log runs again.
		if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if moved, err := RenameCompactLog(dir, deliveries, "missing", "b"); err != nil || moved != 0 {
		t.Fatalf("without a log: moved %d, %v", moved, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(`{"attempts":`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := RenameCompactLog(dir, deliveries, "a", "b"); err == nil {
		t.Fatal("an unreadable log was renamed")
	}
	if got, _, _ := CompactLog(dir, "b"); len(got) != 3 {
		t.Fatalf("the new log changed: %+v", got)
	}
}

func TestRenameCompactLogKeepsTwoEqualAttempts(t *testing.T) {
	root := t.TempDir()
	dir, deliveries := filepath.Join(root, "agent-compact"), filepath.Join(root, "assignments")
	attempt := `{"at":"2026-12-20T19:00:00Z","finished_at":"2026-12-20T19:00:00Z","name":"a","requested_by":"x","outcome":"not_compacted","reason":"recipient_gone"}`
	old := `{"attempts":[` + attempt + `,` + attempt + `]}`
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := os.WriteFile(filepath.Join(dir, "a.json"), []byte(old), 0o644); err != nil {
			t.Fatal(err)
		}
		if moved, err := RenameCompactLog(dir, deliveries, "a", "b"); err != nil || moved != 2 {
			t.Fatalf("moved %d, %v", moved, err)
		}
		if got, _, err := CompactLog(dir, "b"); err != nil || len(got) != 2 {
			t.Fatalf("log %+v, %v", got, err)
		}
	}
}
