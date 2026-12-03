package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func executeLoop(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newLoopCommand(workspace.SystemDependencies())
	command.SilenceUsage, command.SilenceErrors = true, true
	var out bytes.Buffer
	command.SetArgs(append(args, "--format", "json"))
	command.SetIn(strings.NewReader(stdin))
	command.SetOut(&out)
	err := command.Execute()
	return out.String(), err
}

func TestLoopCommandsAndProjectDataUsage(t *testing.T) {
	root := newAssignmentWorkspace(t)
	command, _, err := RootCmd.Find([]string{"loop", "job", "request-run"})
	if err != nil || command.CommandPath() != "ply loop job request-run" {
		t.Fatalf("ply loop job request-run is not registered: %v", err)
	}
	cwd := filepath.Join(root, "a", "app")
	if err := os.WriteFile(filepath.Join(cwd, "prompt.md"), []byte("Create a receipt"), 0o600); err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]any{
		"id": "sweep", "title": "Sweep", "enabled": true, "schedule": "0 3 * * *",
		"provider": "claude", "cwd": cwd, "prompt_file": "prompt.md", "max_duration": "1m",
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := executeLoop(t, string(input), "job", "add", "--project", "a")
	if err != nil || !strings.Contains(out, "PlyLoopJob@1") {
		t.Fatalf("add: %v, %s", err, out)
	}
	out, err = executeLoop(t, "", "job", "list")
	if err != nil || !strings.Contains(out, "PlyLoopJobList@1") || !strings.Contains(out, `"project":"a"`) {
		t.Fatalf("list: %v, %s", err, out)
	}
	out, err = runDataUsage(t, root, "usage", "--project", "a", "--format", "json")
	var usage usageReport
	if err != nil || json.Unmarshal([]byte(out), &usage) != nil ||
		len(usage.Items) != 1 || usage.Items[0].Category != "loop" {
		t.Fatalf("data usage: %v, %s", err, out)
	}
}

// Only plyloop passes --heartbeat; a plain list reads the last one and writes nothing.
func TestLoopJobListRecordsHeartbeatOnlyWhenAsked(t *testing.T) {
	newAssignmentWorkspace(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	file := filepath.Join(state, "ply", "loop-heartbeat.json")

	var list struct {
		Heartbeat *struct {
			At  time.Time `json:"at"`
			PID *int      `json:"pid"`
		} `json:"heartbeat"`
	}
	out, err := executeLoop(t, "", "job", "list")
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat != nil || !strings.Contains(out, `"heartbeat":null`) {
		t.Fatalf("plain list before any heartbeat: %v, %s", err, out)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("plain list wrote the heartbeat: %v", err)
	}

	before := time.Now().UTC().Truncate(time.Second)
	out, err = executeLoop(t, "", "job", "list", "--heartbeat")
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat == nil {
		t.Fatalf("heartbeat list: %v, %s", err, out)
	}
	if list.Heartbeat.At.Before(before) || list.Heartbeat.PID == nil || *list.Heartbeat.PID != os.Getppid() {
		t.Fatalf("heartbeat %+v, want at >= %s and the caller's pid %d", list.Heartbeat, before, os.Getppid())
	}
	recorded := *list.Heartbeat

	out, err = executeLoop(t, "", "job", "list")
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat == nil ||
		!list.Heartbeat.At.Equal(recorded.At) || *list.Heartbeat.PID != *recorded.PID {
		t.Fatalf("plain list after heartbeat: %v, %s", err, out)
	}
}
