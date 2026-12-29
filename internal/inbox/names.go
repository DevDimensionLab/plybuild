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

var namesKeys = []string{"kind", "schema_version", "project_id", "owner", "names"}

func (c *Conversations) namesPath() string { return filepath.Join(c.dir(), namesName) }

// readNames reads names.json ordered by conversation; a missing file has no names.
func (c *Conversations) readNames() ([]ConversationName, error) {
	c.ops.fileReads++
	contents, err := readRegularFile(c.namesPath(), 0)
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
	var name ConversationName
	for _, member := range object {
		value, ok := member.Value.(string)
		if !ok || value == "" {
			return name, errString("invalid " + member.Name)
		}
		switch member.Name {
		case "conversation_id":
			name.ConversationID = value
		case "name":
			name.Name = value
		case "named_at_utc":
			name.NamedAtUTC = value
		case "agent_name":
			name.AgentName = value
		case "agent_project":
			name.AgentProject = value
		case "model":
			name.Model = value
		default:
			return name, errString("unexpected field " + member.Name)
		}
	}
	if err := checkStoredName(name); err != nil {
		return name, err
	}
	return name, nil
}

// checkStoredName checks a stored name, from names.json or a log line.
func checkStoredName(name ConversationName) error {
	if !conversationPattern.MatchString(name.ConversationID) || (name.Name == "" && (name.NamedAtUTC != "" || name.AgentMetadata == (AgentMetadata{}))) ||
		(name.Name != "" && (checkName(name.Name) != nil || !validCanonicalTime(name.NamedAtUTC))) {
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
	return c.NameSetWithAgent(conversation, name, AgentMetadata{})
}

func (c *Conversations) NameSetWithAgent(conversation, name string, agent AgentMetadata) (NameResult, error) {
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
	set := ConversationName{ConversationID: conversation, Name: name, NamedAtUTC: c.nowUTC()}
	i := sort.Search(len(names), func(i int) bool { return names[i].ConversationID >= conversation })
	if i < len(names) && names[i].ConversationID == conversation {
		prior := names[i]
		set.AgentMetadata = prior.AgentMetadata
		if prior.Name == name {
			set.NamedAtUTC = prior.NamedAtUTC
		}
	}
	if agent.AgentName != "" {
		set.AgentName = agent.AgentName
	}
	if agent.AgentProject != "" {
		set.AgentProject = agent.AgentProject
	}
	if agent.Model != "" {
		set.Model = agent.Model
	}
	if i < len(names) && names[i].ConversationID == conversation {
		if set == names[i] {
			return NameResult{NameResultKindV2, SchemaVersionV2, EffectUnchanged, set}, nil
		}
		names[i] = set
	} else {
		names = append(names[:i], append([]ConversationName{set}, names[i:]...)...)
	}
	if err := c.writeNames(names, []ConversationName{set}); err != nil {
		return NameResult{}, err
	}
	return NameResult{NameResultKindV2, SchemaVersionV2, EffectChanged, set}, nil
}

func (c *Conversations) writeNames(names, changed []ConversationName) error {
	encoded, err := encodeJSON(Names{NamesKindV2, SchemaVersionV2, c.project, c.owner, names})
	if err != nil {
		return ioError("encode names", err)
	}
	// The log line goes first: a write that stops after it leaves the old
	// file, so a new try is changed and changes never misses a stored name.
	entries := make([]logEntry, len(changed))
	for i := range changed {
		entries[i] = logEntry{Type: ChangeName, Name: &changed[i]}
	}
	if err := c.appendLog(entries...); err != nil {
		return err
	}
	if err := c.replace(c.namesPath(), encoded, fileMode); err != nil {
		return ioError("write names", err)
	}
	return nil
}
