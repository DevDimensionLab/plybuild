package backlog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
)

// When is optional. Stored strings are readable even when they are unknown to this version.
type When string

const (
	WhenNight When = "night"
	WhenDay   When = "day"
)

// Validate accepts a value that can be assigned by the when command.
func (w When) Validate() error {
	if w == WhenNight || w == WhenDay {
		return nil
	}
	return invalidArguments("when must be night or day")
}

func (w *When) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return invalidArguments("when must be a string")
	}
	*w = When(*value)
	return nil
}

// SetWhen sets when the item should be taken or clears it with an empty value.
func (s Store) SetWhen(id string, when When) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if when != "" {
		if err := when.Validate(); err != nil {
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
	if err != nil || item.When == when {
		return item, err
	}
	item.When = when
	return item, s.write(item)
}
