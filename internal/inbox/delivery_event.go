package inbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"path/filepath"
	"regexp"
)

// EventRequest is one delivery event to store. Project and owner come from
// the store; Ply records the time it stores it.
type EventRequest struct {
	ConversationID string
	MessageID      string
	Number         int64
	State          string
	OccurredAtUTC  string
	WriteKind      string
}

// statePattern is the only rule Ply has for a state; plyapp-server owns the
// words and their meaning.
var statePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

const maxEventNumber = 1 << 31

func checkEventRequest(req EventRequest) (EventRequest, error) {
	if err := checkIdentity(req.ConversationID, req.MessageID); err != nil {
		return req, err
	}
	switch {
	case req.Number < 1 || req.Number > maxEventNumber:
		return req, invalidArguments("--number must be 1 or more")
	case !statePattern.MatchString(req.State):
		return req, invalidArguments("state must match [a-z][a-z0-9_]{0,63}")
	case req.WriteKind != WriteKindLive && req.WriteKind != WriteKindImport:
		return req, invalidArguments("write_kind must be live or import")
	}
	occurred, err := canonicalTime(req.OccurredAtUTC)
	if err != nil {
		return req, invalidArguments("occurred_at_utc must be RFC 3339 with Z and at most 9 fraction digits")
	}
	req.OccurredAtUTC = occurred
	return req, nil
}

// PutEvent stores one delivery event of an existing message. The first event
// has number 1 and each next one more than the last. The same number and
// content (state and time) as the last is unchanged; anything else is a
// conflict. write_kind is provenance, not content. Both effects are logged.
func (c *Conversations) PutEvent(req EventRequest) (EventPutResult, error) {
	req, err := checkEventRequest(req)
	if err != nil {
		return EventPutResult{}, err
	}
	event := Event{EventKindV2, SchemaVersionV2, req.ConversationID, req.MessageID, req.Number, req.State, req.OccurredAtUTC, req.WriteKind, c.nowUTC()}
	unlock, err := c.lockForWrite(c.dir())
	if err != nil {
		return EventPutResult{}, err
	}
	defer unlock()
	if _, _, found, err := c.lookupMessage(req.ConversationID, req.MessageID); err != nil {
		return EventPutResult{}, err
	} else if !found {
		return EventPutResult{}, notFound(req.ConversationID, req.MessageID)
	}
	// Only an existing message gets the directory: an event for an archived
	// message leaves nothing.
	if err := ensureDirectory(filepath.Dir(c.eventsPath(req.ConversationID, req.MessageID))); err != nil {
		return EventPutResult{}, err
	}
	stored, err := c.readEvents(req.ConversationID, req.MessageID)
	if err != nil {
		return EventPutResult{}, err
	}
	last := int64(len(stored))
	result := EventPutResult{EventPutResultKindV2, SchemaVersionV2, EffectCreated, event}
	switch {
	case req.Number == last && stored[last-1].State == event.State && stored[last-1].OccurredAtUTC == event.OccurredAtUTC:
		result.Effect, result.Event = EffectUnchanged, stored[last-1]
	case req.Number == last:
		return EventPutResult{}, &Error{Class: ClassConflict, Detail: "event differs from the last event with this number"}
	case req.Number != last+1:
		return EventPutResult{}, &Error{Class: ClassConflict, Detail: "number must be the last event's number or one more"}
	default:
		line, err := compactLine(event)
		if err != nil {
			return EventPutResult{}, ioError("encode event", err)
		}
		if err := c.appendLine(c.eventsPath(req.ConversationID, req.MessageID), line, nil); err != nil {
			return EventPutResult{}, err
		}
	}
	if err := c.appendLog(logEntry{Type: ChangeEvent, Event: &result.Event}); err != nil {
		return EventPutResult{}, err
	}
	return result, nil
}

// readEvents returns the complete event lines of a message in order; a last
// line without its line break is a write in progress and is left out.
func (c *Conversations) readEvents(conversation, message string) ([]Event, error) {
	contents, err := c.readFile(c.eventsPath(conversation, message))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, err
	}
	if end := bytes.LastIndexByte(contents, '\n'); end >= 0 {
		contents = contents[:end+1]
	} else {
		contents = nil
	}
	events := []Event{}
	for len(contents) > 0 {
		end := bytes.IndexByte(contents, '\n')
		var event Event
		decoder := json.NewDecoder(bytes.NewReader(contents[:end]))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&event); err != nil {
			return nil, itemInvalid("event line is not an event")
		}
		if err := checkStoredEvent(event, conversation, message, int64(len(events))+1); err != nil {
			return nil, err
		}
		events = append(events, event)
		contents = contents[end+1:]
	}
	return events, nil
}

// checkStoredEvent checks a stored event against its message and number.
func checkStoredEvent(event Event, conversation, message string, number int64) error {
	checked, err := checkEventRequest(EventRequest{event.ConversationID, event.MessageID, event.Number, event.State, event.OccurredAtUTC, event.WriteKind})
	switch {
	case event.Kind != EventKindV2 || event.SchemaVersion != SchemaVersionV2:
		return itemInvalid("unsupported event kind")
	case err != nil:
		return itemInvalid("stored event: " + err.(*Error).Detail)
	case event.ConversationID != conversation || event.MessageID != message || event.Number != number:
		return itemInvalid("event does not match its message or number")
	case checked.OccurredAtUTC != event.OccurredAtUTC || !validCanonicalTime(event.RecordedAtUTC):
		return itemInvalid("event times must be canonical")
	}
	return nil
}
