package workspaceview

import (
	"time"

	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// StaleAfter is how long active work may go without a registered change
// before the overview lists it as stale (owner 2026-12-26, PLAN-443 D1).
const StaleAfter = 7 * 24 * time.Hour

// Stale is active work that has rested longer than StaleAfter. It only shows
// what is left; nothing is changed or removed.
type Stale struct {
	Epics []StaleEpic `json:"epics"`
	Plans []StalePlan `json:"plans"`
}

type StaleWorktree struct {
	RepoID  workspace.RepoID `json:"repo_id"`
	Locator string           `json:"locator"`
}

type StaleEpic struct {
	EpicID          taskwork.EpicID     `json:"epic_id"`
	ProjectID       workspace.ProjectID `json:"project_id"`
	Worktrees       []StaleWorktree     `json:"worktrees"`
	LastActivityUTC string              `json:"last_activity_utc"`
	AgeDays         int                 `json:"age_days"`
}

type StalePlan struct {
	ProjectID workspace.ProjectID `json:"project_id"`
	PlanID    string              `json:"plan_id"`
	Title     string              `json:"title"`
	Owner     string              `json:"owner"`
	UpdatedAt string              `json:"updated_at"`
	AgeDays   int                 `json:"age_days"`
}

// staleWork lists the active Epics of epics and the active plans of the
// Projects in scope whose latest registered time is older than StaleAfter.
// An Epic's time is its last registered activity; an Epic without any is left
// out (owner 2026-12-26, PLAN-443 choice 1). Unreadable plans give a reason
// instead of rows.
func staleWork(s *Snapshot, filters EpicFilters, epics []EpicRow) (Stale, []string) {
	out := Stale{Epics: []StaleEpic{}, Plans: []StalePlan{}}
	reasons := []string{}
	now, err := time.Parse(time.RFC3339Nano, s.ObservedAtUTC)
	if err != nil {
		return out, []string{"stale_clock_unavailable"}
	}
	for _, row := range epics {
		if row.Lifecycle != taskwork.LifecycleActive {
			continue
		}
		if row.LastActivityUTC == nil {
			continue
		}
		at := *row.LastActivityUTC
		age, ok := staleAge(now, at)
		if !ok {
			continue
		}
		worktrees := []StaleWorktree{}
		for _, w := range row.Worktrees {
			worktrees = append(worktrees, StaleWorktree{w.RepoID, w.Locator})
		}
		out.Epics = append(out.Epics, StaleEpic{row.EpicID, row.ProjectID, worktrees, at, age})
	}
	for _, project := range s.Projects.Projects {
		if filters.ProjectID != nil && project.ID != *filters.ProjectID {
			continue
		}
		dir, err := project.Data().Plans()
		if err != nil {
			reasons = append(reasons, "plan_source_unavailable")
			continue
		}
		plans, err := plan.Open(dir).List(plan.StatusActive, nil)
		if err != nil || len(plans.Invalid) > 0 {
			reasons = append(reasons, "plan_source_unavailable")
		}
		for _, p := range plans.Items {
			if age, ok := staleAge(now, p.UpdatedAt); ok {
				out.Plans = append(out.Plans, StalePlan{project.ID, p.ID, p.Title, p.Owner, p.UpdatedAt, age})
			}
		}
	}
	return out, reasons
}

// staleAge returns the whole days since at when at is older than StaleAfter.
func staleAge(now time.Time, at string) (int, bool) {
	t, err := time.Parse(time.RFC3339Nano, at)
	if err != nil {
		return 0, false
	}
	age := now.Sub(t)
	return int(age / (24 * time.Hour)), age > StaleAfter
}
