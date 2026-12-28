package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	notification "github.com/devdimensionlab/plybuild/internal/workflownotification"
	"github.com/spf13/cobra"
)

func TestNotificationArgumentErrorsAreTypedAndPrivate(t *testing.T) {
	for _, args := range [][]string{{"send", "--format", "json"}, {"send", "--unexpected", "private-argument", "--format", "json"}, {"show", "id", "--route", "route", "--format", "bad"}, {"send", "--route", "route", "--file", "file", "--check", "--apply", "--confirm", "x", "--format", "json"}, {"send", "--route", "route", "--file", "file", "--confirm", "x", "--format", "json"}, {"private-argument"}} {
		t.Run(args[0]+args[len(args)-1], func(t *testing.T) {
			root := &cobra.Command{Use: "ply", SilenceErrors: true, SilenceUsage: true}
			c := NewWorkflowNotificationCommand(notification.Dependencies{})
			root.AddCommand(c)
			var out, diagnostic bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&diagnostic)
			full := append([]string{"notification"}, args...)
			root.SetArgs(full)
			old := os.Args
			os.Args = append([]string{"ply"}, full...)
			defer func() { os.Args = old }()
			e := root.Execute()
			if ExitCode(e) != 2 {
				t.Fatalf("wrong exit: %v", e)
			}
			if bytes.Contains(append(out.Bytes(), diagnostic.Bytes()...), []byte("private-argument")) || bytes.Contains([]byte(e.Error()), []byte("private-argument")) {
				t.Fatal("raw argument leaked")
			}
			if args[len(args)-1] == "json" {
				var v map[string]any
				if json.Unmarshal(out.Bytes(), &v) != nil || v["kind"] != "ply.workflow.notification-error" {
					t.Fatalf("missing JSON error: %s", out.String())
				}
				if _, present := v["state"]; args[0] == "send" && present {
					t.Fatalf("send argument error contains a state: %s", out.String())
				}
			}
		})
	}
}

func TestNotificationSendHelpDescribesOnlyTheEventAndStorage(t *testing.T) {
	c := NewWorkflowNotificationCommand(notification.Dependencies{})
	send, _, err := c.Find([]string{"send"})
	if err != nil {
		t.Fatal(err)
	}
	var help bytes.Buffer
	send.SetOut(&help)
	if err := send.Help(); err != nil {
		t.Fatal(err)
	}
	for _, obsolete := range []string{"slack", "webhook", "route", "forward", "resend", "sent again", "not_attempted"} {
		if strings.Contains(strings.ToLower(help.String()+" "+c.Long), obsolete) {
			t.Errorf("notification help mentions %q", obsolete)
		}
	}
}

func TestNotificationCommandsRejectRouteSelection(t *testing.T) {
	for _, args := range [][]string{{"send"}, {"list"}, {"show", "ID"}, {"retry", "ID"}} {
		t.Run(args[0], func(t *testing.T) {
			out, err := runNotification(t, notification.Dependencies{}, append(args, "--route", "private-path", "--format", "json")...)
			if ExitCode(err) != 2 || !strings.Contains(err.Error(), "--route has been removed") || strings.Contains(err.Error(), "private-path") || out["kind"] != "ply.workflow.notification-error" {
				t.Fatalf("removed selector: %v, %v", out, err)
			}
		})
	}
}

func TestNotificationShowAndListTextIncludeSummary(t *testing.T) {
	value := "Ferdig."
	var output bytes.Buffer
	command := &cobra.Command{}
	command.SetOut(&output)
	if err := renderNotification(command, "text", notification.Result{ID: "notification-1", Summary: &value, NextAction: "No action"}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output.Bytes(), []byte("Summary: Ferdig.")) {
		t.Fatalf("show text omits summary: %s", output.String())
	}
	output.Reset()
	if err := renderNotification(command, "text", notification.ListResult{Items: []notification.ListItem{{ID: "notification-1", Summary: &value}}}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(output.Bytes(), []byte("notification-1 ")) || !bytes.Contains(output.Bytes(), []byte(" Ferdig.")) {
		t.Fatalf("list text omits summary: %s", output.String())
	}
}

func TestNotificationSenderUsesRegisteredSession(t *testing.T) {
	messageWorld(t)
	sender, err := notificationSender()
	if err != nil || sender == nil || sender.Name != "a-plan" || sender.Actor != "claude:"+messageSenderID {
		t.Fatalf("registered sender %v, error %v", sender, err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	sender, err = notificationSender()
	if err != nil || sender != nil {
		t.Fatalf("outside session: sender %v, error %v", sender, err)
	}
}

func runNotification(t *testing.T, d notification.Dependencies, args ...string) (map[string]any, error) {
	t.Helper()
	root := &cobra.Command{Use: "ply", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(NewWorkflowNotificationCommand(d))
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	full := append([]string{"notification"}, args...)
	root.SetArgs(full)
	old := os.Args
	os.Args = append([]string{"ply"}, full...)
	defer func() { os.Args = old }()
	err := root.Execute()
	var value map[string]any
	if decodeErr := json.Unmarshal(out.Bytes(), &value); decodeErr != nil {
		t.Fatalf("output is not one JSON object: %s", out.String())
	}
	return value, err
}

func TestNotificationSendFlagFormStoresInOneCall(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	work := filepath.Join(home, "repos", "worktree")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	d := notification.Dependencies{
		Getwd:     func() (string, error) { return work, nil },
		Now:       func() time.Time { return time.Date(2026, 10, 3, 19, 0, 0, 0, time.UTC) },
		LookupEnv: func(string) (string, bool) { return "", false },
		Transport: func(context.Context, string, []byte) notification.Observation {
			t.Error("a local notification was posted")
			return notification.Observation{}
		},
	}
	event := []string{"send", "--activity", "cmd/tests", "--run", "run-1", "--event-id", "event-1", "--status", "done",
		"--title", "Varsler", "--summary", "Ferdig.", "--next-action", "No action required.", "--provider", "claude", "--format", "json"}
	first, err := runNotification(t, d, event...)
	if err != nil || len(first) != 2 || first["state"] != "stored" || first["notification_id"] == "" {
		t.Fatalf("first call: %v, %v", first, err)
	}
	show, err := runNotification(t, d, "show", first["notification_id"].(string), "--format", "json")
	if err != nil || show["source_binding"].(map[string]any)["worktree"] != work || show["event"].(map[string]any)["phase"] != "after_start" {
		t.Fatalf("stored event: %v, %v", show, err)
	}
	if again, err := runNotification(t, d, event...); err != nil || !reflect.DeepEqual(first, again) {
		t.Fatalf("repeat: %v, %v", again, err)
	}
	changed := append(append([]string{}, event...), "--summary", "Nesten ferdig.")
	if out, err := runNotification(t, d, changed...); ExitCode(err) != 4 || out["forwarding"] != nil || out["route"] != nil || out["state"] != nil {
		t.Fatalf("changed text: %v, %v", out, err)
	}
	for name, args := range map[string][]string{
		"file":    append(append([]string{}, event...), "--file", "request.json"),
		"route":   append(append([]string{}, event...), "--route", "route.json"),
		"check":   append(append([]string{}, event...), "--check"),
		"confirm": append(append([]string{}, event...), "--apply", "--confirm", "sha256:x"),
	} {
		if out, err := runNotification(t, d, args...); ExitCode(err) != 2 || out["kind"] != "ply.workflow.notification-error" {
			t.Fatalf("flag form with --%s: %v, %v", name, out, err)
		}
	}
	missing := []string{"send", "--activity", "cmd/tests", "--run", "run-1", "--event-id", "event-2", "--status", "done",
		"--title", "Varsler", "--summary", "Ferdig.", "--next-action", "No action required.", "--format", "json"}
	out, err := runNotification(t, d, missing...)
	if reasons, _ := out["reasons"].([]any); ExitCode(err) != 2 || len(reasons) != 1 || !strings.Contains(reasons[0].(map[string]any)["message"].(string), "--provider") {
		t.Fatalf("missing --provider: %v, %v", out, err)
	}
}

func TestNotificationSetupSwitchKeepsTheInbox(t *testing.T) {
	d, event := flagFormWorld(t)
	const webhook = "https://hooks.slack.com/services/TSYNTHETIC/BSYNTHETIC/fixtureOnly"
	d.LookupEnv = func(string) (string, bool) { return webhook, true }
	posts := 0
	d.Transport = func(context.Context, string, []byte) notification.Observation {
		posts++
		return notification.Observation{Status: 400, Body: []byte("invalid_payload"), Dispatch: "started"}
	}
	setup := func(flag, state string) {
		t.Helper()
		out, err := runNotification(t, d, "setup", flag, "--format", "json")
		if err != nil || out["state"] != state {
			t.Fatalf("setup %s: %v, %v", flag, out, err)
		}
	}
	send := func(id string) string {
		t.Helper()
		out, err := runNotification(t, d, append(event, "--event-id", id)...)
		storedID, _ := out["notification_id"].(string)
		if err != nil || len(out) != 2 || out["state"] != "stored" || storedID == "" {
			t.Fatalf("send %s: %v, %v", id, out, err)
		}
		return storedID
	}
	setup("--check", "disabled")
	first := send("disabled")
	if posts != 0 {
		t.Fatal("credentials enabled sending")
	}
	setup("--enable", "enabled")
	d.LookupEnv = func(string) (string, bool) { return "", true }
	setup("--check", "enabled")
	second := send("enabled")
	if send("disabled") != first || send("enabled") != second || posts != 1 {
		t.Fatalf("repeated event or missing dispatch: %d posts", posts)
	}
	d.Fault = func(point string) error {
		if point == "receipt_commit" {
			return errors.New("synthetic receipt write failure")
		}
		return nil
	}
	unconfirmed := send("receipt-write-failure")
	d.Fault = nil
	if send("receipt-write-failure") != unconfirmed || posts != 2 {
		t.Fatalf("repeating a stored event without a dispatch receipt posted again: %d posts", posts)
	}
	credential := filepath.Join(os.Getenv("HOME"), ".config", "ply", "notifications", "ply-log", "webhook")
	if err := os.WriteFile(credential, []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	setup("--check", "misconfigured")
	send("invalid-credential")
	setup("--disable", "disabled")
	setup("--check", "disabled")
	if out, err := runNotification(t, d, "retry", second, "--check", "--format", "json"); ExitCode(err) != 4 || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("retry while disabled: %v, %v", out, err)
	}
	send("disabled-again")
	if out, err := runNotification(t, d, "list", "--format", "json"); err != nil || len(out["items"].([]any)) != 5 || posts != 2 {
		t.Fatalf("inbox: %v, %v, %d posts", out, err, posts)
	}
}

func TestNotificationSetupWritesThePrivateWebhookWithoutSending(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	const webhook = "https://hooks.slack.com/services/TSYNTHETIC/BSYNTHETIC/fixtureOnly"
	present := true
	d := notification.Dependencies{
		Getwd:     os.Getwd,
		Now:       time.Now,
		LookupEnv: func(string) (string, bool) { return webhook, present },
		Transport: func(context.Context, string, []byte) notification.Observation {
			t.Error("setup sent a message")
			return notification.Observation{}
		},
	}
	config := filepath.Join(home, ".config", "ply", "notifications", "ply-log")
	out, err := runNotification(t, d, "setup", "--enable", "--format", "json")
	if err != nil || out["kind"] != "ply.workflow.notification-setup" || out["state"] != "enabled" {
		t.Fatalf("setup: %v, %v", out, err)
	}
	if raw, err := os.ReadFile(filepath.Join(config, "webhook")); err != nil || string(raw) != webhook {
		t.Fatalf("webhook file: %v", err)
	}
	if out, err := runNotification(t, d, "setup", "extra", "--format", "json"); ExitCode(err) != 2 || out["kind"] != "ply.workflow.notification-error" {
		t.Fatalf("setup with an argument: %v, %v", out, err)
	}

	// Without the variable, a webhook file or a terminal there is no webhook.
	t.Setenv("HOME", t.TempDir())
	present = false
	out, err = runNotification(t, d, "setup", "--enable", "--format", "json")
	if reasons, _ := out["reasons"].([]any); ExitCode(err) != 2 || len(reasons) != 1 || reasons[0].(map[string]any)["code"] != "terminal_required" {
		t.Fatalf("setup without a webhook: %v, %v", out, err)
	}
}

func flagFormWorld(t *testing.T) (notification.Dependencies, []string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	work := filepath.Join(home, "repos", "worktree")
	if err := os.MkdirAll(work, 0700); err != nil {
		t.Fatal(err)
	}
	d := notification.Dependencies{
		Getwd:     func() (string, error) { return work, nil },
		Now:       func() time.Time { return time.Date(2026, 10, 3, 19, 0, 0, 0, time.UTC) },
		LookupEnv: func(string) (string, bool) { return "", false },
		Transport: func(context.Context, string, []byte) notification.Observation {
			t.Error("a local notification was posted")
			return notification.Observation{}
		},
	}
	return d, []string{"send", "--activity", "cmd/tests", "--run", "run-1", "--event-id", "event-1", "--status", "done",
		"--title", "Varsler", "--summary", "Ferdig.", "--next-action", "No action required.", "--provider", "claude", "--format", "json"}
}

// The request file form is removed: send takes the event as flags only.
func TestNotificationSendRefusesTheRemovedFileForm(t *testing.T) {
	d, _ := flagFormWorld(t)
	for _, args := range [][]string{
		{"send", "--file", "request.json", "--format", "json"},
		{"send", "--file", "request.json", "--apply", "--confirm", "sha256:x", "--format", "json"},
		{"send", "--format", "json"},
	} {
		out, err := runNotification(t, d, args...)
		if ExitCode(err) != 2 || out["kind"] != "ply.workflow.notification-error" {
			t.Fatalf("%v: %v, %v", args, out, err)
		}
	}
	if list, err := runNotification(t, d, "list", "--format", "json"); err != nil || len(list["items"].([]any)) != 0 {
		t.Fatalf("a refused call stored a notification: %v, %v", list, err)
	}
	c := NewWorkflowNotificationCommand(notification.Dependencies{})
	send, _, err := c.Find([]string{"send"})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "route", "check", "apply", "confirm"} {
		if send.Flags().Lookup(name) != nil {
			t.Errorf("send still has --%s", name)
		}
	}
}

// A running agent that never ran ply agent hello still notifies, without a sender.
func TestNotificationSendFlagFormIsAnonymousInAnUnregisteredSession(t *testing.T) {
	d, event := flagFormWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "0199aaaa-bbbb-7ccc-8ddd-eeeeeeeeeeee")
	d.Sender = notificationSender
	// send --file keeps refusing the session with the message it had.
	if _, err := notificationSender(); !errors.Is(err, notification.ErrSenderNotRegistered) ||
		err.Error() != "assignment_invalid_arguments: this session is not in the agent register; run ply agent hello first" {
		t.Fatalf("unregistered session: %v", err)
	}
	out, err := runNotification(t, d, event...)
	if err != nil || out["state"] != "stored" {
		t.Fatalf("unregistered session: %v, %v", out, err)
	}
	id := out["notification_id"].(string)
	show, err := runNotification(t, d, "show", id, "--format", "json")
	if sender, present := show["sender"]; err != nil || !present || sender != nil {
		t.Fatalf("stored anonymous event: %v, %v", show, err)
	}
}

// A post of this session that cannot be read is not the same as no post: the
// sender is unknown, so nothing is sent in its name or without it.
func TestNotificationSendFlagFormRefusesAnUnreadablePostOfTheSession(t *testing.T) {
	const session = "0199aaaa-bbbb-7ccc-8ddd-ffffffffffff"
	postOf := func(actor string) string {
		sum := sha256.Sum256([]byte(actor))
		return hex.EncodeToString(sum[:16]) + ".json"
	}
	for name, c := range map[string]struct {
		actor string
		exit  int
	}{
		"post of this session":    {"codex:" + session, 2},
		"post of another session": {"codex:0199aaaa-bbbb-7ccc-8ddd-000000000000", 0},
	} {
		t.Run(name, func(t *testing.T) {
			d, event := flagFormWorld(t)
			register := registerSession(t, "", session)
			if err := os.MkdirAll(register, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(register, postOf(c.actor)), []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			d.Sender = notificationSender
			out, err := runNotification(t, d, event...)
			if ExitCode(err) != c.exit {
				t.Fatalf("exit %d, want %d: %v, %v", ExitCode(err), c.exit, out, err)
			}
			list, listErr := runNotification(t, d, "list", "--format", "json")
			if stored := len(list["items"].([]any)); listErr != nil || (c.exit == 0) != (stored == 1) {
				t.Fatalf("%d notifications stored: %v", stored, listErr)
			}
			if c.exit == 0 {
				return
			}
			if reasons, _ := out["reasons"].([]any); len(reasons) != 1 || reasons[0].(map[string]any)["code"] != "invalid_sender" {
				t.Fatalf("want invalid_sender, got %v", out)
			}
		})
	}
}
