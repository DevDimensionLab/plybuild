package workflownotification

import (
	"cmp"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
)

type record struct {
	// Legacy records omitted sender. Keep absence distinct from an explicit null
	// when re-encoding the database for its integrity check.
	SenderBytes      json.RawMessage `json:"sender,omitempty"`
	Sender           *Sender         `json:"-"`
	RequestBytes     []byte          `json:"request_bytes"`
	RequestPath      string          `json:"request_path"`
	Request          Request         `json:"-"`
	Route            Route           `json:"route"`
	RouteSHA         string          `json:"route_sha256"`
	CredentialSHA    string          `json:"credential_sha256"`
	Basis            string          `json:"basis"`
	SendConfirmation string          `json:"send_confirmation"`
	Payload          Payload         `json:"payload"`
	Attempts         []Attempt       `json:"attempts"`
	// historical marks a stored request older than any version this code sends.
	historical bool
	// id is the record's key in the state it was read from.
	id string
}
type database struct {
	Integrity string             `json:"integrity_sha256"`
	Kind      string             `json:"kind"`
	Route     string             `json:"route"`
	RouteSHA  string             `json:"route_sha256"`
	Records   map[string]*record `json:"records"`
	// Expired keeps the identity and final state of a record whose last
	// attempt is older than recordRetention, so the event is never sent
	// again. An older ply refuses a state with this field.
	Expired map[string]*expiredRecord `json:"expired,omitempty"`
}

// expiredRecord is what is kept of a record after recordRetention.
type expiredRecord struct {
	State         string `json:"state"`
	LastAttemptAt string `json:"last_attempt_at"`
	// PublicSHA is the digest of the public text, which a repeat compares.
	PublicSHA string `json:"public_sha256"`
}

// expiredReason tells a reader that only the identity and final state are kept.
var expiredReason = Reason{"expired_record", "This notification is older than 30 days; only its identity and final state are kept. It is not sent again."}

var emptyCredentialDigest = Digest(nil)

func timeNonce() int64 { return time.Now().UnixNano() }
func newDatabase(route Route, sha string) *database {
	return &database{Kind: "ply.workflow.notification-state", Route: route.Name, RouteSHA: sha, Records: map[string]*record{}}
}
func readDatabase(dir *os.File) (*database, error) {
	b, e := readAt(dir, "state.json", 64<<20, true)
	if errors.Is(e, os.ErrNotExist) {
		entries, err := dir.ReadDir(-1)
		if err != nil {
			return nil, err
		}
		// The committed file can appear between the failed open and this
		// directory snapshot. That is a concurrent writer, not corruption.
		for _, entry := range entries {
			if entry.Name() == "state.json" {
				return nil, fail(4, "state_changed", "Notification state appeared during readback; inspect it again.")
			}
		}
		for _, entry := range entries {
			if entry.Name() != ".lock" && !strings.HasPrefix(entry.Name(), ".pending-") {
				return nil, fail(1, "state_corrupt", "Notification state is incomplete or corrupt.")
			}
		}
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var db database
	if _, e = strict(b, &db); e != nil || db.Kind != "ply.workflow.notification-state" || !routePattern.MatchString(db.Route) || !digestPattern.MatchString(db.RouteSHA) || db.Records == nil {
		return nil, fail(1, "state_corrupt", "Notification state is incomplete or corrupt.")
	}
	integrity := db.Integrity
	db.Integrity = ""
	if integrity != digestValue(db) {
		return nil, fail(1, "state_corrupt", "Notification state integrity does not match.")
	}
	db.Integrity = integrity
	binding, bindErr := readAt(dir, "binding", 1024, true)
	if bindErr != nil && !errors.Is(bindErr, os.ErrNotExist) {
		return nil, bindErr
	}
	if bindErr == nil && string(binding) != db.Route+"\n"+db.RouteSHA+"\n" {
		return nil, fail(4, "state_changed", "The state root binding is incomplete or changed.")
	}
	for id, x := range db.Expired {
		if x == nil {
			return nil, fail(1, "state_corrupt", "Notification state is incomplete or corrupt.")
		}
		_, timeErr := time.Parse(time.RFC3339, x.LastAttemptAt)
		if !idPattern.MatchString(id) || db.Records[id] != nil || timeErr != nil || !digestPattern.MatchString(x.PublicSHA) || x.State == "reserved" || !validState(x.State) && x.State != "not_configured" {
			return nil, fail(1, "state_corrupt", "Notification state is incomplete or corrupt.")
		}
	}
	for id, r := range db.Records {
		if r != nil {
			r.Request, r.historical, e = parseRecordedRequest(r.RequestBytes)
			r.id = id
			if len(r.SenderBytes) != 0 && e == nil {
				e = json.Unmarshal(r.SenderBytes, &r.Sender)
			}
		}
		// A historical v1 gate record has no event; the state integrity digest binds its ID.
		if r == nil || e != nil || !idPattern.MatchString(id) || (r.Request.Event != nil || !r.historical) && id != identity(r.Request) || r.Route.Name != db.Route || r.RouteSHA != db.RouteSHA || r.Basis == "" || !digestPattern.MatchString(r.CredentialSHA) || !digestPattern.MatchString(r.SendConfirmation) || len(r.Attempts) == 0 || !r.historical && digestValue(r.Payload) != digestValue(message(r.Request)) {
			return nil, fail(1, "state_corrupt", "Notification state is incomplete or corrupt.")
		}
		for i, a := range r.Attempts {
			stateValid := validState(a.State)
			if r.CredentialSHA == emptyCredentialDigest {
				stateValid = len(r.Attempts) == 1 && a.State == "not_configured" && a.Dispatch == "not_started"
			}
			if a.Number != i+1 || !digestPattern.MatchString(a.Confirmation) || a.ReservedAt == "" || !stateValid || a.Dispatch != "not_started" && a.Dispatch != "started" && a.Dispatch != "unknown" || a.State == "reserved" && a.CompletedAt != nil || a.State != "reserved" && a.CompletedAt == nil {
				return nil, fail(1, "state_corrupt", "Notification state is incomplete or corrupt.")
			}
		}
	}
	return &db, nil
}

// parseRecordedRequest reads a stored request. One older than v4 bound
// documents of the removed delivery process; it stays history, read from its
// raw bytes for identity and outcome, and is never validated or sent again.
func parseRecordedRequest(raw []byte) (Request, bool, error) {
	var version struct {
		SchemaVersion int `json:"schema_version"`
	}
	if json.Unmarshal(raw, &version) != nil {
		return Request{}, false, invalid()
	}
	if version.SchemaVersion >= documentlessSchema {
		r, e := parseStoredRequest(raw, "")
		return r, false, e
	}
	var r Request
	if json.Unmarshal(raw, &r) != nil {
		return r, true, invalid()
	}
	return r, true, nil
}
func validState(s string) bool {
	switch s {
	case "reserved", "transport_acknowledged", "rejected", "not_sent", "rate_limited", "unknown":
		return true
	}
	return false
}
func loadDatabase(route Route) (*database, error) {
	dir, e := route.openState()
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	defer func() { _ = dir.Close() }()
	db, e := readDatabase(dir)
	if e != nil {
		return nil, e
	}
	if db != nil && db.Route != route.Name {
		return nil, fail(4, "route_conflict", "This state root belongs to a different route.")
	}
	return db, nil
}

// recordRetention is how long a record is kept after its last attempt.
const recordRetention = 30 * 24 * time.Hour

// compactExpired replaces each record whose last attempt was reserved more
// than recordRetention before now with its identity and final state. A
// reservation without receipt stays whole: its delivery is unknown.
func compactExpired(db *database, now time.Time) {
	cutoff := now.Add(-recordRetention)
	for id, r := range db.Records {
		last := r.Attempts[len(r.Attempts)-1]
		at, err := time.Parse(time.RFC3339, last.ReservedAt)
		if err == nil && last.State != "reserved" && at.Before(cutoff) {
			if db.Expired == nil {
				db.Expired = map[string]*expiredRecord{}
			}
			db.Expired[id] = &expiredRecord{State: last.State, LastAttemptAt: last.ReservedAt, PublicSHA: digestValue(r.Request.Public)}
			delete(db.Records, id)
		}
	}
}

// expiredResult is the answer to a repeat of an event that only db.Expired
// still knows: the stored final state and nothing from the new call.
func expiredResult(id string, x *expiredRecord, route Route, routeSHA string) Result {
	return Result{Kind: "ply.workflow.notification", SchemaVersion: 1, ID: id, Route: route.view(routeSHA), Knowledge: "reported",
		State: storedState(x.State), Forwarding: Forwarding{State: x.State}, Freshness: "unavailable", Attempts: []Attempt{}, Reasons: []Reason{expiredReason},
		NextAction: "No action required.", Persistence: "expired"}
}

func writeDatabase(dir *os.File, db *database) error {
	db.Integrity = ""
	db.Integrity = digestValue(db)
	b, e := json.Marshal(db)
	if e != nil {
		return e
	}
	return writePrivateStateFile(dir, "state.json", b)
}
func observedState(r *record) string {
	s := r.Attempts[len(r.Attempts)-1].State
	if s == "reserved" {
		return "unknown"
	}
	return s
}

func storedState(forwarding string) string {
	if forwarding == "transport_acknowledged" {
		return forwarding
	}
	return "stored"
}

// historicalReason tells a reader that a record older than request-v4 is never sent again.
var historicalReason = Reason{"historical_request", "This notification predates request-v4; it is history and is never sent again or retried."}

func result(id string, r *record, freshness string) Result {
	attempts := append([]Attempt(nil), r.Attempts...)
	last := &attempts[len(attempts)-1]
	reasons := []Reason{}
	persistence := "stored"
	forwarding := Forwarding{State: observedState(r), Reason: last.ResponseCode}
	if last.State == "reserved" {
		last.State = "unknown"
		last.Dispatch = "unknown"
		reasons = append(reasons, Reason{"attempt_incomplete", "A durable reservation has no completed receipt; delivery is unknown. Do not resend."})
		persistence = "reservation_only"
		forwarding.Reason = new("attempt_incomplete")
	}
	if last.State == "unknown" && len(reasons) == 0 {
		reasons = append(reasons, Reason{"transport_unconfirmed", "Delivery is unknown. Preserve the local return and check Slack separately; do not resend."})
	}
	if r.historical {
		reasons = append(reasons, historicalReason)
	}
	var summary *string
	if r.Request.Public.Summary != "" {
		value := r.Request.Public.Summary
		summary = &value
	}
	return Result{r.Sender, "ply.workflow.notification", 1, id, Digest(r.RequestBytes), r.Request.Source, r.Route.view(r.RouteSHA), "reported", storedState(last.State), forwarding, freshness, digestValue(r.Payload), attempts, last.RetryNotBefore, reasons, r.Request.Public.NextAction, summary, persistence, r.Request.Event}
}

type ListItem struct {
	ID              string    `json:"id"`
	State           string    `json:"state"`
	ForwardingState string    `json:"forwarding_state"`
	Time            time.Time `json:"time"`
	Sender          *Sender   `json:"sender"`
	Status          string    `json:"status"`
	Title           string    `json:"title"`
	Summary         *string   `json:"summary"`
}

type ListResult struct {
	Items []ListItem `json:"items"`
}

func listRecords(db *database, since time.Time) (any, error) {
	out := ListResult{Items: []ListItem{}}
	if db == nil {
		return out, nil
	}
	for id, r := range db.Records {
		stamp := r.Attempts[0].ReservedAt
		at, err := time.Parse(time.RFC3339, stamp)
		if err != nil {
			e := fail(1, "state_corrupt", "The notification reservation time is invalid.")
			return ErrorOutput(e), e
		}
		if since.IsZero() || at.After(since) {
			var summary *string
			if r.Request.Public.Summary != "" {
				value := r.Request.Public.Summary
				summary = &value
			}
			state := observedState(r)
			out.Items = append(out.Items, ListItem{id, storedState(state), state, at.UTC(), r.Sender, r.Request.Public.Status, r.Request.Public.TaskTitle, summary})
		}
	}
	slices.SortFunc(out.Items, func(a, b ListItem) int {
		return cmp.Or(b.Time.Compare(a.Time), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}
