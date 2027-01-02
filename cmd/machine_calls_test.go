package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/calls"
	"github.com/devdimensionlab/plybuild/internal/loop"
)

func callsEnvironment(t *testing.T) string {
	t.Helper()
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	for _, name := range []string{"PLY_CALLER", "PLY_LOOP_RUN_ID", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID"} {
		t.Setenv(name, "")
	}
	return filepath.Join(state, filepath.FromSlash(calls.Dir))
}

func executeRootWith(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	RootCmd.SetOut(&out)
	RootCmd.SetErr(&errOut)
	RootCmd.SetArgs(args)
	t.Cleanup(func() { RootCmd.SetOut(nil); RootCmd.SetErr(nil); RootCmd.SetArgs(nil) })
	err := ExecuteE()
	return out.String(), errOut.String(), err
}

func readCallLines(t *testing.T, dir string) []calls.Line {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var lines []calls.Line
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			var line calls.Line
			if err := json.Unmarshal([]byte(row), &line); err != nil {
				t.Fatalf("%v: %s", err, row)
			}
			lines = append(lines, line)
		}
	}
	return lines
}

func TestEveryRunOfPlyAppendsOneCallLineWithoutArguments(t *testing.T) {
	dir := callsEnvironment(t)
	t.Setenv("PLY_CALLER", "plyapp-server")
	before := time.Now().UTC().Truncate(time.Second)
	out, _, err := executeRootWith(t, "version", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	lines := readCallLines(t, dir)
	if len(lines) != 1 {
		t.Fatalf("lines %+v", lines)
	}
	line := lines[0]
	if line.Command != "version" || line.Caller != "env:plyapp-server" || line.Exit != 0 || line.Error != nil || line.StdoutBytes != int64(len(out)) || line.StdoutBytes == 0 || line.At.Before(before) || line.DurationMS < 0 {
		t.Fatalf("line %+v, stdout %d bytes", line, len(out))
	}
	data, err := os.ReadFile(filepath.Join(dir, line.At.Format("2006-01-02")+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "json") {
		t.Fatalf("the line holds a flag value: %s", data)
	}
}

func TestCallLineHasTheExitAndErrorCodeOfTheRun(t *testing.T) {
	dir := callsEnvironment(t)
	_, _, err := executeRootWith(t, "machine", "calls", "--since", "secret-value")
	if err == nil {
		t.Fatal("accepted an invalid --since")
	}
	lines := readCallLines(t, dir)
	if len(lines) != 1 || lines[0].Command != "machine calls" || lines[0].Exit != ExitCode(err) || lines[0].Exit == 0 || lines[0].Error == nil || *lines[0].Error != "invalid_arguments" || lines[0].Caller != calls.Owner {
		t.Fatalf("lines %+v for %v", lines, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, lines[0].At.Format("2006-01-02")+".jsonl"))
	if strings.Contains(string(data), "secret-value") {
		t.Fatalf("the line holds an argument: %s", data)
	}
}

func TestCallerIsTheLoopRunOrTheSession(t *testing.T) {
	for _, c := range []struct{ name, value, want string }{
		{"PLY_LOOP_RUN_ID", "run1", "loop-run:run1"},
		{"CLAUDE_CODE_SESSION_ID", "s1", "claude:s1"},
		{"CODEX_THREAD_ID", "t1", "codex:t1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := callsEnvironment(t)
			t.Setenv(c.name, c.value)
			if _, _, err := executeRootWith(t, "version"); err != nil {
				t.Fatal(err)
			}
			if lines := readCallLines(t, dir); len(lines) != 1 || lines[0].Caller != c.want {
				t.Fatalf("lines %+v", lines)
			}
		})
	}
}

func TestAFailedCallWriteWarnsAndKeepsTheResult(t *testing.T) {
	state := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	callsEnvironment(t)
	t.Setenv("XDG_STATE_HOME", state)
	out, errOut, err := executeRootWith(t, "version")
	if err != nil || out == "" {
		t.Fatalf("version gave %q, %v", out, err)
	}
	if strings.Count(errOut, "\n") != 1 || !strings.HasPrefix(errOut, "warning: ") {
		t.Fatalf("stderr %q", errOut)
	}
	_, errOut, err = executeRootWith(t, "machine", "calls", "--bucket", "0m")
	if err == nil || ExitCode(err) != 1 || !strings.Contains(errOut, "warning: ") || !strings.Contains(errOut, "Error: invalid_arguments") {
		t.Fatalf("failing run gave %v, %q", err, errOut)
	}
}

func TestMachineCallsWarnsWhenConversionFailsAfterLoggingTheCall(t *testing.T) {
	dir := callsEnvironment(t)
	started := time.Date(2027, 1, 2, 0, 10, 0, 0, time.UTC)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-31.jsonl"), []byte("not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	RootCmd.SetErr(&stderr)
	t.Cleanup(func() { RootCmd.SetErr(nil) })

	recordCall(started, nil, nil, 123)

	var line calls.Line
	data, err := os.ReadFile(filepath.Join(dir, "2027-01-02.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &line); err != nil || !line.At.Equal(started) || line.StdoutBytes != 123 {
		t.Fatalf("saved call %+v, %v", line, err)
	}
	want := "warning: the call was logged, but older days could not be fully converted:"
	if !strings.HasPrefix(stderr.String(), want) || !strings.Contains(stderr.String(), "2026-12-31.jsonl") {
		t.Fatalf("stderr %q, want %q and the failed day", stderr.String(), want)
	}
}

func TestMachineCallsNamesCallersFromTheRegisterAndLoopRuns(t *testing.T) {
	newAssignmentWorkspace(t)
	dir := callsEnvironment(t)
	registerPost(t, agentregister.Record{Actor: "claude:s1", Name: "kall-logg-bygg", Project: "a"})
	writeLoopRun(t, "nightly", loop.OK, false)
	at := time.Now().UTC().Add(-time.Hour)
	for _, line := range []calls.Line{
		{At: at, Command: "backlog list", Caller: "claude:s1", DurationMS: 10},
		{At: at, Command: "backlog list", Caller: "claude:unknown", DurationMS: 10},
		{At: at, Command: "loop run", Caller: "loop-run:" + loopRunID, DurationMS: 10},
		{At: at, Command: "loop run", Caller: "loop-run:zzzzzzzzzzzzzzzzzzzzzzzzzz", DurationMS: 10},
		{At: at, Command: "version", Caller: "env:plyapp", DurationMS: 10},
		{At: at, Command: "version", Caller: calls.Owner, DurationMS: 10},
	} {
		if _, err := calls.Append(dir, line); err != nil {
			t.Fatal(err)
		}
	}
	out, _, err := executeRootWith(t, "machine", "calls", "--since", "24h", "--bucket", "30m", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var report calls.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got := map[string]int{}
	for _, b := range report.Buckets {
		got[b.Caller] += b.Calls
	}
	want := map[string]int{"kall-logg-bygg": 1, "claude:unknown": 1, "loop:nightly": 1, "loop": 1, "plyapp": 1, "owner": 1}
	if len(got) != len(want) {
		t.Fatalf("callers %v, want %v", got, want)
	}
	for caller, n := range want {
		if got[caller] != n {
			t.Fatalf("callers %v, want %v", got, want)
		}
	}
	if report.Kind != calls.Kind || report.BucketMinutes != 30 {
		t.Fatalf("report %+v", report)
	}
	if from, err := time.Parse(time.RFC3339, report.From); err != nil || time.Since(from) < 23*time.Hour {
		t.Fatalf("from %q", report.From)
	}
}

func TestMachineCallsReadsTheChosenPeriodAndBucket(t *testing.T) {
	now := time.Date(2026, 12, 31, 14, 7, 0, 0, time.UTC)
	var gotFrom, gotTo time.Time
	var gotBucket time.Duration
	run := func(args ...string) (string, error) {
		c := newMachineCallsCommand(func(from, to time.Time, bucket time.Duration) (calls.Report, error) {
			gotFrom, gotTo, gotBucket = from, to, bucket
			return calls.Read(t.TempDir(), from, to, bucket, calls.Names{}), nil
		}, func() time.Time { return now })
		c.SilenceUsage, c.SilenceErrors = true, true
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetArgs(args)
		err := c.Execute()
		return out.String(), err
	}
	out, err := run("--since", "2h", "--bucket", "90m")
	if err != nil {
		t.Fatal(err)
	}
	if !gotTo.Equal(now) || !gotFrom.Equal(now.Add(-2*time.Hour)) || gotBucket != 90*time.Minute {
		t.Fatalf("read %v %v %v", gotFrom, gotTo, gotBucket)
	}
	if !strings.Contains(out, "90m") {
		t.Fatalf("text %q", out)
	}
	for _, args := range [][]string{{"--since", "0s"}, {"--since", "x"}, {"--bucket", "90s"}, {"--bucket", "15m"}, {"--bucket", "45m"}, {"--bucket", "-30m"}, {"--format", "yaml"}} {
		if _, err := run(args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
}
