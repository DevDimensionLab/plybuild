package workmeasure

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

func reportItem(t *testing.T, phases []backlog.PhaseChange, m ItemMeasurement, now int) ReportItem {
	t.Helper()
	history := backlog.HistoryResult{From: backlog.HistoryFrom, Items: []backlog.HistoryItem{{ID: itemX, Agent: "plan", Archived: true, Phases: phases}}, Invalid: []backlog.InvalidFile{}}
	report := NewReport("example", history, map[string]ItemMeasurement{itemX: m, itemY: {Runs: observed(0, 3, backlog.PipelineTest, nil)}}, TokenReading{}, at(now))
	if report.Kind != "PlyBacklogMeasurements@1" || report.SchemaVersion != 1 || report.Project != "example" || report.ObservedAt != at(now).UTC().Format("2006-01-02T15:04:05Z") ||
		report.From != backlog.HistoryFrom || report.SampleSeconds != 30 || report.MaxGapSeconds != 90 || report.Invalid == nil || len(report.Items) != 1 {
		t.Fatalf("report: %+v", report)
	}
	item := report.Items[0]
	if item.ID != itemX || item.Agent != "plan" || !item.Archived {
		t.Fatalf("item: %+v", item)
	}
	if item.Work != nil && item.Work.InWorkSeconds != item.PhaseSeconds[backlog.PhaseInWork] {
		t.Fatalf("in_work is %d s as a phase and %d s divided", item.PhaseSeconds[backlog.PhaseInWork], item.Work.InWorkSeconds)
	}
	return item
}

func tokensJSON(item ReportItem) string {
	if item.Tokens == nil {
		return "null"
	}
	raw, _ := json.Marshal(struct {
		Status string `json:"status"`
		Total  *int64 `json:"total"`
	}{Status: item.Tokens.Status, Total: item.Tokens.Total})
	return string(raw)
}

func TestAnItemWorkedOnHasUnknownTokensUntilTokensAreMeasured(t *testing.T) {
	for name, runs := range map[string][]PhaseRun{"fully observed": observed(0, 21, backlog.PipelineDevelopment, nil), "with a hole": observed(300, 11, backlog.PipelineDevelopment, nil)} {
		item := reportItem(t, changes(0, backlog.PhaseInWork, 600, backlog.PhaseDone), ItemMeasurement{Runs: runs}, 9000)
		if tokensJSON(item) != `{"status":"unknown","total":null}` {
			t.Errorf("%s: tokens %s", name, tokensJSON(item))
		}
	}
	item := reportItem(t, changes(0, backlog.PhaseInWork, 600, backlog.PhaseDone), ItemMeasurement{Runs: observed(0, 21, backlog.PipelineDevelopment, nil)}, 9000)
	if *item.Work != (Work{InWorkSeconds: 600, DevelopmentSeconds: 600}) ||
		!reflect.DeepEqual(item.PhaseSeconds, map[backlog.Phase]int64{backlog.PhaseInWork: 600, backlog.PhaseDone: 8400}) {
		t.Fatalf("work: %+v, phases: %v", item.Work, item.PhaseSeconds)
	}
}

func TestAnItemWorkedOnBeforeTheMeasurementsHasUndividedTimeAndUnknownTokens(t *testing.T) {
	item := reportItem(t, changes(-7200, backlog.PhaseNew, -3600, backlog.PhaseInWork, -600, backlog.PhaseDone), ItemMeasurement{}, 9000)
	if item.Work == nil || *item.Work != (Work{InWorkSeconds: 3000, UndividedSeconds: 3000}) || tokensJSON(item) != `{"status":"unknown","total":null}` {
		t.Fatalf("work: %+v, tokens %s", item.Work, tokensJSON(item))
	}
}

func TestFirstInWorkIsTheFirstChangeToInWorkAfterAnotherPhase(t *testing.T) {
	for _, c := range []struct {
		name   string
		phases []backlog.PhaseChange
		want   *string
	}{
		{"two periods", changes(-600, backlog.PhaseNew, 0, backlog.PhaseInWork, 600, backlog.PhaseWaitingOnOwner, 900, backlog.PhaseInWork, 1500, backlog.PhaseDone), new("2026-12-29T23:00:00Z")},
		{"a period of zero seconds", changes(-600, backlog.PhaseNew, 60, backlog.PhaseInWork, 60, backlog.PhaseDone), new("2026-12-29T23:01:00Z")},
		{"never in work", changes(-600, backlog.PhaseNew, 600, backlog.PhaseDone), nil},
		{"in work since an unknown time", changes(-600, backlog.PhaseNew, nil, backlog.PhaseInWork), nil},
		{"in work when its history starts, and again later", changes(-600, backlog.PhaseInWork, 0, backlog.PhaseNew, 600, backlog.PhaseInWork), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			item := reportItem(t, c.phases, ItemMeasurement{Runs: observed(0, 3, backlog.PipelineDevelopment, nil)}, 9000)
			if !reflect.DeepEqual(item.FirstInWorkAt, c.want) {
				t.Fatalf("got %v, want %v", item.FirstInWorkAt, c.want)
			}
		})
	}
	zero := reportItem(t, changes(-600, backlog.PhaseNew, 60, backlog.PhaseInWork, 60, backlog.PhaseDone), ItemMeasurement{}, 9000)
	if zero.Work == nil || *zero.Work != (Work{}) || tokensJSON(zero) != `{"status":"unknown","total":null}` {
		t.Fatalf("a period of zero seconds: work %+v, tokens %s", zero.Work, tokensJSON(zero))
	}
}

func TestAnItemNeverInWorkHasNeitherWorkNorTokens(t *testing.T) {
	item := reportItem(t, changes(0, backlog.PhaseNew, 600, backlog.PhaseDone), ItemMeasurement{Runs: observed(0, 3, backlog.PipelineDevelopment, nil)}, 9000)
	raw, _ := json.Marshal(item)
	if !strings.Contains(string(raw), `"first_in_work_at":null,"phase_seconds":{"done":8400,"new":600},"work":null,"tokens":null`) {
		t.Fatalf("JSON: %s", raw)
	}
}

func TestPhaseSecondsKeepEveryPhaseOfTheHistoryAndCountWaitingOnce(t *testing.T) {
	phases := changes(-3600, backlog.PhaseNew, -600, backlog.Phase("ready"), 0, backlog.PhaseInWork, 600, backlog.PhaseWaitingOnOwner, 900, backlog.PhaseInWork, 1500, backlog.PhaseDone)
	item := reportItem(t, phases, ItemMeasurement{Runs: observed(0, 51, backlog.PipelineDevelopment, nil)}, 2000)
	want := map[backlog.Phase]int64{backlog.PhaseNew: 3000, "ready": 600, backlog.PhaseInWork: 1200, backlog.PhaseWaitingOnOwner: 300, backlog.PhaseDone: 500}
	if !reflect.DeepEqual(item.PhaseSeconds, want) || *item.Work != (Work{InWorkSeconds: 1200, DevelopmentSeconds: 1200}) {
		t.Fatalf("phases %v, work %+v", item.PhaseSeconds, item.Work)
	}
	var sum int64
	for phase, seconds := range item.PhaseSeconds {
		if phase != backlog.PhaseInWork {
			sum += seconds
		}
	}
	w := item.Work
	if sum+w.DesignSeconds+w.DevelopmentSeconds+w.ReviewSeconds+w.TestSeconds+w.UndividedSeconds != 5600 {
		t.Fatalf("the phases and the divided work do not sum to the 5600 s of the item: %v, %+v", item.PhaseSeconds, w)
	}
	legacy := reportItem(t, changes(0, backlog.PhaseNew, nil, backlog.PhaseInWork), ItemMeasurement{Runs: observed(0, 51, backlog.PipelineDevelopment, nil)}, 2000)
	if legacy.PhaseSeconds != nil || legacy.Work != nil || tokensJSON(legacy) != `{"status":"unknown","total":null}` {
		t.Fatalf("in work since an unknown time: %+v, tokens %s", legacy, tokensJSON(legacy))
	}
}
