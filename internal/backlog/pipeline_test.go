package backlog

import (
	"reflect"
	"strconv"
	"testing"
	"time"
)

func pipelineTime(hour int) time.Time {
	return time.Date(2026, 12, 20, hour, 0, 0, 0, time.UTC)
}

func pipelineStamp(hour int) *string {
	s := pipelineTime(hour).Format(time.RFC3339)
	return &s
}

func TestPipelinePhaseTakesTheFirstRuleThatHolds(t *testing.T) {
	open := func(id, agent string) Summary {
		return Summary{ID: id, Title: "t " + id, Status: StatusOpen, Agent: agent, CreatedAt: pipelineTime(1).Format(time.RFC3339)}
	}
	done := func(id string) Summary {
		s := open(id, "plan")
		s.Status = StatusDone
		return s
	}
	working := Periods{"named": {{Start: pipelineTime(2)}}}
	at := func(id string) map[string]time.Time { return map[string]time.Time{id: pipelineTime(4)} }
	work := func(id string) []PipelineEngagement { return []PipelineEngagement{{Item: id, Start: pipelineTime(4)}} }
	review := func(id string) []PipelineEngagement {
		return []PipelineEngagement{{Item: id, Reviewer: true, Start: pipelineTime(4)}}
	}
	for _, test := range []struct {
		name  string
		item  Summary
		facts PipelineFacts
		want  PipelinePhase // empty: outside the pipeline
	}{
		{"closed and delivered is prod", done("x"), PipelineFacts{Delivered: map[string]time.Time{"x": pipelineTime(3)}}, PipelineProd},
		{"closed without a delivery is outside", done("x"), PipelineFacts{}, ""},
		{"closed and named by an active Epic without a delivery is outside", done("named"), PipelineFacts{Work: working}, ""},
		{"named with a live agent is development", open("named", "plan"), PipelineFacts{Work: working, Engagements: work("named")}, PipelineDevelopment},
		{"named without a live agent is development", open("named", "plan"), PipelineFacts{Work: working}, PipelineDevelopment},
		{"named with work only on another item is development", open("named", "plan"), PipelineFacts{Work: working, Engagements: work("other")}, PipelineDevelopment},
		{"work without an active Epic is the queue", open("x", "plan"), PipelineFacts{Engagements: work("x")}, PipelineQueue},
		{"named and owned by a design agent is design", open("named", "designer"), PipelineFacts{Work: working, Engagements: work("named"), Design: map[string]bool{"designer": true}}, PipelineDesign},
		{"named and owned by a design agent without a live agent is design", open("named", "designer"), PipelineFacts{Work: working, Design: map[string]bool{"designer": true}}, PipelineDesign},
		{"design agent without an Epic is in the queue", open("x", "designer"), PipelineFacts{Design: map[string]bool{"designer": true}}, PipelineQueue},
		{"named without an agent is development", open("named", ""), PipelineFacts{Work: working, Engagements: work("named"), Design: map[string]bool{"": true}}, PipelineDevelopment},
		{"only ended Epic periods is the queue", open("x", "plan"), PipelineFacts{Work: Periods{"x": {{Start: pipelineTime(2), End: pipelineTime(3)}}}}, PipelineQueue},
		{"open with a delivery follows the open rules", open("x", "plan"), PipelineFacts{Delivered: map[string]time.Time{"x": pipelineTime(3)}}, PipelineQueue},
		{"nothing is the queue", open("x", ""), PipelineFacts{}, PipelineQueue},
		{"named with a job is test", open("named", "plan"), PipelineFacts{Work: working, Test: at("named"), Engagements: review("named")}, PipelineTest},
		{"named by a design agent with a job is test", open("named", "designer"), PipelineFacts{Work: working, Test: at("named"), Design: map[string]bool{"designer": true}}, PipelineTest},
		{"named with a reviewer is review", open("named", "plan"), PipelineFacts{Work: working, Engagements: review("named")}, PipelineReview},
		{"named by a design agent with a reviewer is review", open("named", "designer"), PipelineFacts{Work: working, Engagements: review("named"), Design: map[string]bool{"designer": true}}, PipelineReview},
		{"named without the reviewer falls back to development", open("named", "plan"), PipelineFacts{Work: working, Engagements: append(work("named"), review("other")...)}, PipelineDevelopment},
		{"named without the job falls back to review", open("named", "plan"), PipelineFacts{Work: working, Test: at("other"), Engagements: review("named")}, PipelineReview},
		{"named without readable agents or queue is development", open("named", "plan"), PipelineFacts{Work: working}, PipelineDevelopment},
		{"a job without an active Epic is the queue", open("x", "plan"), PipelineFacts{Test: at("x")}, PipelineQueue},
		{"a reviewer without an active Epic is the queue", open("x", "plan"), PipelineFacts{Engagements: review("x")}, PipelineQueue},
		{"closed and delivered with a job is prod", done("named"), PipelineFacts{Work: working, Test: at("named"), Delivered: map[string]time.Time{"named": pipelineTime(3)}}, PipelineProd},
		{"closed with a reviewer is outside", done("named"), PipelineFacts{Work: working, Engagements: review("named")}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := NewPipeline([]Summary{test.item}, test.facts, 10)
			if test.want == "" {
				if len(got.Items) != 0 || got.Counts != (PipelineCounts{}) {
					t.Fatalf("pipeline = %+v, want the item outside", got)
				}
				return
			}
			if len(got.Items) != 1 || got.Items[0].Phase != test.want {
				t.Fatalf("items = %+v, want phase %s", got.Items, test.want)
			}
		})
	}
}

func TestPipelineSinceComesFromWhatDecidedThePhase(t *testing.T) {
	created := pipelineTime(1).Format(time.RFC3339)
	activeEpic := Periods{"x": {{Start: pipelineTime(2)}}}
	item := func(id string, status Status, changes ...StatusChange) Summary {
		return Summary{ID: id, Status: status, CreatedAt: created, StatusChanges: changes}
	}
	for _, test := range []struct {
		name  string
		item  Summary
		facts PipelineFacts
		want  *string
	}{
		{"prod is when the delivery completed", item("x", StatusDone), PipelineFacts{Delivered: map[string]time.Time{"x": pipelineTime(5)}}, pipelineStamp(5)},
		{"prod without a readable time is null", item("x", StatusDone), PipelineFacts{Delivered: map[string]time.Time{"x": {}}}, nil},
		{"development keeps its Epic start when engagements begin", item("x", StatusOpen), PipelineFacts{Work: activeEpic, Engagements: []PipelineEngagement{{Item: "x", Start: pipelineTime(4)}, {Item: "x", Start: pipelineTime(3)}}}, pipelineStamp(2)},
		{"development keeps its Epic start with an undated engagement", item("x", StatusOpen), PipelineFacts{Work: activeEpic, Engagements: []PipelineEngagement{{Item: "x"}}}, pipelineStamp(2)},
		{"development keeps its start through consecutive Epic periods", item("x", StatusOpen), PipelineFacts{Work: Periods{"x": {{Start: pipelineTime(4)}, {Start: pipelineTime(2), End: pipelineTime(3)}, {Start: pipelineTime(3), End: pipelineTime(4)}}}}, pipelineStamp(2)},
		{"development starts again after a gap between Epic periods", item("x", StatusOpen), PipelineFacts{Work: Periods{"x": {{Start: pipelineTime(2), End: pipelineTime(3)}, {Start: pipelineTime(4)}}}}, pipelineStamp(4)},
		{"test is the earliest started job", item("x", StatusOpen), PipelineFacts{Work: Periods{"x": {{Start: pipelineTime(2)}}}, Test: map[string]time.Time{"x": pipelineTime(6)}, Engagements: []PipelineEngagement{{Item: "x", Reviewer: true, Start: pipelineTime(5)}}}, pipelineStamp(6)},
		{"test without a readable time is null", item("x", StatusOpen), PipelineFacts{Work: Periods{"x": {{Start: pipelineTime(2)}}}, Test: map[string]time.Time{"x": {}}}, nil},
		{"review is the earliest start of a reviewer", item("x", StatusOpen), PipelineFacts{Work: activeEpic, Engagements: []PipelineEngagement{{Item: "x", Start: pipelineTime(3)}, {Item: "x", Reviewer: true, Start: pipelineTime(6)}, {Item: "x", Reviewer: true, Start: pipelineTime(5)}}}, pipelineStamp(5)},
		{"review without a readable time is null", item("x", StatusOpen), PipelineFacts{Work: activeEpic, Engagements: []PipelineEngagement{{Item: "x", Reviewer: true}}}, nil},
		{"development after a test is when the latest job ended", item("x", StatusOpen), PipelineFacts{Work: activeEpic, TestEnded: map[string]time.Time{"x": pipelineTime(5), "y": pipelineTime(7)}}, pipelineStamp(5)},
		{"development after a review is when the reviewer was done", item("x", StatusOpen), PipelineFacts{Work: activeEpic, Engagements: []PipelineEngagement{{Item: "x", Start: pipelineTime(2)}}, TestEnded: map[string]time.Time{"x": pipelineTime(4)}, ReviewEnded: map[string]time.Time{"x": pipelineTime(6)}}, pipelineStamp(6)},
		{"design after a review is when the reviewer was done", Summary{ID: "x", Status: StatusOpen, CreatedAt: created, Agent: "designer"}, PipelineFacts{Work: activeEpic, Design: map[string]bool{"designer": true}, ReviewEnded: map[string]time.Time{"x": pipelineTime(6)}}, pipelineStamp(6)},
		{"development is its start when it left a later phase before", item("x", StatusOpen), PipelineFacts{Work: Periods{"x": {{Start: pipelineTime(4)}}}, TestEnded: map[string]time.Time{"x": pipelineTime(3)}, ReviewEnded: map[string]time.Time{"x": pipelineTime(2)}}, pipelineStamp(4)},
		{"development without a recorded Epic start uses the end of a test", item("x", StatusOpen), PipelineFacts{Work: Periods{"x": {{}}}, TestEnded: map[string]time.Time{"x": pipelineTime(5)}}, pipelineStamp(5)},
		{"review after a test is when the latest job ended", item("x", StatusOpen), PipelineFacts{Work: activeEpic, Engagements: []PipelineEngagement{{Item: "x", Reviewer: true, Start: pipelineTime(3)}}, TestEnded: map[string]time.Time{"x": pipelineTime(5)}, ReviewEnded: map[string]time.Time{"x": pipelineTime(6)}}, pipelineStamp(5)},
		{"queue is the creation", item("x", StatusOpen), PipelineFacts{}, pipelineStamp(1)},
		{"queue is the latest reopening", item("x", StatusOpen, StatusChange{pipelineTime(2).Format(time.RFC3339), StatusOpen}, StatusChange{pipelineTime(3).Format(time.RFC3339), StatusDone}, StatusChange{pipelineTime(4).Format(time.RFC3339), StatusOpen}), PipelineFacts{}, pipelineStamp(4)},
		{"queue is the end of the latest Epic period", item("x", StatusOpen), PipelineFacts{Work: Periods{"x": {{Start: pipelineTime(2), End: pipelineTime(6)}, {Start: pipelineTime(3), End: pipelineTime(4)}}}}, pipelineStamp(6)},
		{"queue without a readable time is null", Summary{ID: "x", Status: StatusOpen, CreatedAt: "yesterday"}, PipelineFacts{}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := NewPipeline([]Summary{test.item}, test.facts, 10)
			if len(got.Items) != 1 || !reflect.DeepEqual(got.Items[0].Since, test.want) {
				t.Fatalf("items = %+v, want since %v", got.Items, test.want)
			}
		})
	}
}

func TestPipelineSelectsTheNextInTheQueueAllInWorkAndTheLatestInProdAndCountsAll(t *testing.T) {
	var items []Summary
	add := func(id string, status Status, priority Priority, created int) {
		items = append(items, Summary{ID: id, Title: "t", Status: status, Priority: priority, CreatedAt: pipelineTime(created).Format(time.RFC3339)})
	}
	add("q-none-old", StatusOpen, "", 1)
	add("q-none-new", StatusOpen, "", 2)
	add("q-3", StatusOpen, "3", 1)
	add("q-10", StatusOpen, "10", 5)
	add("q-9-new", StatusOpen, "9", 4)
	add("q-9-old", StatusOpen, "9", 3)
	add("q-legacy", StatusOpen, "p1", 1)
	add("w-1", StatusOpen, "", 1)
	add("w-2", StatusOpen, "", 1)
	add("w-3", StatusOpen, "", 1)
	delivered := map[string]time.Time{}
	for i := range 4 {
		id := "p-" + strconv.Itoa(i)
		add(id, StatusDone, "", 1)
		delivered[id] = pipelineTime(10 + i)
	}
	add("closed", StatusDone, "", 1)
	facts := PipelineFacts{
		Work:        Periods{"w-1": {{Start: pipelineTime(3)}}, "w-2": {{Start: pipelineTime(2)}}, "w-3": {{Start: pipelineTime(1)}}},
		Engagements: []PipelineEngagement{{Item: "w-1", Start: pipelineTime(3)}, {Item: "w-2", Start: pipelineTime(2)}, {Item: "w-3"}},
		Delivered:   delivered,
	}
	got := NewPipeline(items, facts, 3)
	if want := (PipelineCounts{Queue: 7, Development: 3, Prod: 4}); got.Counts != want {
		t.Fatalf("counts = %+v, want %+v", got.Counts, want)
	}
	var ids []string
	for _, item := range got.Items {
		ids = append(ids, string(item.Phase)+":"+item.ID)
	}
	want := []string{
		"queue:q-10", "queue:q-9-old", "queue:q-9-new",
		"development:w-3", "development:w-2", "development:w-1",
		"prod:p-3", "prod:p-2", "prod:p-1",
	}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("items = %v, want %v", ids, want)
	}

	got = NewPipeline(items, facts, 20)
	ids = nil
	for _, item := range got.Items {
		if item.Phase == PipelineQueue {
			ids = append(ids, item.ID)
		}
	}
	// Without a priority, also p1 to p3, comes last, oldest first.
	if want := []string{"q-10", "q-9-old", "q-9-new", "q-3", "q-legacy", "q-none-old", "q-none-new"}; !reflect.DeepEqual(ids, want) {
		t.Fatalf("queue = %v, want %v", ids, want)
	}
}

func TestPipelineItemAlwaysHasAgentAndRepos(t *testing.T) {
	got := NewPipeline([]Summary{{ID: "x", Title: "t", Status: StatusOpen}}, PipelineFacts{}, 10)
	if got.Items[0].Agent != "" || got.Items[0].Repos == nil {
		t.Fatalf("item = %+v, want empty agent and a list of repos", got.Items[0])
	}
}

func TestPipelineWorkFromIsTheEarliestCreationOfAnItemNotDoneAndEarlierPeriodsChangeNothing(t *testing.T) {
	t.Parallel()
	items := []Summary{
		{ID: "queued", Status: StatusOpen, CreatedAt: "2026-10-03T08:00:00Z"},
		{ID: "working", Status: StatusOpen, CreatedAt: "2026-10-02T08:00:00Z"},
		{ID: "delivered", Status: StatusDone, CreatedAt: "2026-10-01T08:00:00Z"},
	}
	from := PipelineWorkFrom(items)
	if want := time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC); !from.Equal(want) {
		t.Fatalf("from = %s, want %s", from, want)
	}
	facts := PipelineFacts{
		Work:        Periods{"working": {{Start: time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)}}},
		Engagements: []PipelineEngagement{{Item: "working", Start: time.Date(2026, 10, 3, 9, 0, 0, 0, time.UTC)}},
		Delivered:   map[string]time.Time{"delivered": time.Date(2026, 10, 4, 8, 0, 0, 0, time.UTC)},
	}
	want := NewPipeline(items, facts, 10)
	earlier := Period{Start: from.Add(-time.Hour), End: from.Add(-time.Nanosecond)}
	facts.Work = Periods{"working": {earlier, facts.Work["working"][0]}, "queued": {earlier}, "delivered": {earlier}}
	if got := NewPipeline(items, facts, 10); !reflect.DeepEqual(got, want) {
		t.Fatalf("periods before from changed the pipeline:\n got %+v\nwant %+v", got, want)
	}

	items = append(items, Summary{ID: "unknown", Status: StatusOpen, CreatedAt: "not recorded"})
	if from := PipelineWorkFrom(items); !from.IsZero() {
		t.Fatalf("from = %s with an unknown creation, want zero", from)
	}
}
