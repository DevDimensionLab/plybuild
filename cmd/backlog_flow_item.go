package cmd

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

type flowEvent struct {
	At         string          `json:"at,omitempty"`
	Type       string          `json:"type"`
	Outcome    backlog.Outcome `json:"outcome,omitempty"`
	By         string          `json:"by,omitempty"`
	Run        string          `json:"run,omitempty"`
	Job        string          `json:"job,omitempty"`
	Status     loop.Status     `json:"status,omitempty"`
	reason     *string
	Assignment string          `json:"assignment,omitempty"`
	From       string          `json:"from,omitempty"`
	Title      string          `json:"title,omitempty"`
	Phase      backlog.Phase   `json:"phase,omitempty"`
	Epic       taskwork.EpicID `json:"epic,omitempty"`
	Commit     string          `json:"commit,omitempty"`
}

func (event flowEvent) MarshalJSON() ([]byte, error) {
	type wireEvent flowEvent
	if event.Type != "wake" {
		return json.Marshal(wireEvent(event))
	}
	return json.Marshal(struct {
		wireEvent
		Reason *string `json:"reason"`
	}{wireEvent(event), event.reason})
}

type backlogFlowItem struct {
	Kind          string      `json:"kind"`
	SchemaVersion int         `json:"schema_version"`
	Item          string      `json:"item"`
	Agent         *string     `json:"agent"`
	Events        []flowEvent `json:"events"`
}

func (v backlogFlowView) timeline(id string) (backlogFlowItem, error) {
	index := slices.IndexFunc(v.history, func(item backlog.HistoryItem) bool { return item.ID == id })
	if index < 0 {
		return backlogFlowItem{}, &backlog.Error{Class: backlog.ClassItemNotFound, Detail: id}
	}
	item := v.history[index]
	result := backlogFlowItem{
		Kind: "PlyBacklogFlowItem@1", SchemaVersion: 1, Item: id, Agent: flowAgent(item.Agent),
		Events: []flowEvent{{At: flowTime(parseFlowTime(item.CreatedAt)), Type: "created"}},
	}
	for _, assessment := range item.Summary.Assessments {
		result.Events = append(result.Events, flowEvent{At: assessment.At, Type: "assessed", Outcome: assessment.Outcome, By: assessment.Agent})
	}
	for _, note := range item.Summary.NoteTimes {
		result.Events = append(result.Events, flowEvent{At: note.At, Type: "note", By: note.Author})
	}
	for _, change := range item.Phases {
		event := flowEvent{At: change.At, Type: "phase", Phase: change.Phase}
		switch change.Phase {
		case backlog.PhaseDone:
			event.Type, event.Phase = "done", ""
		case backlog.PhaseInWork:
			for _, binding := range v.bindings[id] {
				if flowBindingContains(binding, parseFlowTime(change.At)) {
					event.Epic = binding.Epic
					break
				}
			}
		}
		result.Events = append(result.Events, event)
	}
	if err := v.addFlowWakeEvents(&result, item); err != nil {
		return backlogFlowItem{}, err
	}
	dir, err := v.area.Assignments()
	if err != nil {
		return backlogFlowItem{}, err
	}
	messages, err := assignment.Open(dir).List()
	if err != nil {
		return backlogFlowItem{}, err
	}
	if len(messages.Invalid) != 0 {
		return backlogFlowItem{}, &assignment.Error{Class: assignment.ClassInvalid, Detail: messages.Invalid[0].File + ": " + messages.Invalid[0].Error}
	}
	for _, message := range messages.Items {
		if message.From != "" && (slices.Contains(message.Refs, id) || slices.Contains(message.Refs, v.project+":"+id)) {
			result.Events = append(result.Events, flowEvent{
				At: message.CreatedAt, Type: "message", Assignment: message.ID, From: message.From, Title: message.Title,
			})
		}
	}
	deliveries, err := v.area.Deliveries()
	if err != nil {
		return backlogFlowItem{}, err
	}
	records, err := delivery.List(deliveries)
	if err != nil {
		return backlogFlowItem{}, err
	}
	for _, record := range records {
		at, epic := parseFlowTime(record.IntegratedAt), taskwork.EpicID(record.EpicID)
		if record.ProjectID != v.project || record.IntegratedOID == "" || at.IsZero() || at.After(v.now) {
			continue
		}
		if slices.Contains(record.BacklogItems, id) || slices.ContainsFunc(v.bindings[id], func(binding taskwork.EpicBacklogBinding) bool {
			return binding.Epic == epic && flowBindingContains(binding, at)
		}) {
			event := flowEvent{At: record.IntegratedAt, Type: "delivered", Epic: epic, Commit: record.IntegratedOID}
			if record.Status == delivery.StatusReverted {
				event.At, event.Type, event.Commit = flowString(record.RevertedAt), "reverted", flowString(record.RevertOID)
			}
			result.Events = append(result.Events, event)
		}
	}
	if len(v.bindings[id]) != 0 {
		registrations, err := taskwork.SystemDependencies().WorkItems.SnapshotRegistrations(v.work)
		if err != nil {
			return backlogFlowItem{}, err
		}
		result.Events = append(result.Events, flowDeliveryEvents(registrations, v.bindings[id])...)
	}
	slices.SortStableFunc(result.Events, func(a, b flowEvent) int {
		at, bt := parseFlowTime(a.At), parseFlowTime(b.At)
		switch {
		case at.IsZero() && !bt.IsZero():
			return 1
		case bt.IsZero() && !at.IsZero():
			return -1
		default:
			return at.Compare(bt)
		}
	})
	for i := range result.Events {
		if at := parseFlowTime(result.Events[i].At); !at.IsZero() {
			result.Events[i].At = flowTime(at)
		}
	}
	return result, nil
}

func (v backlogFlowView) addFlowWakeEvents(result *backlogFlowItem, item backlog.HistoryItem) error {
	created := parseFlowTime(item.CreatedAt)
	for _, job := range v.jobs {
		if job.Owner != item.Agent {
			continue
		}
		if requested := job.RequestedRunAt; requested != nil && !requested.Before(created) && !requested.After(v.now) {
			result.Events = append(result.Events, flowEvent{At: flowTime(*requested), Type: "wake_requested", Job: job.ID})
		}
		runs, err := v.store.ObserveRuns(job.ID)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.StartedAt.Before(created) || run.StartedAt.Before(job.CreatedAt) || run.StartedAt.After(v.now) || !flowItemOpenAt(item.Phases, run.StartedAt) {
				continue
			}
			event := flowEvent{At: flowTime(run.StartedAt), Type: "wake", Run: run.ID, Job: run.Job, Status: run.Status}
			if (run.Status == loop.Skipped || run.Status == loop.Failed) && run.Error != nil {
				event.reason = &run.Error.Code
			}
			if run.Delivery != nil {
				event.Assignment = run.Delivery.AssignmentID
			}
			result.Events = append(result.Events, event)
		}
	}
	return nil
}

func flowItemOpenAt(phases []backlog.PhaseChange, at time.Time) bool {
	for _, phase := range slices.Backward(phases) {
		if phase.At != "" && !parseFlowTime(phase.At).After(at) {
			return phase.Phase != backlog.PhaseDone
		}
	}
	return false
}

func flowBindingContains(binding taskwork.EpicBacklogBinding, at time.Time) bool {
	if at.IsZero() {
		return binding.Start.IsZero()
	}
	return !at.Before(binding.Start) && (binding.End.IsZero() || at.Before(binding.End))
}

func flowDeliveryEvents(registry taskwork.WorkItemRegistry, bindings []taskwork.EpicBacklogBinding) []flowEvent {
	epics := make(map[taskwork.IntegrationIntentID]taskwork.EpicID, len(registry.IntegrationIntents))
	for _, intent := range registry.IntegrationIntents {
		epics[intent.ID] = intent.EpicID
	}
	var events []flowEvent
	for _, result := range registry.IntegrationResults {
		if result.Outcome != "exact_effect" || result.GitChanged == nil || !*result.GitChanged || result.AfterObservation.OID == "" {
			continue
		}
		epic, at := epics[result.IntentID], parseFlowTime(result.RecordedAtUTC)
		for _, binding := range bindings {
			if binding.Epic == epic && flowBindingContains(binding, at) {
				events = append(events, flowEvent{
					At: result.RecordedAtUTC, Type: "integrated", Epic: epic, Commit: result.AfterObservation.OID,
				})
				break
			}
		}
	}
	return events
}
