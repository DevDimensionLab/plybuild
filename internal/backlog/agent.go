package backlog

import (
	"errors"
	"io/fs"
	"os"
)

// SetAgent sets the responsible agent.
func (s Store) SetAgent(id, agent string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if err := validateRequiredAgent(agent); err != nil {
		return Item{}, err
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	finishWrite, err := s.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finishWrite()
	item, err := s.read(id)
	if err != nil || item.Agent == agent {
		return item, err
	}
	item.Agent = agent
	return item, s.write(item)
}

func validateRequiredAgent(agent string) error {
	if agent == "" {
		return invalidArguments("agent name is required")
	}
	return ValidateAgent(agent)
}

// ValidateAgent checks an optional agent name using the topic label rule.
func ValidateAgent(agent string) error {
	if agent != "" && !validLabel(agent) {
		return invalidArguments("agent must be one line of at most 100 characters")
	}
	return nil
}

// RenameAgent writes newName where an item, done or open, names the agent
// name: its agent, the agent of an assessment and the author of a note. It
// returns how many items changed. All items are written under one lock and no
// item write is observed. A file that cannot be read stays as it is.
func (s Store) RenameAgent(name, newName string) (int, error) {
	if err := s.checkDirectory(); err != nil {
		return 0, err
	}
	if err := validateRequiredAgent(newName); err != nil {
		return 0, err
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	unlock, err := s.lock()
	if err != nil {
		return 0, err
	}
	defer unlock()
	s.written = nil
	items, _, err := s.ReadAll()
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, item := range items {
		if !item.renameAgent(name, newName) {
			continue
		}
		if err := s.write(item); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}

// renameAgent writes newName in the fields of the item that hold the agent
// name, and reports whether any did.
func (i *Item) renameAgent(name, newName string) bool {
	renamed := false
	rename := func(field *string) {
		if *field == name {
			*field, renamed = newName, true
		}
	}
	rename(&i.Agent)
	for j := range i.Assessments {
		rename(&i.Assessments[j].Agent)
	}
	for j := range i.Notes {
		rename(&i.Notes[j].Author)
	}
	return renamed
}
