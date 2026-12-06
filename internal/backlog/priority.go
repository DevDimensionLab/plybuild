package backlog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
)

// Priority is optional. Its zero value represents an unprioritized item.
type Priority string

const (
	PriorityP1 Priority = "p1"
	PriorityP2 Priority = "p2"
	PriorityP3 Priority = "p3"
)

func (p Priority) Validate() error {
	switch p {
	case "", PriorityP1, PriorityP2, PriorityP3:
		return nil
	default:
		return invalidArguments("priority must be p1, p2 or p3")
	}
}

func (p *Priority) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return invalidArguments("priority must be a string")
	}
	priority := Priority(*value)
	if err := priority.Validate(); err != nil {
		return err
	}
	*p = priority
	return nil
}

// SetPriority sets the priority or clears it with an empty value.
func (s Store) SetPriority(id string, priority Priority) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if err := priority.Validate(); err != nil {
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
	if err != nil || item.Priority == priority {
		return item, err
	}
	item.Priority = priority
	return item, s.write(item)
}
