package workflownotification

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

const (
	quotaAlertActivity = "plyloop-quota-alert"
	quotaAlertWebhook  = "PLY_SLACK_WEBHOOK_URL"
	quotaAlertProvider = "ply"
	QuotaAlertSent     = "sent"
	QuotaAlertExisting = "already_sent"
	QuotaAlertSkipped  = "skipped"
)

type QuotaAlert struct {
	ReserveID, EventID, Title, Summary, NextAction string
}

func quotaAlertID(reserveID, eventID string) bool {
	return eventID == reserveID+"-6h" || eventID == reserveID+"-48h"
}

func nativePlyAlert(r Request) bool {
	return validNativeAlertID(r) &&
		r.Source.Worktree == r.Presentation.OriginCWD && r.Presentation.Herdr == nil &&
		r.Sender.ActorClaim == quotaAlertProvider && r.Event.Type == "agent_finished" &&
		r.Public.Status == "ready_for_your_check" && r.Public.NextActor == "user"
}

func quotaAlertConfigDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", localError(err)
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return "", localError(err)
	}
	return filepath.Join(home, ".config", "ply", "notifications", "ply-log"), nil
}

// The retired quota-alert job's notify.py key is sorted, compact UTF-8 JSON
// with one trailing newline. The folder and its lock are shared with that job.
func nativeAlertEventDir(routePath string, req Request) (string, error) {
	keyJSON, err := canonicaljson.Marshal(canonicaljson.Object{
		{Name: "activity", Value: req.Source.Activity},
		{Name: "event", Value: req.Event.ID},
		{Name: "run", Value: req.Source.Run},
	})
	if err != nil {
		return "", invalid()
	}
	key := strings.TrimPrefix(Digest(append(keyJSON, '\n')), "sha256:")
	return filepath.Join(filepath.Dir(routePath), "notification-events", key), nil
}

func preservedQuotaAlert(route Route, routeSHA, eventDir, id string) (string, error) {
	db, err := loadDatabase(route)
	if err != nil {
		return "", localError(err)
	}
	if db != nil {
		if db.RouteSHA != routeSHA {
			return "", conflict("route_changed", "Route bytes differ from the original state binding.")
		}
		if r := db.Records[id]; r != nil {
			if observedState(r) == "transport_acknowledged" {
				return QuotaAlertExisting, nil
			}
			return QuotaAlertSkipped, nil
		}
	}

	// notify.py freezes an apply marker before invoking Ply. A crash in
	// between leaves no transport record, but still bars a fresh attempt.
	raw, err := readFile(filepath.Join(eventDir, "apply-started.json"), 4096, true)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", localError(err)
	}
	var marker quotaAlertAttempt
	if _, err := strict(raw, &marker); err != nil || marker.ID != id || !digestPattern.MatchString(marker.Confirmation) {
		return "", conflict("legacy_attempt_unavailable", "The preserved quota notification attempt could not be verified.")
	}
	return QuotaAlertSkipped, nil
}

type quotaAlertAttempt struct {
	ID           string `json:"notification_id"`
	Confirmation string `json:"confirmation"`
}

func bindQuotaAlert(dir *os.File, routePath, stateRoot, sha string) error {
	const leaf = "binding.json"
	type binding struct {
		RoutePath string `json:"route"`
		StateRoot string `json:"state_root"`
		RouteSHA  string `json:"route_sha256"`
	}
	want := binding{routePath, stateRoot, sha}
	raw, err := readAt(dir, leaf, 64<<10, true)
	if errors.Is(err, os.ErrNotExist) {
		b, err := canonicaljson.Marshal(canonicaljson.Object{
			{Name: "route", Value: routePath},
			{Name: "route_sha256", Value: sha},
			{Name: "state_root", Value: stateRoot},
		})
		if err != nil {
			return invalid()
		}
		if err := writePrivateStateFile(dir, leaf, append(b, '\n')); err != nil {
			return localError(err)
		}
		return nil
	}
	if err != nil {
		return localError(err)
	}
	var got binding
	if _, err := strict(raw, &got); err != nil || got != want {
		return conflict("binding_changed", "The preserved notification route binding has changed.")
	}
	return nil
}

func quotaAlertCredential(d Dependencies, route Route) (string, error) {
	if value, present := d.LookupEnv(route.WebhookEnv); present {
		return value, nil
	}
	if route.WebhookEnv != quotaAlertWebhook {
		return "", nil
	}
	dir, err := quotaAlertConfigDir()
	if err != nil {
		return "", err
	}
	raw, err := readFile(filepath.Join(dir, "webhook"), 4096, true)
	if err != nil {
		return "", fail(2, "invalid_credential", "The private webhook credential file could not be read.")
	}
	return string(raw), nil
}

func quotaAlertAppLink(routePath string) (string, error) {
	raw, err := readFile(filepath.Join(filepath.Dir(routePath), "app-link.json"), 4096, true)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", localError(err)
	}
	var value struct {
		Link string `json:"app_link"`
	}
	if _, err := strict(raw, &value); err != nil || value.Link == "" {
		return "", invalid()
	}
	return value.Link, nil
}

func nativeAlertRequest(getwd func() (string, error), req Request, routePath string, now time.Time) ([]byte, error) {
	const timezone = "Europe/Oslo"
	zone, err := time.LoadLocation(timezone)
	if err != nil {
		return nil, localError(err)
	}
	cwd, err := getwd()
	if err != nil {
		return nil, localError(err)
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, localError(err)
	}
	root := filepath.Dir(cwd)
	context, err := filepath.Rel(root, cwd)
	if err != nil {
		return nil, localError(err)
	}
	link, err := quotaAlertAppLink(routePath)
	if err != nil {
		return nil, err
	}
	req.Kind = "ply.workflow.notification-request"
	req.SchemaVersion = documentlessSchema
	if link != "" {
		req.SchemaVersion = appLinkSchema
	}
	req.Source.Kind = "external"
	req.Source.Worktree = cwd
	req.Sender.ActorClaim = quotaAlertProvider
	req.Event.Type = "agent_finished"
	req.Event.Phase = "after_start"
	req.Event.OccurredAt = stamp(now)
	req.Public.NextActor = "user"
	req.Public.Status = "ready_for_your_check"
	req.Presentation = &Presentation{
		Provider: quotaAlertProvider, OriginCWD: cwd, ContextRoot: root, Context: filepath.ToSlash(context),
		Timezone: timezone, LocalOccurredAt: now.In(zone).Format(time.RFC3339), AppLink: link,
	}
	return json.Marshal(req)
}

func SendQuotaAlert(d Dependencies, routePath string, alert QuotaAlert) (string, error) {
	if !cleanText(alert.ReserveID, 77) || !cleanText(alert.EventID, 80) ||
		!quotaAlertID(alert.ReserveID, alert.EventID) {
		return "", invalid()
	}
	req := Request{
		Source: Source{Activity: quotaAlertActivity, Run: alert.ReserveID},
		Event:  &Event{ID: alert.EventID},
		Public: Public{TaskTitle: alert.Title, Summary: alert.Summary, NextAction: alert.NextAction},
	}
	return sendNativeAlert(d, routePath, req)
}

// Quota and workspace alerts use the same route, durable reservation and
// replay handling. Their event identities belong to separate activities.
func sendNativeAlert(d Dependencies, routePath string, req Request) (string, error) {
	if routePath == "" {
		dir, err := quotaAlertConfigDir()
		if err != nil {
			return "", err
		}
		routePath = filepath.Join(dir, "route.json")
	}
	routePath, err := filesystem.Abs(d.Getwd, routePath)
	if err != nil {
		return "", localError(err)
	}
	raw, err := readFile(routePath, 16<<10, false)
	if err != nil {
		return "", sourceError(err, false, false)
	}
	route, err := parseRoute(raw, "")
	if err != nil {
		return "", err
	}
	sha := Digest(raw)
	req.Route = route.Name
	id := identity(req)
	eventDir, err := nativeAlertEventDir(routePath, req)
	if err != nil {
		return "", err
	}
	if path, err := filepath.Rel(route.StateRoot, eventDir); err != nil ||
		(path != ".." && !strings.HasPrefix(path, ".."+string(filepath.Separator))) {
		return "", invalid()
	}
	if status, err := preservedQuotaAlert(route, sha, eventDir, id); status != "" || err != nil {
		return status, err
	}
	// The old helper takes this lock before it writes its apply marker. Hold
	// it through Ply's durable reservation so either entrance wins once.
	root, err := stateDirectory(filepath.Dir(eventDir), true)
	if err != nil {
		return "", localError(err)
	}
	defer root.Close()
	dir, err := stateDirectory(eventDir, true)
	if err != nil {
		return "", localError(err)
	}
	defer dir.Close()
	unlock, err := lockState(dir)
	if err != nil {
		return "", localError(err)
	}
	defer unlock()
	if status, err := preservedQuotaAlert(route, sha, eventDir, id); status != "" || err != nil {
		return status, err
	}

	secret, err := quotaAlertCredential(d, route)
	if err != nil {
		return "", err
	}
	if !credential(secret) {
		return "", fail(2, "invalid_credential", "The named webhook credential is missing or invalid.")
	}
	if _, err = parseRoute(raw, secret); err != nil {
		return "", err
	}
	deps := d
	deps.LookupEnv = func(name string) (string, bool) {
		if name != route.WebhookEnv {
			return "", false
		}
		return secret, true
	}
	if err := bindQuotaAlert(dir, routePath, route.StateRoot, sha); err != nil {
		return "", err
	}
	leaf := "workspace-clean-request.json"
	if req.Source.Activity == quotaAlertActivity {
		leaf = "quota-alert-request.json"
	}
	raw, err = readAt(dir, leaf, 64<<10, true)
	if errors.Is(err, os.ErrNotExist) {
		raw, err = nativeAlertRequest(d.Getwd, req, routePath, d.Now())
		if err != nil {
			return "", err
		}
		if _, err := parseRequest(raw, secret); err != nil {
			return "", err
		}
		if err := writePrivateStateFile(dir, leaf, raw); err != nil {
			return "", localError(err)
		}
	} else if err != nil {
		return "", localError(err)
	}
	stored, err := parseStoredRequest(raw, secret)
	if err != nil || identity(stored) != id {
		return "", conflict("binding_changed", "The preserved notification does not match this event.")
	}
	in := Input{Operation: "send", Route: routePath, File: filepath.Join(eventDir, leaf)}
	out, err := Execute(deps, in)
	if err != nil {
		return "", err
	}
	preview := out.(Preview)
	if preview.Route.SHA256 != sha || preview.ID != id {
		return "", conflict("binding_changed", "The notification route or request changed before sending.")
	}
	if preview.ExistingState != nil {
		if *preview.ExistingState == "transport_acknowledged" {
			return QuotaAlertExisting, nil
		}
		return QuotaAlertSkipped, nil
	}
	in.Apply, in.Confirm = true, *preview.Confirmation
	marker, _ := json.Marshal(quotaAlertAttempt{id, in.Confirm})
	if err := writePrivateStateFile(dir, "apply-started.json", marker); err != nil {
		return "", localError(err)
	}
	if _, err := Execute(deps, in); err != nil {
		return "", err
	}
	return QuotaAlertSent, nil
}
