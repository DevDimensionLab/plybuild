package backlog

import (
	"cmp"
	"slices"
	"strconv"
	"time"
)

// PipelineKind is the JSON kind of ply backlog pipeline.
const PipelineKind = "PlyBacklogPipeline@1"

// PipelinePhase is where an item stands in the Project's pipeline. Like
// Phase it is computed at every read and never stored.
type PipelinePhase string

const (
	PipelinePlanning    PipelinePhase = "planning"
	PipelineQueue       PipelinePhase = "queue"
	PipelineDesign      PipelinePhase = "design"
	PipelineDevelopment PipelinePhase = "development"
	PipelineReview      PipelinePhase = "review"
	PipelineTest        PipelinePhase = "test"
	PipelineProd        PipelinePhase = "prod"
)

// PipelinePhaseValues lists the pipeline phases in their order.
const PipelinePhaseValues = "planning, queue, design, development, review, test, prod"

// PipelineFacts are what the pipeline reads besides the items.
type PipelineFacts struct {
	// Work holds the periods in which an active Epic of the Project named
	// an item, as ply backlog history reads them; a period with a zero end
	// is open, so an Epic names the item now.
	Work      Periods
	EpicRepos map[string][]string
	// Delivered holds the items a completed delivery names, with the time
	// the latest of them completed; a zero time is unknown.
	Delivered map[string]time.Time
	// Design holds the names of the agents whose definition is design.
	Design map[string]bool
	// Engagements are the work of the live agents of the Project on items.
	Engagements []PipelineEngagement
	// Test holds the items an active Epic names whose working copy a heavy
	// job runs in with a clean working tree and commits beyond the target ref, with the earliest
	// time one of the jobs started; a zero time is unknown.
	Test map[string]time.Time
	// TestEnded holds the items an active Epic names whose working copy a
	// completed heavy job ran in, clean and with commits beyond the target
	// ref when it started, with the latest time one of the jobs ended.
	TestEnded map[string]time.Time
	// ReviewEnded holds the items a reviewer that reported done worked on,
	// with the latest time one of them reported it.
	ReviewEnded map[string]time.Time
}

// PipelineEngagement is one live agent's work on Item since Start; a zero
// Start is unknown.
type PipelineEngagement struct {
	Item     string
	Reviewer bool
	Start    time.Time
}

type PipelineCounts struct {
	Planning    int `json:"planning"`
	Queue       int `json:"queue"`
	Design      int `json:"design"`
	Development int `json:"development"`
	Review      int `json:"review"`
	Test        int `json:"test"`
	Prod        int `json:"prod"`
}

type PipelineItem struct {
	ID        string        `json:"id"`
	Title     string        `json:"title"`
	Type      *Type         `json:"type"`
	Agent     string        `json:"agent"`
	Repos     []string      `json:"repos"`
	ItemRepos []string      `json:"item_repos"`
	Phase     PipelinePhase `json:"phase"`
	Since     *string       `json:"since"`
	WaitsOn   *string       `json:"waits_on"`
}

// PipelineWait names an item in waiting_on_item and its open dependency.
type PipelineWait struct {
	Item    string `json:"item"`
	Agent   string `json:"agent"`
	WaitsOn string `json:"waits_on"`
}

// Pipeline counts every item in each phase and lists a selection of them.
type Pipeline struct {
	Counts PipelineCounts
	Items  []PipelineItem
	Waits  []PipelineWait
}

type pipelineEntry struct {
	item     PipelineItem
	since    time.Time
	priority int
	created  time.Time
}

// NewPipeline gives every item its pipeline phase. The first rule that holds
// decides:
//
//  1. a done item is prod when facts.Delivered names it, and otherwise
//     outside the pipeline;
//  2. an item outside work is queue;
//  3. an item in work is test when facts.Test names it, review when a
//     reviewer works on it, design when its agent is in facts.Design,
//     and development otherwise.
//
// Since is when the item came to the phase: the delivery for prod, the
// earliest job for test, the earliest start of a reviewer's work for review,
// the start of continuous Epic membership for design and development, or
// the end of a later test or review when it ended after that start,
// and for queue the latest of creation, reopening and the end of the latest
// Epic period. It is nil when that time is unknown.
//
// Items lists the limit first of queue by priority, 10 first and without a
// priority last, the oldest first among equals; every item in design,
// development, review and test, those whose start is unknown first; and the
// limit latest of prod. Counts counts every item in the pipeline. Waits
// includes every item in waiting_on_item, regardless of the limit.
func NewPipeline(items []Summary, facts PipelineFacts, limit int) Pipeline {
	return NewPipelineWithLimits(items, facts, limit, limit)
}

func NewPipelineWithLimits(items []Summary, facts PipelineFacts, queueLimit, prodLimit int) Pipeline {
	phases := map[PipelinePhase][]pipelineEntry{}
	waits := []PipelineWait{}
	reviewStarts := map[string]time.Time{}
	for _, engagement := range facts.Engagements {
		if engagement.Reviewer {
			KeepEarliest(reviewStarts, engagement.Item, engagement.Start)
		}
	}
	for _, item := range items {
		repos := item.Repos
		if len(repos) == 0 {
			repos = facts.EpicRepos[item.ID]
		}
		entry := pipelineEntry{item: PipelineItem{
			ID: item.ID, Title: item.Title, Agent: item.Agent,
			Repos:     append([]string{}, repos...),
			ItemRepos: append([]string{}, item.Repos...),
		}}
		if item.Type != "" {
			entry.item.Type = &item.Type
		}
		epicStart, named := activeEpicStart(facts.Work[item.ID])
		delivered, isDelivered := facts.Delivered[item.ID]
		test, testing := facts.Test[item.ID]
		reviewed, reviewing := reviewStarts[item.ID]
		switch {
		case item.Status == StatusDone && !isDelivered:
			continue
		case item.Status == StatusDone:
			entry.item.Phase, entry.since = PipelineProd, delivered
		case !isInWork(named, item.Phase == PhaseWaitingOnOwner):
			entry.item.Phase = PipelineQueue
			entry.created, _ = time.Parse(time.RFC3339Nano, item.CreatedAt)
			entry.since = queuedSince(entry.created, item.StatusChanges, append(slices.Clip(facts.Work[item.ID]), item.inWork...))
			entry.priority, _ = strconv.Atoi(string(item.Priority))
		case testing:
			entry.item.Phase, entry.since = PipelineTest, test
		case reviewing:
			entry.item.Phase, entry.since = PipelineReview, returnedSince(reviewed, facts.TestEnded[item.ID])
		default:
			entry.item.Phase = PipelineDevelopment
			entry.since = slices.MaxFunc([]time.Time{epicStart, facts.TestEnded[item.ID], facts.ReviewEnded[item.ID]}, time.Time.Compare)
			if item.Agent != "" && facts.Design[item.Agent] {
				entry.item.Phase = PipelineDesign
			}
		}
		if item.Phase == PhaseWaitingOnItem && item.WaitsOn != nil {
			target := item.WaitsOn.String()
			entry.item.WaitsOn = &target
			waits = append(waits, PipelineWait{Item: item.ID, Agent: item.Agent, WaitsOn: target})
		}
		if !entry.since.IsZero() {
			since := entry.since.UTC().Format(time.RFC3339)
			entry.item.Since = &since
		}
		phases[entry.item.Phase] = append(phases[entry.item.Phase], entry)
	}
	result := Pipeline{Counts: PipelineCounts{
		Queue: len(phases[PipelineQueue]), Design: len(phases[PipelineDesign]), Development: len(phases[PipelineDevelopment]),
		Review: len(phases[PipelineReview]), Test: len(phases[PipelineTest]), Prod: len(phases[PipelineProd]),
	}, Items: []PipelineItem{}, Waits: waits}
	slices.SortFunc(phases[PipelineQueue], func(a, b pipelineEntry) int {
		return cmp.Or(cmp.Compare(b.priority, a.priority), compareKnownFirst(a.created, b.created, false), cmp.Compare(a.item.ID, b.item.ID))
	})
	slices.SortFunc(phases[PipelineProd], func(a, b pipelineEntry) int {
		return cmp.Or(compareKnownFirst(a.since, b.since, true), cmp.Compare(a.item.ID, b.item.ID))
	})
	for _, phase := range []PipelinePhase{PipelineQueue, PipelineDesign, PipelineDevelopment, PipelineReview, PipelineTest, PipelineProd} {
		entries := phases[phase]
		switch phase {
		case PipelineQueue:
			entries = entries[:min(len(entries), max(queueLimit, 0))]
		case PipelineProd:
			entries = entries[:min(len(entries), max(prodLimit, 0))]
		default:
			slices.SortFunc(entries, func(a, b pipelineEntry) int {
				return cmp.Or(a.since.Compare(b.since), cmp.Compare(a.item.ID, b.item.ID))
			})
		}
		for _, entry := range entries {
			result.Items = append(result.Items, entry.item)
		}
	}
	return result
}

// returnedSince is the latest of start and the ends of later phases, or zero
// when start is unknown.
func returnedSince(start time.Time, ends ...time.Time) time.Time {
	if start.IsZero() {
		return start
	}
	for _, end := range ends {
		if end.After(start) {
			start = end
		}
	}
	return start
}

// KeepEarliest gives id the earliest of at and the time it has; a zero time
// is unknown and gives way to a known one.
func KeepEarliest(times map[string]time.Time, id string, at time.Time) {
	if previous, ok := times[id]; !ok || previous.IsZero() || (!at.IsZero() && at.Before(previous)) {
		times[id] = at
	}
}

// compareKnownFirst orders times ascending, or descending when latest is
// set, with zero times last either way.
func compareKnownFirst(a, b time.Time, latest bool) int {
	switch {
	case a.IsZero() != b.IsZero() && a.IsZero():
		return 1
	case a.IsZero() != b.IsZero():
		return -1
	case latest:
		return b.Compare(a)
	}
	return a.Compare(b)
}

func activeEpicStart(periods []Period) (start time.Time, named bool) {
	previous := map[time.Time][]time.Time{}
	var starts []time.Time
	for _, period := range periods {
		switch {
		case period.End.IsZero():
			named = true
			if !period.Start.IsZero() {
				starts = append(starts, period.Start.UTC())
			}
		case !period.Start.IsZero() && period.Start.Before(period.End):
			end := period.End.UTC()
			previous[end] = append(previous[end], period.Start.UTC())
		}
	}
	for len(starts) > 0 {
		current := starts[len(starts)-1]
		starts = starts[:len(starts)-1]
		if start.IsZero() || current.Before(start) {
			start = current
		}
		starts = append(starts, previous[current]...)
		delete(previous, current)
	}
	return start, named
}

func queuedSince(created time.Time, changes []StatusChange, work []Period) time.Time {
	since := created
	for _, change := range changes {
		if at, err := time.Parse(time.RFC3339Nano, change.At); err == nil && change.Value == StatusOpen && at.After(since) {
			since = at
		}
	}
	for _, p := range work {
		if p.End.After(since) {
			since = p.End
		}
	}
	return since
}

// PipelineWorkFrom is the earliest creation of an item in items that is not
// done. An Epic period that ends before it changes no pipeline phase or since
// of items. It is zero when there is no such item or the creation of one is
// not recorded.
func PipelineWorkFrom(items []Summary) time.Time {
	var from time.Time
	for _, item := range items {
		if item.Status == StatusDone {
			continue
		}
		created, err := time.Parse(time.RFC3339Nano, item.CreatedAt)
		if err != nil {
			return time.Time{}
		}
		if from.IsZero() || created.Before(from) {
			from = created
		}
	}
	return from
}

// PipelineItems gives active, the active items, their phases and adds, from
// the archive, those done items named in delivered that are no longer active.
// Archive groups are read only when one is needed. An item that is both,
// while an archive write awaits removal of the active copy, is counted once.
func PipelineItems(active ListResult, archive Archive, facts PipelineFacts, readWaitingOnOwner func() map[string]bool) ([]Summary, []InvalidFile, error) {
	inWork := make(map[string]bool, len(facts.Work))
	for id, periods := range facts.Work {
		_, inWork[id] = activeEpicStart(periods)
	}
	active.SetPhases(nil, inWork)
	if slices.ContainsFunc(active.Items, func(item Summary) bool {
		return item.Phase == PhaseInWork || item.Phase == PhaseWaitingOnItem
	}) {
		if waiting := readWaitingOnOwner(); len(waiting) != 0 {
			active.SetPhases(waiting, inWork)
		}
	}
	items, invalid := active.Items, active.Invalid
	known := make(map[string]bool, len(items))
	for _, item := range items {
		known[item.ID] = true
	}
	missing := false
	for id := range facts.Delivered {
		missing = missing || !known[id]
	}
	if !missing {
		return items, invalid, nil
	}
	groups, archiveInvalid, err := archive.readAll()
	if err != nil {
		return nil, nil, err
	}
	invalid = append(invalid, archiveInvalid...)
	for _, group := range groups {
		for _, item := range group.Items {
			if _, ok := facts.Delivered[item.ID]; ok && !known[item.ID] {
				known[item.ID] = true
				items = append(items, item.historySummary())
			}
		}
	}
	return items, invalid, nil
}
