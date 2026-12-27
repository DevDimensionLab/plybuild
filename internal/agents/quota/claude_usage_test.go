//go:build !windows

package quota

import (
	"context"
	"encoding/json"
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

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
)

var (
	usageNow   = time.Date(2026, 12, 11, 21, 40, 0, 0, time.UTC)
	fableReset = time.Date(2026, 12, 13, 15, 59, 59, 783903000, time.UTC)
)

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

// storedLimits reads the stored file as Ply wrote it.
func storedLimits(t *testing.T, store string) claudeModelLimits {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(store, "claude-model-limits.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored claudeModelLimits
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return stored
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
	state := State(t.TempDir())
	exe, _ := fakeClaude(t, realUsage())
	got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Report{measuredFable(40, usageNow)}; !reflect.DeepEqual(got, want) {
		t.Fatalf("reports %+v, want %+v", got, want)
	}
}

func TestClaudeUsageSendsOneGetUsageControlRequestFromTheStoreDirectory(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	exe, log := fakeClaude(t, realUsage())
	if _, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil); err != nil {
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
	state := State(t.TempDir())
	exe, log := fakeClaude(t, realUsage())
	for i, c := range []struct {
		at   time.Duration
		runs int
		read time.Time
	}{{0, 1, usageNow}, {9 * time.Minute, 1, usageNow}, {11 * time.Minute, 2, usageNow.Add(11 * time.Minute)}} {
		got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow.Add(c.at), ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
		if err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, c.read)}) {
			t.Fatalf("call %d: %+v %v", i, got, err)
		}
		if runs := runsIn(t, log); runs != c.runs {
			t.Fatalf("call %d: %d runs, want %d", i, runs, c.runs)
		}
	}
}

func TestClaudeModelReportsWithoutRefreshNeverStartClaude(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	exe, log := fakeClaude(t, realUsage())
	options := ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}
	if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, ClaudeMeasureNever, ClaudeModelLimitsMaxAge, nil); err != nil || got != nil {
		t.Fatalf("without a stored read: %+v %v", got, err)
	}
	if err := os.MkdirAll(store, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "claude-model-limits.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, ClaudeMeasureNever, ClaudeModelLimitsMaxAge, nil); err != nil || got != nil {
		t.Fatalf("with an unreadable stored read: %+v %v", got, err)
	}
	if runs := runsIn(t, log); runs != 0 {
		t.Fatalf("%d runs without refresh", runs)
	}
	if _, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow.Add(5*time.Minute), ClaudeMeasureNever, ClaudeModelLimitsMaxAge, nil); err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow)}) {
		t.Fatalf("fresh stored read: %+v %v", got, err)
	}
	if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow.Add(11*time.Minute), ClaudeMeasureNever, ClaudeModelLimitsMaxAge, nil); err != nil || got != nil {
		t.Fatalf("old stored read: %+v %v", got, err)
	}
	if runs := runsIn(t, log); runs != 1 {
		t.Fatalf("%d runs, want the one refresh", runs)
	}
}

// ply agent choose preview uses the stored read whatever its age, until
// each limit's reset, and never starts Claude Code (PLAN-394).
func TestClaudeModelReportsOfAnyAgeUseTheStoredReadUntilItsReset(t *testing.T) {
	state := State(t.TempDir())
	exe, log := fakeClaude(t, realUsage())
	options := ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}
	if _, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), fableReset.Add(-time.Second), ClaudeMeasureNever, ClaudeModelLimitsAnyAge, nil); err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow)}) {
		t.Fatalf("a day-old stored read: %+v %v", got, err)
	}
	if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), fableReset, ClaudeMeasureNever, ClaudeModelLimitsAnyAge, nil); err != nil || got != nil {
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
			state := State(t.TempDir())
			store := filepath.Dir(state.claudeModelLimitsPath())
			exe, _ := fakeClaude(t, usageAnswer(c.response))
			got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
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
			state := State(t.TempDir())
			store := filepath.Dir(state.claudeModelLimitsPath())
			exe, _ := fakeClaude(t, body)
			got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
			if err == nil || got != nil {
				t.Fatalf("got %+v, %v", got, err)
			}
			if stored := storedLimits(t, store); !stored.ReadAt.IsZero() || !stored.AttemptedAt.Equal(usageNow) {
				t.Fatalf("a failed read stored %+v, want only the attempt", stored)
			}
		})
	}
}

func TestClaudeUsageTimesOut(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	exe, _ := fakeClaude(t, "exec sleep 3600")
	got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: 300 * time.Millisecond}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
	if !errors.Is(err, ErrTimeout) || got != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	if stored := storedLimits(t, store); !stored.ReadAt.IsZero() || !stored.AttemptedAt.Equal(usageNow) {
		t.Fatalf("a timed out read stored %+v, want only the attempt", stored)
	}
}

// The grandchild opens the only write end of a FIFO and the script waits for
// it, so neither exits by itself. The test cancels only after the reader's
// open returns, the grandchild's sign that it runs; EOF then proves it was
// killed. Each wait has a local bound, and a failed test kills the grandchild
// and frees the FIFO reader.
func TestClaudeUsageCanceledDuringTheReadReapsItsChildren(t *testing.T) {
	const bound = time.Minute
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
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
		reports, err := state.ClaudeModelReports(ctx, ClaudeUsageOptions{Executable: exe, Timeout: time.Hour}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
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
	if stored := storedLimits(t, store); !stored.ReadAt.IsZero() || !stored.AttemptedAt.Equal(usageNow) {
		t.Fatalf("a canceled read stored %+v, want only the attempt", stored)
	}
}

func TestClaudeModelReportsThatCannotBeStoredAreGivenWithAStoreError(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	if err := os.MkdirAll(filepath.Join(store, "claude-model-limits.json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	exe, _ := fakeClaude(t, realUsage())
	got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
	if !errors.Is(err, ErrClaudeModelLimitsNotStored) || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow)}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// ply agent measures only when the attempt can be remembered: without the
// mark a failing measurement would start Claude Code at every call.
func TestClaudeModelReportsPacedDoNotMeasureWhenTheAttemptCannotBeStored(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	if err := os.MkdirAll(filepath.Join(store, "claude-model-limits.json", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	exe, log := fakeClaude(t, realUsage())
	got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge, nil)
	if err == nil || errors.Is(err, ErrClaudeModelLimitsNotStored) || got != nil || runsIn(t, log) != 0 {
		t.Fatalf("got %+v, %v after %d runs", got, err, runsIn(t, log))
	}
}

func TestClaudeModelReportsWithoutClaudeAreNone(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: filepath.Join(t.TempDir(), "claude")}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
	if err != nil || got != nil {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(store, "claude-model-limits.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("store: %v", err)
	}
}

func TestClaudeModelReportsFollowThePolicysModelIDs(t *testing.T) {
	state := State(t.TempDir())
	exe, _ := fakeClaude(t, realUsage())
	policy := DefaultPolicy()
	policy.Providers[SourceClaude] = map[string][]ModelChoice{LevelExpert: {{Model: "claude-fable-6-0", Effort: "high"}}, LevelStandard: {{Model: "claude-opus-5-5", Effort: "medium"}}}
	got, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, policy, usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
	if err != nil || len(got) != 1 || got[0].Model != "claude-fable-6-0" || *got[0].RemainingPercent != 40 {
		t.Fatalf("got %+v, %v", got, err)
	}
}

// recordedPoint is one call of the record function ClaudeModelReports got.
type recordedPoint struct {
	series string
	point  quotahistory.Point
}

func recorder(points *[]recordedPoint) func(string, quotahistory.Point) {
	return func(series string, p quotahistory.Point) { *points = append(*points, recordedPoint{series, p}) }
}

func TestClaudeModelReportsRecordAPointPerModelLimitOfEachNewRead(t *testing.T) {
	state := State(t.TempDir())
	exe, _ := fakeClaude(t, realUsage())
	var points []recordedPoint
	for i, c := range []struct {
		at     time.Duration
		points int
	}{{0, 1}, {5 * time.Minute, 1}, {11 * time.Minute, 2}} {
		if _, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow.Add(c.at), ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, recorder(&points)); err != nil {
			t.Fatal(err)
		}
		if len(points) != c.points {
			t.Fatalf("call %d: points %+v, want %d", i, points, c.points)
		}
	}
	for i, at := range []time.Time{usageNow, usageNow.Add(11 * time.Minute)} {
		if p := points[i]; p.series != "claude.model.fable" || !p.point.At.Equal(at) || p.point.Used != 60 || p.point.Limit != nil || p.point.ResetsAt == nil || !p.point.ResetsAt.Equal(fableReset) {
			t.Fatalf("point %d: %+v", i, p)
		}
	}
}

// The series ID becomes a directory name: a label that gives no valid ID
// gives no point and no error.
func TestClaudeModelReportsRecordNoPointForALabelThatNamesNoSeries(t *testing.T) {
	const reset = `"resets_at":"2026-12-13T15:59:59.783903+00:00"`
	state := State(t.TempDir())
	exe, _ := fakeClaude(t, usageAnswer(`{"rate_limits_available":true,"rate_limits":{"model_scoped":[`+
		`{"display_name":"Fable 5","utilization":60,`+reset+`},{"display_name":"../x","utilization":50,`+reset+`},{"display_name":"","utilization":40,`+reset+`},`+
		`{"display_name":"Nimbus-2","utilization":10,`+reset+`}]}}`))
	var points []recordedPoint
	if _, err := state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, recorder(&points)); err != nil {
		t.Fatal(err)
	}
	if len(points) != 1 || points[0].series != "claude.model.nimbus-2" || points[0].point.Used != 10 {
		t.Fatalf("points %+v", points)
	}
}

// ply agent (paced) measures when the read is ten minutes old, but not while
// an attempt is younger; choose and start (unpaced) measure whatever the
// attempt. A failed attempt keeps the last read for ply agent choose preview.
func TestClaudeModelReportsPacedWaitTenMinutesAfterAnAttempt(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	working, workingLog := fakeClaude(t, realUsage())
	failing, failingLog := fakeClaude(t, "printf '%s\n' garbage")
	var points []recordedPoint
	call := func(exe string, after time.Duration, measure ClaudeMeasure, maxAge time.Duration) ([]Report, error) {
		return state.ClaudeModelReports(context.Background(), ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow.Add(after), measure, maxAge, recorder(&points))
	}
	runs := func(step string, wantWorking, wantFailing int) {
		t.Helper()
		if w, f := runsIn(t, workingLog), runsIn(t, failingLog); w != wantWorking || f != wantFailing {
			t.Fatalf("%s: %d working and %d failing runs, want %d and %d", step, w, f, wantWorking, wantFailing)
		}
	}
	read := []Report{measuredFable(40, usageNow)}

	if got, err := call(working, 0, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge); err != nil || !reflect.DeepEqual(got, read) {
		t.Fatalf("first read: %+v %v", got, err)
	}
	if got, err := call(failing, 9*time.Minute, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge); err != nil || !reflect.DeepEqual(got, read) {
		t.Fatalf("fresh read: %+v %v", got, err)
	}
	runs("a fresh read", 1, 0)
	if got, err := call(failing, 10*time.Minute, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge); err == nil || got != nil {
		t.Fatalf("failed measurement: %+v %v", got, err)
	}
	runs("a read ten minutes old", 1, 1)
	stored := storedLimits(t, store)
	if !stored.AttemptedAt.Equal(usageNow.Add(10*time.Minute)) || !stored.ReadAt.Equal(usageNow) || len(stored.Limits) != 1 || stored.Limits[0].UsedPercent != 60 {
		t.Fatalf("after a failed attempt: %+v", stored)
	}
	if got, err := call(failing, 19*time.Minute, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge); err != nil || got != nil {
		t.Fatalf("paced nine minutes after an attempt: %+v %v", got, err)
	}
	runs("paced nine minutes after an attempt", 1, 1)
	if got, err := call(failing, 19*time.Minute, ClaudeMeasureNever, ClaudeModelLimitsAnyAge); err != nil || !reflect.DeepEqual(got, read) {
		t.Fatalf("the last read of any age after a failed attempt: %+v %v", got, err)
	}
	if got, err := call(failing, 19*time.Minute, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge); err == nil || got != nil {
		t.Fatalf("unpaced nine minutes after an attempt: %+v %v", got, err)
	}
	runs("unpaced nine minutes after an attempt", 1, 2)
	if got, err := call(working, 28*time.Minute, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge); err != nil || got != nil {
		t.Fatalf("paced nine minutes after the unpaced attempt: %+v %v", got, err)
	}
	runs("paced nine minutes after the unpaced attempt", 1, 2)
	if got, err := call(working, 29*time.Minute, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge); err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow.Add(29*time.Minute))}) {
		t.Fatalf("paced ten minutes after the attempt: %+v %v", got, err)
	}
	runs("paced ten minutes after the attempt", 2, 2)
	if len(points) != 2 || !points[1].point.At.Equal(usageNow.Add(29*time.Minute)) {
		t.Fatalf("points %+v, want one per successful read", points)
	}
}

// A file with only an attempt is valid: it holds ply agent back and gives no reports.
func TestClaudeModelReportsPacedWaitAfterAFirstAttemptThatFailed(t *testing.T) {
	state := State(t.TempDir())
	store := filepath.Dir(state.claudeModelLimitsPath())
	exe, log := fakeClaude(t, "printf '%s\n' garbage")
	options := ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}
	if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow, ClaudeMeasurePaced, ClaudeModelLimitsMaxAge, nil); err == nil || got != nil {
		t.Fatalf("failed measurement: %+v %v", got, err)
	}
	if stored := storedLimits(t, store); !stored.AttemptedAt.Equal(usageNow) || !stored.ReadAt.IsZero() {
		t.Fatalf("stored %+v", stored)
	}
	for _, c := range []struct {
		measure ClaudeMeasure
		maxAge  time.Duration
	}{{ClaudeMeasurePaced, ClaudeModelLimitsMaxAge}, {ClaudeMeasureNever, ClaudeModelLimitsAnyAge}} {
		if got, err := state.ClaudeModelReports(context.Background(), options, DefaultPolicy(), usageNow.Add(5*time.Minute), c.measure, c.maxAge, nil); err != nil || got != nil {
			t.Fatalf("measure %v: %+v %v", c.measure, got, err)
		}
	}
	if runs := runsIn(t, log); runs != 1 {
		t.Fatalf("%d runs, want the first attempt only", runs)
	}
}

func TestClaudeModelReportsKeepsReportsWhenLockReleaseFails(t *testing.T) {
	state := State(t.TempDir())
	exe, _ := fakeClaude(t, realUsage())
	acquire := acquireClaudeModelLimitsLock
	t.Cleanup(func() { acquireClaudeModelLimitsLock = acquire })
	releaseFailure := errors.New("lock close failed")
	acquireClaudeModelLimitsLock = func(path string) (*filelock.Lock, error) {
		return filelock.Acquire(path, filelock.Options{Fail: func(op string) error {
			if op == "lock-close" {
				return releaseFailure
			}
			return nil
		}})
	}
	var warnings strings.Builder
	options := ClaudeUsageOptions{Executable: exe, Timeout: time.Minute, Warnings: &warnings}
	got, err := state.ClaudeModelReports(t.Context(), options, DefaultPolicy(), usageNow, ClaudeMeasureUnpaced, ClaudeModelLimitsMaxAge, nil)
	if err != nil || !reflect.DeepEqual(got, []Report{measuredFable(40, usageNow)}) {
		t.Fatalf("measurement with failed lock release: %+v, %v", got, err)
	}
	if warning := warnings.String(); strings.Count(warning, "\n") != 1 || !strings.HasPrefix(warning, "warning: ") || !strings.Contains(warning, releaseFailure.Error()) {
		t.Fatalf("warnings %q, want one release warning", warning)
	}
}

// The test holds the lock of the measurement, so the call waits in it after
// its first look at the store. What the test then stores is what another call
// that held the lock would have stored, with that call's later clock.
func TestClaudeModelReportsWaitingForTheLockUseWhatWasStoredMeanwhile(t *testing.T) {
	const bound = time.Minute
	later := usageNow.Add(time.Second)
	newRead := `{"attempted_at":"2026-12-11T21:40:01Z","read_at":"2026-12-11T21:40:01Z","limits":[{"label":"Fable","used_percent":25,"resets_at":"2026-12-13T15:59:59.783903Z"}]}`
	newAttempt := `{"attempted_at":"2026-12-11T21:40:01Z"}`
	type result struct {
		reports []Report
		err     error
	}
	for name, c := range map[string]struct {
		measure  ClaudeMeasure
		stored   string // stored while the call waits; "" cancels the call instead
		want     []Report
		runs     int
		canceled bool
	}{
		"unpaced uses the new read":           {ClaudeMeasureUnpaced, newRead, []Report{measuredFable(75, later)}, 0, false},
		"paced uses the new read":             {ClaudeMeasurePaced, newRead, []Report{measuredFable(75, later)}, 0, false},
		"paced waits after the new attempt":   {ClaudeMeasurePaced, newAttempt, nil, 0, false},
		"unpaced measures after the attempt":  {ClaudeMeasureUnpaced, newAttempt, []Report{measuredFable(40, usageNow)}, 1, false},
		"canceled while waiting never starts": {ClaudeMeasurePaced, "", nil, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			state := State(t.TempDir())
			store := filepath.Dir(state.claudeModelLimitsPath())
			exe, log := fakeClaude(t, realUsage())
			if err := os.MkdirAll(store, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(store, "claude-model-limits.json")
			held, err := filelock.Acquire(path+".lock", filelock.Options{})
			if err != nil {
				t.Fatal(err)
			}
			release := func() {
				if held != nil {
					_ = held.Release()
					held = nil
				}
			}
			t.Cleanup(release)
			acquire, waiting := acquireClaudeModelLimitsLock, make(chan struct{})
			t.Cleanup(func() { acquireClaudeModelLimitsLock = acquire })
			acquireClaudeModelLimitsLock = func(path string) (*filelock.Lock, error) {
				close(waiting)
				return acquire(path)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan result, 1)
			go func() {
				reports, err := state.ClaudeModelReports(ctx, ClaudeUsageOptions{Executable: exe, Timeout: time.Minute}, DefaultPolicy(), usageNow, c.measure, ClaudeModelLimitsMaxAge, nil)
				done <- result{reports, err}
			}()
			select {
			case <-waiting:
			case r := <-done:
				t.Fatalf("the call ended without the lock: %+v, %v", r.reports, r.err)
			case <-time.After(bound):
				t.Fatal("the call never asked for the lock")
			}
			if c.stored == "" {
				cancel()
			} else if err := os.WriteFile(path, []byte(c.stored), 0o600); err != nil {
				t.Fatal(err)
			}
			release()
			var r result
			select {
			case r = <-done:
			case <-time.After(bound):
				t.Fatal("the call did not end after the lock was released")
			}
			if (r.err != nil) != c.canceled || (c.canceled && !errors.Is(r.err, context.Canceled)) || !reflect.DeepEqual(r.reports, c.want) {
				t.Fatalf("got %+v, %v", r.reports, r.err)
			}
			if runs := runsIn(t, log); runs != c.runs {
				t.Fatalf("%d runs, want %d", runs, c.runs)
			}
			if c.canceled {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a call canceled before it measured stored an attempt: %v", err)
				}
			}
		})
	}
}
