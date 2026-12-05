package backlog

import (
	"errors"
	"io/fs"
	"os"
)

// SetAgent sets the responsible agent or clears it with an empty value.
func (s Store) SetAgent(id, agent string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if err := ValidateAgent(agent); err != nil {
		return Item{}, err
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	unlock, err := s.lock()
	if err != nil {
		return Item{}, err
	}
	defer unlock()
	item, err := s.read(id)
	if err != nil || item.Agent == agent {
		return item, err
	}
	item.Agent = agent
	return item, s.write(item)
}

// ValidateAgent checks an optional agent name using the topic label rule.
func ValidateAgent(agent string) error {
	if agent != "" && !validLabel(agent) {
		return invalidArguments("agent must be one line of at most 100 characters")
	}
	return nil
}
