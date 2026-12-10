package inbox

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"math"
	"path/filepath"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

// The followed conversations are one ordered list per owner in follow.json,
// replaced whole under the lock. Its revision grows with every change; a
// write that changes nothing keeps it.

var (
	followKeys      = []string{"kind", "schema_version", "project_id", "owner", "revision", "conversations"}
	followEntryKeys = []string{"conversation_id", "label", "labeled_at_utc"}
)

func (c *Conversations) followPath() string { return filepath.Join(c.dir(), followName) }

// readFollow reads follow.json; a missing file is the uninitialized list.
func (c *Conversations) readFollow() (FollowList, error) {
	list := FollowList{FollowListKindV2, SchemaVersionV2, c.project, c.owner, false, 0, []FollowEntry{}}
	contents, err := c.readFile(c.followPath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return list, nil
	case err != nil:
		return FollowList{}, err
	}
	follow, err := c.decodeFollow(contents)
	if err != nil {
		return FollowList{}, err
	}
	list.Initialized, list.Revision, list.Conversations = true, follow.Revision, follow.Conversations
	return list, nil
}

func (c *Conversations) decodeFollow(contents []byte) (Follow, error) {
	invalid := func(detail string) (Follow, error) { return Follow{}, itemInvalid("follow list: " + detail) }
	f, err := closedObject(contents, followKeys)
	if err != nil {
		return invalid(err.Error())
	}
	follow := Follow{SchemaVersion: SchemaVersionV2, Conversations: []FollowEntry{}}
	if !f.str("kind", &follow.Kind) || !f.integer("schema_version", SchemaVersionV2) || !f.str("project_id", &follow.ProjectID) ||
		!f.str("owner", &follow.Owner) || !f.int64("revision", &follow.Revision) {
		return invalid(f.problem)
	}
	if follow.Kind != FollowKindV2 || follow.ProjectID != c.project || follow.Owner != c.owner || follow.Revision < 1 {
		return invalid("kind, scope or revision does not match")
	}
	entries, ok := f.values["conversations"].([]canonicaljson.Value)
	if !ok {
		return invalid("conversations must be a list")
	}
	seen := map[string]bool{}
	for _, value := range entries {
		object, ok := value.(canonicaljson.Object)
		if !ok {
			return invalid("entry is not an object")
		}
		entry, err := followEntry(object)
		if err != nil {
			return invalid(err.Error())
		}
		if seen[entry.ConversationID] {
			return invalid("duplicate conversation")
		}
		seen[entry.ConversationID] = true
		follow.Conversations = append(follow.Conversations, entry)
	}
	return follow, nil
}

func followEntry(object canonicaljson.Object) (FollowEntry, error) {
	values := map[string]canonicaljson.Value{}
	for _, member := range object {
		values[member.Name] = member.Value
	}
	if len(values) != len(followEntryKeys) {
		return FollowEntry{}, errString("entry must have exactly conversation_id, label and labeled_at_utc")
	}
	f := fields{values: values}
	var entry FollowEntry
	if !f.str("conversation_id", &entry.ConversationID) || !f.nullableStr("label", &entry.Label) || !f.nullableStr("labeled_at_utc", &entry.LabeledAtUTC) {
		return FollowEntry{}, errString(f.problem)
	}
	switch {
	case !conversationPattern.MatchString(entry.ConversationID):
		return FollowEntry{}, errString("invalid conversation_id")
	case (entry.Label == nil) != (entry.LabeledAtUTC == nil):
		return FollowEntry{}, errString("label and labeled_at_utc are both set or both null")
	case entry.Label != nil && (checkLabel(*entry.Label) != nil || !validCanonicalTime(*entry.LabeledAtUTC)):
		return FollowEntry{}, errString("invalid label")
	}
	return entry, nil
}

// checkLabel accepts one line of 1-64 code points without control characters.
func checkLabel(label string) error {
	if label == "" || utf8.RuneCountInString(label) > maxLabelRunes || !oneLine(label) {
		return invalidArguments("label must be one line of 1-64 code points without control characters")
	}
	return nil
}

// FollowList returns the followed conversations in order.
func (c *Conversations) FollowList() (FollowList, error) { return c.readFollow() }

// FollowAdd adds conversation at the end unless it is followed.
func (c *Conversations) FollowAdd(conversation string) (FollowResult, error) {
	return c.changeFollow([]string{conversation}, false, func(entries []FollowEntry) ([]FollowEntry, error) {
		for _, entry := range entries {
			if entry.ConversationID == conversation {
				return entries, nil
			}
		}
		return append(entries, FollowEntry{ConversationID: conversation}), nil
	})
}

// FollowRemove removes conversation when it is followed.
func (c *Conversations) FollowRemove(conversation string) (FollowResult, error) {
	return c.changeFollow([]string{conversation}, false, func(entries []FollowEntry) ([]FollowEntry, error) {
		kept := []FollowEntry{}
		for _, entry := range entries {
			if entry.ConversationID != conversation {
				kept = append(kept, entry)
			}
		}
		return kept, nil
	})
}

// FollowSet replaces the list with conversations in this order; a
// conversation that stays keeps its label.
func (c *Conversations) FollowSet(conversations []string) (FollowResult, error) {
	seen := map[string]bool{}
	for _, conversation := range conversations {
		if seen[conversation] {
			return FollowResult{}, invalidArguments("a conversation is given twice")
		}
		seen[conversation] = true
	}
	return c.changeFollow(conversations, true, func(entries []FollowEntry) ([]FollowEntry, error) {
		byID := map[string]FollowEntry{}
		for _, entry := range entries {
			byID[entry.ConversationID] = entry
		}
		next := []FollowEntry{}
		for _, conversation := range conversations {
			entry, found := byID[conversation]
			if !found {
				entry = FollowEntry{ConversationID: conversation}
			}
			next = append(next, entry)
		}
		return next, nil
	})
}

// FollowLabel sets the last seen name of a followed conversation.
func (c *Conversations) FollowLabel(conversation, label string) (FollowResult, error) {
	if err := checkLabel(label); err != nil {
		return FollowResult{}, err
	}
	return c.changeFollow([]string{conversation}, false, func(entries []FollowEntry) ([]FollowEntry, error) {
		next := append([]FollowEntry{}, entries...)
		for i, entry := range next {
			if entry.ConversationID != conversation {
				continue
			}
			if entry.Label == nil || *entry.Label != label {
				at := c.nowUTC()
				next[i].Label, next[i].LabeledAtUTC = &label, &at
			}
			return next, nil
		}
		return nil, &Error{Class: ClassItemNotFound, Detail: conversation + " is not followed"}
	})
}

// changeFollow applies change to the list under the lock, writes it when it
// changed or was not initialized, and logs the write. With replaceInvalid a
// malformed follow.json counts as an empty list whose revision is the highest
// follow revision in the log, so the written revision never goes back.
func (c *Conversations) changeFollow(conversations []string, replaceInvalid bool, change func([]FollowEntry) ([]FollowEntry, error)) (FollowResult, error) {
	for _, conversation := range conversations {
		if !conversationPattern.MatchString(conversation) {
			return FollowResult{}, invalidArguments("conversation must match conv_ and 32 lowercase hex")
		}
	}
	unlock, err := c.lockForWrite(c.dir())
	if err != nil {
		return FollowResult{}, err
	}
	defer unlock()
	list, err := c.readFollow()
	var inboxError *Error
	if err != nil && replaceInvalid && errors.As(err, &inboxError) && inboxError.Class == ClassItemInvalid {
		list = FollowList{FollowListKindV2, SchemaVersionV2, c.project, c.owner, false, 0, []FollowEntry{}}
		list.Revision, err = c.lastFollowRevision()
	}
	if err != nil {
		return FollowResult{}, err
	}
	next, err := change(list.Conversations)
	if err != nil {
		return FollowResult{}, err
	}
	result := FollowResult{FollowResultKindV2, SchemaVersionV2, EffectUnchanged, list}
	if !list.Initialized || !sameEntries(list.Conversations, next) {
		follow := Follow{FollowKindV2, SchemaVersionV2, c.project, c.owner, list.Revision + 1, next}
		encoded, err := encodeJSON(follow)
		if err != nil {
			return FollowResult{}, ioError("encode follow list", err)
		}
		if err := c.replace(c.followPath(), encoded, fileMode); err != nil {
			return FollowResult{}, ioError("write follow list", err)
		}
		result.Effect = EffectChanged
		result.Follow.Initialized, result.Follow.Revision, result.Follow.Conversations = true, follow.Revision, next
	}
	if err := c.appendLog(logEntry{Type: ChangeFollow, Revision: result.Follow.Revision}); err != nil {
		return FollowResult{}, err
	}
	return result, nil
}

func sameEntries(a, b []FollowEntry) bool {
	if len(a) != len(b) {
		return false
	}
	text := func(value *string) string {
		if value == nil {
			return "\x00"
		}
		return *value
	}
	for i := range a {
		if a[i].ConversationID != b[i].ConversationID || text(a[i].Label) != text(b[i].Label) || text(a[i].LabeledAtUTC) != text(b[i].LabeledAtUTC) {
			return false
		}
	}
	return true
}

// lastFollowRevision is the highest follow revision in the log; lines that
// cannot be decoded are passed.
func (c *Conversations) lastFollowRevision() (int64, error) {
	file, _, headerEnd, err := c.openLog()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 0, nil
	case err != nil:
		return 0, err
	}
	defer func() { _ = file.Close() }()
	contents, err := io.ReadAll(io.NewSectionReader(file, headerEnd, math.MaxInt64-headerEnd))
	if err != nil {
		return 0, ioError("read log", err)
	}
	var last int64
	for _, line := range bytes.Split(contents, []byte{'\n'}) {
		if entry, err := decodeLogEntry(line); err == nil && entry.Type == ChangeFollow && entry.Revision > last {
			last = entry.Revision
		}
	}
	return last, nil
}
