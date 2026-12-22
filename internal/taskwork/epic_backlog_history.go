package taskwork

import (
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// EpicBacklogPeriods returns the intervals in which an active Epic named an item.
func EpicBacklogPeriods(work workspace.ProjectWork) (backlog.Periods, error) {
	bindings, err := ReadEpicBacklogBindings(work)
	if err != nil {
		return nil, err
	}
	return bindings.Periods(), nil
}

// EpicBacklogBinding is an interval in which an active Epic names an item.
type EpicBacklogBinding struct {
	Epic EpicID
	backlog.Period
}

type EpicBacklogBindings map[string][]EpicBacklogBinding

func (bindings EpicBacklogBindings) Periods() backlog.Periods {
	periods := backlog.Periods{}
	for item, byEpic := range bindings {
		for _, p := range byEpic {
			periods[item] = append(periods[item], p.Period)
		}
	}
	return periods
}

// ReadEpicBacklogBindings includes the Epic associated with each interval.
func ReadEpicBacklogBindings(work workspace.ProjectWork) (EpicBacklogBindings, error) {
	registry, err := newSystemWorkItemStore().SnapshotRegistrations(work)
	if err != nil {
		return nil, err
	}
	lifecycle, err := ReadProjectLifecycle(work)
	if err != nil {
		return nil, err
	}
	events := map[EpicID][]WorkItemLifecycleEvent{}
	for _, event := range lifecycle.Events {
		if event.SubjectKind == "epic" {
			id := EpicID(event.SubjectID)
			events[id] = append(events[id], event)
		}
	}
	periods := EpicBacklogBindings{}
	for _, epic := range registry.Epics {
		if epic.ProjectID != work.Project {
			continue
		}
		if len(epic.BacklogItemChanges) == 0 {
			if lifecycle.Epic(epic.ID) == LifecycleActive {
				for _, id := range epic.BacklogItems {
					periods[id] = append(periods[id], EpicBacklogBinding{Epic: epic.ID})
				}
			}
			continue
		}
		addEpicPeriods(periods, epic, events[epic.ID])
	}
	return periods, nil
}

// Each binding or lifecycle change starts a new interval. Between events the
// membership and the Epic's lifecycle are both constant.
func addEpicPeriods(periods EpicBacklogBindings, epic EpicRecord, lifecycle []WorkItemLifecycleEvent) {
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
			periods[id] = append(periods[id], EpicBacklogBinding{Epic: epic.ID, Period: p})
		}
	}
}
