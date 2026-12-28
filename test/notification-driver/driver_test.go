// The acceptance driver is a separate test executable. It composes the actual
// production command graph with a transport that cannot perform network I/O.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/cmd"
	"github.com/devdimensionlab/plybuild/internal/testutil"
	notification "github.com/devdimensionlab/plybuild/internal/workflownotification"
)

func die() {
	fmt.Fprintln(os.Stderr, "Invalid or unsafe notification fixture configuration.")
	os.Exit(2)
}
func driverMain() {
	if len(os.Args) == 2 && os.Args[1] == "--capabilities" {
		fmt.Println(`{"kind":"PlyNotificationAcceptanceDriver@1","production_command_graph":true,"live_network":false,"features":["fake_transport","fixed_clock","post_log","fault_after_reservation","fault_receipt_commit"]}`)
		return
	}
	if len(os.Args) < 6 || os.Args[1] != "--config" || os.Args[3] != "--" {
		die()
	}
	args := os.Args[4:]
	if len(args) < 3 || args[0] != "workflow" || args[1] != "notification" || args[2] != "send" && args[2] != "show" && args[2] != "retry" && args[2] != "list" && args[2] != "setup" {
		die()
	}
	var cfg struct {
		Kind      string `json:"kind"`
		Root      string `json:"artifacts_root"`
		Now       string `json:"now"`
		Log       string `json:"post_log"`
		Transport struct {
			Kind    string            `json:"kind"`
			Status  int               `json:"status"`
			Body    string            `json:"body"`
			Headers map[string]string `json:"headers"`
			Code    string            `json:"code"`
		} `json:"transport"`
		Fault *string `json:"fault"`
	}
	b, e := os.ReadFile(os.Args[2])
	if e != nil || json.Unmarshal(b, &cfg) != nil || cfg.Kind != "PlyNotificationAcceptanceCase@1" {
		die()
	}
	root, e := filepath.EvalSymlinks(cfg.Root)
	if e != nil || root != cfg.Root || !filepath.IsAbs(root) {
		die()
	}
	for _, p := range []string{os.Args[2], cfg.Log} {
		parent, e := filepath.EvalSymlinks(filepath.Dir(p))
		if e != nil || parent != filepath.Dir(p) || !strings.HasPrefix(p, root+string(filepath.Separator)) {
			die()
		}
	}
	if !fixturePath(root, cfg.Log) {
		die()
	}
	cwd, e := os.Getwd()
	if e != nil || cwd != root && !fixturePath(root, cwd) {
		die()
	}
	if e := os.Setenv("HOME", root); e != nil {
		die()
	}
	now, e := time.Parse(time.RFC3339, cfg.Now)
	if e != nil {
		die()
	}
	switch cfg.Transport.Kind {
	case "http", "not_sent", "unknown":
	default:
		die()
	}
	if cfg.Fault != nil && *cfg.Fault != "after_reservation" && *cfg.Fault != "receipt_commit" {
		die()
	}
	d := notification.Dependencies{Getwd: os.Getwd, Now: func() time.Time { return now }, LookupEnv: os.LookupEnv}
	d.Transport = func(_ context.Context, _ string, payload []byte) notification.Observation {
		dispatch := "started"
		if cfg.Transport.Kind == "not_sent" {
			dispatch = "not_started"
		}
		entry := struct {
			Kind     string          `json:"kind"`
			Payload  json.RawMessage `json:"payload"`
			Dispatch string          `json:"dispatch"`
		}{"PlyNotificationFakePost@1", payload, dispatch}
		data, _ := json.Marshal(entry)
		data = append(data, '\n')
		f, e := os.OpenFile(cfg.Log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if e != nil {
			die()
		}
		n, e := f.Write(data)
		if e != nil || n != len(data) || f.Sync() != nil || f.Close() != nil {
			die()
		}
		o := notification.Observation{Status: cfg.Transport.Status, Body: []byte(cfg.Transport.Body), Dispatch: dispatch, Failed: cfg.Transport.Kind != "http"}
		if s, ok := cfg.Transport.Headers["Retry-After"]; ok {
			o.RetryAfter = []string{s}
		}
		return o
	}
	d.Fault = func(point string) error {
		if cfg.Fault != nil && point == *cfg.Fault {
			if point == "after_reservation" {
				os.Exit(86)
			}
			return errors.New("injected durable receipt failure")
		}
		return nil
	}
	workflow, _, e := cmd.RootCmd.Find([]string{"workflow"})
	if e != nil {
		die()
	}
	for _, child := range workflow.Commands() {
		if child.Name() == "notification" {
			workflow.RemoveCommand(child)
		}
	}
	workflow.AddCommand(cmd.NewWorkflowNotificationCommand(d))
	cmd.RootCmd.SetArgs(os.Args[4:])
	if e = cmd.ExecuteE(); e != nil {
		os.Exit(cmd.ExitCode(e))
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "--capabilities" || os.Args[1] == "--config") {
		driverMain()
		os.Exit(0)
	}
	os.Exit(testutil.Isolate(m))
}

func TestDriverRefusesCommandsOutsideNotification(t *testing.T) {
	if os.Getenv("PLY_DRIVER_SCOPE_CHILD") == "1" {
		driverMain()
		return
	}
	root, e := filepath.EvalSymlinks(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	config := filepath.Join(root, "case.json")
	b, _ := json.Marshal(map[string]any{"kind": "PlyNotificationAcceptanceCase@1", "artifacts_root": root, "now": "2026-10-03T19:00:00Z", "post_log": filepath.Join(root, "posts"), "transport": map[string]any{"kind": "http", "status": 200, "body": "ok"}, "fault": nil})
	os.WriteFile(config, b, 0600)
	command := exec.Command(os.Args[0], "--config", config, "--", "workspace", "init")
	command.Dir = root
	command.Env = append(os.Environ(), "PLY_DRIVER_SCOPE_CHILD=1")
	output, e := command.CombinedOutput()
	if e == nil {
		t.Fatalf("non-notification command was executed: %s", output)
	}
	if _, e = os.Stat(filepath.Join(root, ".ply")); !os.IsNotExist(e) {
		t.Fatal("driver created unrelated workspace state")
	}
}

func TestDriverUsesTheInboxUnderItsFixtureRoot(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(root, "case.json")
	postLog := filepath.Join(root, "posts")
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"kind": "PlyNotificationAcceptanceCase@1", "artifacts_root": root, "now": "2026-10-03T19:00:00Z",
		"post_log": postLog, "transport": map[string]any{"kind": "http", "status": 200, "body": "ok"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, raw, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) []byte {
		t.Helper()
		command := exec.Command(os.Args[0], append([]string{"--config", config, "--", "workflow", "notification"}, args...)...)
		command.Dir = work
		command.Env = append(os.Environ(), "PLY_SLACK_WEBHOOK_URL=https://hooks.slack.com/services/TFIXTURE/BFIXTURE/fixtureOnly")
		output, err := command.Output()
		if err != nil {
			t.Fatalf("%v: %s, %v", args, output, err)
		}
		return output
	}
	run("setup", "--enable", "--format", "json")
	out := run("send", "--activity", "fixture", "--run", "first", "--event-id", "done", "--status", "done",
		"--title", "Ferdig", "--summary", "Testvarsel.", "--next-action", "No action required.", "--provider", "codex", "--format", "json")
	var receipt struct {
		ID    string `json:"notification_id"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(out, &receipt); err != nil || receipt.ID == "" || receipt.State != "stored" {
		t.Fatalf("receipt: %s, %v", out, err)
	}
	if out := run("show", receipt.ID, "--format", "json"); !strings.Contains(string(out), "transport_acknowledged") {
		t.Fatalf("show did not read the stored fake post: %s", out)
	}
	if raw, err := os.ReadFile(postLog); err != nil || strings.Count(string(raw), "\n") != 1 {
		t.Fatalf("expected one fake post: %v", err)
	}
}

func fixturePath(root, path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || !strings.HasPrefix(path, root+string(filepath.Separator)) {
		return false
	}
	parent, e := filepath.EvalSymlinks(filepath.Dir(path))
	if e != nil || parent != filepath.Dir(path) {
		return false
	}
	info, e := os.Lstat(path)
	return os.IsNotExist(e) || e == nil && info.Mode()&os.ModeSymlink == 0
}
