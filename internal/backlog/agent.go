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
