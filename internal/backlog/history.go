package backlog

import (
	"maps"
	"slices"
	"time"
)

// HistoryFrom is the first recorded assessment or status change in the
// original backlog. Archiving or removing that item must not move the cutoff.
const HistoryFrom = "2026-12-20T13:26:34Z"

// A Period is half open. A zero end means still active. A zero start
// identifies a current Epic binding whose start was never recorded.
type Period struct{ Start, End time.Time }
type Periods map[string][]Period

type PhaseChange struct {
	At    string `json:"at,omitempty"`
	Phase Phase  `json:"phase"`
}
type HistoryItem struct {
	ID        string        `json:"id"`
	CreatedAt string        `json:"created_at"`
	Repos     []string      `json:"repos"`
	Agent     string        `json:"agent"`
	Archived  bool          `json:"archived"`
	Phases    []PhaseChange `json:"phases"`
}
type HistoryResult struct {
	From    string        `json:"from"`
	Items   []HistoryItem `json:"items"`
	Invalid []InvalidFile `json:"invalid"`
}

// History reads the same items and archive groups as list and group. If an
// archive write is awaiting removal of the active copy, count the item once.
func (s Store) History(archive Archive, waiting, inWork Periods, now time.Time) (HistoryResult, error) {
	active, err := s.List()
	if err != nil {
		return HistoryResult{}, err
	}
	groups, invalid, err := archive.readAll()
	if err != nil {
		return HistoryResult{}, err
	}
	from, _ := time.Parse(time.RFC3339, HistoryFrom)
	result := HistoryResult{From: HistoryFrom, Items: []HistoryItem{}, Invalid: append(active.Invalid, invalid...)}
	add := func(item Summary, archived bool, file string) {
		changes, err := item.history(from, now, waiting[item.ID], inWork[item.ID])
		if err != nil {
			result.Invalid = append(result.Invalid, InvalidFile{File: file, Error: item.ID + ": " + err.Error()})
			return
		}
		result.Items = append(result.Items, HistoryItem{item.ID, item.CreatedAt, append([]string{}, item.Repos...), item.Agent, archived, changes})
	}
	archived := map[string]bool{}
	for _, group := range groups {
		for _, item := range group.Items {
			archived[item.ID] = true
			add(item.historySummary(), true, group.Group+fileSuffix)
		}
	}
	for _, item := range active.Items {
		if !archived[item.ID] {
			add(item, false, item.ID+fileSuffix)
		}
	}
	return result, nil
}

func (item ArchivedItem) historySummary() Summary {
	s := Summary{ID: item.ID, CreatedAt: item.CreatedAt, Repos: item.Repos, Agent: item.Agent, Status: StatusDone}
	for _, v := range item.StatusChanges {
		s.StatusChanges = append(s.StatusChanges, StatusChange(v))
	}
	for _, v := range item.Assessments {
		s.Assessments = append(s.Assessments, Assessment(v))
	}
	for _, v := range item.Notes {
		s.NoteTimes = append(s.NoteTimes, NoteTime{At: v.At, Author: v.Author})
	}
	return s
}

type historyEvent struct {
	status           Status
	notes            []NoteTime
	assessments      []Assessment
	waiting, working int
}
type timeline map[time.Time]*historyEvent

func (events timeline) at(t time.Time) *historyEvent {
	t = t.UTC()
	if events[t] == nil {
		events[t] = &historyEvent{}
	}
	return events[t]
}

func (item Summary) history(from, now time.Time, waiting, work []Period) ([]PhaseChange, error) {
	if item.Status == StatusDone && len(item.StatusChanges) == 0 {
		return []PhaseChange{{Phase: PhaseDone}}, nil
	}
	created, err := time.Parse(time.RFC3339Nano, item.CreatedAt)
	if err != nil {
		return nil, itemInvalid("invalid creation timestamp")
	}
	if created.After(from) {
		from = created
	}
	events := timeline{}
	events.at(from)
	for _, v := range item.StatusChanges {
		at, err := time.Parse(time.RFC3339Nano, v.At)
		if err != nil {
			return nil, itemInvalid("invalid status change timestamp")
		}
		events.at(at).status = v.Value
	}
	for _, v := range item.Assessments {
		at, err := time.Parse(time.RFC3339Nano, v.At)
		if err != nil {
			return nil, itemInvalid("invalid assessment timestamp")
		}
		e := events.at(at)
		e.assessments = append(e.assessments, v)
	}
	for _, v := range item.NoteTimes {
		if at, err := time.Parse(time.RFC3339Nano, v.At); err == nil {
			e := events.at(at)
			e.notes = append(e.notes, v)
		}
	}
	for _, p := range waiting {
		events.at(p.Start).waiting++
		if !p.End.IsZero() {
			events.at(p.End).waiting--
		}
	}
	unknownStart := false
	for _, p := range work {
		if p.Start.IsZero() {
			unknownStart = true
			continue
		}
		events.at(p.Start).working++
		if !p.End.IsZero() {
			events.at(p.End).working--
		}
	}

	status := StatusOpen
	if len(item.StatusChanges) > 0 && item.StatusChanges[0].Value == StatusOpen {
		status = StatusDone
	}
	var notes []NoteTime
	var assessments []Assessment
	waitCount, workCount := 0, 0
	changes := []PhaseChange{}
	record := func(at string, working bool) {
		p := phase(status, item.Agent, notes, assessments, waitCount > 0, working)
		if len(changes) == 0 || changes[len(changes)-1].Phase != p {
			changes = append(changes, PhaseChange{at, p})
		}
	}
	for _, at := range slices.SortedFunc(maps.Keys(events), time.Time.Compare) {
		if at.After(now) {
			break
		}
		e := events[at]
		if e.status != "" {
			status = e.status
		}
		notes = append(notes, e.notes...)
		assessments = append(assessments, e.assessments...)
		waitCount += e.waiting
		workCount += e.working
		if !at.Before(from) {
			record(at.Format(time.RFC3339Nano), workCount > 0)
		}
	}
	if unknownStart && !now.Before(from) {
		record("", true)
	}
	return changes, nil
}
