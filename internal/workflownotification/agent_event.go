package workflownotification

import (
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
)

// Request v4 is the oldest request this code sends: a public event without
// source documents; its local request is the only record.
const documentlessSchema = 4

// Request v5 is v4 with the proven Herdr workspace and tab display labels.
const herdrSchema = 5

// Request v6 is v4, with an optional v5 Herdr origin, plus one owner-selected app link.
const appLinkSchema = 6

type Event struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	OccurredAt string `json:"occurred_at"`
	Phase      string `json:"phase"`
}

func agentSchema(version int) bool { return version >= documentlessSchema && version <= appLinkSchema }

func parseAgentRequest(r Request, m map[string]any, secret string, fresh bool) (Request, error) {
	if !keys(m, "kind", "schema_version", "route", "source", "event", "sender", "public", "presentation") ||
		!keys(m["event"], "id", "type", "occurred_at", "phase") ||
		(!keys(m["sender"], "actor_claim") && !keys(m["sender"], "actor_claim", "name")) || !keys(m["public"], "task_title", "summary", "next_action", "next_actor", "status") ||
		!keys(m["source"], "kind", "activity", "run", "worktree") || r.Event == nil {
		return r, invalid()
	}
	e, public := r.Event, r.Public
	_, named := m["sender"].(map[string]any)["name"]
	occurred, err := time.Parse("2006-01-02T15:04:05Z", e.OccurredAt)
	// Whether the answer is necessary is a caller claim. Require an explicit
	// question as well as the user continuation, without inferring product state.
	question := e.Type == "feedback_required"
	if err := firstInvalid([]fieldRule{
		{"", r.Kind == "ply.workflow.notification-request" && r.Source.Kind == "external" && routePattern.MatchString(r.Route) && validPath(r.Source.Worktree)},
		{"source.activity", cleanText(r.Source.Activity, 200)},
		{"source.run", cleanText(r.Source.Run, 200) && publicText(r.Source.Run)},
		{"event.id", cleanText(e.ID, 80) && publicText(e.ID)},
		{"sender.actor_claim", cleanText(r.Sender.ActorClaim, 100)},
		{"public.task_title", cleanText(public.TaskTitle, 100) && publicText(public.TaskTitle)},
		{"public.summary", cleanText(public.Summary, 300) && publicText(public.Summary)},
		{"public.next_action", cleanText(public.NextAction, 300) && publicText(public.NextAction)},
		{"public.next_actor", public.NextActor == "user" || public.NextActor == "coordinator"},
		{"sender.name", !named || agentregister.NamePattern.MatchString(r.Sender.Name)},
		{"event.occurred_at", err == nil && occurred.Format("2006-01-02T15:04:05Z") == e.OccurredAt && publicText(e.OccurredAt)},
		{"event.type", e.Type == "agent_finished" || e.Type == "agent_stopped" || question},
		{"event.phase", e.Phase == "after_start" || e.Phase == "before_start" && e.Type == "agent_stopped"},
		{"public.next_actor", !question || public.NextActor == "user"},
		{"public.summary", !question || strings.Contains(public.Summary, "?")},
		{"", privateSafe(m, secret)},
	}); err != nil {
		return r, err
	}
	presentationFields := []string{"provider", "origin_cwd", "context_root", "context", "timezone", "local_occurred_at"}
	presentation, _ := m["presentation"].(map[string]any)
	if _, herdr := presentation["herdr"]; r.SchemaVersion == herdrSchema || r.SchemaVersion == appLinkSchema && herdr {
		presentationFields = append(presentationFields, "herdr")
		if !keys(presentation["herdr"], "workspace", "tab") {
			return r, invalid()
		}
	}
	if r.SchemaVersion == appLinkSchema {
		presentationFields = append(presentationFields, "app_link")
	}
	if !keys(m["presentation"], presentationFields...) {
		return r, invalid()
	}
	return r, checkCompact(r, fresh)
}
