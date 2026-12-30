package backlog

import (
	"errors"
	"io/fs"
	"os"
)

// MoveToOpen marks an open item as moved out of the owner's new items. An
// item already marked keeps its first time.
func (s Store) MoveToOpen(id string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !ValidID(id) {
		return Item{}, invalidArguments("invalid item id")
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
	if err != nil {
		return Item{}, err
	}
	if item.Status == StatusDone {
		return Item{}, invalidArguments("cannot move a done item to open")
	}
	if item.MovedToOpenAt != "" {
		return item, nil
	}
	item.MovedToOpenAt = s.now().UTC().Format(timestampStyle)
	return item, s.write(item)
}
