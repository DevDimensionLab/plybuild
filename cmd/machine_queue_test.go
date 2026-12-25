//go:build !windows

package cmd

import (
	"bytes"
	"encoding/json"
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
	err            error
}

// runMachineQueue runs ply machine run or queue on the queue in dir at a fixed time.
func runMachineQueue(t *testing.T, command func(machineQueue) *cobra.Command, dir, stdin string, args ...string) machineQueueRun {
	t.Helper()
	var run machineQueueRun
	c := command(machineQueue{
		dir:   func() (string, error) { return dir, nil },
		now:   func() time.Time { return time.Date(2026, 12, 25, 21, 0, 0, 0, time.UTC) },
		actor: func() string { return "plyapp-dev" },
		poll:  time.Millisecond,
		exit:  func(code int) { run.exits = append(run.exits, code) },
	})
	c.SilenceUsage, c.SilenceErrors = true, true // as ExecuteE sets on the root
	var out, errOut bytes.Buffer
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
	if !reflect.DeepEqual(run.exits, []int{7}) {
		t.Fatalf("exits %v, want the 7 of the command", run.exits)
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
	want := map[string]any{"state": "running", "kind": "go-test", "agent": "plyapp-dev", "pid": float64(os.Getpid()), "estimate_seconds": float64(120),
		"queued_at": "2026-12-25T21:00:00Z", "started_at": "2026-12-25T21:00:00Z"}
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
}

func TestMachineQueueShowsRunningAndWaitingJobs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "queue")
	if run := runMachineQueue(t, newMachineQueueCommand, dir, ""); run.err != nil || run.stdout != "Heavy jobs: 0 of 2 running, 0 waiting\n" {
		t.Fatalf("empty queue: %q, %v", run.stdout, run.err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("the queue directory was created")
	}

	at := time.Date(2026, 12, 25, 20, 58, 0, 0, time.UTC)
	for i, r := range []machine.JobRequest{
		{Kind: "playwright", Agent: "plyapp-dev", PID: 41, Estimate: 20 * time.Minute},
		{Kind: "playwright", PID: 42},
		{Kind: "go-test", Agent: "machine-queue", PID: 43},
	} {
		place, _, err := machine.JoinQueue(dir, r, at.Add(time.Duration(i)*30*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		defer place.Leave()
	}
	wantJSON := `{"kind":"MachineQueue@1","schema_version":1,"observed_at":"2026-12-25T21:00:00Z","max_running":2,` +
		`"running":[{"kind":"playwright","agent":"plyapp-dev","pid":41,"estimate_seconds":1200,"queued_at":"2026-12-25T20:58:00Z","started_at":"2026-12-25T20:58:00Z","waited_seconds":0},` +
		`{"kind":"go-test","agent":"machine-queue","pid":43,"estimate_seconds":null,"queued_at":"2026-12-25T20:59:00Z","started_at":"2026-12-25T20:59:00Z","waited_seconds":0}],` +
		`"waiting":[{"kind":"playwright","agent":null,"pid":42,"estimate_seconds":null,"queued_at":"2026-12-25T20:58:30Z","started_at":null,"waited_seconds":90}],` +
		`"unreadable":[]}` + "\n"
	if run := runMachineQueue(t, newMachineQueueCommand, dir, "", "--format", "json"); run.err != nil || run.stdout != wantJSON {
		t.Fatalf("json %v\n%s\nwant\n%s", run.err, run.stdout, wantJSON)
	}
	wantText := "Heavy jobs: 2 of 2 running, 1 waiting\n" +
		"  running  playwright  agent plyapp-dev  pid 41  estimate 20m0s  since 2026-12-25T20:58:00Z  waited 0s\n" +
		"  running  go-test  agent machine-queue  pid 43  since 2026-12-25T20:59:00Z  waited 0s\n" +
		"  waiting  playwright  pid 42  since 2026-12-25T20:58:30Z  waited 1m30s\n"
	if run := runMachineQueue(t, newMachineQueueCommand, dir, ""); run.err != nil || run.stdout != wantText {
		t.Fatalf("text %v\n%s\nwant\n%s", run.err, run.stdout, wantText)
	}
	if run := runMachineQueue(t, newMachineQueueCommand, dir, "", "--format", "yaml"); run.err == nil || run.err.Error() != "format must be text or json" {
		t.Fatalf("format: %v", run.err)
	}
}
