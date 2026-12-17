package backlog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
)

// Automation is optional. Stored strings are readable even when they are unknown to this version.
type Automation string

const (
	AutomationYes Automation = "yes"
	AutomationNo  Automation = "no"
)

// Validate accepts a value that can be assigned by the automation command.
func (a Automation) Validate() error {
	if a == AutomationYes || a == AutomationNo {
		return nil
	}
	return invalidArguments("automation must be yes or no")
}

func (a *Automation) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return invalidArguments("automation must be a string")
	}
	*a = Automation(*value)
	return nil
}

// SetAutomation sets an item's automation marker or clears it with an empty value.
func (s Store) SetAutomation(id string, automation Automation) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if automation != "" {
		if err := automation.Validate(); err != nil {
			return Item{}, err
		}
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
	if err != nil || item.Automation == automation {
		return item, err
	}
	item.Automation = automation
	return item, s.write(item)
}
