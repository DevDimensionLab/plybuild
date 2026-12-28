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
	f := newFixture(t)
	writeJSON(t, filepath.Join(notificationConfigDir(f.root), "app-link.json"), map[string]string{"app_link": fixtureAppLink})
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
	if status, err := SendQuotaAlert(f.deps, alert); status != "sent" || err != nil {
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
		out, err := Execute(f.deps, Input{Operation: "show", ID: id})
		if err != nil || out.(Result).State != "transport_acknowledged" {
			t.Fatalf("existing notification reader: %v, %v", out, err)
		}
	}
	alert.Summary = "Weekly 25 % igjen"
	if status, err := SendQuotaAlert(f.deps, alert); status != "already_sent" || err != nil || f.posts != 1 {
		t.Fatalf("repeat: %s, %v, %d posts", status, err, f.posts)
	}
	alert.EventID, alert.Title = "reserve-1-6h", "Kvote går ut innen 6h: codex full"
	if status, err := SendQuotaAlert(f.deps, alert); status != "sent" || err != nil || f.posts != 2 {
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
	if _, err := SetupSlack(f.deps, false, true); err != nil {
		t.Fatal(err)
	}
	status, err := SendQuotaAlert(f.deps, QuotaAlert{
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
	dir := filepath.Join(notificationConfigDir(f.root), "notification-events", "5b1e427753e62e8bca24881d9d1de0bc55cdbed2fdfede63ebd004bfc479c156")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(dir, "apply-started.json"), map[string]string{
		"notification_id": "ntf_0876e50f32cace44cc0faa606a1ad55ee53a45bf44945ae6ca5fe139a36fe473",
		"confirmation":    "sha256:" + strings.Repeat("a", 64),
	})
	status, err := SendQuotaAlert(f.deps, QuotaAlert{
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

func TestQuotaAlertStoredWithDispatchDisabled(t *testing.T) {
	f := newFixture(t)
	if _, err := SetupSlack(f.deps, false, true); err != nil {
		t.Fatal(err)
	}
	alert := QuotaAlert{ReserveID: "reserve-1", EventID: "reserve-1-6h", Title: "Kvote går ut", Summary: "6h igjen", NextAction: "Bruk kvoten."}
	for _, want := range []string{QuotaAlertSent, QuotaAlertExisting} {
		status, err := SendQuotaAlert(f.deps, alert)
		if err != nil || status != want || f.posts != 0 {
			t.Fatalf("status %q, want %q, posts=%d: %v", status, want, f.posts, err)
		}
	}
}

func TestNativeAlertsUseTheMachineDispatchSetting(t *testing.T) {
	f, _ := flagFixture(t)
	if _, err := SetupSlack(f.deps, false, true); err != nil {
		t.Fatal(err)
	}
	send := func(suffix string) {
		t.Helper()
		reserve := "reserve-" + suffix
		if _, err := SendQuotaAlert(f.deps, QuotaAlert{
			ReserveID: reserve, EventID: reserve + "-6h", Title: "Kvote går ut", Summary: "6h igjen", NextAction: "Bruk kvoten.",
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := SendWorkspaceCleanAlert(f.deps, WorkspaceCleanAlert{
			Condition: suffix, Title: "Lite diskplass", Summary: "Disken er 81 prosent full.", NextAction: "Frigjør plass.",
		}); err != nil {
			t.Fatal(err)
		}
	}
	send("disabled")
	if f.posts != 0 {
		t.Fatalf("disabled: %d posts", f.posts)
	}
	if _, err := SetupSlack(f.deps, true, false); err != nil {
		t.Fatal(err)
	}
	send("disabled")
	send("enabled")
	if len(storedRequests(t, f)) != 4 || f.posts != 2 {
		t.Fatalf("expected four stored alerts and two posts, got %d posts", f.posts)
	}
}
