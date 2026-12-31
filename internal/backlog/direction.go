package backlog

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/origin"
)

// DirectionsKind is the kind of ply backlog direction list --format json.
const DirectionsKind = "BacklogDirections@1"

// DirectionChange is one activation or deactivation of a direction.
type DirectionChange struct {
	At     string         `json:"at"`
	By     *origin.Origin `json:"by,omitempty"`
	Active bool           `json:"active"`
}

// Direction is the exact content of one direction file.
type Direction struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Examples    []string          `json:"examples"`
	Active      bool              `json:"active"`
	Log         []DirectionChange `json:"log"`
}

// DirectionList holds readable directions in creation order and unreadable files; both are never nil.
type DirectionList struct {
	Items   []Direction   `json:"items"`
	Invalid []InvalidFile `json:"invalid"`
}

// DirectionEdit names the fields an edit replaces; nil keeps a field.
type DirectionEdit struct {
	Name        *string
	Description *string
	Examples    *[]string
}

// Directions reads and writes the directions of a backlog in their own
// directory; every write holds the backlog lock.
type Directions struct {
	store Store
	dir   string
}

// Directions returns the directions in directory, which must be absolute.
func (s Store) Directions(directory string) Directions {
	return Directions{store: s, dir: directory}
}

// Add creates an active direction and logs its activation.
func (d Directions) Add(name, description string, examples []string) (Direction, error) {
	if err := d.checkDirectories(); err != nil {
		return Direction{}, err
	}
	name, err := checkDirectionName(name)
	if err != nil {
		return Direction{}, err
	}
	if description, err = checkDirectionDescription(description); err != nil {
		return Direction{}, err
	}
	if examples, err = checkDirectionExamples(examples); err != nil {
		return Direction{}, err
	}
	for _, dir := range []string{d.store.dir, d.dir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return Direction{}, ioError("create backlog directory", err)
		}
	}
	unlock, err := d.store.lock()
	if err != nil {
		return Direction{}, err
	}
	defer unlock()
	now := d.store.now().UTC()
	for attempt := 0; attempt < maxIDAttempts; attempt++ {
		id, taken, err := d.store.candidateIDAt(now, d.path)
		if err != nil {
			return Direction{}, err
		}
		if taken {
			continue
		}
		direction := Direction{ID: id, Name: name, Description: description, Examples: examples, Active: true,
			Log: []DirectionChange{{At: now.Format(directionTimeStyle), By: d.store.creator, Active: true}}}
		return direction, d.write(direction)
	}
	return Direction{}, errNoUniqueID
}

// Edit replaces the fields edit names; a direction left as it was is not written.
func (d Directions) Edit(id string, edit DirectionEdit) (Direction, error) {
	if edit.Name == nil && edit.Description == nil && edit.Examples == nil {
		return Direction{}, invalidArguments("give a name, examples or a description to change")
	}
	var name string
	var examples []string
	var err error
	if edit.Name != nil {
		if name, err = checkDirectionName(*edit.Name); err != nil {
			return Direction{}, err
		}
	}
	var description string
	if edit.Description != nil {
		if description, err = checkDirectionDescription(*edit.Description); err != nil {
			return Direction{}, err
		}
	}
	if edit.Examples != nil {
		if examples, err = checkDirectionExamples(*edit.Examples); err != nil {
			return Direction{}, err
		}
	}
	return d.update(id, func(direction *Direction) error {
		if edit.Name != nil {
			direction.Name = name
		}
		if edit.Description != nil {
			direction.Description = description
		}
		if edit.Examples != nil {
			direction.Examples = examples
		}
		return nil
	})
}

// SetActive activates or deactivates a direction and logs the change; a
// direction already in that state is refused.
func (d Directions) SetActive(id string, active bool) (Direction, error) {
	return d.update(id, func(direction *Direction) error {
		if direction.Active == active {
			return invalidArguments("direction " + id + " is already " + DirectionState(active))
		}
		direction.Active = active
		direction.Log = append(direction.Log, DirectionChange{At: d.store.now().UTC().Format(directionTimeStyle), By: d.store.creator, Active: active})
		return nil
	})
}

// DirectionState names a direction's state: active or inactive.
func DirectionState(active bool) string {
	if active {
		return "active"
	}
	return "inactive"
}

// Read returns the direction with id.
func (d Directions) Read(id string) (Direction, error) {
	if err := d.checkDirectories(); err != nil {
		return Direction{}, err
	}
	if !itemID.MatchString(id) {
		return Direction{}, invalidArguments("invalid direction id")
	}
	return d.read(id)
}

// List returns every readable direction, the earliest activated first, and every unreadable *.json file.
func (d Directions) List() (DirectionList, error) {
	list := DirectionList{Items: []Direction{}, Invalid: []InvalidFile{}}
	if err := d.checkDirectories(); err != nil {
		return list, err
	}
	entries, err := os.ReadDir(d.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return list, nil
	}
	if err != nil {
		return list, ioError("read directions directory", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, fileSuffix) {
			continue
		}
		direction, err := d.read(strings.TrimSuffix(name, fileSuffix))
		if err != nil {
			list.Invalid = append(list.Invalid, InvalidFile{File: name, Error: detail(err)})
			continue
		}
		list.Items = append(list.Items, direction)
	}
	sort.Slice(list.Items, func(i, j int) bool {
		a, b := list.Items[i], list.Items[j]
		if at := directionTime(a).Compare(directionTime(b)); at != 0 {
			return at < 0
		}
		return a.ID < b.ID
	})
	return list, nil
}

// SetItemDirections replaces the directions of the item with id; each must
// be an existing direction, named once, and active unless the item has it.
func (d Directions) SetItemDirections(id string, directions []string) (Item, error) {
	if err := d.checkDirectories(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	for i, direction := range directions {
		if !itemID.MatchString(direction) {
			return Item{}, invalidArguments("invalid direction id")
		}
		if slices.Contains(directions[:i], direction) {
			return Item{}, invalidArguments("direction " + direction + " is named twice")
		}
	}
	if _, err := os.Stat(d.store.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	store := d.store
	finishWrite, err := store.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finishWrite()
	item, err := store.read(id)
	if err != nil {
		return item, err
	}
	for _, directionID := range directions {
		direction, err := d.read(directionID)
		if failure, ok := errors.AsType[*Error](err); ok && failure.Class == ClassItemNotFound {
			return Item{}, invalidArguments("direction " + directionID + " does not exist")
		}
		if err != nil {
			return Item{}, err
		}
		if !direction.Active && !slices.Contains(item.Directions, directionID) {
			return Item{}, invalidArguments("direction " + directionID + " is inactive")
		}
	}
	if directions == nil {
		directions = []string{}
	}
	if slices.Equal(item.Directions, directions) {
		return item, nil
	}
	item.Directions = directions
	return item, store.write(item)
}

func (d Directions) update(id string, change func(*Direction) error) (Direction, error) {
	if err := d.checkDirectories(); err != nil {
		return Direction{}, err
	}
	if !itemID.MatchString(id) {
		return Direction{}, invalidArguments("invalid direction id")
	}
	if _, err := os.Stat(d.store.dir); errors.Is(err, fs.ErrNotExist) {
		return Direction{}, directionNotFound(id)
	}
	unlock, err := d.store.lock()
	if err != nil {
		return Direction{}, err
	}
	defer unlock()
	direction, err := d.read(id)
	if err != nil {
		return direction, err
	}
	changed := direction
	changed.Examples, changed.Log = slices.Clone(direction.Examples), slices.Clone(direction.Log)
	if err := change(&changed); err != nil {
		return direction, err
	}
	if changed.Name == direction.Name && changed.Description == direction.Description && slices.Equal(changed.Examples, direction.Examples) && len(changed.Log) == len(direction.Log) {
		return direction, nil
	}
	return changed, d.write(changed)
}

func (d Directions) checkDirectories() error {
	if err := d.store.checkDirectory(); err != nil {
		return err
	}
	if !filepath.IsAbs(d.dir) {
		return invalidArguments("directions directory must be an absolute path")
	}
	return nil
}

func (d Directions) path(id string) string { return filepath.Join(d.dir, id+fileSuffix) }

func (d Directions) read(id string) (Direction, error) {
	contents, err := os.ReadFile(d.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return Direction{}, directionNotFound(id)
	}
	if err != nil {
		return Direction{}, ioError("read direction "+id, err)
	}
	var direction Direction
	if err := json.Unmarshal(contents, &direction); err != nil {
		var syntax *json.SyntaxError
		switch {
		case errors.As(err, &syntax):
			return Direction{}, itemInvalid(fmt.Sprintf("invalid JSON at offset %d", syntax.Offset))
		case errors.Is(err, io.ErrUnexpectedEOF):
			return Direction{}, itemInvalid(fmt.Sprintf("invalid JSON at offset %d", len(contents)))
		}
		return Direction{}, itemInvalid("invalid direction JSON")
	}
	_, nameErr := checkDirectionName(direction.Name)
	_, examplesErr := checkDirectionExamples(direction.Examples)
	switch {
	case direction.ID != id:
		return Direction{}, itemInvalid("id does not match file name")
	case nameErr != nil:
		return Direction{}, itemInvalid("invalid name")
	case !validDirectionDescription(direction.Description):
		return Direction{}, itemInvalid("invalid description")
	case examplesErr != nil:
		return Direction{}, itemInvalid("invalid examples")
	case len(direction.Log) == 0 || direction.Log[len(direction.Log)-1].Active != direction.Active:
		return Direction{}, itemInvalid("log does not end with the direction's state")
	}
	if direction.Examples == nil {
		direction.Examples = []string{}
	}
	return direction, nil
}

func (d Directions) write(direction Direction) error {
	contents, err := encodeIndented(direction)
	if err != nil {
		return ioError("encode direction "+direction.ID, err)
	}
	if err := d.store.replace(d.path(direction.ID), contents, 0o644); err != nil {
		return ioError("write direction "+direction.ID, err)
	}
	return nil
}

func checkDirectionName(name string) (string, error) {
	name, err := checkTitle(name)
	if err != nil {
		return "", invalidArguments("name must be one non-empty line of at most 200 characters")
	}
	return name, nil
}

func checkDirectionExamples(examples []string) ([]string, error) {
	checked := make([]string, 0, len(examples))
	for _, example := range examples {
		example, err := checkTitle(example)
		if err != nil {
			return nil, invalidArguments("each example must be one non-empty line of at most 200 characters")
		}
		checked = append(checked, example)
	}
	return checked, nil
}

func directionNotFound(id string) error {
	return &Error{Class: ClassItemNotFound, Detail: "direction " + id}
}

const directionTimeStyle = time.RFC3339Nano

func directionTime(direction Direction) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, direction.Log[0].At)
	return at
}

func checkDirectionDescription(text string) (string, error) {
	if !validDirectionDescription(text) {
		return "", invalidArguments("description must be UTF-8 of at most 64 KiB")
	}
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	return text, nil
}

func validDirectionDescription(text string) bool {
	return utf8.ValidString(text) && len(text) <= maxTextBytes
}
