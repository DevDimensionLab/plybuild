package workflownotification

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
)

type prepared struct {
	getwd            func() (string, error)
	uncertain        bool
	input            Input
	route            Route
	routeSHA, secret string
	db               *database
	prior            *record
	current          *record
	preview          Preview
}

func localError(e error) error {
	if _, ok := e.(*Error); ok {
		return e
	}
	return fail(1, "local_io", "Local notification storage could not be read or written.")
}
func conflict(code, message string) error { return fail(4, code, message) }
func sourceError(e error, existing, apply bool) error {
	if existing || apply {
		return conflict("source_changed", "The confirmed source is no longer current.")
	}
	return fail(2, "invalid_source", "Source files or their identities could not be validated.")
}
func noEffects() []string { return []string{} }

// registeredSender is the caller's registered session, or nil outside one.
func registeredSender(d Dependencies) (*Sender, error) {
	if d.Sender == nil {
		return nil, nil
	}
	sender, err := d.Sender()
	if err != nil {
		return nil, fail(2, "invalid_sender", err.Error())
	}
	return sender, nil
}

func bindSender(in Input, prior *record, d Dependencies, req Request, raw []byte) (Request, *Sender, []byte, error) {
	originalName := req.Sender.Name
	var sender *Sender
	switch in.Operation {
	case "send":
		req.Sender.Name = ""
		if prior != nil && prior.Request.Sender.Name != "" {
			req.Sender.Name = prior.Request.Sender.Name
			sender = prior.Sender
		} else if prior == nil {
			var err error
			sender, err = registeredSender(d)
			if err != nil {
				return req, nil, nil, err
			}
			if sender != nil {
				req.Sender.Name = sender.Name
			}
		}
	case "retry":
		if prior.Request.Sender.Name != "" {
			req.Sender.Name = prior.Request.Sender.Name
			sender = prior.Sender
		}
	}
	requestBytes := raw
	if req.Sender.Name != originalName || req.Sender.Name != "" {
		var err error
		requestBytes, err = json.Marshal(req)
		if err != nil || len(requestBytes) > 64<<10 {
			return req, nil, nil, invalid()
		}
	}
	return req, sender, requestBytes, nil
}

func prepare(d Dependencies, in Input) (*prepared, error) {
	p := &prepared{input: in, getwd: d.Getwd}
	resolved, e := resolveRoute(d, in.Route)
	if e != nil {
		return p, e
	}
	p.route, p.routeSHA = resolved.Route, resolved.sha
	p.db, e = loadDatabase(p.route)
	if e != nil {
		if typed, ok := localError(e).(*Error); ok && typed.Code != "invalid_state_parent" {
			p.uncertain = true
		}
		return p, localError(e)
	}
	if p.db != nil && p.db.RouteSHA != p.routeSHA {
		return p, conflict("route_changed", "Route bytes differ from the original state binding.")
	}
	if in.Operation == "list" {
		return p, nil
	}
	if in.Operation == "show" || in.Operation == "retry" {
		if !idPattern.MatchString(in.ID) || p.db == nil || p.db.Records[in.ID] == nil {
			return p, conflict("unknown_id", "No notification with this ID exists in this route.")
		}
		p.prior = p.db.Records[in.ID]
		p.current = p.prior
		if in.Operation == "show" {
			return p, nil
		}
		if p.prior.historical {
			return p, conflict(historicalReason.Code, historicalReason.Message)
		}
	}
	var raw []byte
	var req Request
	var requestPath string
	if in.Operation == "send" {
		requestPath, e = filesystem.Abs(d.Getwd, in.File)
		if e != nil {
			return p, invalid()
		}
		raw, e = readFile(requestPath, 64<<10, false)
		if e != nil {
			return p, sourceError(e, false, in.Apply)
		}
		req, e = parseStoredRequest(raw, "")
		if e != nil {
			return p, e
		}
		if p.db != nil {
			p.prior = p.db.Records[identity(req)]
			if p.db.Expired[identity(req)] != nil {
				return p, conflict(expiredReason.Code, expiredReason.Message)
			}
		}
	} else {
		requestPath = p.prior.RequestPath
		raw, e = readFile(requestPath, 64<<10, false)
		if e != nil {
			return p, conflict("request_changed", "The original request file has changed or is unavailable.")
		}
		req, e = parseStoredRequest(raw, "")
		if e != nil {
			return p, e
		}
	}
	if p.route.Transport != localTransport {
		p.secret, _ = d.LookupEnv(p.route.WebhookEnv)
		if e := resolved.validateCredential(p.secret); e != nil {
			return p, e
		}
	}
	if _, e = parseRequestMode(raw, p.secret, p.prior == nil); e != nil {
		return p, e
	}
	originalRaw := raw
	if req.Route != p.route.Name {
		return p, invalid()
	}
	if req.Source.Worktree == p.route.StateRoot {
		return p, invalid()
	}
	for _, path := range []string{requestPath, resolved.path, req.Source.Worktree} {
		if strings.HasPrefix(path, p.route.StateRoot+string(filepath.Separator)) {
			return p, invalid()
		}
	}
	if e = checkSources(req); e != nil {
		return p, sourceError(e, p.prior != nil, in.Apply)
	}
	req, sender, requestBytes, bindErr := bindSender(in, p.prior, d, req, raw)
	if bindErr != nil {
		return p, bindErr
	}
	// Retry is bound to the original file too, not just a deserialized copy.
	if in.Operation == "retry" {
		current, e := readFile(requestPath, 64<<10, false)
		if e != nil || Digest(current) != Digest(raw) {
			return p, conflict("request_changed", "The original request file has changed or is unavailable.")
		}
	}
	payload := message(req)
	basis := digestValue([]any{Digest(originalRaw), requestPath, p.routeSHA, p.route.StateRoot, Digest([]byte(p.secret)), digestValue(payload), req.Source})
	p.current = &record{RequestBytes: requestBytes, RequestPath: requestPath, Request: req, Route: p.route, RouteSHA: p.routeSHA, CredentialSHA: Digest([]byte(p.secret)), Basis: basis, Payload: payload, Attempts: []Attempt{}}
	p.current.Sender = sender
	p.current.SenderBytes, _ = json.Marshal(sender)
	payload = p.current.Payload
	if p.prior != nil && p.prior.Basis != p.current.Basis {
		return p, conflict("binding_changed", "The immutable notification or credential binding has changed.")
	}
	id := identity(req)
	requestSHABytes := raw
	if in.Operation == "send" && req.Sender.Name != "" {
		requestSHABytes = requestBytes
	}
	p.preview = Preview{Kind: "ply.workflow.notification-preview", SchemaVersion: 1, ID: id, RequestSHA: Digest(requestSHABytes), Operation: in.Operation, Allowed: true, Reasons: []Reason{}, Route: p.route.view(p.routeSHA), StateRoot: p.route.StateRoot, NextAttempt: 1, Payload: payload, PayloadSHA: digestValue(payload), Effects: []string{"Preserve a private durable attempt reservation and receipt.", "Perform at most one Slack POST."}, SourceKind: req.Source.Kind}
	if p.route.Transport == localTransport {
		p.preview.Effects = []string{"Store the notification locally."}
	}
	if p.prior != nil {
		s := observedState(p.prior)
		p.preview.ExistingState = &s
	}
	if in.Operation == "send" && p.prior != nil {
		p.preview.Confirmation = &p.prior.SendConfirmation
		p.preview.Effects = noEffects()
		p.current = p.prior
		return p, nil
	}
	var attempts []Attempt
	var deadline *string
	if in.Operation == "retry" {
		p.current = p.prior
		attempts = p.prior.Attempts
		p.preview.NextAttempt = len(attempts) + 1
		last := attempts[len(attempts)-1]
		deadline = last.RetryNotBefore
		// Previously registered retry confirmations are readback authority, even when
		// the current terminal state cannot be retried again.
		if in.Apply {
			for _, a := range attempts[1:] {
				if in.Confirm == a.Confirmation {
					p.preview.Confirmation = &a.Confirmation
					p.preview.Effects = noEffects()
					return p, nil
				}
			}
		}
		state := observedState(p.prior)
		if state != "rejected" && state != "not_sent" && state != "rate_limited" {
			return blocked(p, "retry_forbidden", "Only a documented rejection or proven non-delivery permits retry. Unknown and acknowledged delivery cannot be retried.")
		}
		if state == "rate_limited" {
			if deadline == nil {
				return p, fail(1, "state_corrupt", "A rate-limited attempt has no valid deadline.")
			}
			t, e := time.Parse(time.RFC3339, *deadline)
			if e != nil {
				return p, fail(1, "state_corrupt", "A rate-limited attempt has no valid deadline.")
			}
			if d.Now().Before(t) {
				return blocked(p, "retry_too_early", "The retry deadline has not been reached.")
			}
		}
	}
	confirmation := digestValue([]any{p.current.Basis, in.Operation, p.preview.NextAttempt, attempts, deadline})
	p.preview.Confirmation = &confirmation
	if in.Operation == "send" {
		p.current.SendConfirmation = confirmation
	}
	return p, nil
}
func blocked(p *prepared, code, msg string) (*prepared, error) {
	p.preview.Allowed = false
	p.preview.Confirmation = nil
	p.preview.Effects = noEffects()
	p.preview.Reasons = []Reason{{code, msg}}
	return p, conflict(code, msg)
}
func freshness(p *prepared) string {
	r := p.prior
	if r == nil {
		return "unavailable"
	}
	b, e := readFile(r.RequestPath, 64<<10, false)
	if e != nil {
		return "unavailable"
	}
	changed := p.routeSHA != r.RouteSHA || Digest(b) != Digest(r.RequestBytes)
	if changed {
		return "changed"
	}
	if checkSources(r.Request) != nil {
		return "changed"
	}
	return "current"
}
func failureOutput(p *prepared, err error) any {
	if p != nil && p.uncertain {
		id := p.input.ID
		var source any
		var event any
		var requestSHA any
		if p.input.Operation == "send" {
			path, e := filesystem.Abs(p.getwd, p.input.File)
			if e == nil {
				if raw, e := readFile(path, 64<<10, false); e == nil {
					if req, e := parseStoredRequest(raw, ""); e == nil {
						id = identity(req)
						source = req.Source
						event = req.Event
						requestSHA = Digest(raw)
					}
				}
			}
		}
		out := map[string]any{"kind": "ply.workflow.notification", "schema_version": 1, "notification_id": id, "request_sha256": requestSHA, "source_binding": source, "route": p.route.view(p.routeSHA), "event": event, "knowledge": "reported", "state": "unknown", "forwarding": Forwarding{State: "unknown", Reason: new("state_unavailable")}, "freshness": "unavailable", "payload_sha256": nil, "attempts": []Attempt{}, "retry_not_before": nil, "reasons": []Reason{{"state_unavailable", "Existing attempt state cannot be established. No new receipt was created; do not resend."}}, "next_action": "Preserve the local return and inspect the existing state.", "persistence": "not_created"}
		return out
	}

	if p != nil && p.prior != nil {
		r := result(p.prior.id, p.prior, freshness(p))
		e := ErrorOutput(err)
		r.Reasons = append(r.Reasons, e.Reasons...)
		return r
	}
	return ErrorOutput(err)
}

// Execute returns a public value independently of the executable exit status.
func Execute(d Dependencies, in Input) (output any, err error) {
	if d.Getwd == nil || d.Now == nil || d.LookupEnv == nil || d.Transport == nil {
		return ErrorOutput(invalid()), invalid()
	}
	p, e := prepare(d, in)
	if e != nil {
		if p != nil && p.preview.Kind != "" && !p.preview.Allowed && !in.Apply {
			return p.preview, e
		}
		return failureOutput(p, e), e
	}
	if in.Operation == "list" {
		return listRecords(p.db, in.Since)
	}
	if in.Operation == "show" {
		return result(in.ID, p.prior, freshness(p)), nil
	}
	if !in.Apply {
		return p.preview, nil
	}
	if p.preview.Confirmation == nil || in.Confirm != *p.preview.Confirmation {
		e = conflict("confirmation_changed", "Confirmation does not match the current notification basis.")
		return failureOutput(p, e), e
	}
	if len(p.preview.Effects) == 0 {
		return result(p.preview.ID, p.prior, "current"), nil
	}
	dir, e := p.route.openState(true)
	if e != nil {
		return failureOutput(p, localError(e)), localError(e)
	}
	defer func() {
		if closeErr := dir.Close(); closeErr != nil && err == nil {
			err = localError(closeErr)
		}
	}()
	unlock, e := lockState(dir)
	if e != nil {
		return failureOutput(p, localError(e)), localError(e)
	}
	defer unlock()
	// Revalidate under the interprocess lock. Concurrent winners become readbacks;
	// source changes never inherit the already-checked confirmation.
	p, e = prepare(d, in)
	if e != nil {
		return failureOutput(p, e), e
	}
	if p.preview.Confirmation == nil || in.Confirm != *p.preview.Confirmation {
		e = conflict("confirmation_changed", "Confirmation changed before reservation.")
		return failureOutput(p, e), e
	}
	if len(p.preview.Effects) == 0 {
		return result(p.preview.ID, p.prior, "current"), nil
	}
	currentDir, e := openDirectory(p.route.StateRoot)
	if e != nil {
		return failureOutput(p, localError(e)), localError(e)
	}
	a, _ := dir.Stat()
	b, _ := currentDir.Stat()
	_ = currentDir.Close()
	if a == nil || b == nil || !os.SameFile(a, b) {
		e = conflict("state_changed", "The physical state root changed.")
		return failureOutput(p, e), e
	}
	if d.Fault != nil {
		if e = d.Fault("before_reservation"); e != nil {
			return failureOutput(p, localError(e)), localError(e)
		}
	}
	if p.db == nil {
		p.db = newDatabase(p.route, p.routeSHA)
	}
	r := p.current
	if in.Operation == "send" {
		r.SenderBytes, _ = json.Marshal(r.Sender)
	}
	attempt := Attempt{Number: p.preview.NextAttempt, State: "reserved", ReservedAt: stamp(d.Now()), Confirmation: in.Confirm, Dispatch: "not_started"}
	if p.route.Transport == localTransport {
		attempt.State = "not_configured"
		completed := attempt.ReservedAt
		attempt.CompletedAt = &completed
	}
	r.Attempts = append(r.Attempts, attempt)
	compactExpired(p.db, d.Now())
	p.db.Records[p.preview.ID] = r
	if e = writeDatabase(dir, p.db); e != nil {
		// A failed directory sync may follow a successful rename. Inspect that fact
		// conservatively; never equate a write error with absence of a reservation.
		saved, readErr := readDatabase(dir)
		if readErr == nil && saved != nil && saved.Records[p.preview.ID] != nil {
			return result(p.preview.ID, saved.Records[p.preview.ID], "current"), localError(e)
		}
		out := result(p.preview.ID, r, "current")
		out.Persistence = "not_created"
		out.State = "unknown"
		return out, localError(e)
	}
	if e = bindRoot(dir, p.route.Name, p.routeSHA); e != nil {
		return result(p.preview.ID, r, "current"), localError(e)
	}
	if p.route.Transport == localTransport {
		return result(p.preview.ID, r, "current"), nil
	}
	if d.Fault != nil {
		if e = d.Fault("after_reservation"); e != nil {
			return result(p.preview.ID, r, "current"), localError(e)
		}
	}

	// Recheck the paths and immutable input after the durable reservation. A path
	// change at this boundary must preserve uncertainty without dispatching.
	guard, guardErr := prepare(d, in)
	latestDir, dirErr := openDirectory(p.route.StateRoot)
	sameRoot := false
	if dirErr == nil {
		oldInfo, _ := dir.Stat()
		newInfo, _ := latestDir.Stat()
		sameRoot = oldInfo != nil && newInfo != nil && os.SameFile(oldInfo, newInfo)
		_ = latestDir.Close()
	}
	if guardErr != nil || !sameRoot || guard == nil || guard.prior == nil || guard.prior.Basis != r.Basis {
		out := result(p.preview.ID, r, "changed")
		out.Reasons = append(out.Reasons, Reason{"binding_changed", "The reserved source or state root changed before dispatch."})
		return out, conflict("binding_changed", "The reserved source or state root changed before dispatch.")
	}
	data, _ := json.Marshal(p.preview.Payload)
	observation := d.Transport(context.Background(), p.secret, data)
	if d.Fault != nil {
		if e = d.Fault("after_transport"); e != nil {
			return result(p.preview.ID, r, "current"), localError(e)
		}
	}
	finished := classify(observation, d.Now())
	last := &r.Attempts[len(r.Attempts)-1]
	finished.Number = last.Number
	finished.ReservedAt = last.ReservedAt
	finished.Confirmation = last.Confirmation
	*last = finished
	if d.Fault != nil {
		e = d.Fault("receipt_commit")
	}
	if e == nil {
		e = writeDatabase(dir, p.db)
	}
	if e != nil {
		last.State = "reserved"
		last.CompletedAt = nil
		last.HTTPStatus = nil
		last.ResponseCode = nil
		last.RetryNotBefore = nil
		out := result(p.preview.ID, r, "current")
		return out, fail(1, "receipt_not_stored", "Delivery is unknown because the completed receipt could not be durably preserved.")
	}
	return result(p.preview.ID, r, "current"), nil
}
