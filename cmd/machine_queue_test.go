//go:build !windows

package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/spf13/cobra"
)

type machineQueueRun struct {
	stdout, stderr string
	exits          []int
	// timeouts holds each timeout the run waited for, with the jobs running and
	// the stdout of the command when it began.
	timeouts []string
	err      error
}

// runMachineQueue runs ply machine run or queue on the queue in dir at a fixed time.
func runMachineQueue(t *testing.T, command func(machineQueue) *cobra.Command, dir, stdin string, args ...string) machineQueueRun {
	t.Helper()
	var run machineQueueRun
	// The command's output is copied by goroutines of exec while ply writes its own lines.
	var out, errOut lockedBuffer
	c := command(machineQueue{
		dir:   func() (string, error) { return dir, nil },
		now:   func() time.Time { return time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC) },
		actor: func() string { return "plyapp-dev" },
		poll:  time.Millisecond,
		exit:  func(code int) { run.exits = append(run.exits, code) },
		after: func(d time.Duration) <-chan time.Time {
			queue, err := machine.ReadQueue(dir, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			// A timer begun before the command started finds no output; the minute only ends a test that would hang.
			for deadline := time.Now().Add(time.Minute); out.String() == "" && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			run.timeouts = append(run.timeouts, fmt.Sprintf("%s with %s running and %q on stdout", d, queueRunning(queue), out.String()))
			expired := make(chan time.Time)
			close(expired)
			return expired
		},
	})
	c.SilenceUsage, c.SilenceErrors = true, true // as ExecuteE sets on the root
	c.SetIn(strings.NewReader(stdin))
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SetArgs(args)
	run.err = c.Execute()
	run.stdout, run.stderr = out.String(), errOut.String()
	return run
}

func TestMachineRunRejectsBadArgumentsBeforeItTouchesTheQueue(t *testing.T) {
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no kind":          {[]string{"--", "true"}, "invalid_arguments: --kind must be 1 to 32 lower-case letters, digits and hyphens, and not begin with a hyphen"},
		"invalid kind":     {[]string{"--kind", "Go_Test", "--", "true"}, "invalid_arguments: --kind must be 1 to 32 lower-case letters, digits and hyphens, and not begin with a hyphen"},
		"invalid estimate": {[]string{"--kind", "go-test", "--estimate", "soon", "--", "true"}, "invalid_arguments: --estimate must be a duration of at least one second, such as 20m"},
		"no estimate":      {[]string{"--kind", "go-test", "--estimate", "0s", "--", "true"}, "invalid_arguments: --estimate must be a duration of at least one second, such as 20m"},
		"invalid timeout":  {[]string{"--kind", "go-test", "--timeout", "later", "--", "true"}, "invalid_arguments: --timeout must be a duration of at least one second, such as 15m"},
		"short timeout":    {[]string{"--kind", "go-test", "--timeout", "500ms", "--", "true"}, "invalid_arguments: --timeout must be a duration of at least one second, such as 15m"},
		"no command":       {[]string{"--kind", "go-test", "--"}, "invalid_arguments: give the command to run after --"},
		"only flags":       {[]string{"--kind", "go-test"}, "invalid_arguments: give the command to run after --"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "queue")
			run := runMachineQueue(t, newMachineRunCommand, dir, "", tc.args...)
			if run.err == nil || run.err.Error() != tc.want {
				t.Fatalf("error %v, want %s", run.err, tc.want)
			}
			if _, err := os.Stat(dir); err == nil {
				t.Fatal("the queue directory was created")
			}
			if run.stdout != "" || run.stderr != "" || len(run.exits) != 0 {
				t.Fatalf("stdout %q, stderr %q, exits %v", run.stdout, run.stderr, run.exits)
			}
		})
	}
}

func TestMachineRunRunsTheCommandAsTheQueuedJobAndEndsWithItsExitCode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	wd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(wd)
	t.Setenv("PLYTEST_QUEUE_VALUE", "from the environment")
	// The command copies stdin, shows its environment and directory, and then its own job in the queue.
	run := runMachineQueue(t, newMachineRunCommand, dir, "from stdin\n", "--kind", "go-test", "--estimate", "2m", "--",
		"/bin/sh", "-c", `cat; echo "$PLYTEST_QUEUE_VALUE"; pwd -P; echo to stderr >&2; cat "$1"/*.json; exit 7`, "sh", dir)
	if run.err != nil {
		t.Fatal(run.err)
	}
	if !reflect.DeepEqual(run.exits, []int{7}) || len(run.timeouts) != 0 {
		t.Fatalf("exits %v, want the 7 of the command; timeouts %v, want none", run.exits, run.timeouts)
	}
	if want := "ply machine run: starting after waiting 0s\nto stderr\n"; run.stderr != want {
		t.Fatalf("stderr %q, want %q", run.stderr, want)
	}
	lines := strings.SplitN(run.stdout, "\n", 4)
	if len(lines) != 4 || !reflect.DeepEqual(lines[:3], []string{"from stdin", "from the environment", wd}) {
		t.Fatalf("stdout %q", run.stdout)
	}
	var job map[string]any
	if err := json.Unmarshal([]byte(lines[3]), &job); err != nil {
		t.Fatalf("job file %q: %v", lines[3], err)
	}
	want := map[string]any{"state": "running", "kind": "go-test", "agent": "plyapp-dev", "cwd": wd, "pid": float64(os.Getpid()), "estimate_seconds": float64(120),
		"queued_at": "2026-12-25T21:00:00Z", "started_at": "2026-12-25T21:00:00Z", "short_slot": false}
	if !reflect.DeepEqual(job, want) {
		t.Fatalf("job %v, want %v", job, want)
	}
	if left, err := filepath.Glob(filepath.Join(dir, "*.json")); err != nil || len(left) != 0 {
		t.Fatalf("job files left: %v, %v", left, err)
	}

	run = runMachineQueue(t, newMachineRunCommand, dir, "", "--kind", "go-test", "/bin/sh", "-c", "echo $1", "sh", "--kind")
	if run.err != nil || len(run.exits) != 0 || run.stdout != "--kind\n" {
		t.Fatalf("a command that succeeds: error %v, exits %v, stdout %q", run.err, run.exits, run.stdout)
	}
	if records := completedMachineJobs(t, dir); len(records) != 2 ||
		records[0]["exit_code"] != float64(0) || records[1]["exit_code"] != float64(7) ||
		records[0]["repo"] != nil || records[0]["commit"] != nil {
		t.Fatalf("completed jobs: %v", records)
	}
}

func TestMachineRunRecordsTheGitHeadAndCleanWorkingCopyFromBeforeTheCommand(t *testing.T) {
	root := physicalTempDir(t)
	loopGit(t, root, "init", "-q")
	loopGit(t, root, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "initial", "--allow-empty")
	head := loopGit(t, root, "rev-parse", "HEAD")
	cwd := filepath.Join(root, "subdir")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(cwd)
	dir := filepath.Join(t.TempDir(), "queue")
	command := []string{"git", "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "second commit", "--allow-empty"}
	run := runMachineQueue(t, newMachineRunCommand, dir, "", append([]string{"--kind", "go-test", "--"}, command...)...)
	if run.err != nil || len(run.exits) != 0 || loopGit(t, root, "rev-parse", "HEAD") == head {
		t.Fatalf("command did not advance HEAD: %+v", run)
	}
	records := completedMachineJobs(t, dir)
	commandJSON, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	var wantCommand []any
	if err := json.Unmarshal(commandJSON, &wantCommand); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"kind": "go-test", "agent": "plyapp-dev", "cwd": cwd, "repo": root, "commit": head, "clean": true, "command": wantCommand,
		"exit_code": float64(0), "started_at": "2026-12-25T21:00:00Z", "ended_at": "2026-12-25T21:00:00Z",
	}
	if len(records) != 1 || !reflect.DeepEqual(records[0], want) {
		t.Fatalf("completed jobs %v, want %v", records, want)
	}
	if err := os.WriteFile(filepath.Join(root, "untracked"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if run := runMachineQueue(t, newMachineRunCommand, dir, "", "--kind", "go-test", "--", "true"); run.err != nil || len(run.exits) != 0 {
		t.Fatalf("a job in a changed working copy: %+v", run)
	}
	if records := completedMachineJobs(t, dir); len(records) != 2 || records[0]["clean"] != false || records[0]["commit"] == nil {
		t.Fatalf("completed jobs in a changed working copy: %v", records)
	}
	text := runMachineQueue(t, newMachineQueueCommand, dir, "", "--completed")
	for _, field := range []string{cwd, root, head, "plyapp-dev", "exit 0", `"second commit"`, "2026-12-25T21:00:00Z"} {
		if text.err != nil || !strings.Contains(text.stdout, field) {
			t.Fatalf("completed jobs text missing %q: %+v", field, text)
		}
	}
}

func completedMachineJobs(t *testing.T, dir string) []map[string]any {
	t.Helper()
	run := runMachineQueue(t, newMachineQueueCommand, dir, "", "--completed", "--format", "json")
	if run.err != nil {
		t.Fatal(run.err)
	}
	var doc struct {
		Jobs []map[string]any `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(run.stdout), &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Jobs
}

func TestMachineRunTimeoutCountsFromTheStartOfTheCommandAndEndsWith124(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "queue")
	run := runMachineQueue(t, newMachineRunCommand, dir, "", "--kind", "go-test", "--timeout", "15m", "--", "/bin/sh", "-c", "echo started; exec sleep 600")
	if run.err != nil || !reflect.DeepEqual(run.exits, []int{124}) {
		t.Fatalf("error %v, exits %v, want 124", run.err, run.exits)
	}
	if want := []string{`15m0s with go-test running and "started\n" on stdout`, `10s with go-test running and "started\n" on stdout`}; !reflect.DeepEqual(run.timeouts, want) {
		t.Fatalf("timeouts %v, want %v", run.timeouts, want)
	}
	if want := "ply machine run: starting after waiting 0s\nply machine run: the command ran past --timeout 15m0s; stopping it\n"; run.stderr != want {
		t.Fatalf("stderr %q, want %q", run.stderr, want)
	}
	if left, err := filepath.Glob(filepath.Join(dir, "*.json")); err != nil || len(left) != 0 {
		t.Fatalf("job files left: %v, %v", left, err)
	}
	if records := completedMachineJobs(t, dir); len(records) != 1 || records[0]["exit_code"] != float64(124) {
		t.Fatalf("completed jobs: %v", records)
	}
}

func queueRunning(q machine.Queue) string {
	var kinds []string
	for _, j := range q.Running {
		kinds = append(kinds, j.Kind)
	}
	return strings.Join(kinds, ",")
}

func TestMachineRunReportsTheShortSlotOnStderr(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join(t.TempDir(), "queue")
	at := time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC)
	for _, kind := range []string{"playwright", "go-test"} {
		place, _, err := machine.JoinQueue(dir, machine.JobRequest{Kind: kind, PID: 1, Estimate: 20 * time.Minute}, at)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = place.Leave() })
	}
	run := runMachineQueue(t, newMachineRunCommand, dir, "", "--kind", "screenshots", "--estimate", "5m", "--", "/bin/sh", "-c", ":")
	if want := "ply machine run: starting after waiting 0s (short slot)\n"; run.err != nil || run.stderr != want {
		t.Fatalf("stderr %q, error %v, want %q", run.stderr, run.err, want)
	}
}

func TestMachineQueueShowsRunningAndWaitingJobs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	if run := runMachineQueue(t, newMachineQueueCommand, dir, ""); run.err != nil || run.stdout != "Heavy jobs: 0 of 3 running, 0 waiting\n" {
		t.Fatalf("empty queue: %q, %v", run.stdout, run.err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("the queue directory was created")
	}

	at := time.Date(2026, 12, 25, 20, 58, 0, 0, time.UTC)
	for i, r := range []machine.JobRequest{
		{Kind: "playwright", Agent: "plyapp-dev", Cwd: "/w/plyapp/epic", PID: 41, Estimate: 20 * time.Minute},
		{Kind: "playwright", PID: 42},
		{Kind: "delivery", Agent: "machine-queue", Repo: "/w/ply/main", PID: 43},
		{Kind: "vite", PID: 44, Estimate: 4 * time.Minute},
	} {
		place, _, err := machine.JoinQueue(dir, r, at.Add(time.Duration(i)*30*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		defer place.Leave()
	}
	wantJSON := `{"kind":"MachineQueue@1","schema_version":1,"observed_at":"2026-12-25T21:00:00Z","max_running":3,` +
		`"running":[{"kind":"playwright","agent":"plyapp-dev","cwd":"/w/plyapp/epic","repo":null,"pid":41,"estimate_seconds":1200,"queued_at":"2026-12-25T20:58:00Z","started_at":"2026-12-25T20:58:00Z","waited_seconds":0,"short_slot":false},` +
		`{"kind":"delivery","agent":"machine-queue","cwd":null,"repo":"/w/ply/main","pid":43,"estimate_seconds":null,"queued_at":"2026-12-25T20:59:00Z","started_at":"2026-12-25T20:59:00Z","waited_seconds":0,"short_slot":false},` +
		`{"kind":"vite","agent":null,"cwd":null,"repo":null,"pid":44,"estimate_seconds":240,"queued_at":"2026-12-25T20:59:30Z","started_at":"2026-12-25T20:59:30Z","waited_seconds":0,"short_slot":true}],` +
		`"waiting":[{"kind":"playwright","agent":null,"cwd":null,"repo":null,"pid":42,"estimate_seconds":null,"queued_at":"2026-12-25T20:58:30Z","started_at":null,"waited_seconds":90,"short_slot":false}],` +
		`"unreadable":[]}` + "\n"
	if run := runMachineQueue(t, newMachineQueueCommand, dir, "", "--format", "json"); run.err != nil || run.stdout != wantJSON {
		t.Fatalf("json %v\n%s\nwant\n%s", run.err, run.stdout, wantJSON)
	}
	wantText := "Heavy jobs: 3 of 3 running, 1 waiting\n" +
		"  running  playwright  agent plyapp-dev  pid 41  estimate 20m0s  since 2026-12-25T20:58:00Z  waited 0s\n" +
		"  running  delivery  agent machine-queue  pid 43  repo /w/ply/main  since 2026-12-25T20:59:00Z  waited 0s\n" +
		"  running  vite  pid 44  estimate 4m0s  since 2026-12-25T20:59:30Z  waited 0s  short slot\n" +
		"  waiting  playwright  pid 42  since 2026-12-25T20:58:30Z  waited 1m30s\n"
	if run := runMachineQueue(t, newMachineQueueCommand, dir, ""); run.err != nil || run.stdout != wantText {
		t.Fatalf("text %v\n%s\nwant\n%s", run.err, run.stdout, wantText)
	}
	if run := runMachineQueue(t, newMachineQueueCommand, dir, "", "--format", "yaml"); run.err == nil || run.err.Error() != "format must be text or json" {
		t.Fatalf("format: %v", run.err)
	}
}
