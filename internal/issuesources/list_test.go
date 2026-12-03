package issuesources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/pkg/config"
)

func TestIssueSourcesProcessOutcomes(t *testing.T) {
	for _, tc := range []struct{ mode, code string }{
		{"ok", ""}, {"auth", "auth"}, {"exit-1-with-ok", "source_invalid"}, {"exit-0-with-error", "source_invalid"},
		{"exit-2-with-error", "source_invalid"}, {"empty", "source_invalid"}, {"invalid-issue", "source_invalid"},
		{"stdout-at-limit", ""}, {"stdout-over-limit", "source_invalid"}, {"missing", "source_missing"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			source := syntheticSource(t, "demo", tc.mode)
			if tc.mode == "missing" {
				source.Command = []string{filepath.Join(t.TempDir(), "missing")}
			}
			got := listIssues(t.Context(), []config.IssueSourceConfig{source}, testIssueRun(t))
			if tc.code == "" {
				if got.Status != "ok" || len(got.Issues) != 1 || got.Sources[0].Error != nil {
					t.Fatalf("result %+v", got)
				}
				return
			}
			row := got.Sources[0]
			if got.Status != "error" || len(got.Issues) != 0 || row.Error == nil || row.Error.Code != tc.code {
				t.Fatalf("result %+v source error %+v", got, row.Error)
			}
			if tc.mode == "auth" && row.Error.Description != "Please sign in" {
				t.Fatalf("source error %+v", row.Error)
			}
		})
	}
}

func TestIssueSourcesRunInParallelAndKeepOrder(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "signal")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	got := listIssues(t.Context(), []config.IssueSourceConfig{
		syntheticSource(t, "first", "await", fifo),
		syntheticSource(t, "second", "signal", fifo),
		syntheticSource(t, "third", "ok"),
	}, testIssueRun(t))
	if got.Status != "ok" || len(got.Issues) != 2 || got.Issues[0].Source != "first" || got.Issues[1].Source != "third" {
		t.Fatalf("wrong issue order or parallel result: %+v", got)
	}
	for i, name := range []string{"first", "second", "third"} {
		if got.Sources[i].Name != name {
			t.Fatalf("source order %+v", got.Sources)
		}
	}
	if got.Sources[1].Error == nil || got.Sources[1].Error.Code != "auth" {
		t.Fatalf("wrong source error: %+v", got.Sources[1].Error)
	}
}

func TestIssueSourceDeadlineKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	readyPath, blockPath := filepath.Join(dir, "ready"), filepath.Join(dir, "block")
	for _, path := range []string{readyPath, blockPath} {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("ISSUE_TEST_READY", readyPath)
	t.Setenv("ISSUE_TEST_BLOCK", blockPath)
	// The child keeps a private descriptor open until group cleanup. The
	// parent closes stdout before waiting, so the deadline must cover Wait.
	source := config.IssueSourceConfig{Name: "demo", Command: []string{"/bin/sh", "-c", `
		exec 1>&-
		/bin/sh -c 'exec 3>"$ISSUE_TEST_READY"; echo ready >&3; read x < "$ISSUE_TEST_BLOCK"' &
		wait
	`}}
	guard, cancelGuard := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelGuard()
	ctx, cancel := context.WithCancelCause(guard)
	defer cancel(nil)
	childClosed := make(chan error, 1)
	go func() {
		ready, err := os.Open(readyPath)
		if err != nil {
			childClosed <- err
			return
		}
		defer ready.Close()
		var buffer [6]byte
		if _, err := io.ReadFull(ready, buffer[:]); err != nil || string(buffer[:]) != "ready\n" {
			childClosed <- fmt.Errorf("child readiness = %q, err = %v", buffer, err)
			return
		}
		cancel(context.DeadlineExceeded)
		if n, err := ready.Read(buffer[:]); n != 0 || err != io.EOF {
			childClosed <- fmt.Errorf("child pipe read = %d, err = %v", n, err)
			return
		}
		childClosed <- nil
	}()
	run := testIssueRun(t)
	got := listIssues(ctx, []config.IssueSourceConfig{source}, run)
	if got.Sources[0].Error == nil || got.Sources[0].Error.Code != "timeout" {
		t.Fatalf("deadline did not report timeout: %+v", got)
	}
	select {
	case err := <-childClosed:
		if err != nil {
			t.Fatal(err)
		}
	case <-guard.Done():
		t.Fatal("child did not announce readiness and close its descriptor")
	}
}

func TestIssueSourcesRememberAndClearRateLimits(t *testing.T) {
	run := testIssueRun(t)
	now := run.now()
	run.now = func() time.Time { return now }
	until := now.Add(time.Hour)
	argv := []config.IssueSourceConfig{
		syntheticSource(t, "first", "rate", until.Format(time.RFC3339)),
		syntheticSource(t, "second", "rate", until.Format(time.RFC3339)),
		syntheticSource(t, "no-retry", "rate"),
	}
	if _, err := os.Stat(run.statePath); !os.IsNotExist(err) {
		t.Fatalf("initial state exists: %v", err)
	}
	first := listIssues(t.Context(), argv, run)
	for _, row := range first.Sources {
		if row.Error == nil || row.Error.Code != "rate_limited" || row.Error.Description != "Fixture rate limit" {
			t.Fatalf("rate limit was not forwarded: %+v", row.Error)
		}
	}
	assertRateLimitState(t, run.statePath, map[string]time.Time{"first": until, "second": until})
	argv = []config.IssueSourceConfig{
		syntheticSource(t, "first", "ok"), syntheticSource(t, "second", "ok"), syntheticSource(t, "no-retry", "ok"),
	}
	blocked := listIssues(t.Context(), argv, run)
	for _, row := range blocked.Sources[:2] {
		if row.Status != "error" || row.DurationMS != 0 || row.Error == nil || row.Error.Code != "rate_limited" ||
			row.Error.RetryAfter == nil || *row.Error.RetryAfter != until.Format(time.RFC3339) {
			t.Fatalf("rate limit not applied: %+v error %+v", row, row.Error)
		}
	}
	if len(blocked.Issues) != 1 || blocked.Issues[0].Source != "no-retry" {
		t.Fatalf("unexpected blocked issues: %+v", blocked.Issues)
	}
	now = until
	if expired := listIssues(t.Context(), argv[:1], run); expired.Status != "ok" || len(expired.Issues) != 1 {
		t.Fatalf("did not retry expired source: %+v", expired)
	}
	assertRateLimitState(t, run.statePath, map[string]time.Time{"second": until})
}

func assertRateLimitState(t *testing.T, path string, want map[string]time.Time) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]time.Time
	if err := json.Unmarshal(data, &got); err != nil || len(got) != len(want) {
		t.Fatalf("state %s, %v", data, err)
	}
	for name, value := range want {
		if !got[name].Equal(value) {
			t.Fatalf("state %s, want %v", data, want)
		}
	}
}

func testIssueRun(t *testing.T) issueRun {
	return issueRun{
		now:       func() time.Time { return time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC) },
		timeout:   5 * time.Second,
		statePath: filepath.Join(t.TempDir(), "ply", "issue-sources-rate-limit.json"),
	}
}

func syntheticSource(t *testing.T, name, mode string, args ...string) config.IssueSourceConfig {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return config.IssueSourceConfig{Name: name, Command: append([]string{binary, "-test.run=^TestIssueSourceFixture$", "--", mode}, args...)}
}

func TestIssueSourceFixture(t *testing.T) {
	_, args, ok := strings.Cut(strings.Join(os.Args[1:], "\x00"), "\x00--\x00")
	if !ok {
		return
	}
	argv := strings.Split(args, "\x00")
	good := successHeader + `,"issues":[` + validIssue + `]}`
	auth := errorHeader + `{"code":"auth","description":"Please sign in"}}`
	fmt.Fprintln(os.Stderr, "fixture-only stderr")
	exit := 0
	switch argv[0] {
	case "ok":
		fmt.Print(good)
	case "auth", "exit-0-with-error", "exit-2-with-error":
		fmt.Print(auth)
		exit = map[string]int{"auth": 1, "exit-2-with-error": 2}[argv[0]]
	case "exit-1-with-ok":
		fmt.Print(good)
		exit = 1
	case "invalid-issue":
		fmt.Print(successHeader + `,"issues":[` + validIssue + `,{}]}`)
	case "stdout-at-limit", "stdout-over-limit":
		fmt.Print(good)
		padding := 4*1024*1024 - len(good)
		if argv[0] == "stdout-over-limit" {
			padding++
		}
		os.Stdout.Write(bytes.Repeat([]byte(" "), padding))
	case "rate":
		retry := "null"
		if len(argv) > 1 {
			retry = fmt.Sprintf("%q", argv[1])
		}
		fmt.Print(errorHeader + `{"code":"rate_limited","description":"Fixture rate limit","retry_after":` + retry + "}}")
		exit = 1
	case "await":
		f, err := os.Open(argv[1])
		if err != nil {
			os.Exit(9)
		}
		var token [1]byte
		if _, err := f.Read(token[:]); err != nil || token[0] != 'x' {
			os.Exit(9)
		}
		f.Close()
		fmt.Print(good)
	case "signal":
		f, err := os.OpenFile(argv[1], os.O_WRONLY, 0)
		if err != nil {
			os.Exit(9)
		}
		if _, err := f.WriteString("x"); err != nil {
			os.Exit(9)
		}
		f.Close()
		fmt.Print(auth)
		exit = 1
	}
	os.Exit(exit)
}
