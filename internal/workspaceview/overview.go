package workspaceview

import (
	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

const OverviewKind = "WorkspaceOverviewReadback@1"

type Overview struct {
	Kind          string          `json:"kind"`
	SchemaVersion int             `json:"schema_version"`
	Workspace     WorkspaceRef    `json:"workspace"`
	Scope         EpicFilters     `json:"scope"`
	Tasks         []TaskRow       `json:"tasks"`
	Epics         []EpicRow       `json:"epics"`
	Attention     []AttentionItem `json:"attention"`
	Stale         Stale           `json:"stale"`
	SourceBasis   string          `json:"source_basis"`
	Freshness     string          `json:"freshness"`
	Reasons       []string        `json:"reasons"`
}

// ReadOverview reads sources once and derives the Home collections from
// that captured basis. It does not claim an atomic transaction across stores.
func ReadOverview(d taskwork.Dependencies, filters EpicFilters) (Overview, error) {
	taskFilters := taskwork.TaskListFilters{ProjectID: filters.ProjectID}
	if err := taskFilters.Validate(); err != nil {
		return Overview{}, err
	}
	s, err := LoadSnapshot(d)
	if err != nil {
		return Overview{}, err
	}
	if err := ValidateTaskFilters(s, taskFilters); err != nil {
		return Overview{}, err
	}
	process := readProgressProcess(d, s, true)
	s.RefreshFreshness(d)
	tasks, err := BuildTaskList(s, taskFilters, process)
	if err != nil {
		return Overview{}, err
	}
	epics := epicsFromTasks(s, filters, tasks)
	attention := attentionFromTasks(tasks)
	stale, reasons := staleWork(s, filters, epics.Epics)
	freshness := tasks.Freshness
	if len(reasons) > 0 {
		// The stale part could not read all its sources (docs/workspace-views.md).
		freshness = "unknown"
	}
	return Overview{OverviewKind, 1, tasks.Workspace, filters, tasks.Tasks, epics.Epics, attention.Items, stale, "registered", freshness, sortedUnique(append(tasks.Reasons, reasons...))}, nil
}
