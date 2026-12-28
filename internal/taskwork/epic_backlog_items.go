package taskwork

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workitem"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// MaxEpicBacklogItems is the most backlog items one Epic names.
const MaxEpicBacklogItems = 32

// validateEpicBacklogItemIDs checks the form of the backlog items an Epic
// names: at most MaxEpicBacklogItems unique backlog item IDs.
func validateEpicBacklogItemIDs(ids []string) error {
	if len(ids) > MaxEpicBacklogItems {
		return workspace.WorkInvalidArguments(fmt.Sprintf("an Epic names at most %d backlog items", MaxEpicBacklogItems))
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !backlog.ValidID(id) || seen[id] {
			return workspace.WorkInvalidArguments("backlog items must be unique backlog item IDs such as 20261218-9f916047")
		}
		seen[id] = true
	}
	return nil
}

// checkEpicBacklogItems requires every ID to name an item in the backlog of
// project. An archived item is not in the backlog.
func checkEpicBacklogItems(project workspace.ProjectRecord, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		return workspace.WorkError(workspace.ErrorWorkIO, "the backlog of project "+string(project.ID)+" cannot be resolved", err)
	}
	items := backlog.Open(dir)
	for _, id := range ids {
		_, err := items.Read(id)
		var be *backlog.Error
		switch {
		case err == nil:
		case errors.As(err, &be) && be.Class == backlog.ClassItemNotFound:
			return workspace.WorkInvalidArguments("backlog item " + id + " is not in the backlog of project " + string(project.ID))
		default:
			return workspace.WorkError(workspace.ErrorWorkIO, "backlog item "+id+" cannot be read", err)
		}
	}
	return nil
}

// SetEpicBacklogItems replaces the backlog items Epic id names with ids; no
// IDs names none. Every ID must name an item in the backlog of the Epic's
// Project.
func SetEpicBacklogItems(d Dependencies, id EpicID, ids []string) (EpicRecord, error) {
	var out EpicRecord
	if err := validateEpicBacklogItemIDs(ids); err != nil {
		return out, err
	}
	if err := requireWorkMutationDependencies(d); err != nil {
		return out, err
	}
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return out, err
	}
	err = d.ProjectLocks.WithSnapshotLock(root, func(projects workspace.ProjectSnapshot) error {
		work, err := LocateEpic(d, root, id)
		if err != nil {
			return err
		}
		return d.WorkItems.WithLock(work, func(s WorkItemStoreSession) error {
			r, err := s.Snapshot()
			if err != nil {
				return err
			}
			epic, index := findEpic(r, id)
			if epic == nil {
				return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("Epic %s is not registered; inspect ply workspace epic show %s --format json", id, id), nil)
			}
			project, found := snapshotProject(projects, epic.ProjectID)
			if !found {
				return workspace.WorkError(workspace.ErrorWorkProjectConflict, "the Project of Epic "+string(id)+" is not registered", nil)
			}
			if err := checkEpicBacklogItems(project, ids); err != nil {
				return err
			}
			if err := recordEpicBacklogItems(&r.Epics[index], ids, d.WorkClock); err != nil {
				return err
			}
			if err := s.Publish(r); err != nil {
				return err
			}
			out = r.Epics[index]
			return nil
		})
	})
	return out, err
}

// The current binding and its snapshot are published in the same registry write.
func recordEpicBacklogItems(epic *EpicRecord, ids []string, clock WorkClock) error {
	if slices.Equal(epic.BacklogItems, ids) {
		return nil
	}
	if clock == nil {
		return workspace.WorkError(workspace.ErrorWorkIO, "clock dependency is required", nil)
	}
	epic.BacklogItems = slices.Clone(ids)
	epic.BacklogItemChanges = append(epic.BacklogItemChanges, workitem.EpicBacklogChange{
		At: clock.Now().UTC().Format(time.RFC3339Nano), Items: append([]string{}, ids...),
	})
	return nil
}

func snapshotProject(projects workspace.ProjectSnapshot, id workspace.ProjectID) (workspace.ProjectRecord, bool) {
	for _, project := range projects.Projects {
		if project.ID == id {
			return project, true
		}
	}
	return workspace.ProjectRecord{}, false
}

// ActiveEpicBacklogItems reads the IDs of the backlog items that an active
// Epic of work's Project names. An Epic that is integrated or discarded is
// archived and names none.
func ActiveEpicBacklogItems(work workspace.ProjectWork) (map[string]bool, error) {
	return ActiveEpicBacklogItemsExcept(work, nil)
}

func ActiveEpicBacklogItemsExcept(work workspace.ProjectWork, excluded map[EpicID]bool) (map[string]bool, error) {
	registry, err := newSystemWorkItemStore().SnapshotRegistrations(work)
	if err != nil {
		return nil, err
	}
	lifecycle, err := ReadProjectLifecycle(work)
	if err != nil {
		return nil, err
	}
	items := map[string]bool{}
	for _, epic := range registry.Epics {
		if epic.ProjectID != work.Project || excluded[epic.ID] || lifecycle.Epic(epic.ID) != LifecycleActive {
			continue
		}
		for _, id := range epic.BacklogItems {
			items[id] = true
		}
	}
	return items, nil
}
