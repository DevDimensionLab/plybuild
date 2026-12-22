package backlog

import (
	"errors"
	"io/fs"
	"os"
	"time"
)

// Wait is the current dependency and the time it was set.
type Wait struct {
	Item string `json:"item"`
	At   string `json:"at"`
}

func (w *Wait) valid(id string) bool {
	if w == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339Nano, w.At)
	return ValidID(w.Item) && w.Item != id && err == nil
}

// SetWait sets one dependency in the same store. An empty target clears it.
func (s Store) SetWait(id, target string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !ValidID(id) || target != "" && !ValidID(target) {
		return Item{}, invalidArguments("invalid item id")
	}
	if id == target {
		return Item{}, invalidArguments("an item cannot wait on itself")
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	finish, err := s.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finish()
	item, err := s.read(id)
	if err != nil {
		return Item{}, err
	}
	if target == "" {
		if item.WaitsOn == nil {
			return item, nil
		}
		item.WaitsOn = nil
	} else {
		other, err := s.read(target)
		if err != nil {
			return Item{}, err
		}
		if other.Status == StatusDone {
			return Item{}, invalidArguments("cannot wait on a done item")
		}
		if item.WaitsOn != nil && item.WaitsOn.Item == target {
			return item, nil
		}
		item.WaitsOn = &Wait{Item: target, At: s.now().UTC().Format(timestampStyle)}
	}
	return item, s.write(item)
}

// DependencyOpen reports whether the dependency still exists as an open item.
// An archived dependency is absent from the active store and is done.
func (s Store) DependencyOpen(wait *Wait) (bool, error) {
	if wait == nil {
		return false, nil
	}
	item, err := s.Read(wait.Item)
	if failure, ok := errors.AsType[*Error](err); ok && failure.Class == ClassItemNotFound {
		return false, nil
	}
	return item.Status == StatusOpen, err
}
