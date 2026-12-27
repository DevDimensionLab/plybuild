package workflownotification

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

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

// preservedQuotaAlert finds what an earlier call left for the event: its
// stored notification, or an attempt marker without one.
func preservedQuotaAlert(route Route, routeSHA, eventDir, id string) (string, *record, *expiredRecord, error) {
	db, err := loadDatabase(route)
	if err != nil {
		return "", nil, nil, localError(err)
	}
	if db != nil {
		if db.RouteSHA != routeSHA {
			return "", nil, nil, conflict("route_changed", "Route bytes differ from the original state binding.")
		}
		if r := db.Records[id]; r != nil {
			if state := observedState(r); state == "transport_acknowledged" || state == "not_configured" {
				return QuotaAlertExisting, r, nil, nil
			}
			return QuotaAlertSkipped, r, nil, nil
		}
		if x := db.Expired[id]; x != nil {
			if x.State == "transport_acknowledged" || x.State == "not_configured" {
				return QuotaAlertExisting, nil, x, nil
			}
			return QuotaAlertSkipped, nil, x, nil
		}
	}

	// notify.py freezes an apply marker before invoking Ply. A crash in
	// between leaves no transport record, but still bars a fresh attempt.
	raw, err := readFile(filepath.Join(eventDir, "apply-started.json"), 4096, true)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, nil, nil
	}
	if err != nil {
		return "", nil, nil, localError(err)
	}
	var marker quotaAlertAttempt
	if _, err := strict(raw, &marker); err != nil || marker.ID != id || !digestPattern.MatchString(marker.Confirmation) {
		return "", nil, nil, conflict("legacy_attempt_unavailable", "The preserved quota notification attempt could not be verified.")
	}
	return QuotaAlertSkipped, nil, nil, nil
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
	home, err := notificationHome()
	if err != nil {
		return "", err
	}
	raw, err := readCredentialFile(filepath.Join(notificationConfigDir(home), "webhook"), 4096)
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
func sendNativeAlert(d Dependencies, requestedRoute string, req Request) (string, error) {
	leaf := "workspace-clean-request.json"
	if req.Source.Activity == quotaAlertActivity {
		leaf = "quota-alert-request.json"
	}
	status, _, err := sendNativeEvent(d, requestedRoute, nativeEvent{
		request: req, leaf: leaf, marker: true,
		build: func(route Route, routePath, _ string) ([]byte, error) {
			req.Route = route.Name
			return nativeAlertRequest(d.Getwd, req, routePath, d.Now())
		},
	})
	return status, err
}

// nativeEvent is an event Ply freezes in the route's event folder and sends
// itself: a quota or workspace alert, or an agent event given as flags.
type nativeEvent struct {
	// request carries the identity: activity, run and event ID.
	request Request
	// leaf is the frozen request in the event folder.
	leaf string
	// build returns the request of a new event. It runs once per event; a
	// repeated call sends the frozen bytes.
	build func(route Route, routePath, secret string) ([]byte, error)
	// repeat, when set, makes a repeated call return the stored notification
	// as show does, after refusing a call that describes another event.
	repeat func(stored Request) error
	// webhookEnv, when set, is the only credential variable the route may name.
	webhookEnv string
	// marker writes notify.py's attempt marker before apply. An attempt that
	// then fails before its reservation is never sent again.
	marker bool
}

// sendNativeEvent returns sent, already_sent or skipped, and with
// event.repeat the stored notification when there is one.
func sendNativeEvent(d Dependencies, requestedRoute string, event nativeEvent) (string, any, error) {
	resolved, err := resolveRoute(d, requestedRoute)
	if err != nil {
		return "", nil, err
	}
	route, routePath, sha := resolved.Route, resolved.path, resolved.sha
	req := event.request
	req.Route = route.Name
	id := identity(req)
	eventDir, err := nativeAlertEventDir(routePath, req)
	if err != nil {
		return "", nil, err
	}
	if path, err := filepath.Rel(route.StateRoot, eventDir); err != nil ||
		(path != ".." && !strings.HasPrefix(path, ".."+string(filepath.Separator))) {
		return "", nil, invalid()
	}
	preserved := func() (string, any, error) {
		status, prior, expired, err := preservedQuotaAlert(route, sha, eventDir, id)
		if err == nil && expired != nil && event.repeat != nil {
			out := expiredResult(id, expired, route, sha)
			if expired.PublicSHA != digestValue(req.Public) {
				err := conflict("event_changed", "This event is already stored with other public text. A new event needs a new --event-id.")
				out.Reasons = append(out.Reasons, ErrorOutput(err).Reasons...)
				return "", out, err
			}
			return status, out, nil
		}
		if err != nil || prior == nil || event.repeat == nil {
			return status, nil, err
		}
		out, err := Execute(d, Input{Operation: "show", Route: requestedRoute, ID: id})
		if err != nil {
			return "", out, err
		}
		if err := event.repeat(prior.Request); err != nil {
			stored := out.(Result)
			stored.Reasons = append(stored.Reasons, ErrorOutput(err).Reasons...)
			return "", stored, err
		}
		return status, out, nil
	}
	if status, out, err := preserved(); status != "" || err != nil {
		return status, out, err
	}
	// The old helper takes this lock before it writes its apply marker. Hold
	// it through Ply's durable reservation so either entrance wins once.
	if route.Transport == localTransport {
		config, err := walkDirectory(filepath.Dir(routePath), true)
		if err != nil {
			return "", nil, localError(err)
		}
		if err := config.Close(); err != nil {
			return "", nil, localError(err)
		}
	}
	root, err := stateDirectory(filepath.Dir(eventDir), true)
	if err != nil {
		return "", nil, localError(err)
	}
	defer func() { _ = root.Close() }() // The directory handle has no buffered writes.
	dir, err := stateDirectory(eventDir, true)
	if err != nil {
		return "", nil, localError(err)
	}
	defer func() { _ = dir.Close() }() // The directory handle has no buffered writes.
	unlock, err := lockState(dir)
	if err != nil {
		return "", nil, localError(err)
	}
	defer unlock()
	if status, out, err := preserved(); status != "" || err != nil {
		return status, out, err
	}

	var secret string
	deps := d
	if route.Transport != localTransport {
		if event.webhookEnv != "" && route.WebhookEnv != event.webhookEnv {
			return "", nil, fail(2, "invalid_credential", "The route must name "+event.webhookEnv+" as its webhook variable.")
		}
		secret, err = quotaAlertCredential(d, route)
		if err != nil {
			return "", nil, err
		}
		if err := resolved.validateCredential(secret); err != nil {
			return "", nil, err
		}
		deps.LookupEnv = func(name string) (string, bool) {
			if name != route.WebhookEnv {
				return "", false
			}
			return secret, true
		}
	}
	if err := bindQuotaAlert(dir, routePath, route.StateRoot, sha); err != nil {
		return "", nil, err
	}
	raw, err := readAt(dir, event.leaf, 64<<10, true)
	if errors.Is(err, os.ErrNotExist) {
		raw, err = event.build(route, routePath, secret)
		if err != nil {
			return "", nil, err
		}
		if _, err := parseRequest(raw, secret); err != nil {
			return "", nil, err
		}
		if err := writePrivateStateFile(dir, event.leaf, raw); err != nil {
			return "", nil, localError(err)
		}
	} else if err != nil {
		return "", nil, localError(err)
	}
	stored, err := parseStoredRequest(raw, secret)
	if err != nil || identity(stored) != id {
		return "", nil, conflict("binding_changed", "The preserved notification does not match this event.")
	}
	if event.repeat != nil {
		if err := event.repeat(stored); err != nil {
			return "", nil, err
		}
	}
	in := Input{Operation: "send", Route: requestedRoute, File: filepath.Join(eventDir, event.leaf)}
	out, err := Execute(deps, in)
	if err != nil {
		return "", out, err
	}
	preview := out.(Preview)
	if preview.Route.SHA256 != sha || preview.ID != id {
		return "", nil, conflict("binding_changed", "The notification route or request changed before sending.")
	}
	if preview.ExistingState != nil {
		return preserved()
	}
	in.Apply, in.Confirm = true, *preview.Confirmation
	if event.marker {
		marker, _ := json.Marshal(quotaAlertAttempt{id, in.Confirm})
		if err := writePrivateStateFile(dir, "apply-started.json", marker); err != nil {
			return "", nil, localError(err)
		}
	}
	out, err = Execute(deps, in)
	if err != nil {
		return "", out, err
	}
	return QuotaAlertSent, out, nil
}
