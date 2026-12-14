//go:build !windows

package quota

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var (
	usageNow   = time.Date(2026, 12, 11, 21, 40, 0, 0, time.UTC)
	fableReset = time.Date(2026, 12, 13, 15, 59, 59, 783903000, time.UTC)
)

// claudeUsageState isolates the store and returns the directory that holds it.
func claudeUsageState(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	return filepath.Join(dir, "ply")
}

// fakeClaude writes an isolated sh claude that logs its arguments, every
// stdin line until EOF and its working directory, then runs body.
func fakeClaude(t *testing.T, body string) (executable, log string) {
	t.Helper()
	dir := t.TempDir()
	executable, log = filepath.Join(dir, "claude"), filepath.Join(dir, "runs.log")
	script := "#!/bin/sh\n" +
		"{ printf 'args:'; for a in \"$@\"; do printf ' [%s]' \"$a\"; done; printf '\\n'; } >> '" + log + "'\n" +
		"while IFS= read -r l; do printf 'stdin: %s\\n' \"$l\" >> '" + log + "'; done\n" +
		"printf 'pwd: %s\\n' \"$(pwd -P)\" >> '" + log + "'\n" + body + "\n"
	if err := os.WriteFile(executable, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return executable, log
}

// realUsage prints noise, an answer to another request and then the real
// get_usage answer with this reader's request id.
func realUsage() string {
	path, _ := filepath.Abs(filepath.Join("testdata", "claude-get-usage.json"))
	return `printf '%s\n' '{"type":"system","subtype":"init"}' 'not json' '{"type":"control_response","response":{"subtype":"success","request_id":"other","response":{}}}'` +
		"\nsed 's/ply-probe-4/" + claudeUsageRequestID + "/' '" + path + "'"
}

// usageAnswer prints a successful get_usage answer with response as its body.
func usageAnswer(response string) string {
	return `printf '%s\n' '{"type":"control_response","response":{"subtype":"success","request_id":"` + claudeUsageRequestID + `","response":` + response + `}}'`
}

func runsIn(t *testing.T, log string) int {
	t.Helper()
	raw, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "args:")
}

func measuredFable(remaining float64, readAt time.Time) Report {
	return Report{RemainingPercent: &remaining, Provider: SourceClaude, Model: "claude-fable-5-2", ReportedAt: readAt, ResetsAt: fableReset, Reporter: "claude get_usage", Measured: true}
}

func TestClaudeModelReportsMeasureFableFromGetUsage(t *testing.T) {
	claudeUsageState(t)
	exe, _ := fakeClaude(t, realUsage())
	got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Report{measuredFable(40, usageNow)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reports %+v, want %+v", got, want)
	}
}

func TestClaudeUsageSendsOneGetUsageControlRequestFromTheStoreDirectory(t *testing.T) {
	store := claudeUsageState(t)
	exe, log := fakeClaude(t, realUsage())
	if _, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(log)
	text := string(raw)
	args := `args: [-p] [--input-format] [stream-json] [--output-format] [stream-json] [--verbose] [--no-session-persistence] [--settings] [{"disableAllHooks":true}]` + "\n"
	request := `stdin: {"type":"control_request","request_id":"` + claudeUsageRequestID + `","request":{"subtype":"get_usage","skip_behaviors":true}}` + "\n"
	if !strings.HasPrefix(text, args+request+"pwd: ") || strings.Count(text, "stdin:") != 1 {
		t.Fatalf("log:\n%s", text)
	}
	for _, want := range []string{"get_usage", "skip_behaviors", "disableAllHooks", "--no-session-persistence"} {
		if !strings.Contains(text, want) {
			t.Fatalf("log lacks %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"type":"user"`) {
		t.Fatalf("a user message was sent:\n%s", text)
	}
	dir, err := filepath.EvalSymlinks(store)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "pwd: "+dir+"\n") {
		t.Fatalf("working directory is not %s:\n%s", dir, text)
	}
}

func TestClaudeModelReportsReuseOneReadForTenMinutes(t *testing.T) {
	claudeUsageState(t)
	exe, log := fakeClaude(t, realUsage())
	for i, c := range []struct {
		at   time.Duration
		runs int
		read time.Time
	}{{0, 1, usageNow}, {9 * time.Minute, 1, usageNow}, {11 * time.Minute, 2, usageNow.Add(11 * time.Minute)}} {
		got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe}, DefaultPolicy(), usageNow.Add(c.at), true, ClaudeModelLimitsMaxAge)
		if err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, c.read)}) {
			t.Fatalf("call %d: %+v %v", i, got, err)
		}
		if runs := runsIn(t, log); runs != c.runs {
			t.Fatalf("call %d: %d runs, want %d", i, runs, c.runs)
		}
	}
}

func TestClaudeModelReportsWithoutRefreshNeverStartClaude(t *testing.T) {
	store := claudeUsageState(t)
	exe, log := fakeClaude(t, realUsage())
	options := ClaudeUsageOptions{Executable: exe}
	if got, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, false, ClaudeModelLimitsMaxAge); err != nil || got != nil {
		t.Fatalf("without a stored read: %+v %v", got, err)
	}
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "claude-model-limits.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, false, ClaudeModelLimitsMaxAge); err != nil || got != nil {
		t.Fatalf("with an unreadable stored read: %+v %v", got, err)
	}
	if runs := runsIn(t, log); runs != 0 {
		t.Fatalf("%d runs without refresh", runs)
	}
	if _, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge); err != nil {
		t.Fatal(err)
	}
	if got, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow.Add(5*time.Minute), false, ClaudeModelLimitsMaxAge); err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow)}) {
		t.Fatalf("fresh stored read: %+v %v", got, err)
	}
	if got, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow.Add(11*time.Minute), false, ClaudeModelLimitsMaxAge); err != nil || got != nil {
		t.Fatalf("old stored read: %+v %v", got, err)
	}
	if runs := runsIn(t, log); runs != 1 {
		t.Fatalf("%d runs, want the one refresh", runs)
	}
}

// ply agent choose preview uses the stored read whatever its age, until
// each limit's reset, and never starts Claude Code (PLAN-394).
func TestClaudeModelReportsOfAnyAgeUseTheStoredReadUntilItsReset(t *testing.T) {
	claudeUsageState(t)
	exe, log := fakeClaude(t, realUsage())
	options := ClaudeUsageOptions{Executable: exe}
	if _, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge); err != nil {
		t.Fatal(err)
	}
	if got, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), fableReset.Add(-time.Second), false, ClaudeModelLimitsAnyAge); err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow)}) {
		t.Fatalf("a day-old stored read: %+v %v", got, err)
	}
	if got, err := ClaudeModelReports(context.Background(), options, DefaultPolicy(), fableReset, false, ClaudeModelLimitsAnyAge); err != nil || got != nil {
		t.Fatalf("at the limit's reset: %+v %v", got, err)
	}
	if runs := runsIn(t, log); runs != 1 {
		t.Fatalf("%d runs, want only the first read", runs)
	}
}

func TestClaudeModelReportsTolerateWhatTheyCannotUse(t *testing.T) {
	const reset = `"resets_at":"2026-12-13T15:59:59.783903+00:00"`
	for name, c := range map[string]struct {
		response string
		want     map[string]float64
	}{
		"rate limits unavailable": {`{"rate_limits_available":false,"rate_limits":{"model_scoped":[{"display_name":"Fable","utilization":60,` + reset + `}]}}`, nil},
		"no rate limits":          {`{"rate_limits_available":true}`, nil},
		"null rate limits":        {`{"rate_limits_available":true,"rate_limits":null}`, nil},
		"null model scoped":       {`{"rate_limits_available":true,"rate_limits":{"model_scoped":null}}`, nil},
		"no reset":                {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Fable","utilization":60}]}}`, nil},
		"passed reset":            {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Fable","utilization":60,"resets_at":"2026-12-11T21:39:59.5+00:00"}]}}`, nil},
		"unknown label":           {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Nimbus","utilization":60,` + reset + `}]}}`, nil},
		"label not text":          {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":5,"utilization":60,` + reset + `}]}}`, nil},
		"utilization as text":     {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Opus","utilization":"60",` + reset + `},{"display_name":"fable","utilization":30,` + reset + `,"extra":1}]}}`, map[string]float64{"claude-fable-5-2": 70}},
		"null utilization":        {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Fable","utilization":null,` + reset + `}]}}`, nil},
		"element not an object":   {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[42,"x",null,{"display_name":"Fable","utilization":60,` + reset + `}]}}`, map[string]float64{"claude-fable-5-2": 40}},
		"utilization over 100":    {`{"rate_limits_available":true,"rate_limits":{"model_scoped":[{"display_name":"Fable","utilization":130,` + reset + `}]}}`, map[string]float64{"claude-fable-5-2": 0}},
	} {
		t.Run(name, func(t *testing.T) {
			store := claudeUsageState(t)
			exe, _ := fakeClaude(t, usageAnswer(c.response))
			got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge)
			if err != nil {
				t.Fatal(err)
			}
			remaining := map[string]float64{}
			for _, r := range got {
				remaining[r.Model] = *r.RemainingPercent
			}
			if len(got) != len(c.want) || (len(c.want) > 0 && !reflect.DeepEqual(remaining, c.want)) {
				t.Fatalf("reports %+v, want %v", got, c.want)
			}
			if _, err := os.Stat(filepath.Join(store, "claude-model-limits.json")); err != nil {
				t.Fatalf("a successful read was not stored: %v", err)
			}
		})
	}
}

func TestClaudeModelReportsFailWithoutAUsableAnswer(t *testing.T) {
	for name, body := range map[string]string{
		"garbage":           `printf '%s\n' 'garbage' '{"type":"control_response"'`,
		"empty":             ":",
		"error subtype":     `printf '%s\n' '{"type":"control_response","response":{"subtype":"error","request_id":"` + claudeUsageRequestID + `","error":"no"}}'`,
		"response not JSON": usageAnswer(`"text"`),
		"null response":     usageAnswer(`null`),
	} {
		t.Run(name, func(t *testing.T) {
			store := claudeUsageState(t)
			exe, _ := fakeClaude(t, body)
			got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge)
			if err == nil || got != nil {
				t.Fatalf("got %+v, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(store, "claude-model-limits.json")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("a failed read was stored: %v", err)
			}
		})
	}
}

func TestClaudeUsageTimesOut(t *testing.T) {
	store := claudeUsageState(t)
	exe, _ := fakeClaude(t, "exec sleep 3600")
	got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: 300 * time.Millisecond}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge)
	if !errors.Is(err, ErrTimeout) || got != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(store, "claude-model-limits.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a timed out read was stored: %v", err)
	}
}

// The grandchild opens the only write end of a FIFO and the script waits for
// it, so neither exits by itself. The test cancels only after the reader's
// open returns, the grandchild's sign that it runs; EOF then proves it was
// killed. Each wait has a local bound, and a failed test kills the grandchild
// and frees the FIFO reader.
func TestClaudeUsageCanceledDuringTheReadReapsItsChildren(t *testing.T) {
	const bound = time.Minute
	store := claudeUsageState(t)
	dir := t.TempDir()
	fifo, pidfile := filepath.Join(dir, "child"), filepath.Join(dir, "grandchild.pid")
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
	exe, _ := fakeClaude(t, "sleep 3600 > '"+fifo+"' &\necho $! > '"+pidfile+"'\nwait")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		reports []Report
		err     error
	}
	done := make(chan result, 1)
	go func() {
		reports, err := ClaudeModelReports(ctx, ClaudeUsageOptions{Executable: exe, Timeout: time.Hour}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge)
		done <- result{reports, err}
	}()
	select {
	case <-started:
	case err := <-childGone:
		t.Fatalf("the FIFO failed before the grandchild started: %v", err)
	case r := <-done:
		t.Fatalf("the read ended before the grandchild started: %+v, %v", r.reports, r.err)
	case <-time.After(bound):
		t.Fatal("the grandchild did not start")
	}
	cancel()
	var r result
	select {
	case r = <-done:
	case <-time.After(bound):
		t.Fatal("the read did not end after it was canceled")
	}
	if !errors.Is(r.err, context.Canceled) || errors.Is(r.err, ErrTimeout) || r.reports != nil {
		t.Fatalf("got %+v, %v", r.reports, r.err)
	}
	select {
	case err := <-childGone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(bound):
		t.Fatal("the grandchild was not killed")
	}
	if _, err := os.Stat(filepath.Join(store, "claude-model-limits.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a canceled read was stored: %v", err)
	}
}

func TestClaudeModelReportsThatCannotBeStoredAreGivenWithAStoreError(t *testing.T) {
	store := claudeUsageState(t)
	if err := os.MkdirAll(filepath.Join(store, "claude-model-limits.json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	exe, _ := fakeClaude(t, realUsage())
	got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge)
	if !errors.Is(err, ErrClaudeModelLimitsNotStored) || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow)}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

func TestClaudeModelReportsWithoutClaudeAreNone(t *testing.T) {
	store := claudeUsageState(t)
	got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: filepath.Join(t.TempDir(), "claude")}, DefaultPolicy(), usageNow, true, ClaudeModelLimitsMaxAge)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(store, "claude-model-limits.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store: %v", err)
	}
}

func TestClaudeModelReportsFollowThePolicysModelIDs(t *testing.T) {
	claudeUsageState(t)
	exe, _ := fakeClaude(t, realUsage())
	policy := DefaultPolicy()
	policy.Providers[SourceClaude] = map[string][]ModelChoice{LevelExpert: {{Model: "claude-fable-6-0", Effort: "high"}}, LevelStandard: {{Model: "claude-opus-5-5", Effort: "medium"}}}
	got, err := ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe}, policy, usageNow, true, ClaudeModelLimitsMaxAge)
	if err != nil || len(got) != 1 || got[0].Model != "claude-fable-6-0" || *got[0].RemainingPercent != 40 {
		t.Fatalf("got %+v, %v", got, err)
	}
}
