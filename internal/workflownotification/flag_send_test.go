package workflownotification

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The folder name is recorded from notify.py's key for (notification/tests, run-1, event-1).
const flagEventFolder = "857210b751e2cbf81dcc4cc1d10f3dc72ad287b6f4c119e9c7a19e4d0402cc6c"

// flagFixture is an installation with the default Slack route in its own HOME.
func flagFixture(t *testing.T) (*fixture, AgentEvent) {
	t.Helper()
	f := newFixture(t)
	t.Setenv("HOME", f.root)
	config := flagConfigDir(f)
	state := filepath.Join(f.root, ".local", "state", "ply", "agent-notifications", "ply-log")
	for _, dir := range []string{config, state} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.route = Route{"ply.workflow.notification-route", 1, "ply-log", "slack_incoming_webhook", "ply-log", "PLY_SLACK_WEBHOOK_URL", state}
	f.input.Route = filepath.Join(config, "route.json")
	writeJSON(t, f.input.Route, f.route)
	return f, AgentEvent{Activity: "notification/tests", Run: "run-1", EventID: "event-1", Status: "done",
		Title: "Varsler", Summary: "Ferdig.", NextAction: "No action required.", NextActor: "user",
		Provider: "claude", Phase: "after_start", Timezone: "Europe/Oslo"}
}

func flagConfigDir(f *fixture) string {
	return filepath.Join(f.root, ".config", "ply", "notifications", "ply-log")
}

func flagEventDir(f *fixture) string {
	return filepath.Join(flagConfigDir(f), "notification-events", flagEventFolder)
}

func reasonCode(err error) string {
	var typed *Error
	if errors.As(err, &typed) {
		return typed.Code
	}
	return ""
}

func storedRequests(t *testing.T, f *fixture) []Request {
	t.Helper()
	db, err := loadDatabase(f.route)
	if err != nil {
		t.Fatal(err)
	}
	var requests []Request
	if db != nil {
		for _, record := range db.Records {
			requests = append(requests, record.Request)
		}
	}
	return requests
}

func TestFlagSendStoresAndForwardsInOneCall(t *testing.T) {
	f, event := flagFixture(t)
	var payload Payload
	f.deps.Transport = func(_ context.Context, _ string, body []byte) Observation {
		f.posts++
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Error(err)
		}
		return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
	}
	out, err := SendAgentEvent(f.deps, event)
	result, ok := out.(Result)
	if err != nil || !ok || result.Kind != "ply.workflow.notification" || result.State != "transport_acknowledged" || f.posts != 1 {
		t.Fatalf("send: %+v, %v, %d posts", out, err, f.posts)
	}
	if payload.Text != "21:00:00 · claude\nDone: Varsler — Ferdig.\nNext: No action required." {
		t.Fatalf("payload: %q", payload.Text)
	}
	show, err := Execute(f.deps, Input{Operation: "show", ID: result.ID})
	if err != nil || !reflect.DeepEqual(out, show) {
		t.Fatalf("show differs from the send output: %+v, %v", show, err)
	}
	// The frozen request shares notify.py's folder, outside the route's state root.
	raw, err := os.ReadFile(filepath.Join(flagEventDir(f), "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := parseStoredRequest(raw, "")
	if err != nil || frozen.Event.OccurredAt != "2026-10-03T19:00:00Z" || frozen.Presentation.LocalOccurredAt != "2026-10-03T21:00:00+02:00" ||
		frozen.Source.Worktree != f.request.Source.Worktree || frozen.Presentation.ContextRoot != f.root || frozen.Presentation.Context != "worktree" {
		t.Fatalf("frozen request: %+v, %v", frozen, err)
	}
	if _, err := os.Stat(filepath.Join(flagEventDir(f), "apply-started.json")); !os.IsNotExist(err) {
		t.Fatalf("the flag form wrote an attempt marker: %v", err)
	}
}

func TestFlagSendNamesTheInvalidFlag(t *testing.T) {
	for flag, change := range map[string]func(*AgentEvent){
		"--activity":     func(e *AgentEvent) { e.Activity = "" },
		"--run":          func(e *AgentEvent) { e.Run = "" },
		"--event-id":     func(e *AgentEvent) { e.EventID = strings.Repeat("e", 81) },
		"--status":       func(e *AgentEvent) { e.Status = "finished" },
		"--title":        func(e *AgentEvent) { e.Title = "<!here>" },
		"--summary":      func(e *AgentEvent) { e.Summary = strings.Repeat("s", 101) },
		"--next-action":  func(e *AgentEvent) { e.NextAction = "" },
		"--next-actor":   func(e *AgentEvent) { e.NextActor = "robot" },
		"--provider":     func(e *AgentEvent) { e.Provider = "" },
		"--phase":        func(e *AgentEvent) { e.Phase = "before_start" },
		"--timezone":     func(e *AgentEvent) { e.Timezone = "Mars/Olympus" },
		"--context-root": func(e *AgentEvent) { e.ContextRoot = "/missing-context-root" },
	} {
		t.Run(flag, func(t *testing.T) {
			f, event := flagFixture(t)
			change(&event)
			out, err := SendAgentEvent(f.deps, event)
			if exitOf(err) != 2 || reasonCode(err) != "invalid_input" || !strings.HasPrefix(err.Error(), "Invalid "+flag+".") {
				t.Fatalf("want exit 2 naming %s, got %v (%+v)", flag, err, out)
			}
			if _, statErr := os.Stat(filepath.Join(flagConfigDir(f), "notification-events")); !os.IsNotExist(statErr) || f.posts != 0 {
				t.Fatalf("invalid input left an event folder or sent: %v, %d posts", statErr, f.posts)
			}
		})
	}
	for flag, change := range map[string]func(*AgentEvent){
		"--status":     func(e *AgentEvent) { e.Status = "" },
		"--summary":    func(e *AgentEvent) { e.Summary = "" },
		"--next-actor": func(e *AgentEvent) { e.NextActor = "" },
	} {
		t.Run("empty "+flag, func(t *testing.T) {
			f, event := flagFixture(t)
			change(&event)
			if _, err := SendAgentEvent(f.deps, event); exitOf(err) != 2 || !strings.HasPrefix(err.Error(), "Invalid "+flag+".") || f.posts != 0 {
				t.Fatalf("want exit 2 naming %s, got %v", flag, err)
			}
		})
	}
	// ply is the origin of Ply's own alerts, never of an agent's event.
	t.Run("the provider of a native alert", func(t *testing.T) {
		f, event := flagFixture(t)
		event.Activity, event.Run, event.EventID = quotaAlertActivity, "reserve-1", "reserve-1-6h"
		event.Status, event.Provider = "ready_for_your_check", quotaAlertProvider
		if _, err := SendAgentEvent(f.deps, event); exitOf(err) != 2 || !strings.HasPrefix(err.Error(), "Invalid --provider.") || f.posts != 0 {
			t.Fatalf("provider ply: %v, %d posts", err, f.posts)
		}
	})
	t.Run("a question needs a question mark", func(t *testing.T) {
		f, event := flagFixture(t)
		event.Status = "needs_answer"
		if _, err := SendAgentEvent(f.deps, event); exitOf(err) != 2 || !strings.HasPrefix(err.Error(), "Invalid --summary.") {
			t.Fatalf("needs_answer without a question: %v", err)
		}
	})
}

func TestFlagSendBindsTheRegisteredSender(t *testing.T) {
	f, event := flagFixture(t)
	sender := &Sender{Name: "a-plan", Actor: "claude:11111111-2222-3333-4444-555555555555"}
	f.deps.Sender = func() (*Sender, error) { return sender, nil }
	f.deps.HerdrLabels = func(string) (string, string) {
		t.Error("a registered session looked up Herdr")
		return "ply", "tab"
	}
	var payload Payload
	f.deps.Transport = func(_ context.Context, _ string, body []byte) Observation {
		f.posts++
		_ = json.Unmarshal(body, &payload)
		return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
	}
	out, err := SendAgentEvent(f.deps, event)
	if err != nil || !reflect.DeepEqual(out.(Result).Sender, sender) || !strings.HasPrefix(payload.Text, "a-plan · 21:00\n") {
		t.Fatalf("registered sender: %+v, %v, %q", out, err, payload.Text)
	}
	list, err := Execute(f.deps, Input{Operation: "list"})
	if err != nil || len(list.(ListResult).Items) != 1 || !reflect.DeepEqual(list.(ListResult).Items[0].Sender, sender) {
		t.Fatalf("list sender: %+v, %v", list, err)
	}

	// Outside a registered session the notification has no sender.
	f.deps.Sender = func() (*Sender, error) { return nil, nil }
	f.deps.HerdrLabels = nil
	event.EventID = "event-2"
	out, err = SendAgentEvent(f.deps, event)
	if err != nil || out.(Result).Sender != nil || !strings.HasPrefix(payload.Text, "21:00:00 · claude\n") {
		t.Fatalf("unregistered sender: %+v, %v, %q", out, err, payload.Text)
	}
}

func TestFlagSendRepeatReadsBackAndChangedTextConflicts(t *testing.T) {
	f, event := flagFixture(t)
	first, err := SendAgentEvent(f.deps, event)
	if err != nil || f.posts != 1 {
		t.Fatalf("first: %+v, %v", first, err)
	}
	// A repeat from another directory, at another time and with another time
	// zone describes the same event: the frozen values are not compared.
	later := f.deps
	later.Now = func() time.Time { return time.Date(2026, 10, 4, 8, 30, 0, 0, time.UTC) }
	later.Getwd = func() (string, error) { return filepath.Join(f.root, "ply", "planning"), nil }
	repeat := event
	repeat.Timezone, repeat.Provider, repeat.ContextRoot = "UTC", "codex", f.root
	again, err := SendAgentEvent(later, repeat)
	if err != nil || !reflect.DeepEqual(first, again) || f.posts != 1 {
		t.Fatalf("repeat: %+v, %v, %d posts", again, err, f.posts)
	}
	for field, change := range map[string]func(*AgentEvent){
		"status":      func(e *AgentEvent) { e.Status = "ready_for_review" },
		"title":       func(e *AgentEvent) { e.Title = "Annet" },
		"summary":     func(e *AgentEvent) { e.Summary = "Nesten ferdig." },
		"next action": func(e *AgentEvent) { e.NextAction = "Les rapporten." },
		"next actor":  func(e *AgentEvent) { e.NextActor = "coordinator" },
	} {
		changed := event
		change(&changed)
		out, err := SendAgentEvent(later, changed)
		result, ok := out.(Result)
		if exitOf(err) != 4 || reasonCode(err) != "event_changed" || !ok || result.ID != first.(Result).ID || f.posts != 1 {
			t.Fatalf("changed %s: %+v, %v, %d posts", field, out, err, f.posts)
		}
		if last := result.Reasons[len(result.Reasons)-1]; last.Code != "event_changed" {
			t.Fatalf("changed %s: reasons %+v", field, result.Reasons)
		}
	}
}

// notify.py froze this marker before it invoked Ply; without a stored
// notification the outcome of that attempt is unknown.
func TestFlagSendDoesNotResendAPreservedAttempt(t *testing.T) {
	f, event := flagFixture(t)
	if err := os.MkdirAll(flagEventDir(f), 0700); err != nil {
		t.Fatal(err)
	}
	request := Request{Route: "ply-log", Source: Source{Activity: event.Activity, Run: event.Run}, Event: &Event{ID: event.EventID}}
	writeJSON(t, filepath.Join(flagEventDir(f), "apply-started.json"), map[string]string{
		"notification_id": identity(request), "confirmation": "sha256:" + strings.Repeat("a", 64),
	})
	out, err := SendAgentEvent(f.deps, event)
	if _, isResult := out.(Result); exitOf(err) != 4 || reasonCode(err) != "attempt_preserved" || isResult || f.posts != 0 {
		t.Fatalf("preserved attempt: %+v, %v, %d posts", out, err, f.posts)
	}
	if _, err := os.Stat(filepath.Join(f.route.StateRoot, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("a preserved attempt was reserved again: %v", err)
	}
}

func TestFlagSendCrashAfterReservationNeverSendsAgain(t *testing.T) {
	f, event := flagFixture(t)
	crashing := f.deps
	crashing.Fault = func(point string) error {
		if point == "after_reservation" {
			return errors.New("crash")
		}
		return nil
	}
	if out, err := SendAgentEvent(crashing, event); exitOf(err) != 1 || f.posts != 0 {
		t.Fatalf("crash: %+v, %v, %d posts", out, err, f.posts)
	}
	for range 2 {
		out, err := SendAgentEvent(f.deps, event)
		result, ok := out.(Result)
		if err != nil || !ok || result.State != "stored" || result.Forwarding.State != "unknown" || f.posts != 0 {
			t.Fatalf("repeat after crash: %+v, %v, %d posts", out, err, f.posts)
		}
	}
}

func TestFlagSendConcurrentCallsSendOnce(t *testing.T) {
	f, event := flagFixture(t)
	reached, release := make(chan struct{}), make(chan struct{})
	holding := f.deps
	holding.Fault = func(point string) error {
		if point == "before_reservation" {
			close(reached)
			<-release
		}
		return nil
	}
	type outcome struct {
		out any
		err error
	}
	first := make(chan outcome, 1)
	go func() {
		out, err := SendAgentEvent(holding, event)
		first <- outcome{out, err}
	}()
	select {
	case <-reached:
	case got := <-first:
		t.Fatalf("the first call ended before its reservation: %+v, %v", got.out, got.err)
	}
	// The first call holds the event and the state root before its reservation.
	if out, err := SendAgentEvent(f.deps, event); exitOf(err) != 4 || reasonCode(err) != "busy" {
		t.Errorf("same event while the first call holds it: %+v, %v", out, err)
	}
	other := event
	other.EventID = "event-2"
	if out, err := SendAgentEvent(f.deps, other); exitOf(err) != 4 || reasonCode(err) != "busy" {
		t.Errorf("other event while the state root is held: %+v, %v", out, err)
	}
	close(release)
	if got := <-first; got.err != nil || got.out.(Result).State != "transport_acknowledged" || f.posts != 1 {
		t.Fatalf("first call: %+v, %v, %d posts", got.out, got.err, f.posts)
	}
	if out, err := SendAgentEvent(f.deps, event); err != nil || out.(Result).State != "transport_acknowledged" || f.posts != 1 {
		t.Fatalf("repeat of the sent event: %+v, %v, %d posts", out, err, f.posts)
	}
	// A busy call reserved nothing, so repeating it sends.
	if out, err := SendAgentEvent(f.deps, other); err != nil || out.(Result).State != "transport_acknowledged" || f.posts != 2 {
		t.Fatalf("repeat of the busy event: %+v, %v, %d posts", out, err, f.posts)
	}
}

func TestFlagSendSucceedsWhenTheNotificationIsStored(t *testing.T) {
	f, event := flagFixture(t)
	unknownTransport(f)
	out, err := SendAgentEvent(f.deps, event)
	if result, ok := out.(Result); err != nil || !ok || result.State != "stored" || result.Forwarding.State != "unknown" || f.posts != 1 {
		t.Fatalf("unacknowledged forwarding: %+v, %v", out, err)
	}

	// Without a route file the notification is stored locally.
	local, event := flagFixture(t)
	if err := os.Remove(local.input.Route); err != nil {
		t.Fatal(err)
	}
	local.deps.LookupEnv = func(string) (string, bool) { return "", false }
	out, err = SendAgentEvent(local.deps, event)
	if result, ok := out.(Result); err != nil || !ok || result.State != "stored" || result.Forwarding.State != "not_configured" || local.posts != 0 {
		t.Fatalf("local storage: %+v, %v", out, err)
	}

	// A state root that cannot be read is a local failure.
	broken, event := flagFixture(t)
	if err := os.WriteFile(filepath.Join(broken.route.StateRoot, "state.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := SendAgentEvent(broken.deps, event); exitOf(err) != 1 || broken.posts != 0 {
		t.Fatalf("corrupt state: %+v, %v", out, err)
	}
}

func TestFlagSendWebhookComesFromTheEnvironmentOrThePrivateFile(t *testing.T) {
	const fileSecret = "https://hooks.slack.com/services/TFILE/BFILE/fileOnly"
	absent := func(string) (string, bool) { return "", false }
	for name, c := range map[string]struct {
		env        func(string) (string, bool)
		mode       os.FileMode
		webhookEnv string
		endpoint   string
		linked     bool
	}{
		"private file":                 {absent, 0600, "PLY_SLACK_WEBHOOK_URL", fileSecret, false},
		"environment wins":             {func(string) (string, bool) { return syntheticSecret, true }, 0600, "PLY_SLACK_WEBHOOK_URL", syntheticSecret, false},
		"empty environment bars file":  {func(string) (string, bool) { return "", true }, 0600, "PLY_SLACK_WEBHOOK_URL", "", false},
		"invalid environment bars it":  {func(string) (string, bool) { return "https://example.com/hook", true }, 0600, "PLY_SLACK_WEBHOOK_URL", "", false},
		"readable by others":           {absent, 0644, "PLY_SLACK_WEBHOOK_URL", "", false},
		"not writable by the owner":    {absent, 0400, "PLY_SLACK_WEBHOOK_URL", "", false},
		"a second hard link":           {absent, 0600, "PLY_SLACK_WEBHOOK_URL", "", true},
		"a setuid bit":                 {absent, 0600 | os.ModeSetuid, "PLY_SLACK_WEBHOOK_URL", "", false},
		"another environment variable": {func(string) (string, bool) { return syntheticSecret, true }, 0600, "OTHER_WEBHOOK", "", false},
	} {
		t.Run(name, func(t *testing.T) {
			f, event := flagFixture(t)
			f.route.WebhookEnv = c.webhookEnv
			writeJSON(t, f.input.Route, f.route)
			webhook := filepath.Join(flagConfigDir(f), "webhook")
			if err := os.WriteFile(webhook, []byte(fileSecret), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(webhook, c.mode); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(webhook); err != nil || info.Mode()&os.ModeSetuid != c.mode&os.ModeSetuid {
				t.Skipf("the file system did not keep the mode %v: %v, %v", c.mode, info, err)
			}
			if c.linked {
				if err := os.Link(webhook, filepath.Join(f.root, "webhook-link")); err != nil {
					t.Fatal(err)
				}
			}
			f.deps.LookupEnv = c.env
			var endpoint string
			f.deps.Transport = func(_ context.Context, secret string, _ []byte) Observation {
				f.posts++
				endpoint = secret
				return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
			}
			out, err := SendAgentEvent(f.deps, event)
			if c.endpoint != "" {
				if err != nil || endpoint != c.endpoint || f.posts != 1 {
					t.Fatalf("send: %+v, %v, endpoint %q", out, err, endpoint)
				}
				return
			}
			if exitOf(err) != 2 || reasonCode(err) != "invalid_credential" || f.posts != 0 {
				t.Fatalf("want invalid_credential, got %+v, %v, %d posts", out, err, f.posts)
			}
			if _, err := os.Stat(filepath.Join(f.route.StateRoot, "state.json")); !os.IsNotExist(err) {
				t.Fatalf("an invalid webhook left a reservation: %v", err)
			}
		})
	}
}

func TestFlagSendFreezesTheAppLinkOfANewEvent(t *testing.T) {
	f, event := flagFixture(t)
	link := filepath.Join(flagConfigDir(f), "app-link.json")
	writeJSON(t, link, map[string]string{"app_link": fixtureAppLink})
	var payload Payload
	f.deps.Transport = func(_ context.Context, _ string, body []byte) Observation {
		f.posts++
		_ = json.Unmarshal(body, &payload)
		return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
	}
	first, err := SendAgentEvent(f.deps, event)
	if err != nil || len(payload.Blocks) != 2 || payload.Blocks[1].Elements[0].Text != "<"+fixtureAppLink+"|Åpne plyapp>" {
		t.Fatalf("first: %+v, %v, %+v", first, err, payload)
	}
	// The link file is read for a new event only.
	if err := os.WriteFile(link, []byte(`{"app_link":"not a link"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if again, err := SendAgentEvent(f.deps, event); err != nil || !reflect.DeepEqual(first, again) || f.posts != 1 {
		t.Fatalf("repeat: %+v, %v", again, err)
	}
	event.EventID = "event-2"
	if out, err := SendAgentEvent(f.deps, event); exitOf(err) != 2 || f.posts != 1 {
		t.Fatalf("invalid link file: %+v, %v, %d posts", out, err, f.posts)
	}
}

func TestFlagSendUsesPhysicalPathsUnderTheContextRoot(t *testing.T) {
	f, event := flagFixture(t)
	work := f.request.Source.Worktree
	link := filepath.Join(f.root, "link")
	if err := os.Symlink(work, link); err != nil {
		t.Fatal(err)
	}
	f.deps.Getwd = func() (string, error) { return link, nil }
	event.ContextRoot = filepath.Join(link, "..")
	if out, err := SendAgentEvent(f.deps, event); err != nil {
		t.Fatalf("send through a symlink: %+v, %v", out, err)
	}
	requests := storedRequests(t, f)
	if len(requests) != 1 || requests[0].Source.Worktree != work || requests[0].Presentation.OriginCWD != work ||
		requests[0].Presentation.ContextRoot != f.root || requests[0].Presentation.Context != "worktree" {
		t.Fatalf("stored paths: %+v", requests)
	}

	// link/.. is the parent of the link's target, not of the link.
	nested := filepath.Join(f.root, "ply", "planning", "link")
	if err := os.Symlink(work, nested); err != nil {
		t.Fatal(err)
	}
	event.EventID, event.ContextRoot = "event-3", nested+string(filepath.Separator)+".."
	if out, err := SendAgentEvent(f.deps, event); err != nil {
		t.Fatalf("context root through a link: %+v, %v", out, err)
	}
	for _, request := range storedRequests(t, f) {
		if request.Presentation.ContextRoot != f.root || request.Presentation.Context != "worktree" {
			t.Fatalf("stored paths: %+v", request.Presentation)
		}
	}

	event.EventID, event.ContextRoot = "event-2", filepath.Join(f.root, "ply")
	if out, err := SendAgentEvent(f.deps, event); exitOf(err) != 2 || !strings.Contains(err.Error(), "--context-root") || f.posts != 2 {
		t.Fatalf("directory outside the context root: %+v, %v, %d posts", out, err, f.posts)
	}
}

func TestFlagSendAddsHerdrLabelsOnlyOutsideARegisteredSession(t *testing.T) {
	for name, c := range map[string]struct {
		workspace, tab, first string
	}{
		"proven origin":        {"ply-master", "  notify\tshort   form ", "21:00:00 · claude · ply-master › notify short form\n"},
		"long label":           {"ply-master", strings.Repeat("t", 40), "21:00:00 · claude · ply-master › " + strings.Repeat("t", 31) + "…\n"},
		"unproven origin":      {"", "", "21:00:00 · claude\n"},
		"one label only":       {"ply-master", "", "21:00:00 · claude\n"},
		"unsafe label":         {"ply-master", "<!here>", "21:00:00 · claude\n"},
		"webhook label":        {"ply-master", syntheticSecret, "21:00:00 · claude\n"},
		"unsafe after the cut": {"ply-master", strings.Repeat("t", 40) + "<", "21:00:00 · claude\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f, event := flagFixture(t)
			f.deps.HerdrLabels = func(provider string) (string, string) {
				if provider != "claude" {
					t.Errorf("provider %q", provider)
				}
				return c.workspace, c.tab
			}
			var payload Payload
			f.deps.Transport = func(_ context.Context, _ string, body []byte) Observation {
				f.posts++
				_ = json.Unmarshal(body, &payload)
				return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
			}
			if out, err := SendAgentEvent(f.deps, event); err != nil || !strings.HasPrefix(payload.Text, c.first) {
				t.Fatalf("send: %+v, %v, %q", out, err, payload.Text)
			}
		})
	}
}

func TestFlagSendIsAnonymousWhenTheSessionIsNotRegistered(t *testing.T) {
	f, event := flagFixture(t)
	f.deps.Sender = func() (*Sender, error) { return nil, ErrSenderNotRegistered }
	lookups := 0
	f.deps.HerdrLabels = func(string) (string, string) {
		lookups++
		return "ply-master", "tab"
	}
	out, err := SendAgentEvent(f.deps, event)
	if result, ok := out.(Result); err != nil || !ok || result.Sender != nil || lookups != 1 || f.posts != 1 {
		t.Fatalf("unregistered session: %+v, %v, %d lookups, %d posts", out, err, lookups, f.posts)
	}
	// A register that cannot be read is still an error.
	f.deps.Sender = func() (*Sender, error) { return nil, errors.New("register unreadable") }
	event.EventID = "event-2"
	if out, err := SendAgentEvent(f.deps, event); exitOf(err) != 2 || reasonCode(err) != "invalid_sender" || f.posts != 1 {
		t.Fatalf("unreadable register: %+v, %v, %d posts", out, err, f.posts)
	}
}

// After 30 days only the identity and final state of a notification are
// kept; a repeat of the event answers as for a delivered one and never sends.
func TestFlagSendRepeatAfter30DaysDoesNotResend(t *testing.T) {
	f, event := flagFixture(t)
	first, err := SendAgentEvent(f.deps, event)
	if err != nil || f.posts != 1 {
		t.Fatalf("first: %+v, %v", first, err)
	}
	later := f.deps
	later.Now = func() time.Time { return f.deps.Now().Add(31 * 24 * time.Hour) }
	next := event
	next.EventID = "event-2"
	if _, err := SendAgentEvent(later, next); err != nil || f.posts != 2 {
		t.Fatalf("next: %v, %d posts", err, f.posts)
	}
	db, err := loadDatabase(f.route)
	id := first.(Result).ID
	if err != nil || db.Records[id] != nil || db.Expired[id] == nil || db.Expired[id].State != "transport_acknowledged" {
		t.Fatalf("state after 30 days: %+v %v", db, err)
	}
	again, err := SendAgentEvent(later, event)
	result, ok := again.(Result)
	if err != nil || !ok || result.ID != id || result.State != "transport_acknowledged" || f.posts != 2 {
		t.Fatalf("repeat after 30 days: %+v, %v, %d posts", again, err, f.posts)
	}
	if last := result.Reasons[len(result.Reasons)-1]; last.Code != "expired_record" {
		t.Fatalf("reasons %+v", result.Reasons)
	}
	// The answer holds only what is stored, not the time or directory of the new call.
	if result.Event != nil || result.Source != (Source{}) {
		t.Fatalf("answer took values from the new call: %+v", result)
	}
	changed := event
	changed.Title = "Annet"
	out, err := SendAgentEvent(later, changed)
	if exitOf(err) != 4 || reasonCode(err) != "event_changed" || f.posts != 2 {
		t.Fatalf("changed text after 30 days: %+v, %v, %d posts", out, err, f.posts)
	}
}
