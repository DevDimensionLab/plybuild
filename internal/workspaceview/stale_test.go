package workspaceview

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func addStalePlan(t *testing.T, project workspace.ProjectRecord, title, status string) plan.View {
	t.Helper()
	dir, err := project.Data().Plans()
	if err != nil {
		t.Fatal(err)
	}
	step := "active"
	if status == plan.StatusDone {
		step = plan.StatusDone
	}
	snapshot, err := json.Marshal(map[string]any{"title": title, "goal": "Goal", "scope": "Project", "owner": "planner", "selection": "selected",
		"status": status, "summary": "Summary", "next_action": "Work",
		"steps": []map[string]any{{"id": "work", "title": "Work", "outcome": "Done", "owner": "planner", "status": step, "next_action": "Work"}}})
	if err != nil {
		t.Fatal(err)
	}
	v, err := plan.Open(dir).Add(snapshot, "fixture", "Start plan")
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// touchEpic gives an active Epic registered activity at at: it is parked and
// made active again, two lifecycle events the overview reads.
func touchEpic(t *testing.T, d taskwork.Dependencies, id taskwork.EpicID, at time.Time) {
	t.Helper()
	d.WorkClock = activityClock{at}
	for _, state := range []taskwork.LifecycleState{taskwork.LifecycleParked, taskwork.LifecycleActive} {
		if _, err := taskwork.SetWorkItemLifecycle(withViewLocks(d), taskwork.WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: string(id), State: state, ActorClaim: "fixture owner"}); err != nil {
			t.Fatal(err)
		}
	}
}

func staleEpicIDs(s Stale) []taskwork.EpicID {
	out := []taskwork.EpicID{}
	for _, e := range s.Epics {
		if e.EpicID != "epic" { // the shared fixture's own Epic is not part of this test
			out = append(out, e.EpicID)
		}
	}
	return out
}

func TestOverviewListsActiveEpicsAndPlansWithoutActivityForSevenDays(t *testing.T) {
	d, items, projects := viewDiskFixture(t)
	root, err := d.Files.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// Plans take their time from the wall clock, after base; the overview
	// clock is set eight days after the plan's own time, so every margin to
	// the limit is close to a whole day.
	base := time.Now().UTC().Truncate(time.Second)
	week := 8 * 24 * time.Hour
	for _, id := range []taskwork.EpicID{"old", "young", "archived", "untimed"} {
		defineViewEpic(t, root, items, projects, "project", "repo", id, string(id))
	}
	touchEpic(t, d, "old", base)
	touchEpic(t, d, "young", base.Add(week-24*time.Hour))
	d.WorkClock = activityClock{base}
	if _, err := taskwork.SetWorkItemLifecycle(withViewLocks(d), taskwork.WorkItemLifecycleInput{SubjectKind: "epic", SubjectID: "archived", State: taskwork.LifecycleArchived, ActorClaim: "fixture owner"}); err != nil {
		t.Fatal(err)
	}
	project := projects.projects.Projects[0]
	active := addStalePlan(t, project, "Old plan", "active")
	addStalePlan(t, project, "Done plan", plan.StatusDone)

	planTime, err := time.Parse(time.RFC3339Nano, active.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	d.WorkClock = activityClock{planTime.Add(week)}
	out, err := ReadOverview(d, EpicFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if got := staleEpicIDs(out.Stale); !reflect.DeepEqual(got, []taskwork.EpicID{"old"}) {
		t.Fatalf("stale Epics = %v, want [old]: %+v", got, out.Stale)
	}
	for _, e := range out.Stale.Epics {
		if e.EpicID == "old" {
			want := StaleEpic{EpicID: "old", ProjectID: "project", Worktrees: []StaleWorktree{{RepoID: "repo", Locator: filepath.Join(root, "project", "old")}}, LastActivityUTC: base.Format(time.RFC3339Nano), AgeDays: 8}
			if !reflect.DeepEqual(e, want) {
				t.Fatalf("stale Epic = %+v, want %+v", e, want)
			}
		}
	}
	wantPlans := []StalePlan{{ProjectID: "project", PlanID: active.ID, Title: "Old plan", Owner: "planner", UpdatedAt: active.UpdatedAt, AgeDays: 8}}
	if !reflect.DeepEqual(out.Stale.Plans, wantPlans) {
		t.Fatalf("stale plans = %+v, want %+v", out.Stale.Plans, wantPlans)
	}

	d.WorkClock = activityClock{base.Add(24 * time.Hour)}
	fresh, err := ReadOverview(d, EpicFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if got := staleEpicIDs(fresh.Stale); len(got) != 0 || len(fresh.Stale.Plans) != 0 || fresh.Stale.Plans == nil {
		t.Fatalf("recent work listed as stale: %+v", fresh.Stale)
	}
}

func TestOverviewFreshnessIsUnknownWhenPlansCannotBeRead(t *testing.T) {
	d, _, projects := viewDiskFixture(t)
	dir, err := projects.projects.Projects[0].Data().Plans()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := ReadOverview(d, EpicFilters{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Freshness != "unknown" || !slices.Contains(out.Reasons, "plan_source_unavailable") {
		t.Fatalf("freshness = %q, reasons = %v", out.Freshness, out.Reasons)
	}
}

func TestOverviewStaleJSONHasEpicAndPlanLists(t *testing.T) {
	d, _, _ := viewDiskFixture(t)
	out, err := ReadOverview(d, EpicFilters{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var shape struct {
		Stale map[string]json.RawMessage `json:"stale"`
	}
	if err := json.Unmarshal(b, &shape); err != nil {
		t.Fatal(err)
	}
	if len(shape.Stale) != 2 || string(shape.Stale["plans"]) != "[]" || shape.Stale["epics"] == nil {
		t.Fatalf("stale JSON = %s", b)
	}
	row, err := json.Marshal(StaleEpic{EpicID: "e", ProjectID: "p", Worktrees: []StaleWorktree{{RepoID: "r", Locator: "/w"}}, LastActivityUTC: "2026-12-01T00:00:00Z", AgeDays: 9})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"epic_id":"e","project_id":"p","worktrees":[{"repo_id":"r","locator":"/w"}],"last_activity_utc":"2026-12-01T00:00:00Z","age_days":9}`; string(row) != want {
		t.Fatalf("Epic row = %s, want %s", row, want)
	}
	plan, err := json.Marshal(StalePlan{ProjectID: "p", PlanID: "PLAN-1", Title: "T", Owner: "o", UpdatedAt: "2026-12-01T00:00:00Z", AgeDays: 9})
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"project_id":"p","plan_id":"PLAN-1","title":"T","owner":"o","updated_at":"2026-12-01T00:00:00Z","age_days":9}`; string(plan) != want {
		t.Fatalf("plan row = %s, want %s", plan, want)
	}
}
