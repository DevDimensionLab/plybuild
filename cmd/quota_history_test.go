package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
)

type recorded struct {
	series string
	point  quotahistory.Point
}

func TestAgentRecordsTheSharedWindowsInTheHistory(t *testing.T) {
	var got []recorded
	fakes := &agentFakes{
		codex: func(context.Context) (*quota.Snapshot, error) {
			s := codexOK()
			s.Windows = append(s.Windows, quota.Window{ID: quota.Weekly, Pool: "spark", UsedPercent: 3}, quota.Window{ID: quota.WindowID{Minutes: 60}, UsedPercent: 9})
			return s, nil
		},
		claude: func() (*quota.Snapshot, error) { return claudeOK(), nil },
	}
	readers := fakes.readers(t)
	readers.record = func(series string, p quotahistory.Point) error {
		got = append(got, recorded{series, p})
		return nil
	}
	root, _, _ := agentTestRoot(t, newAgentCommand(readers))
	root.SetArgs([]string{"agent", "--json"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	codexAt, claudeAt := agentNow.Add(-5*time.Second), agentNow.Add(-10*time.Minute)
	want := []recorded{
		{"codex.five_hour", quotahistory.Point{At: codexAt, Used: 38, ResetsAt: agentAt(2 * time.Hour)}},
		{"codex.weekly", quotahistory.Point{At: codexAt, Used: 82}},
		{"claude.five_hour", quotahistory.Point{At: claudeAt, Used: 14}},
		{"claude.weekly", quotahistory.Point{At: claudeAt, Used: 61}},
	}
	if len(got) != len(want) {
		t.Fatalf("recorded %+v", got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.series != w.series || !g.point.At.Equal(w.point.At) || g.point.Used != w.point.Used || (g.point.ResetsAt == nil) != (w.point.ResetsAt == nil) ||
			g.point.ResetsAt != nil && !g.point.ResetsAt.Equal(*w.point.ResetsAt) || g.point.Limit != nil {
			t.Fatalf("%d: %+v, want %+v", i, g, w)
		}
	}
}

func TestAgentOutputIgnoresAFailedHistoryWrite(t *testing.T) {
	run := func(record func(string, quotahistory.Point) error) (string, error) {
		fakes := &agentFakes{codex: func(context.Context) (*quota.Snapshot, error) { return codexOK(), nil }, claude: func() (*quota.Snapshot, error) { return claudeOK(), nil }}
		readers := fakes.readers(t)
		readers.record = record
		root, out, _ := agentTestRoot(t, newAgentCommand(readers))
		root.SetArgs([]string{"agent", "--json"})
		err := root.Execute()
		return out.String(), err
	}
	plain, err := run(nil)
	if err != nil {
		t.Fatal(err)
	}
	failing, err := run(func(string, quotahistory.Point) error { return errors.New("read-only file system") })
	if err != nil || failing != plain {
		t.Fatalf("output changed: %q vs %q, %v", failing, plain, err)
	}
}

func TestGitHubActionsQuotaRecordsTheMonthInTheHistory(t *testing.T) {
	var got []recorded
	env := githubActionsTestEnv(githubActionsHome(t, 3000), nil)
	env.record = func(series string, p quotahistory.Point) error {
		got = append(got, recorded{series, p})
		return nil
	}
	if _, err := executeGitHub(t, env, "actions", "quota", "--format", "json"); err != nil {
		t.Fatal(err)
	}
	reset := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	if len(got) != 1 || got[0].series != "github.actions" || !got[0].point.At.Equal(githubActionsNow) || got[0].point.Used != 1308 ||
		got[0].point.Limit == nil || *got[0].point.Limit != 3000 || got[0].point.ResetsAt == nil || !got[0].point.ResetsAt.Equal(reset) {
		t.Fatalf("recorded %+v", got)
	}
	got = nil
	if _, err := executeGitHub(t, githubActionsTestEnvRecording(githubActionsHome(t, 0), errors.New("gh failed"), &got), "actions", "quota", "--format", "json"); err == nil || len(got) != 0 {
		t.Fatalf("a failed read recorded %+v (%v)", got, err)
	}
}

func githubActionsTestEnvRecording(home string, err error, got *[]recorded) githubActionsEnv {
	env := githubActionsTestEnv(home, err)
	env.record = func(series string, p quotahistory.Point) error {
		*got = append(*got, recorded{series, p})
		return nil
	}
	return env
}

func runQuota(t *testing.T, now time.Time, args ...string) (string, error) {
	t.Helper()
	command := newQuotaCommand(quotaEnv{state: quota.SystemState, historyDir: systemQuotaHistoryDirectory, now: func() time.Time { return now }})
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

func TestQuotaHistoryReadsTheStateDirectory(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	store := quotahistory.Open(state + "/ply/quota-history")
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, p := range []struct {
		series string
		at     time.Time
		used   float64
	}{{"claude.weekly", now.Add(-time.Hour), 40}, {"claude.weekly", now.Add(-9 * 24 * time.Hour), 10}, {"github.actions", now.Add(-2 * time.Hour), 100}} {
		if _, err := store.Record(p.series, quotahistory.Point{At: p.at, Used: p.used}); err != nil {
			t.Fatal(err)
		}
	}
	out, err := runQuota(t, now, "history", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var h struct {
		Kind          string                    `json:"kind"`
		SchemaVersion int                       `json:"schema_version"`
		Since         string                    `json:"since"`
		Until         string                    `json:"until"`
		Series        []quotahistory.SeriesView `json:"series"`
		Invalid       []quotahistory.Invalid    `json:"invalid"`
	}
	if err := json.Unmarshal([]byte(out), &h); err != nil || h.Kind != "PlyQuotaHistory@1" || h.SchemaVersion != 1 || h.Since != "2026-11-20T12:00:00Z" ||
		len(h.Series) != 5 || len(h.Series[1].Points) != 1 || h.Series[1].Points[0].Used != 40 || len(h.Series[4].Points) != 1 || h.Invalid == nil {
		t.Fatalf("%s %v", out, err)
	}
	out, err = runQuota(t, now, "history", "--series", "github.actions", "--since", "2026-11-28T11:00:00Z", "--format", "json")
	if err != nil || strings.Count(out, `"id"`) != 1 || !strings.Contains(out, `"since": "2026-11-28T11:00:00Z"`) || strings.Contains(out, `"used": 100`) {
		t.Fatalf("filtered %s %v", out, err)
	}
	if _, err := runQuota(t, now, "history", "--series", "claude.daily"); err == nil || !strings.HasPrefix(err.Error(), "quota_invalid_arguments: ") {
		t.Fatalf("unknown series: %v", err)
	}
	if _, err := runQuota(t, now, "history", "--since", "yesterday"); err == nil || !strings.HasPrefix(err.Error(), "quota_invalid_arguments: ") {
		t.Fatalf("bad since: %v", err)
	}
	if text, err := runQuota(t, now, "history"); err != nil || !strings.Contains(text, "claude.weekly") {
		t.Fatalf("text %q %v", text, err)
	}
}

// weeklySnapshot is a snapshot with one shared weekly window.
func weeklySnapshot(t *testing.T, source quota.Source, observed string, used float64, resets string) *quota.Snapshot {
	t.Helper()
	at, err := time.Parse(time.RFC3339, observed)
	if err != nil {
		t.Fatal(err)
	}
	reset, err := time.Parse(time.RFC3339, resets)
	if err != nil {
		t.Fatal(err)
	}
	return &quota.Snapshot{Source: source, ObservedAt: at, Windows: []quota.Window{{ID: quota.Weekly, UsedPercent: used, ResetsAt: &reset}}}
}

// earlyResetFixture gives the test its own state with the history of this
// machine around an early reset of the weekly window of source (backlog
// 20261214-ef44878a): Claude's on 2026-12-10 or Codex's on 2026-12-12. The
// readers record to that history, show source's weekly window as used, and
// after reset() as reset; the other provider's window stays the same.
type earlyResetFixture struct {
	readers agentQuotaReaders
	source  quota.Source
	weekly  *quota.Snapshot
	now     time.Time
}

// earlyResets holds the point before and the point of each early reset.
var earlyResets = map[quota.Source][2][3]any{
	quota.SourceClaude: {{"2026-12-10T04:57:41Z", 84.0, "2026-12-13T16:00:00Z"}, {"2026-12-10T04:59:48Z", 0.0, "2026-12-13T16:00:00Z"}},
	quota.SourceCodex:  {{"2026-12-12T03:57:55Z", 76.0, "2026-12-14T15:39:31Z"}, {"2026-12-12T04:01:58Z", 0.0, "2026-12-19T04:01:57Z"}},
}

func newEarlyResetFixture(t *testing.T, source quota.Source) *earlyResetFixture {
	t.Helper()
	quotaReportState(t)
	f := &earlyResetFixture{source: source}
	f.see(t, earlyResets[source][0][0].(string), earlyResets[source][0][1].(float64), earlyResets[source][0][2].(string))
	f.now = f.weekly.ObservedAt.Add(5 * time.Second)
	codex := func(context.Context) (*quota.Snapshot, error) { return f.weekly, nil }
	claude := func() (*quota.Snapshot, error) { return f.weekly, nil }
	if source == quota.SourceClaude {
		other := weeklySnapshot(t, quota.SourceCodex, "2026-12-10T04:50:00Z", 30, "2026-12-14T15:39:31Z")
		codex = func(context.Context) (*quota.Snapshot, error) { return other, nil }
	} else {
		other := weeklySnapshot(t, quota.SourceClaude, "2026-12-12T03:50:00Z", 30, "2026-12-13T16:00:00Z")
		claude = func() (*quota.Snapshot, error) { return other, nil }
	}
	f.readers = (&agentFakes{codex: codex, claude: claude}).readers(t)
	f.readers.record, f.readers.now = recordQuotaHistory, func() time.Time { return f.now }
	return f
}

// see shows the readers a later weekly snapshot of the fixture's source.
func (f *earlyResetFixture) see(t *testing.T, observed string, used float64, resets string) {
	t.Helper()
	f.weekly = weeklySnapshot(t, f.source, observed, used, resets)
	f.now = f.weekly.ObservedAt.Add(12 * time.Second)
}

func (f *earlyResetFixture) reset(t *testing.T) {
	p := earlyResets[f.source][1]
	f.see(t, p[0].(string), p[1].(float64), p[2].(string))
}

func (f *earlyResetFixture) run(t *testing.T, args ...string) (stdout, stderr string) {
	t.Helper()
	root, out, errOut := agentTestRoot(t, newAgentCommand(f.readers))
	root.SetArgs(args)
	if err := root.Execute(); err != nil {
		t.Fatalf("%v: %v\n%s", args, err, errOut.String())
	}
	return out.String(), errOut.String()
}

// addReserve stores a weekly reserve of the fixture's source: claude weekly
// or codex full.
func (f *earlyResetFixture) addReserve(t *testing.T, expires string) quota.Reserve {
	t.Helper()
	at, err := time.Parse(time.RFC3339, expires)
	if err != nil {
		t.Fatal(err)
	}
	kind := quota.ReserveWeekly
	if f.source == quota.SourceCodex {
		kind = quota.ReserveFull
	}
	r, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: f.source, Kind: kind, ExpiresAt: at}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// Ply uses no stored reset when it sees an early reset, for either
// provider: Codex resets early without using one (agents:ASSIGNMENT-2613), and
// a Claude model reset also gives back the model's share of the weekly limit,
// so a fall of claude.weekly does not show which reset was used (backlog
// 20261214-63917a9a). ply quota history still lists the jump as early_reset,
// without a reserve, and ply agent choose still counts the reserve.
func TestAnEarlyResetUsesNoReserve(t *testing.T) {
	for _, source := range []quota.Source{quota.SourceClaude, quota.SourceCodex} {
		t.Run(string(source), func(t *testing.T) {
			f := newEarlyResetFixture(t, source)
			reserve := f.addReserve(t, "2026-12-16T06:08:00Z")
			f.run(t, "agent", "--json")
			f.reset(t)
			if _, stderr := f.run(t, "agent", "--json"); strings.Contains(stderr, "quota reserve") {
				t.Fatalf("stderr %q", stderr)
			}
			reserves, err := quota.SystemState().ReadReserves(f.now)
			if err != nil || len(reserves) != 1 || reserves[0].ID != reserve.ID {
				t.Fatalf("reserves %+v %v", reserves, err)
			}
			if used, err := quota.SystemState().ReadUsedReserves(); err != nil || len(used) != 0 {
				t.Fatalf("used %+v %v", used, err)
			}
			out, err := runQuota(t, f.now, "history", "--series", string(source)+".weekly", "--since", "2026-12-01T00:00:00Z", "--format", "json")
			var h struct {
				Series []quotaHistorySeries `json:"series"`
			}
			if err != nil || json.Unmarshal([]byte(out), &h) != nil || len(h.Series) != 1 {
				t.Fatalf("history %s %v", out, err)
			}
			reset := earlyResets[source][1]
			want := []quotaHistoryJump{{At: reset[0].(string), Kind: quota.JumpEarlyReset, From: earlyResets[source][0][1].(float64), To: reset[1].(float64)}}
			if !reflect.DeepEqual(h.Series[0].Jumps, want) {
				t.Fatalf("jumps %+v, want %+v", h.Series[0].Jumps, want)
			}
			if source != quota.SourceClaude {
				return
			}
			out, _ = f.run(t, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
			var choice quota.AgentChoice
			if err := json.Unmarshal([]byte(out), &choice); err != nil {
				t.Fatalf("choice %s %v", out, err)
			}
			for _, p := range choice.Providers {
				if p.Source == quota.SourceClaude && (p.CountedReserve == nil || p.CountedReserve.ID != reserve.ID) {
					t.Fatalf("choose after the early reset does not count the reserve: %+v", p.GuardProvider)
				}
			}
		})
	}
}

// PLAN-394: ply quota history classifies the jumps of each series with
// quota.ClassifyJump and names the reserve an older Ply used for an early
// reset (reason observed_reset). The points are this machine's: Codex's early
// reset on 2026-12-12, which uses no reserve, Claude's early reset on
// 2026-12-10, which used one, Claude's weekly reset on 2026-12-13 and Codex's
// unclassified fall on 2026-12-02.
func TestQuotaHistoryClassifiesTheJumpsOfEachSeries(t *testing.T) {
	quotaReportState(t)
	store := quotahistory.Open(filepath.Join(os.Getenv("XDG_STATE_HOME"), "ply", "quota-history"))
	points := map[string][][3]any{
		"codex.weekly": {
			{"2026-12-02T04:35:43Z", 17.0, "2026-12-07T21:53:54Z"}, {"2026-12-02T04:45:50Z", 0.0, "2026-12-09T04:45:50Z"},
			{"2026-12-12T03:57:55Z", 76.0, "2026-12-14T15:39:31Z"}, {"2026-12-12T04:01:58Z", 0.0, "2026-12-19T04:01:57Z"},
		},
		"claude.weekly": {
			{"2026-12-10T04:57:41Z", 84.0, "2026-12-13T16:00:00Z"}, {"2026-12-10T04:59:48Z", 0.0, "2026-12-13T16:00:00Z"},
			{"2026-12-13T15:59:00Z", 94.0, "2026-12-13T16:00:00Z"}, {"2026-12-13T16:00:59Z", 0.0, "2026-12-20T16:00:00Z"},
		},
	}
	for series, list := range points {
		for _, p := range list {
			point := historyPointAt(t, p[0].(string), p[1].(float64), p[2].(string))
			if _, err := store.Record(series, point); err != nil {
				t.Fatal(err)
			}
		}
	}
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	// An observed use of another point and a manual use are not linked.
	other, reserveID := observedResetUse("claude.weekly", "2026-12-03T15:23:29Z"), observedResetUse("claude.weekly", "2026-12-10T04:59:48Z")
	writeObservedResetUses(t, other, reserveID)
	if _, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{Provider: quota.SourceCodex, Kind: quota.ReserveFull, ExpiresAt: now.Add(time.Hour)}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := quota.SystemState().UseReserve(io.Discard, quota.SourceCodex, quota.ReserveFull, "", "", now); err != nil {
		t.Fatal(err)
	}
	out, err := runQuota(t, now, "history", "--since", "2026-12-01T00:00:00Z", "--format", "json")
	var h struct {
		Kind          string               `json:"kind"`
		SchemaVersion int                  `json:"schema_version"`
		Series        []quotaHistorySeries `json:"series"`
	}
	if err != nil || json.Unmarshal([]byte(out), &h) != nil || h.Kind != quotahistory.Kind || h.SchemaVersion != 1 || len(h.Series) != len(quotahistory.Series) {
		t.Fatalf("history %s %v", out, err)
	}
	jumps := map[string][]quotaHistoryJump{}
	for _, s := range h.Series {
		if s.Jumps == nil || len(s.Points) != len(points[s.ID]) {
			t.Fatalf("series %+v", s)
		}
		jumps[s.ID] = s.Jumps
	}
	id := func(s string) *string { return &s }
	want := map[string][]quotaHistoryJump{
		"codex.weekly":  {{At: "2026-12-12T04:01:58Z", Kind: quota.JumpEarlyReset, From: 76, To: 0}},
		"claude.weekly": {{At: "2026-12-10T04:59:48Z", Kind: quota.JumpEarlyReset, From: 84, To: 0, ReserveID: id(reserveID.ID)}, {At: "2026-12-13T16:00:59Z", Kind: quota.JumpReset, From: 94, To: 0}},
	}
	for _, series := range []string{"claude.five_hour", "codex.five_hour", "github.actions"} {
		want[series] = []quotaHistoryJump{}
	}
	if !reflect.DeepEqual(jumps, want) {
		t.Fatalf("jumps %s, want %+v", out, want)
	}
	if !strings.Contains(out, `"reserve_id": null`) {
		t.Fatalf("an early reset without a reserve has no null reserve_id: %s", out)
	}
}

// historyPointAt is a point at observed with used and an optional reset.
func historyPointAt(t *testing.T, observed string, used float64, resets string) quotahistory.Point {
	t.Helper()
	at, err := time.Parse(time.RFC3339, observed)
	if err != nil {
		t.Fatal(err)
	}
	p := quotahistory.Point{At: at, Used: used}
	if resets != "" {
		reset, err := time.Parse(time.RFC3339, resets)
		if err != nil {
			t.Fatal(err)
		}
		p.ResetsAt = &reset
	}
	return p
}
