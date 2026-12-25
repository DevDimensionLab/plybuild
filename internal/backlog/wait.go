package backlog

import (
	"errors"
	"io/fs"
	"os"
	"regexp"
	"time"
)

// projectID is the form of a Project ID, workspace.IdentifierPattern, which
// this package may not import.
var projectID = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

func validProjectID(value string) bool { return len(value) <= 63 && projectID.MatchString(value) }

// Wait is the current dependency and the time it was set. Project names the
// Project of the item when it is another Project than the waiting item's.
type Wait struct {
	Item    string `json:"item"`
	Project string `json:"project,omitempty"`
	At      string `json:"at"`
}

// Dependency names an item in another Project.
type Dependency struct{ Project, Item string }

func (w *Wait) valid(id string) bool {
	if w == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339Nano, w.At)
	if w.Project != "" {
		return ValidID(w.Item) && validProjectID(w.Project) && err == nil
	}
	return ValidID(w.Item) && w.Item != id && err == nil
}

// String is the item ID, as project:id for an item in another Project.
func (w *Wait) String() string {
	if w.Project != "" {
		return w.Project + ":" + w.Item
	}
	return w.Item
}

// Open reports whether the dependency is open: same holds the open items of
// the waiting item's Project, elsewhere those read from other Projects.
func (w *Wait) Open(same map[string]bool, elsewhere map[Dependency]bool) bool {
	switch {
	case w == nil:
		return false
	case w.Project != "":
		return elsewhere[Dependency{w.Project, w.Item}]
	}
	return same[w.Item]
}

// WithProjects returns a copy of s that reads the backlogs of other Projects
// through projects, for dependencies on items there.
func (s Store) WithProjects(projects func(project string) (Store, error)) Store {
	s.projects = projects
	return s
}

// OpenElsewhere reads each item in another Project that waits names once and
// reports whether it is open. An item that cannot be read is not open.
func (s Store) OpenElsewhere(waits []*Wait) map[Dependency]bool {
	open := map[Dependency]bool{}
	read := map[Dependency]bool{}
	for _, wait := range waits {
		if wait == nil || wait.Project == "" {
			continue
		}
		dependency := Dependency{wait.Project, wait.Item}
		if read[dependency] {
			continue
		}
		read[dependency] = true
		open[dependency] = s.openElsewhere(dependency)
	}
	return open
}

func (s Store) openElsewhere(dependency Dependency) bool {
	if s.projects == nil {
		return false
	}
	other, err := s.projects(dependency.Project)
	if err != nil {
		return false
	}
	item, err := other.Read(dependency.Item)
	return err == nil && item.Status == StatusOpen
}

// SetWait sets one dependency, on an item in the same store when project is
// empty and otherwise on an item in that Project's backlog, which is only
// read. An empty target clears it.
func (s Store) SetWait(id, project, target string) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !ValidID(id) || target != "" && !ValidID(target) || project != "" && target == "" {
		return Item{}, invalidArguments("invalid item id")
	}
	if project != "" && !validProjectID(project) {
		return Item{}, invalidArguments("invalid project ID")
	}
	if project == "" && id == target {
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
		other, err := s.readDependency(project, target)
		if err != nil {
			return Item{}, err
		}
		if other.Status == StatusDone {
			return Item{}, invalidArguments("cannot wait on a done item")
		}
		if item.WaitsOn != nil && item.WaitsOn.Item == target && item.WaitsOn.Project == project {
			return item, nil
		}
		item.WaitsOn = &Wait{Item: target, Project: project, At: s.now().UTC().Format(timestampStyle)}
	}
	return item, s.write(item)
}

func (s Store) readDependency(project, target string) (Item, error) {
	if project == "" {
		return s.read(target)
	}
	if s.projects == nil {
		return Item{}, invalidArguments("cannot read project " + project)
	}
	other, err := s.projects(project)
	if err != nil {
		return Item{}, err
	}
	item, err := other.Read(target)
	if failure, ok := errors.AsType[*Error](err); ok && failure.Class == ClassItemNotFound {
		return Item{}, notFound(project + ":" + target)
	}
	return item, err
}

// DependencyOpen reports whether the dependency still exists as an open item.
// An archived dependency is absent from the active store and is done. An item
// in another Project that cannot be read is not open.
func (s Store) DependencyOpen(wait *Wait) (bool, error) {
	if wait == nil {
		return false, nil
	}
	if wait.Project != "" {
		return s.openElsewhere(Dependency{wait.Project, wait.Item}), nil
	}
	item, err := s.Read(wait.Item)
	if failure, ok := errors.AsType[*Error](err); ok && failure.Class == ClassItemNotFound {
		return false, nil
	}
	return item.Status == StatusOpen, err
}
