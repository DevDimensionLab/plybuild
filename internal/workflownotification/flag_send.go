package workflownotification

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
	"golang.org/x/text/unicode/norm"
)

// AgentEvent is one agent event given as flags instead of a request file.
// (Activity, Run, EventID) is the event; a repeated call never sends again.
type AgentEvent struct {
	Activity, Run, EventID                        string
	Status, Title, Summary, NextAction, NextActor string
	Provider, Phase, Timezone                     string
	// ContextRoot defaults to the parent of the working directory.
	ContextRoot string
}

// eventFlags names the flag that sets each request field.
var eventFlags = map[string]string{
	"source.activity": "--activity", "source.run": "--run", "event.id": "--event-id",
	"event.type": "--status", "public.status": "--status", "public.task_title": "--title",
	"public.summary": "--summary", "public.next_action": "--next-action", "public.next_actor": "--next-actor",
	"sender.actor_claim": "--provider", "presentation.provider": "--provider", "event.phase": "--phase",
	"presentation.context_root": "--context-root", "presentation.timezone": "--timezone",
}

// SendAgentEvent stores one agent event on the default route and forwards it
// when the route is configured, in a single call. The first call freezes the
// time, working directory, Herdr labels and app link. A repeat with the same
// public text returns the stored notification; one with other text is a
// conflict. The output is the notification as show prints it.
func SendAgentEvent(d Dependencies, event AgentEvent) (any, error) {
	if d.Getwd == nil || d.Now == nil || d.LookupEnv == nil || d.Transport == nil {
		return ErrorOutput(invalid()), invalid()
	}
	// A running agent without a register post notifies without a sender.
	if registered := d.Sender; registered != nil {
		d.Sender = func() (*Sender, error) {
			sender, err := registered()
			if errors.Is(err, ErrSenderNotRegistered) {
				return nil, nil
			}
			return sender, err
		}
	}
	request, err := event.request(d)
	if err != nil {
		err = flagError(err)
		return ErrorOutput(err), err
	}
	status, out, err := sendNativeEvent(d, "", nativeEvent{
		request: request, leaf: "request.json", webhookEnv: quotaAlertWebhook,
		build: func(route Route, routePath, secret string) ([]byte, error) {
			return freezeAgentEvent(d, request, route, routePath, secret)
		},
		repeat: func(stored Request) error {
			if stored.Public != request.Public {
				return conflict("event_changed", "This event is already stored with other public text. A new event needs a new --event-id.")
			}
			return nil
		},
	})
	if err == nil && status == QuotaAlertSkipped && out == nil {
		err = conflict("attempt_preserved", "An earlier attempt for this event left no stored notification. It is not sent again.")
	}
	if err != nil {
		err = flagError(err)
		if out == nil {
			out = ErrorOutput(err)
		}
	}
	return out, err
}

// request builds the event from the flags and validates it with the rules of
// a request file. The values a new event freezes later are left out.
func (event AgentEvent) request(d Dependencies) (Request, error) {
	var request Request
	cwd, err := d.Getwd()
	if err != nil {
		return request, localError(err)
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return request, localError(err)
	}
	root := filepath.Dir(cwd)
	if event.ContextRoot != "" {
		// Links are resolved before "..", so link/.. is the parent of the target.
		if root, err = filesystem.FromWorkingDirectory(d.Getwd, event.ContextRoot); err == nil {
			root, err = filepath.EvalSymlinks(root)
		}
		if err != nil {
			return request, invalidField("presentation.context_root")
		}
	}
	// ply is the origin of Ply's own alerts only.
	if event.Provider == quotaAlertProvider {
		return request, invalidField("presentation.provider")
	}
	// Validation names a directory outside the root and an unknown time zone.
	context, _ := filepath.Rel(root, cwd)
	zone, err := time.LoadLocation(event.Timezone)
	if err != nil {
		zone = time.UTC
	}
	now := d.Now()
	request = Request{
		Kind: "ply.workflow.notification-request", SchemaVersion: documentlessSchema, Route: defaultRouteName,
		Source: Source{Kind: "external", Activity: event.Activity, Run: event.Run, Worktree: cwd},
		Event:  &Event{ID: event.EventID, Type: statusEvents[event.Status], OccurredAt: stamp(now), Phase: event.Phase},
		Public: Public{TaskTitle: event.Title, Summary: event.Summary, NextAction: event.NextAction, NextActor: event.NextActor, Status: event.Status},
		Presentation: &Presentation{
			Provider: event.Provider, OriginCWD: cwd, ContextRoot: root, Context: filepath.ToSlash(context),
			Timezone: event.Timezone, LocalOccurredAt: now.In(zone).Format(time.RFC3339),
		},
	}
	request.Sender.ActorClaim = event.Provider
	// An empty flag is a field with an empty value, not a missing field.
	type public struct {
		TaskTitle  string `json:"task_title"`
		NextAction string `json:"next_action"`
		Summary    string `json:"summary"`
		NextActor  string `json:"next_actor"`
		Status     string `json:"status"`
	}
	raw, err := json.Marshal(struct {
		Request
		Public public `json:"public"`
	}{request, public(request.Public)})
	if err != nil {
		return request, invalid()
	}
	_, err = parseRequest(raw, "")
	return request, err
}

// freezeAgentEvent completes a new event with the route, the proven Herdr
// labels of an unregistered session and the owner's app link.
func freezeAgentEvent(d Dependencies, request Request, route Route, routePath, secret string) ([]byte, error) {
	presentation := *request.Presentation
	request.Route, request.Presentation = route.Name, &presentation
	sender, err := registeredSender(d)
	if err != nil {
		return nil, err
	}
	// A registered session's name opens the message; Herdr labels would not show.
	if sender == nil && d.HerdrLabels != nil {
		workspace, tab := d.HerdrLabels(presentation.Provider)
		if presentation.Herdr = herdrOrigin(workspace, tab, secret); presentation.Herdr != nil {
			request.SchemaVersion = herdrSchema
		}
	}
	presentation.AppLink, err = quotaAlertAppLink(routePath)
	if err != nil {
		return nil, err
	}
	if presentation.AppLink != "" {
		request.SchemaVersion = appLinkSchema
	}
	return json.Marshal(request)
}

// herdrOrigin is the display form of two Herdr labels, or nil when one is
// missing or not public text.
func herdrOrigin(workspace, tab, secret string) *HerdrOrigin {
	origin := &HerdrOrigin{Workspace: herdrLabel(workspace, secret), Tab: herdrLabel(tab, secret)}
	if origin.Workspace == "" || origin.Tab == "" {
		return nil
	}
	return origin
}

// herdrLabel collapses whitespace and cuts the label to 32 characters. The
// whole label must be public text, also the part that is cut away; otherwise
// the result is empty.
func herdrLabel(label, secret string) string {
	space := func(r rune) bool { return strings.ContainsRune(" \t\n\r\f\v", r) || unicode.Is(unicode.Zs, r) }
	label = strings.Join(strings.FieldsFunc(norm.NFC.String(label), space), " ")
	runes := []rune(label)
	if !compactText(label, len(runes)) || !privateSafe(label, secret) {
		return ""
	}
	if len(runes) > 32 {
		label = strings.TrimRightFunc(string(runes[:31]), space) + "…"
	}
	return label
}

// flagError names the flag behind an invalid request field.
func flagError(err error) error {
	var typed *Error
	if errors.As(err, &typed) && eventFlags[typed.Field] != "" {
		return fail(2, "invalid_input", "Invalid "+eventFlags[typed.Field]+". Its rule is in ply workflow notification send --help.")
	}
	return err
}
