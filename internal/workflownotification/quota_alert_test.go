package workflownotification

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQuotaAlertDoesNotResendChangedSummary(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	writeJSON(t, filepath.Join(f.root, "app-link.json"), map[string]string{"app_link": fixtureAppLink})
	var payload Payload
	f.deps.Transport = func(_ context.Context, _ string, body []byte) Observation {
		f.posts++
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatal(err)
		}
		return Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
	}
	alert := QuotaAlert{
		ReserveID: "reserve-1", EventID: "reserve-1-48h",
		Title: "Kvote går ut innen 48h: codex full", Summary: "Weekly 30 % igjen",
		NextAction: "Bruk kvoten før den går ut, hvis det lønner seg.",
	}
	if status, err := SendQuotaAlert(f.deps, f.input.Route, alert); status != "sent" || err != nil {
		t.Fatalf("first alert: %s, %v", status, err)
	}
	if len(payload.Blocks) != 2 || !strings.HasPrefix(payload.Text, "21:00:00 · ply\n") ||
		!strings.Contains(payload.Text, "Weekly 30 % igjen") ||
		payload.Blocks[1].Elements[0].Text != "<"+fixtureAppLink+"|Åpne plyapp>" {
		t.Fatalf("payload: %+v", payload)
	}
	db, err := loadDatabase(f.route)
	if err != nil || db == nil || len(db.Records) != 1 {
		t.Fatalf("read stored notification: %v", err)
	}
	for id, record := range db.Records {
		if record.Request.Source.Worktree != f.request.Source.Worktree || record.Request.Presentation.Provider != "ply" || record.Request.Sender.ActorClaim != "ply" {
			t.Fatalf("stored notification has the wrong origin: %s", id)
		}
		out, err := Execute(f.deps, Input{Operation: "show", Route: f.input.Route, ID: id})
		if err != nil || out.(Result).State != "transport_acknowledged" {
			t.Fatalf("existing notification reader: %v, %v", out, err)
		}
	}
	alert.Summary = "Weekly 25 % igjen"
	if status, err := SendQuotaAlert(f.deps, f.input.Route, alert); status != "already_sent" || err != nil || f.posts != 1 {
		t.Fatalf("repeat: %s, %v, %d posts", status, err, f.posts)
	}
	alert.EventID, alert.Title = "reserve-1-6h", "Kvote går ut innen 6h: codex full"
	if status, err := SendQuotaAlert(f.deps, f.input.Route, alert); status != "sent" || err != nil || f.posts != 2 {
		t.Fatalf("second threshold: %s, %v, %d posts", status, err, f.posts)
	}
}

func TestPlyOriginIsLimitedToNativeQuotaAlerts(t *testing.T) {
	f := newFixture(t)
	f.request.Presentation.Provider = "ply"
	f.request.Sender.ActorClaim = "ply"
	f.request.Source.Activity = "plyloop-quota-alert"
	f.request.Source.Worktree = f.request.Presentation.OriginCWD
	f.request.Source.Run = "reserve-1"
	f.request.Event.ID = "reserve-1-48h"
	f.request.Public.NextActor = "user"
	f.request.Public.Status = "ready_for_your_check"
	raw, err := json.Marshal(f.request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseRequest(raw, syntheticSecret); err != nil {
		t.Fatalf("native quota alert without app link: %v", err)
	}
	for _, test := range []struct {
		name   string
		change func(Request) Request
	}{
		{"other activity", func(r Request) Request { r.Source.Activity = "other"; return r }},
		{"other event", func(r Request) Request { e := *r.Event; e.ID = "other"; r.Event = &e; return r }},
		{"other sender", func(r Request) Request { r.Sender.ActorClaim = "claude"; return r }},
		{"other status", func(r Request) Request { r.Public.Status = "done"; return r }},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, err := json.Marshal(test.change(f.request))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parseRequest(raw, syntheticSecret); err == nil {
				t.Fatal("accepted ply origin outside the native quota event contract")
			}
		})
	}
}

func TestQuotaAlertHonorsLegacyNotificationReceipt(t *testing.T) {
	f := newFixture(t)
	f.request.Source.Activity = "plyloop-quota-alert"
	f.request.Source.Run = "reserve-1"
	f.request.Event.ID = "reserve-1-6h"
	f.request.Public.Status = "ready_for_your_check"
	f.request.Sender.ActorClaim = "claude"
	f.save(t)
	if _, err := f.apply(t, f.preview(t)); err != nil {
		t.Fatal(err)
	}
	f.deps.LookupEnv = func(string) (string, bool) { return "", false }
	status, err := SendQuotaAlert(f.deps, f.input.Route, QuotaAlert{
		ReserveID: "reserve-1", EventID: "reserve-1-6h",
		Title: "Kvote går ut innen 6h: codex full", Summary: "Changed quota",
		NextAction: "Bruk kvoten før den går ut, hvis det lønner seg.",
	})
	if status != "already_sent" || err != nil || f.posts != 1 {
		t.Fatalf("legacy replay: %s, %v, %d posts", status, err, f.posts)
	}
}

func TestQuotaAlertPreservesLegacyAttemptWithoutReceipt(t *testing.T) {
	f := newFixture(t)
	// The name and ID are recorded from the Python helper's event naming and
	// the workflow notification identity for this fixture.
	dir := filepath.Join(f.root, "notification-events", "5b1e427753e62e8bca24881d9d1de0bc55cdbed2fdfede63ebd004bfc479c156")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(dir, "apply-started.json"), map[string]string{
		"notification_id": "ntf_e670385df96e1e69b77ac15c677eed9720f340089c920d37d0c25ffa692f0581",
		"confirmation":    "sha256:" + strings.Repeat("a", 64),
	})
	status, err := SendQuotaAlert(f.deps, f.input.Route, QuotaAlert{
		ReserveID: "reserve-1", EventID: "reserve-1-6h",
		Title: "Kvote går ut innen 6h: codex full", Summary: "Changed quota",
		NextAction: "Bruk kvoten før den går ut, hvis det lønner seg.",
	})
	if status != "skipped" || err != nil || f.posts != 0 {
		t.Fatalf("legacy reservation without receipt: %s, %v, %d posts", status, err, f.posts)
	}
	if _, err := os.Stat(f.route.StateRoot); !os.IsNotExist(err) {
		t.Fatalf("legacy marker must prevent a new reservation: %v", err)
	}
}

func TestQuotaAlertDefaultCredentialUsesPrivateFileOnlyWhenEnvironmentIsAbsent(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", f.root)
	dir := filepath.Join(f.root, ".config", "ply", "notifications", "ply-log")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "webhook"), []byte(syntheticSecret), 0600); err != nil {
		t.Fatal(err)
	}
	f.route.WebhookEnv = "PLY_SLACK_WEBHOOK_URL"
	f.deps.LookupEnv = func(string) (string, bool) { return "", false }
	got, err := quotaAlertCredential(f.deps, f.route)
	if err != nil || got != syntheticSecret {
		t.Fatal("authorized private file was not used", err)
	}
	f.deps.LookupEnv = func(string) (string, bool) { return "", true }
	got, err = quotaAlertCredential(f.deps, f.route)
	if err != nil || got != "" {
		t.Fatal("explicit empty environment entry was ignored", err)
	}
}

func TestQuotaAlertStoredWithoutRoute(t *testing.T) {
	f := newFixture(t)
	t.Setenv("HOME", f.root)
	alert := QuotaAlert{ReserveID: "reserve-1", EventID: "reserve-1-6h", Title: "Kvote går ut", Summary: "6h igjen", NextAction: "Bruk kvoten."}
	for _, want := range []string{QuotaAlertSent, QuotaAlertExisting} {
		status, err := SendQuotaAlert(f.deps, "", alert)
		if err != nil || status != want || f.posts != 0 {
			t.Fatalf("status %q, want %q, posts=%d: %v", status, want, f.posts, err)
		}
	}
}

// The webhook file is a credential: exactly 0600, owned by the user and
// without a second hard link.
func TestQuotaAlertCredentialFileMustBeExactlyPrivate(t *testing.T) {
	for name, spoil := range map[string]func(*testing.T, string){
		"not writable by the owner": func(t *testing.T, path string) {
			if err := os.Chmod(path, 0400); err != nil {
				t.Fatal(err)
			}
		},
		"a setuid bit": func(t *testing.T, path string) {
			if err := os.Chmod(path, 0600|os.ModeSetuid); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Stat(path); err != nil || info.Mode()&os.ModeSetuid == 0 {
				t.Skipf("the file system did not keep the setuid bit: %v, %v", info, err)
			}
		},
		"a second hard link": func(t *testing.T, path string) {
			if err := os.Link(path, path+"-link"); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			t.Setenv("HOME", f.root)
			dir := filepath.Join(f.root, ".config", "ply", "notifications", "ply-log")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "webhook"), []byte(syntheticSecret), 0600); err != nil {
				t.Fatal(err)
			}
			spoil(t, filepath.Join(dir, "webhook"))
			f.route.WebhookEnv = "PLY_SLACK_WEBHOOK_URL"
			f.deps.LookupEnv = func(string) (string, bool) { return "", false }
			if got, err := quotaAlertCredential(f.deps, f.route); exitOf(err) != 2 || got != "" {
				t.Fatalf("credential file was read: %v", err)
			}
		})
	}
}
