package taskwork

import (
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// EpicBacklogPeriods returns the intervals in which an active Epic named an item.
func EpicBacklogPeriods(work workspace.ProjectWork) (backlog.Periods, error) {
	registry, err := newSystemWorkItemStore().snapshotHistory(work)
	if err != nil {
		return nil, err
	}
	lifecycle, err := ReadProjectLifecycle(work)
	if err != nil {
		return nil, err
	}
	return epicBacklogPeriods(registry, lifecycle, work.Project), nil
}

// BacklogWorkStarted reads when an Epic of work's Project, active or
// archived, first named each backlog item.
func BacklogWorkStarted(work workspace.ProjectWork) (map[string]time.Time, error) {
	registry, err := newSystemWorkItemStore().snapshotHistory(work)
	if err != nil {
		return nil, err
	}
	started := map[string]time.Time{}
	for _, epic := range registry.Epics {
		if epic.ProjectID != work.Project {
			continue
		}
		for _, change := range epic.BacklogItemChanges {
			at, _ := time.Parse(time.RFC3339Nano, change.At) // validated by the registry reader
			for _, id := range change.Items {
				if first, found := started[id]; !found || at.Before(first) {
					started[id] = at
				}
			}
		}
	}
	return started, nil
}

func epicBacklogPeriods(registry WorkItemRegistry, lifecycle WorkItemLifecycleSnapshot, project workspace.ProjectID) backlog.Periods {
	events := map[EpicID][]WorkItemLifecycleEvent{}
	for _, event := range lifecycle.Events {
		if event.SubjectKind == "epic" {
			id := EpicID(event.SubjectID)
			events[id] = append(events[id], event)
		}
	}
	periods := backlog.Periods{}
	for _, epic := range registry.Epics {
		if epic.ProjectID != project {
			continue
		}
		if len(epic.BacklogItemChanges) == 0 {
			if lifecycle.Epic(epic.ID) == LifecycleActive {
				for _, id := range epic.BacklogItems {
					periods[id] = append(periods[id], backlog.Period{})
				}
			}
			continue
		}
		addEpicPeriods(periods, epic, events[epic.ID])
	}
	return periods
}

// Each binding or lifecycle change starts a new interval. Between events the
// membership and the Epic's lifecycle are both constant.
func addEpicPeriods(periods backlog.Periods, epic EpicRecord, lifecycle []WorkItemLifecycleEvent) {
	type change struct {
		at    time.Time
		items []string
		state LifecycleState
	}
	var changes []change
	for _, binding := range epic.BacklogItemChanges {
		at, _ := time.Parse(time.RFC3339Nano, binding.At) // validated by the registry reader
		changes = append(changes, change{at: at, items: binding.Items})
	}
	for _, event := range lifecycle {
		at, _ := time.Parse(time.RFC3339Nano, event.RecordedAtUTC) // validated by the lifecycle reader
		changes = append(changes, change{at: at, state: event.To})
	}
	slices.SortStableFunc(changes, func(a, b change) int { return a.at.Compare(b.at) })
	state := LifecycleActive
	var items []string
	for i, c := range changes {
		if c.state != "" {
			state = c.state
		} else {
			items = c.items
		}
		if state != LifecycleActive {
			continue
		}
		p := backlog.Period{Start: c.at}
		if i+1 < len(changes) {
			p.End = changes[i+1].at
		}
		for _, id := range items {
			periods[id] = append(periods[id], p)
		}
	}
}

// epicsEndedBefore names the Epics whose latest lifecycle change, as
// addEpicPeriods orders them, left them inactive before from: addEpicPeriods
// gives such an Epic no period that ends at from or later.
func epicsEndedBefore(lifecycle WorkItemLifecycleSnapshot, from time.Time) map[EpicID]bool {
	type last struct {
		at    time.Time
		state LifecycleState
	}
	latest := map[EpicID]last{}
	for _, event := range lifecycle.Events {
		if event.SubjectKind != "epic" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, event.RecordedAtUTC) // validated by the lifecycle reader
		if previous, ok := latest[EpicID(event.SubjectID)]; !ok || !at.Before(previous.at) {
			latest[EpicID(event.SubjectID)] = last{at: at, state: event.To}
		}
	}
	ended := map[EpicID]bool{}
	for id, l := range latest {
		if l.state != LifecycleActive && lifecycle.Epic(id) != LifecycleActive && l.at.Before(from) {
			ended[id] = true
		}
	}
	return ended
}
