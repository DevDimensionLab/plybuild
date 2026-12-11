package inbox

import (
	"errors"
	"io/fs"
	"path/filepath"
	"sort"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

// The last set name of each conversation is one file per owner, names.json,
// replaced whole under the lock as follow.json is. A name needs no follow.
// Only a set that changes a name writes the file and the log.

var (
	namesKeys     = []string{"kind", "schema_version", "project_id", "owner", "names"}
	nameEntryKeys = []string{"conversation_id", "name", "named_at_utc"}
)

func (c *Conversations) namesPath() string { return filepath.Join(c.dir(), namesName) }

// readNames reads names.json ordered by conversation; a missing file has no names.
func (c *Conversations) readNames() ([]ConversationName, error) {
	contents, err := c.readFile(c.namesPath())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return []ConversationName{}, nil
	case err != nil:
		return nil, err
	}
	return c.decodeNames(contents)
}

func (c *Conversations) decodeNames(contents []byte) ([]ConversationName, error) {
	invalid := func(detail string) ([]ConversationName, error) { return nil, itemInvalid("names: " + detail) }
	f, err := closedObject(contents, namesKeys)
	if err != nil {
		return invalid(err.Error())
	}
	var kind, project, owner string
	if !f.str("kind", &kind) || !f.integer("schema_version", SchemaVersionV2) || !f.str("project_id", &project) || !f.str("owner", &owner) {
		return invalid(f.problem)
	}
	if kind != NamesKindV2 || project != c.project || owner != c.owner {
		return invalid("kind or scope does not match")
	}
	entries, ok := f.values["names"].([]canonicaljson.Value)
	if !ok {
		return invalid("names must be a list")
	}
	names := []ConversationName{}
	for _, value := range entries {
		object, ok := value.(canonicaljson.Object)
		if !ok {
			return invalid("entry is not an object")
		}
		name, err := nameEntry(object)
		if err != nil {
			return invalid(err.Error())
		}
		if len(names) > 0 && names[len(names)-1].ConversationID >= name.ConversationID {
			return invalid("names are not ordered by conversation or a conversation is given twice")
		}
		names = append(names, name)
	}
	return names, nil
}

func nameEntry(object canonicaljson.Object) (ConversationName, error) {
	values := map[string]canonicaljson.Value{}
	for _, member := range object {
		values[member.Name] = member.Value
	}
	if len(values) != len(nameEntryKeys) {
		return ConversationName{}, errString("entry must have exactly conversation_id, name and named_at_utc")
	}
	f := fields{values: values}
	var name ConversationName
	if !f.str("conversation_id", &name.ConversationID) || !f.str("name", &name.Name) || !f.str("named_at_utc", &name.NamedAtUTC) {
		return ConversationName{}, errString(f.problem)
	}
	if checkStoredName(name) != nil {
		return ConversationName{}, errString("invalid conversation_id, name or named_at_utc")
	}
	return name, nil
}

// checkStoredName checks a stored name, from names.json or a log line.
func checkStoredName(name ConversationName) error {
	if !conversationPattern.MatchString(name.ConversationID) || checkName(name.Name) != nil || !validCanonicalTime(name.NamedAtUTC) {
		return itemInvalid("invalid conversation_id, name or named_at_utc")
	}
	return nil
}

// checkName accepts one line of 1-64 code points without control characters.
func checkName(name string) error {
	if name == "" || utf8.RuneCountInString(name) > maxLabelRunes || !oneLine(name) {
		return invalidArguments("name must be one line of 1-64 code points without control characters")
	}
	return nil
}

// NameList returns every name of the owner, ordered by conversation.
func (c *Conversations) NameList() (NameList, error) {
	names, err := c.readNames()
	if err != nil {
		return NameList{}, err
	}
	return NameList{NameListKindV2, SchemaVersionV2, c.project, c.owner, names}, nil
}

// NameSet sets the name of conversation. The same name again is unchanged and
// keeps its time; a new name is logged whole, then written, with the time now.
func (c *Conversations) NameSet(conversation, name string) (NameResult, error) {
	if !conversationPattern.MatchString(conversation) {
		return NameResult{}, invalidArguments("conversation must match conv_ and 32 lowercase hex")
	}
	if err := checkName(name); err != nil {
		return NameResult{}, err
	}
	unlock, err := c.lockForWrite(c.dir())
	if err != nil {
		return NameResult{}, err
	}
	defer unlock()
	names, err := c.readNames()
	if err != nil {
		return NameResult{}, err
	}
	set := ConversationName{conversation, name, c.nowUTC()}
	i := sort.Search(len(names), func(i int) bool { return names[i].ConversationID >= conversation })
	switch {
	case i < len(names) && names[i].ConversationID == conversation && names[i].Name == name:
		return NameResult{NameResultKindV2, SchemaVersionV2, EffectUnchanged, names[i]}, nil
	case i < len(names) && names[i].ConversationID == conversation:
		names[i] = set
	default:
		names = append(names[:i], append([]ConversationName{set}, names[i:]...)...)
	}
	encoded, err := encodeJSON(Names{NamesKindV2, SchemaVersionV2, c.project, c.owner, names})
	if err != nil {
		return NameResult{}, ioError("encode names", err)
	}
	// The log line goes first: a write that stops after it leaves the old
	// file, so a new try is changed and changes never misses a stored name.
	if err := c.appendLog(logEntry{Type: ChangeName, Name: &set}); err != nil {
		return NameResult{}, err
	}
	if err := c.replace(c.namesPath(), encoded, fileMode); err != nil {
		return NameResult{}, ioError("write names", err)
	}
	return NameResult{NameResultKindV2, SchemaVersionV2, EffectChanged, set}, nil
}
