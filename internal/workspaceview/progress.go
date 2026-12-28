package workspaceview

import (
	"sort"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const (
	TaskListKind = "WorkspaceTaskProgressListReadback@1"
	TaskKind     = "WorkspaceTaskProgressReadback@1"
)

type Action struct {
	Source      string   `json:"source"`
	Kind        string   `json:"kind"`
	Actor       string   `json:"actor"`
	Reason      string   `json:"reason"`
	Severity    string   `json:"severity"`
	SinceUTC    *string  `json:"since_utc"`
	EvidenceIDs []string `json:"evidence_ids"`
}

type Progress struct {
	State                     string   `json:"state"`
	HasProgress               bool     `json:"has_progress"`
	IntegrationClassification string   `json:"integration_classification"`
	IntegrationResultID       *string  `json:"integration_result_id"`
	NextActions               []Action `json:"next_actions"`
	LastActivityUTC           *string  `json:"last_activity_utc"`
	Freshness                 string   `json:"freshness"`
	SourceBasis               string   `json:"source_basis"`
	Reasons                   []string `json:"reasons"`
}

type TaskRow struct {
	TaskID        taskwork.TaskID         `json:"task_id"`
	ProjectID     workspace.ProjectID     `json:"project_id"`
	RepoID        workspace.RepoID        `json:"repo_id"`
	ParentEpicID  taskwork.EpicID         `json:"parent_epic_id"`
	WorktreeState taskwork.WorkItemState  `json:"worktree_state"`
	Lifecycle     taskwork.LifecycleState `json:"lifecycle"`
	EpicLifecycle taskwork.LifecycleState `json:"epic_lifecycle"`
	taskwork.TaskListTitle
	Progress Progress `json:"progress"`
}

type TaskList struct {
	Kind          string                   `json:"kind"`
	SchemaVersion int                      `json:"schema_version"`
	Workspace     WorkspaceRef             `json:"workspace"`
	Scope         taskwork.TaskListFilters `json:"scope"`
	Tasks         []TaskRow                `json:"tasks"`
	Freshness     string                   `json:"freshness"`
	SourceBasis   string                   `json:"source_basis"`
	Reasons       []string                 `json:"reasons"`
}

type TaskReadback struct {
	Kind          string       `json:"kind"`
	SchemaVersion int          `json:"schema_version"`
	Workspace     WorkspaceRef `json:"workspace"`
	Task          TaskRow      `json:"task"`
	Freshness     string       `json:"freshness"`
	SourceBasis   string       `json:"source_basis"`
	Reasons       []string     `json:"reasons"`
}

func ReadTaskList(d taskwork.Dependencies, filters taskwork.TaskListFilters) (TaskList, error) {
	if err := filters.Validate(); err != nil {
		return TaskList{}, err
	}
	load := LoadSnapshot
	if filters.All {
		load = LoadHistorySnapshot
	}
	s, err := load(d)
	if err != nil {
		return TaskList{}, err
	}
	if err := ValidateTaskFilters(s, filters); err != nil {
		return TaskList{}, err
	}
	process := readProgressProcess(d, s, false)
	s.RefreshFreshness(d)
	return BuildTaskList(s, filters, process)
}

func snapshotHasTask(s *Snapshot, id taskwork.TaskID) bool {
	for _, task := range s.Registry.Tasks {
		if task.ID == id {
			return true
		}
	}
	return false
}

func ReadTask(d taskwork.Dependencies, id taskwork.TaskID) (TaskReadback, error) {
	if _, err := taskwork.ParseTaskID(string(id)); err != nil {
		return TaskReadback{}, err
	}
	s, err := LoadSnapshot(d)
	if err != nil {
		return TaskReadback{}, err
	}
	if !snapshotHasTask(s, id) {
		if s, err = LoadHistorySnapshot(d); err != nil {
			return TaskReadback{}, err
		}
	}
	if !snapshotHasTask(s, id) {
		return TaskReadback{}, notFound("Task", string(id))
	}
	process := readProgressProcess(d, s, false)
	s.RefreshFreshness(d)
	list, err := BuildTaskList(s, taskwork.TaskListFilters{}, process)
	if err != nil {
		return TaskReadback{}, err
	}
	for _, row := range list.Tasks {
		if row.TaskID == id {
			return TaskReadback{TaskKind, 1, list.Workspace, row, list.Freshness, list.SourceBasis, list.Reasons}, nil
		}
	}
	return TaskReadback{}, notFound("Task", string(id))
}

func ReadTaskProgress(d taskwork.Dependencies, id taskwork.TaskID) (Progress, error) {
	result, err := ReadTask(d, id)
	return result.Task.Progress, err
}

// readProgressProcess reads the process facts of every Task, or with live only
// those of live Tasks (see liveRegistries).
func readProgressProcess(d taskwork.Dependencies, s *Snapshot, live bool) map[taskwork.TaskID]ProcessFacts {
	read := ReadProcessFacts
	if live {
		read = readLiveProcessFacts
	}
	process, err := read(d, s)
	if err == nil {
		return process
	}
	// A damaged optional process history must not hide independently validated
	// registrations/results. Unavailability remains explicit in the response.
	s.Freshness = "unknown"
	s.Reasons = sortedUnique(append(s.Reasons, "process_history_unavailable"))
	process = map[taskwork.TaskID]ProcessFacts{}
	for _, task := range s.Registry.Tasks {
		process[task.ID] = ProcessFacts{Freshness: "unknown", Reasons: []string{"process_history_unavailable"}}
	}
	return process
}

func BuildTaskList(s *Snapshot, filters taskwork.TaskListFilters, process map[taskwork.TaskID]ProcessFacts) (TaskList, error) {
	if err := ValidateTaskFilters(s, filters); err != nil {
		return TaskList{}, err
	}
	result := TaskList{TaskListKind, 1, WorkspaceRef{s.Workspace.Root}, filters, []TaskRow{}, s.Freshness, "registered", sortedUnique(s.Reasons)}
	facts := taskwork.RecordedTaskProgressFacts(s.Registry)
	for _, task := range s.Registry.Tasks {
		if !MatchesTaskFilters(task, filters) {
			continue
		}
		title, ok := s.Titles[task.ID]
		if !ok {
			registeredTitle := task.Title
			title = taskwork.TaskListTitle{Title: &registeredTitle, Source: "registration", Status: "available"}
		}
		p := buildProgress(task, facts[task.ID], process[task.ID], s.Freshness, s.Reasons)
		for _, event := range s.Lifecycle.Events() {
			if event.SubjectKind == "task" && event.SubjectID == string(task.ID) && event.Activity() {
				p.LastActivityUTC = latestTime(p.LastActivityUTC, &event.RecordedAtUTC)
			}
		}
		result.Tasks = append(result.Tasks, TaskRow{task.ID, task.ProjectID, task.RepoID, task.ParentEpicID, task.WorktreeState, s.Lifecycle.Task(task.ID), s.Lifecycle.Epic(task.ParentEpicID), title, p})
	}
	sort.Slice(result.Tasks, func(i, j int) bool { return result.Tasks[i].TaskID < result.Tasks[j].TaskID })
	return result, nil
}

func BuildTaskProgress(s *Snapshot, id taskwork.TaskID, process map[taskwork.TaskID]ProcessFacts) (Progress, error) {
	if _, err := taskwork.ParseTaskID(string(id)); err != nil {
		return Progress{}, err
	}
	list, err := BuildTaskList(s, taskwork.TaskListFilters{}, process)
	if err != nil {
		return Progress{}, err
	}
	for _, row := range list.Tasks {
		if row.TaskID == id {
			return row.Progress, nil
		}
	}
	return Progress{}, notFound("Task", string(id))
}

func buildProgress(task taskwork.TaskRecord, fact taskwork.TaskRecordedProgressFacts, process ProcessFacts, freshness string, reasons []string) Progress {
	p := Progress{State: "nothing", IntegrationClassification: "unknown", HasProgress: fact.HasProgress || process.HasProgress, NextActions: []Action{}, LastActivityUTC: latestTime(fact.LastActivityUTC, process.LastActivityUTC), Freshness: freshness, SourceBasis: "registered", Reasons: sortedUnique(append(append([]string{}, reasons...), process.Reasons...))}
	if process.Freshness != "" && process.Freshness != "fresh" {
		p.Freshness = "unknown"
	}
	if p.HasProgress {
		p.State = "in_progress"
	}
	add := func(source, kind, actor, reason, severity string, since *string, evidence string) {
		ids := []string{}
		if evidence != "" {
			ids = append(ids, evidence)
		}
		p.NextActions = append(p.NextActions, Action{source, kind, actor, reason, severity, since, ids})
	}
	switch {
	case fact.Ambiguous:
		p.State, p.IntegrationClassification = "attention", "conflict"
		p.Reasons = append(p.Reasons, "recorded_integration_selection_conflict")
		add("integration", "resolve_integration_conflict", "human", "Several integration attempts compete for this Task; inspect them before a new check.", "attention", fact.LastActivityUTC, "")
	case fact.IntegrationResult != nil:
		integration := fact.IntegrationResult
		p.IntegrationClassification = integration.Outcome
		p.IntegrationResultID = stringValue(string(integration.ID))
		switch integration.Outcome {
		case "exact_effect", "already_integrated":
			p.State = "integrated"
		case "conflict", "partial", "unknown":
			p.State = "attention"
			add("integration", "resolve_integration_conflict", "human", "Inspect the recorded integration outcome and choose the recovery action.", "attention", stringValue(integration.RecordedAtUTC), string(integration.ID))
		case "no_effect", "blocked":
			p.State = "attention"
			add("integration", "inspect_integration", "agent", "Inspect the recorded integration prerequisite before another attempt.", "attention", stringValue(integration.RecordedAtUTC), string(integration.ID))
		}
	case fact.IntegrationPending:
		add("integration", "inspect_integration", "agent", "Follow the existing integration before considering another attempt.", "next_step", fact.LastActivityUTC, "")
	case task.WorktreeState == taskwork.WorkItemReconciliationRequired:
		p.State = "attention"
		add("readiness", "inspect_worktree", "agent", "Inspect the recorded worktree reconciliation state.", "attention", nil, "")
	}
	for _, waiting := range process.Waiting {
		if !p.HasProgress || waiting.Actor != "human" && waiting.Actor != "agent" && waiting.Actor != "ply" {
			continue
		}
		kind := waiting.Kind
		if kind == "" {
			kind = "resolve_wait"
		}
		add("journal", kind, waiting.Actor, waiting.Reason, "next_step", waiting.SinceUTC, waiting.EventID)
	}
	p.Reasons = sortedUnique(p.Reasons)
	sort.Slice(p.NextActions, func(i, j int) bool {
		a, b := p.NextActions[i], p.NextActions[j]
		if a.Source != b.Source {
			return a.Source < b.Source
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Actor != b.Actor {
			return a.Actor < b.Actor
		}
		return a.Reason < b.Reason
	})
	return p
}
