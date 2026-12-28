package backlog

import (
	"errors"
	"maps"
	"os"
	"slices"
	"time"
)

// HistoryFrom is the first recorded assessment or status change in the
// original backlog. Archiving or removing that item must not move the cutoff.
const HistoryFrom = "2026-12-20T13:26:34Z"

// A Period is half open. A zero end means still active. A zero start
// identifies a current Epic binding whose start was never recorded.
type Period struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}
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
	WaitsOn   *Wait         `json:"waits_on,omitempty"`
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
	from, _ := time.Parse(time.RFC3339, HistoryFrom)
	groups, invalid, err := archive.readAll()
	if err != nil {
		return HistoryResult{}, err
	}
	result := HistoryResult{From: HistoryFrom, Items: []HistoryItem{}, Invalid: append(active.Invalid, invalid...)}
	items := make(map[string]Summary, len(active.Items))
	for _, item := range active.Items {
		items[item.ID] = item
	}
	for _, group := range groups {
		for _, item := range group.Items {
			items[item.ID] = item.historySummary()
		}
	}
	add := func(item Summary, archived bool, file string) {
		var dependency []Period
		// A dependency on an item in another Project has no periods.
		if item.WaitsOn != nil && item.WaitsOn.Project == "" {
			dependency = items[item.WaitsOn.Item].openPeriods(item.WaitsOn.At)
		}
		changes, err := item.history(from, now, append(slices.Clip(waiting[item.ID]), item.ownerWaits...), append(slices.Clip(inWork[item.ID]), item.inWork...), dependency)
		if err != nil {
			result.Invalid = append(result.Invalid, InvalidFile{File: file, Error: item.ID + ": " + err.Error()})
			return
		}
		result.Items = append(result.Items, HistoryItem{item.ID, item.CreatedAt, append([]string{}, item.Repos...), item.Agent, archived, changes, item.WaitsOn})
	}
	archived := map[string]bool{}
	for _, group := range groups {
		for _, item := range group.Items {
			archived[item.ID] = true
			add(items[item.ID], true, group.Group+fileSuffix)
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
	s := Summary{ID: item.ID, Title: item.Title, CreatedAt: item.CreatedAt, CreatedBy: item.CreatedBy, Repos: item.Repos, Agent: item.Agent, Type: item.Type, Status: StatusDone, WaitsOn: item.WaitsOn, ownerWaits: item.OwnerWaits, inWork: item.InWork}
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
	status                    Status
	notes                     []NoteTime
	assessments               []Assessment
	waiting, working, blocked int
}
type timeline map[time.Time]*historyEvent

func (events timeline) at(t time.Time) *historyEvent {
	t = t.UTC()
	if events[t] == nil {
		events[t] = &historyEvent{}
	}
	return events[t]
}

func (item Summary) history(from, now time.Time, waiting, work, dependency []Period) ([]PhaseChange, error) {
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
	for _, p := range dependency {
		events.at(p.Start).blocked++
		if !p.End.IsZero() {
			events.at(p.End).blocked--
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
	waitCount, workCount, blockedCount := 0, 0, 0
	changes := []PhaseChange{}
	record := func(at string, working bool) {
		p := phase(status, item.Agent, notes, assessments, waitCount > 0, working, blockedCount > 0)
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
		blockedCount += e.blocked
		if !at.Before(from) {
			record(at.Format(time.RFC3339Nano), workCount > 0)
		}
	}
	if unknownStart && !now.Before(from) {
		record("", true)
	}
	return changes, nil
}

// openPeriods gives the lifetime of the current dependency intersected with
// the target's recorded open periods.
func (item Summary) openPeriods(since string) []Period {
	if item.ID == "" || item.Status == StatusDone && len(item.StatusChanges) == 0 {
		return nil
	}
	start, _ := time.Parse(time.RFC3339Nano, since)
	open := len(item.StatusChanges) == 0 || item.StatusChanges[0].Value != StatusOpen
	var periods []Period
	for _, change := range item.StatusChanges {
		at, err := time.Parse(time.RFC3339Nano, change.At)
		if err != nil {
			continue
		}
		if at.Before(start) {
			open = change.Value == StatusOpen
			continue
		}
		if change.Value == StatusOpen && !open {
			start, open = at, true
		}
		if change.Value == StatusDone && open {
			periods = append(periods, Period{Start: start, End: at})
			open = false
		}
	}
	if open {
		periods = append(periods, Period{Start: start})
	}
	return periods
}

func (s Store) KeepOwnerWait(archive Archive, id string, period Period, apply bool) error {
	return s.keepPeriod(archive, id, period, apply, "cleaning its question", func(item *Item) *[]Period { return &item.OwnerWaits }, func(item *ArchivedItem) *[]Period { return &item.OwnerWaits })
}

func (s Store) KeepInWork(archive Archive, id string, period Period, apply bool) error {
	return s.keepPeriod(archive, id, period, apply, "deleting its Epic", func(item *Item) *[]Period { return &item.InWork }, func(item *ArchivedItem) *[]Period { return &item.InWork })
}

func (s Store) keepPeriod(archive Archive, id string, period Period, apply bool, purpose string, active func(*Item) *[]Period, archived func(*ArchivedItem) *[]Period) error {
	if apply {
		if err := s.checkDirectory(); err != nil {
			return err
		}
		if err := os.MkdirAll(s.dir, 0755); err != nil {
			return err
		}
		unlock, err := s.lockItemWrite()
		if err != nil {
			return err
		}
		defer unlock()
	}
	item, readErr := s.Read(id)
	var missing *Error
	if readErr != nil && !(errors.As(readErr, &missing) && missing.Class == ClassItemNotFound) {
		return readErr
	}
	groups, invalid, err := archive.readAll()
	if err != nil {
		return err
	}
	if len(invalid) > 0 {
		return archiveInvalid(invalid[0].File + ": " + invalid[0].Error)
	}
	for _, group := range groups {
		i := slices.IndexFunc(group.Items, func(item ArchivedItem) bool { return item.ID == id })
		if i < 0 {
			continue
		}
		if readErr == nil {
			return archiveConflict("complete the interrupted archive of " + id + " before " + purpose)
		}
		periods := archived(&group.Items[i])
		if !apply || slices.Contains(*periods, period) {
			return nil
		}
		*periods = append(*periods, period)
		raw, err := encodeIndented(group)
		if err != nil {
			return err
		}
		return archive.replace(archive.groupPath(group.Group), raw, 0644)
	}
	if readErr != nil {
		return readErr
	}
	periods := active(&item)
	if !apply || slices.Contains(*periods, period) {
		return nil
	}
	*periods = append(*periods, period)
	return s.write(item)
}
