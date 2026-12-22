package backlog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strconv"
)

// Priority is optional. Its zero value represents an unprioritized item.
// Ply writes 1 to 10, 10 the most important, as canonical decimal text.
// Items stored with p1, p2 or p3 before that scale are read unchanged.
type Priority string

const (
	minPriority = 1
	maxPriority = 10
)

var storedOnlyPriorities = []Priority{"p1", "p2", "p3"}

var errPriority = invalidArguments("priority must be 1 to 10")

// Validate accepts what Ply writes: empty or canonical decimal 1 to 10.
func (p Priority) Validate() error {
	if p == "" {
		return nil
	}
	n, err := strconv.Atoi(string(p))
	if err != nil || n < minPriority || n > maxPriority || strconv.Itoa(n) != string(p) {
		return errPriority
	}
	return nil
}

// ValidateStored also accepts p1, p2 and p3, which are read but never written.
func (p Priority) ValidateStored() error {
	if slices.Contains(storedOnlyPriorities, p) {
		return nil
	}
	return p.Validate()
}

func (p *Priority) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return invalidArguments("priority must be a string")
	}
	priority := Priority(*value)
	if err := priority.ValidateStored(); err != nil {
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
	finishWrite, err := s.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finishWrite()
	item, err := s.read(id)
	if err != nil || item.Priority == priority {
		return item, err
	}
	item.Priority = priority
	return item, s.write(item)
}
