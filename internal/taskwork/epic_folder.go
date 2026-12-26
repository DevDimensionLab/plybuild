package taskwork

import (
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// ActiveEpic is an active Epic and the backlog items it names.
type ActiveEpic struct {
	ID           EpicID
	BacklogItems []string
}

// EpicFolders are the working copies of a Project's active Epics: each
// Epic's own, one per repository, and those of the Tasks under it.
type EpicFolders struct {
	folders []epicFolder
}

type epicFolder struct {
	path string
	epic ActiveEpic
}

// EpicBacklogWork reads, in one read of the registry and lifecycle of work's
// Project, what EpicBacklogPeriods gives and the working copies of its active
// Epics.
func EpicBacklogWork(work workspace.ProjectWork) (backlog.Periods, EpicFolders, error) {
	registry, err := newSystemWorkItemStore().SnapshotRegistrations(work)
	if err != nil {
		return nil, EpicFolders{}, err
	}
	lifecycle, err := ReadProjectLifecycle(work)
	if err != nil {
		return nil, EpicFolders{}, err
	}
	active := func(id EpicID) bool { return lifecycle.Epic(id) == LifecycleActive }
	return epicBacklogPeriods(registry, lifecycle, work.Project), newEpicFolders(registry, work.Project, active), nil
}

// newEpicFolders keeps the locators the registry records for the active
// Epics of project and for the Tasks whose working copy is not retired.
func newEpicFolders(registry WorkItemRegistry, project workspace.ProjectID, active func(EpicID) bool) EpicFolders {
	epics := map[EpicID]ActiveEpic{}
	var f EpicFolders
	for _, epic := range registry.Epics {
		if epic.ProjectID != project || !active(epic.ID) {
			continue
		}
		epics[epic.ID] = ActiveEpic{ID: epic.ID, BacklogItems: epic.BacklogItems}
		for _, binding := range epic.RepoBindings {
			f.add(binding.Worktree.Locator, epics[epic.ID])
		}
	}
	for _, task := range registry.Tasks {
		if task.Worktree == nil || task.WorktreeState == WorkItemRetired {
			continue
		}
		if epic, ok := epics[task.Worktree.ParentEpicID]; ok {
			f.add(task.Worktree.Locator, epic)
		}
	}
	return f
}

func (f *EpicFolders) add(locator string, epic ActiveEpic) {
	if filepath.IsAbs(locator) {
		f.folders = append(f.folders, epicFolder{path: filepath.Clean(locator), epic: epic})
	}
}

// Epic is the active Epic whose working copy holds dir, itself or a folder
// below it; the deepest working copy decides. dir must be absolute.
func (f EpicFolders) Epic(dir string) (ActiveEpic, bool) {
	if !filepath.IsAbs(dir) {
		return ActiveEpic{}, false
	}
	dir = filepath.Clean(dir)
	var found *epicFolder
	for i, folder := range f.folders {
		if (dir == folder.path || strings.HasPrefix(dir, folder.path+string(filepath.Separator))) && (found == nil || len(folder.path) > len(found.path)) {
			found = &f.folders[i]
		}
	}
	if found == nil {
		return ActiveEpic{}, false
	}
	return found.epic, true
}
