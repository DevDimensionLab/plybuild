// Package workflownotification delivers explicitly claimed agent events.
// Transport acknowledgement never attests product correctness or human approval.
package workflownotification

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

type Reason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type Error struct {
	Exit          int
	Code, Message string
	// Field is the request field that failed validation, when one is known.
	Field string
}

func (e *Error) Error() string { return e.Message }
func fail(exit int, code, message string) error {
	return &Error{Exit: exit, Code: code, Message: message}
}
func Digest(b []byte) string   { h := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(h[:]) }
func digestValue(v any) string { b, _ := json.Marshal(v); return Digest(b) }

type Source struct {
	Kind     string `json:"kind"`
	Activity string `json:"activity"`
	Run      string `json:"run"`
	Worktree string `json:"worktree"`
}
type Public struct {
	TaskTitle  string `json:"task_title"`
	NextAction string `json:"next_action"`
	Summary    string `json:"summary,omitempty"`
	NextActor  string `json:"next_actor,omitempty"`
	Status     string `json:"status,omitempty"`
}
type Request struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Route         string `json:"route"`
	Source        Source `json:"source"`
	Sender        struct {
		ActorClaim string `json:"actor_claim"`
		Name       string `json:"name,omitempty"`
	} `json:"sender"`
	Public       Public        `json:"public"`
	Event        *Event        `json:"event,omitempty"`
	Presentation *Presentation `json:"presentation,omitempty"`
}
type Route struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Name          string `json:"name"`
	Transport     string `json:"transport"`
	ChannelLabel  string `json:"channel_label"`
	WebhookEnv    string `json:"webhook_env"`
	StateRoot     string `json:"state_root"`
}
type RouteView struct {
	Name                string `json:"name"`
	ChannelLabel        string `json:"channel_label"`
	ChannelVerification string `json:"channel_verification"`
	SHA256              string `json:"route_sha256,omitempty"`
}
type Payload struct {
	Text        string `json:"text"`
	Mrkdwn      bool   `json:"mrkdwn"`
	Parse       string `json:"parse"`
	UnfurlLinks bool   `json:"unfurl_links"`
	UnfurlMedia bool   `json:"unfurl_media"`
	// Omitted below v6, so earlier payload bytes are unchanged.
	Blocks []Block `json:"blocks,omitempty"`
}

// Block is the Slack Block Kit subset that keeps agent text plain and only
// the Ply-built app link in mrkdwn.
type Block struct {
	Type     string       `json:"type"`
	Text     *PlainText   `json:"text,omitempty"`
	Elements []MrkdwnText `json:"elements,omitempty"`
}
type PlainText struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Emoji bool   `json:"emoji"`
}
type MrkdwnText struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Verbatim bool   `json:"verbatim"`
}
type Preview struct {
	Kind          string    `json:"kind"`
	SchemaVersion int       `json:"schema_version"`
	ID            string    `json:"notification_id"`
	RequestSHA    string    `json:"request_sha256"`
	Confirmation  *string   `json:"confirmation"`
	Operation     string    `json:"operation"`
	Allowed       bool      `json:"allowed"`
	Reasons       []Reason  `json:"reasons"`
	Route         RouteView `json:"route"`
	StateRoot     string    `json:"state_root"`
	ExistingState *string   `json:"existing_state"`
	NextAttempt   int       `json:"next_attempt"`
	Payload       Payload   `json:"payload"`
	PayloadSHA    string    `json:"payload_sha256"`
	Effects       []string  `json:"effects"`
	SourceKind    string    `json:"source_kind"`
}
type Attempt struct {
	Number         int     `json:"number"`
	State          string  `json:"state"`
	ReservedAt     string  `json:"reserved_at"`
	CompletedAt    *string `json:"completed_at"`
	HTTPStatus     *int    `json:"http_status"`
	ResponseCode   *string `json:"response_code"`
	RetryNotBefore *string `json:"retry_not_before"`
	Confirmation   string  `json:"confirmation"`
	Dispatch       string  `json:"dispatch"`
}
type Sender struct {
	Name  string `json:"name"`
	Actor string `json:"actor"`
}

// ErrSenderNotRegistered is the error of Dependencies.Sender for a running
// agent session without a register post.
var ErrSenderNotRegistered = errors.New("the session is not in the agent register")

type Forwarding struct {
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

type Result struct {
	Sender         *Sender    `json:"sender"`
	Kind           string     `json:"kind"`
	SchemaVersion  int        `json:"schema_version"`
	ID             string     `json:"notification_id"`
	RequestSHA     string     `json:"request_sha256"`
	Source         Source     `json:"source_binding"`
	Route          RouteView  `json:"route"`
	Knowledge      string     `json:"knowledge"`
	State          string     `json:"state"`
	Forwarding     Forwarding `json:"forwarding"`
	Freshness      string     `json:"freshness"`
	PayloadSHA     string     `json:"payload_sha256"`
	Attempts       []Attempt  `json:"attempts"`
	RetryNotBefore *string    `json:"retry_not_before"`
	Reasons        []Reason   `json:"reasons"`
	NextAction     string     `json:"next_action"`
	Summary        *string    `json:"summary"`
	Persistence    string     `json:"persistence"`
	Event          *Event     `json:"event,omitempty"`
}
type ErrorResult struct {
	Kind          string   `json:"kind"`
	SchemaVersion int      `json:"schema_version"`
	ID            *string  `json:"notification_id"`
	State         string   `json:"state"`
	Reasons       []Reason `json:"reasons"`
}

func ErrorOutput(err error) ErrorResult {
	e, ok := err.(*Error)
	if !ok {
		e = &Error{Exit: 1, Code: "local_io", Message: "Local notification storage could not be read or written."}
	}
	return ErrorResult{"ply.workflow.notification-error", 1, nil, "not_attempted", []Reason{{e.Code, e.Message}}}
}

type Input struct {
	Operation, File, Route, ID, Confirm string
	Since                               time.Time
	Apply                               bool
}

// Dependencies are an internal composition boundary. Production uses SystemDependencies;
// test executables can replace external transport, time and durable-write fault boundaries.
type Dependencies struct {
	Getwd     func() (string, error)
	Sender    func() (*Sender, error)
	Now       func() time.Time
	LookupEnv func(string) (string, bool)
	Transport func(context.Context, string, []byte) Observation
	Fault     func(string) error
	// HerdrLabels returns the workspace and tab labels of the caller's proven
	// Herdr pane, or empty labels. Nil means no Herdr.
	HerdrLabels func(provider string) (workspace, tab string)
	// HiddenInput reads one line from the terminal without echo. Nil means
	// no terminal.
	HiddenInput func(label string) (string, error)
}
type Observation struct {
	Status     int
	Body       []byte
	RetryAfter []string
	Dispatch   string
	Failed     bool
	Oversize   bool
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }
