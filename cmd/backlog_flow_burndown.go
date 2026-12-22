package cmd

import (
	"cmp"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

type flowOldest struct {
	Item      string `json:"item"`
	Title     string `json:"title"`
	CreatedAt string `json:"created_at"`
}

type flowDay struct {
	Day        string      `json:"day"`
	Start      string      `json:"start"`
	OpenAtEnd  int         `json:"open_at_end"`
	In         int         `json:"in"`
	Out        int         `json:"out"`
	OldestOpen *flowOldest `json:"oldest_open"`
}

type flowOpenChange struct {
	at   time.Time
	item flowOldest
	open bool
}

func backlogBurndown(items []backlog.HistoryItem, filter string, now time.Time) []flowDay {
	cutoff := parseFlowTime(backlog.HistoryFrom)
	y, m, d := cutoff.Date()
	first := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	var changes []flowOpenChange
	intake, departures := map[string]int{}, map[string]int{}
	for _, item := range items {
		if filter != "" && item.Agent != filter {
			continue
		}
		created := parseFlowTime(item.CreatedAt)
		if created.IsZero() || created.After(now) {
			continue
		}
		row := flowOldest{Item: item.ID, Title: item.Summary.Title, CreatedAt: flowTime(created)}
		intake[created.In(now.Location()).Format(time.DateOnly)]++
		for _, status := range item.Summary.StatusChanges {
			at := parseFlowTime(status.At)
			if at.IsZero() || at.After(now) {
				continue
			}
			day := at.In(now.Location()).Format(time.DateOnly)
			if status.Value == backlog.StatusDone {
				departures[day]++
			} else if at.After(created) {
				intake[day]++
			}
		}
		open := false
		for _, phase := range item.Phases {
			at := parseFlowTime(phase.At)
			if at.IsZero() {
				continue
			}
			isOpen := phase.Phase != backlog.PhaseDone
			if isOpen != open {
				changes = append(changes, flowOpenChange{at, row, isOpen})
				open = isOpen
			}
		}
	}
	slices.SortStableFunc(changes, func(a, b flowOpenChange) int { return a.at.Compare(b.at) })
	open := map[string]flowOldest{}
	days := []flowDay{}
	next := 0
	for day := first; !day.After(now); day = day.AddDate(0, 0, 1) {
		row := flowDay{Day: day.Format(time.DateOnly), Start: day.Format(time.RFC3339)}
		row.In, row.Out = intake[row.Day], departures[row.Day]
		end := day.AddDate(0, 0, 1)
		for ; next < len(changes) && changes[next].at.Before(end) && !changes[next].at.After(now); next++ {
			change := changes[next]
			if change.open {
				open[change.item.Item] = change.item
			} else {
				delete(open, change.item.Item)
			}
		}
		row.OpenAtEnd = len(open)
		for _, item := range open {
			if row.OldestOpen == nil || cmp.Or(parseFlowTime(item.CreatedAt).Compare(parseFlowTime(row.OldestOpen.CreatedAt)), cmp.Compare(item.Item, row.OldestOpen.Item)) < 0 {
				row.OldestOpen = &item
			}
		}
		days = append(days, row)
	}
	return days
}
