//go:build !windows

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
	"github.com/spf13/cobra"
)

// claudeModelFixture runs the commands with the real measurement of Claude's
// model limits against a fake claude, in its own state: the fake answers
// get_usage with the body in the answer file, or with garbage without one.
type claudeModelFixture struct {
	readers agentQuotaReaders
	now     time.Time
	dir     string
}

// fakeClaudeScript writes an sh claude that logs each run and reads the
// request to its end before it runs body, where $id is the request's ID.
func fakeClaudeScript(t *testing.T, dir, body string) string {
	t.Helper()
	executable := filepath.Join(dir, "claude")
	script := "#!/bin/sh\necho run >> '" + filepath.Join(dir, "runs.log") + "'\n" +
		`id=$(sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')` + "\n" + body + "\n"
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return executable
}

func newClaudeModelFixture(t *testing.T, body string, timeout time.Duration) *claudeModelFixture {
	t.Helper()
	quotaReportState(t)
	f := &claudeModelFixture{now: agentNow, dir: t.TempDir()}
	if body == "" {
		answer := filepath.Join(f.dir, "answer.json")
		body = "[ -f '" + answer + "' ] || { echo garbage; exit 0; }\n" +
			`printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":%s}}\n' "$id" "$(cat '` + answer + `')"`
	}
	executable := fakeClaudeScript(t, f.dir, body)
	f.readers = goalQuota(40, 60).readers(t)
	f.readers.now, f.readers.record = func() time.Time { return f.now }, recordQuotaHistory
	f.readers.claudeModels = func(ctx context.Context, warnings io.Writer, state quota.State, policy quota.Policy, now time.Time, measure quota.ClaudeMeasure, maxAge time.Duration, record func(string, quotahistory.Point)) ([]quota.Report, error) {
		return state.ClaudeModelReports(ctx, quota.ClaudeUsageOptions{Executable: executable, Timeout: timeout, Warnings: warnings}, policy, now, measure, maxAge, record)
	}
	return f
}

// fable makes the fake claude answer with one Fable limit.
func (f *claudeModelFixture) fable(t *testing.T, used float64, resets time.Time) {
	t.Helper()
	answer := `{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Fable","utilization":` + strconv.FormatFloat(used, 'f', -1, 64) + `,"resets_at":"` + agentTime(resets) + `"}]}}`
	if err := os.WriteFile(filepath.Join(f.dir, "answer.json"), []byte(answer), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *claudeModelFixture) runs(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, "runs.log"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "run\n")
}

// run runs ply at after agentNow; choose may answer that no model can be chosen.
func (f *claudeModelFixture) run(after time.Duration, args ...string) (stdout, stderr string, err error) {
	f.now = agentNow.Add(after)
	root := &cobra.Command{Use: "ply", SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().Bool("json", false, "logging")
	root.AddCommand(newAgentCommand(f.readers))
	var out, errOut bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"agent"}, args...))
	err = root.Execute()
	return out.String(), errOut.String(), err
}

type modelHistory struct {
	Series []quotaHistorySeries `json:"series"`
}

func (f *claudeModelFixture) history(t *testing.T, args ...string) modelHistory {
	t.Helper()
	out, err := runQuota(t, f.now, append([]string{"history", "--format", "json"}, args...)...)
	var h modelHistory
	if err != nil || json.Unmarshal([]byte(out), &h) != nil {
		t.Fatalf("history %s %v", out, err)
	}
	return h
}

// ply agent measures Claude's model limits when the last read is ten minutes
// old, and each read is a point of claude.model.<label>; ply agent choose
// preview never measures (PLAN-395).
func TestAgentMeasuresClaudeModelLimitsEveryTenMinutesIntoTheHistory(t *testing.T) {
	f := newClaudeModelFixture(t, "", 0)
	reset := agentNow.Add(48 * time.Hour)
	f.fable(t, 60, reset)
	for _, c := range []struct {
		after      time.Duration
		args       []string
		used       float64
		runs       int
		reportedAt time.Duration
		remaining  string
	}{
		{0, []string{"--json"}, 60, 1, 0, "40"},
		{9 * time.Minute, []string{"--json"}, 65, 1, 0, "40"},
		{10 * time.Minute, []string{"--json"}, 65, 2, 10 * time.Minute, "35"},
		{25 * time.Minute, []string{"choose", "preview", "--format", "json"}, 70, 2, 10 * time.Minute, "35"},
	} {
		f.fable(t, c.used, reset)
		out, stderr, err := f.run(c.after, c.args...)
		if err != nil || stderr != "" {
			t.Fatalf("after %s: %v %s\n%s", c.after, err, stderr, out)
		}
		if runs := f.runs(t); runs != c.runs {
			t.Fatalf("after %s: %d runs of claude, want %d", c.after, runs, c.runs)
		}
		compact := strings.NewReplacer(" ", "", "\n", "").Replace(out)
		if want := `"remaining_percent":` + c.remaining + `,`; !strings.Contains(compact, want) || !strings.Contains(compact, `"reported_at":"`+agentTime(agentNow.Add(c.reportedAt))+`"`) {
			t.Fatalf("after %s: no %s read at %s in\n%s", c.after, want, c.reportedAt, out)
		}
	}
	h := f.history(t, "--series", "claude.model.fable")
	if len(h.Series) != 1 {
		t.Fatalf("series %+v", h.Series)
	}
	fable := h.Series[0]
	if fable.ID != "claude.model.fable" || fable.Unit != "percent" || len(fable.Points) != 2 || fable.Jumps == nil || len(fable.Jumps) != 0 {
		t.Fatalf("%+v", fable)
	}
	for i, want := range []quotahistory.Point{{At: agentNow, Used: 60}, {At: agentNow.Add(10 * time.Minute), Used: 65}} {
		if p := fable.Points[i]; !p.At.Equal(want.At) || p.Used != want.Used || p.Limit != nil || p.ResetsAt == nil || !p.ResetsAt.Equal(reset) {
			t.Fatalf("point %d: %+v", i, p)
		}
	}
	if all := f.history(t).Series; len(all) != 6 || all[4].ID != "github.actions" || all[5].ID != "claude.model.fable" || len(all[5].Points) != 2 {
		t.Fatalf("every series: %+v", all)
	}
}

// A failed measurement holds ply agent back for ten minutes, also one that
// ply agent choose made, but never choose itself.
func TestAgentWaitsTenMinutesAfterAnAttemptToMeasureButChooseDoesNot(t *testing.T) {
	f := newClaudeModelFixture(t, "", 0)
	const warning = "warning: Claude's model limits could not be measured; reported model limits are used\n"
	choose := []string{"choose", "--level", "light", "--reason", "r", "--format", "json"}
	for _, c := range []struct {
		after    time.Duration
		args     []string
		runs     int
		warnings int
	}{
		{0, []string{"--json"}, 1, 1},
		{5 * time.Minute, []string{"--json"}, 1, 0},
		{5 * time.Minute, choose, 2, 1},
		{14 * time.Minute, []string{"--json"}, 2, 0},
		{15 * time.Minute, []string{"--json"}, 3, 1},
	} {
		out, stderr, err := f.run(c.after, c.args...)
		if err != nil || out == "" || strings.Count(stderr, warning) != c.warnings {
			t.Fatalf("after %s %v: %v %s\n%s", c.after, c.args, err, stderr, out)
		}
		if runs := f.runs(t); runs != c.runs {
			t.Fatalf("after %s %v: %d runs of claude, want %d", c.after, c.args, runs, c.runs)
		}
	}
	if h := f.history(t, "--series", "claude.model.fable"); len(h.Series) != 1 || len(h.Series[0].Points) != 0 {
		t.Fatalf("failed measurements gave points: %+v", h.Series)
	}
}

// A model limit that falls as an early reset does is listed as that jump, but
// uses no stored reset: neither the weekly nor the model one (PLAN-395 a).
func TestAgentUsesNoReserveForAnEarlyResetOfAClaudeModelLimit(t *testing.T) {
	f := newClaudeModelFixture(t, "", 0)
	for _, r := range []quota.Reserve{{Provider: quota.SourceClaude, Kind: quota.ReserveWeekly}, {Provider: quota.SourceClaude, Kind: quota.ReserveModel, Model: "claude-fable-5-2"}} {
		r.ExpiresAt = agentNow.Add(72 * time.Hour)
		if _, err := quota.SystemState().AddReserve(io.Discard, r, agentNow); err != nil {
			t.Fatal(err)
		}
	}
	f.fable(t, 60, agentNow.Add(48*time.Hour))
	if _, stderr, err := f.run(0, "--json"); err != nil || stderr != "" {
		t.Fatalf("%v %s", err, stderr)
	}
	f.fable(t, 0, agentNow.Add(7*24*time.Hour))
	if _, stderr, err := f.run(10*time.Minute, "--json"); err != nil || stderr != "" {
		t.Fatalf("the reset: %v %s", err, stderr)
	}
	reserves, err := quota.SystemState().ReadReserves(f.now)
	used, usedErr := quota.SystemState().ReadUsedReserves()
	if err != nil || usedErr != nil || len(reserves) != 2 || len(used) != 0 {
		t.Fatalf("reserves %+v, used %+v, %v %v", reserves, used, err, usedErr)
	}
	h := f.history(t, "--series", "claude.model.fable")
	if len(h.Series) != 1 || len(h.Series[0].Jumps) != 1 {
		t.Fatalf("%+v", h.Series)
	}
	if jump := h.Series[0].Jumps[0]; jump.Kind != quota.JumpEarlyReset || jump.From != 60 || jump.To != 0 || jump.At != agentTime(agentNow.Add(10*time.Minute)) || jump.ReserveID != nil {
		t.Fatalf("jump %+v", jump)
	}
}

// plyapp-server ends a ply agent that outlives its deadline with SIGTERM. The
// fake claude's child opens the only write end of a FIFO and the script waits
// for it, so neither exits by itself. The test sends SIGTERM only after the
// FIFO's reader has it open, the child's sign that it runs; EOF then proves
// that the child was killed. Each wait has a local bound, and a failed test
// kills the child and frees the FIFO reader.
func TestAgentInterruptedWhileItMeasuresLeavesNoClaudeProcess(t *testing.T) {
	const bound = time.Minute
	dir := t.TempDir()
	fifo, pidfile := filepath.Join(dir, "child"), filepath.Join(dir, "child.pid")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		if raw, err := os.ReadFile(pidfile); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = f.Close()
		}
	})
	started, childGone := make(chan struct{}), make(chan error, 1)
	go func() {
		f, err := os.Open(fifo)
		if err == nil {
			close(started)
			_, err = io.Copy(io.Discard, f)
			_ = f.Close()
		}
		childGone <- err
	}()
	f := newClaudeModelFixture(t, "sleep 3600 > '"+fifo+"' &\necho $! > '"+pidfile+"'\nwait", time.Hour)
	type result struct {
		out string
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, _, err := f.run(0, "--json")
		done <- result{out, err}
	}()
	select {
	case <-started:
	case err := <-childGone:
		t.Fatalf("the FIFO failed before the child started: %v", err)
	case r := <-done:
		t.Fatalf("ply agent ended before the child started: %q, %v", r.out, r.err)
	case <-time.After(bound):
		t.Fatal("the child did not start")
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if !errors.Is(r.err, errQuotaReadInterrupted) || r.out != "" {
			t.Fatalf("out %q, err %v", r.out, r.err)
		}
	case <-time.After(bound):
		t.Fatal("ply agent did not end after SIGTERM")
	}
	select {
	case err := <-childGone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(bound):
		t.Fatal("the child was not killed")
	}
}
