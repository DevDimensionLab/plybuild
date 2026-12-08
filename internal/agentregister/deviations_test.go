package agentregister

import (
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentstatus"
)

func registered(actor, name, cwd string) Record {
	provider, _, _ := strings.Cut(actor, ":")
	return Record{Actor: actor, Name: name, Role: "developer", Project: "ply", Cwd: cwd, Provider: provider,
		RegisteredAt: "2026-12-06T18:00:00Z", StartedBy: StartedByAgent}
}

func live(provider, session, pane, tab, cwd string) LiveAgent {
	return LiveAgent{Provider: provider, Session: session, State: "working", Pane: pane, Tab: tab, ForegroundCwd: cwd}
}

func underWork(cwd string) bool { return strings.HasPrefix(cwd, "/work/") }

func byActor(t *testing.T, agents []Agent, actor string) Agent {
	t.Helper()
	for _, a := range agents {
		if a.Actor == actor {
			return a
		}
	}
	t.Fatalf("no agent %s in %+v", actor, agents)
	return Agent{}
}

func TestMergeJoinsRegisterHerdrAndStatusWithoutDeviations(t *testing.T) {
	herdr := Herdr{
		Agents: []LiveAgent{live("claude", "s-1", "w1:p1", "w1:t1", "/work/ply/main")},
		Tabs:   map[string]string{"w1:t1": "ply-planner"},
	}
	status := Status{Project: "ply", Item: agentstatus.Item{Actor: "claude:s-1", Pane: "w1:p1", State: "needs_answer"}}
	agents := Merge([]Record{registered("claude:s-1", "ply-planner", "/work/ply/old")}, herdr, map[string]Status{"claude:s-1": status}, underWork)
	if len(agents) != 1 {
		t.Fatalf("agents %+v", agents)
	}
	a := agents[0]
	if a.Name != "ply-planner" || a.Role != "developer" || a.Project != "ply" {
		t.Fatalf("register fields %+v", a.Record)
	}
	want := Observed{Pane: "w1:p1", TabID: "w1:t1", TabLabel: "ply-planner", ForegroundCwd: "/work/ply/main", State: "working"}
	if a.Observed != want {
		t.Fatalf("observed %+v, want %+v", a.Observed, want)
	}
	if a.Status == nil || *a.Status != status {
		t.Fatalf("status %+v", a.Status)
	}
	if a.Deviations == nil || len(a.Deviations) != 0 {
		t.Fatalf("deviations %#v, want an empty list", a.Deviations)
	}
}

func TestMergeDeviations(t *testing.T) {
	records := []Record{
		registered("claude:outside", "outside", "/work/ply/main"),
		registered("claude:moved", "moved", "/backup/ply/main"),
		registered("claude:gone", "gone-agent", "/work/ply/main"),
		registered("claude:mislabeled", "reviewer", "/work/ply/main"),
		registered("claude:twin-a", "twin", "/work/ply/main"),
		registered("codex:twin-b", "twin", "/work/ply/main"),
		registered("claude:twin-gone", "twin", "/work/ply/main"),
	}
	herdr := Herdr{
		Agents: []LiveAgent{
			// Herdr's foreground cwd wins over the registered one.
			live("claude", "outside", "w1:p1", "w1:t1", "/backup/ply/main"),
			// Without a foreground cwd the registered one counts.
			live("claude", "moved", "w1:p2", "w1:t2", ""),
			live("claude", "mislabeled", "w1:p3", "w1:t3", "/work/ply/main"),
			live("claude", "twin-a", "w1:p4", "w1:t4", "/work/ply/main"),
			live("codex", "twin-b", "w1:p5", "w1:t5", "/work/ply/main"),
			live("codex", "stranger", "w1:p6", "w1:t6", "/work/ply/main"),
			live("claude", "", "w1:p7", "w1:t7", "/backup/x"),
			live("gemini", "other", "w1:p8", "w1:t8", "/backup/x"),
		},
		Tabs: map[string]string{"w1:t1": "outside", "w1:t2": "moved", "w1:t3": "review go", "w1:t4": "twin", "w1:t5": "twin"},
	}
	agents := Merge(records, herdr, nil, underWork)
	for actor, want := range map[string][]string{
		"claude:outside":    {DeviationCwdOutsideRepo},
		"claude:moved":      {DeviationCwdOutsideRepo},
		"claude:gone":       {DeviationGone},
		"claude:mislabeled": {}, // the tab label is display only
		"claude:twin-a":     {DeviationDuplicateName},
		"codex:twin-b":      {DeviationDuplicateName},
		// A session Herdr does not know is not live, so it is no duplicate.
		"claude:twin-gone": {DeviationGone},
		"codex:stranger":   {DeviationUnregistered},
	} {
		if got := byActor(t, agents, actor).Deviations; !reflect.DeepEqual(got, want) {
			t.Errorf("%s deviations %v, want %v", actor, got, want)
		}
	}
	if label := byActor(t, agents, "claude:mislabeled").Observed.TabLabel; label != "review go" {
		t.Errorf("tab label %q is not shown as Herdr has it", label)
	}
	sessionless := byActor(t, agents, "")
	if sessionless.Provider != "claude" || sessionless.Observed.Pane != "w1:p7" ||
		!reflect.DeepEqual(sessionless.Deviations, []string{DeviationCwdOutsideRepo, DeviationUnregistered}) {
		t.Fatalf("agent without a session %+v", sessionless)
	}
	if len(agents) != len(records)+2 {
		t.Fatalf("%d agents, want the registered ones, the stranger and the one without a session: %+v", len(agents), agents)
	}
	stranger := byActor(t, agents, "codex:stranger")
	if stranger.Name != "" || stranger.Provider != "codex" || stranger.Observed.Pane != "w1:p6" {
		t.Fatalf("stranger %+v", stranger)
	}
}

func TestMergeWithoutAnAnswerFromHerdrKnowsNoLiveness(t *testing.T) {
	records := []Record{
		registered("claude:a", "twin", "/work/ply/main"),
		registered("claude:b", "twin", "/backup/ply"),
	}
	agents := Merge(records, Herdr{Error: "herdr_source_unavailable"}, nil, underWork)
	a, b := byActor(t, agents, "claude:a"), byActor(t, agents, "claude:b")
	if (a.Observed != Observed{Error: "herdr_source_unavailable"}) || len(a.Deviations) != 0 {
		t.Fatalf("agent a %+v", a)
	}
	// The registered cwd is still known, so that deviation holds.
	if !reflect.DeepEqual(b.Deviations, []string{DeviationCwdOutsideRepo}) {
		t.Fatalf("agent b deviations %v", b.Deviations)
	}
}

func TestMergeWithoutTabLabelsLeavesTheLabelOut(t *testing.T) {
	herdr := Herdr{Agents: []LiveAgent{live("claude", "a", "w1:p1", "w1:t1", "/work/ply/main")}, Error: "herdr_tabs_invalid"}
	a := Merge([]Record{registered("claude:a", "planner", "/work/ply/main")}, herdr, nil, underWork)[0]
	want := Observed{Pane: "w1:p1", TabID: "w1:t1", ForegroundCwd: "/work/ply/main", State: "working", Error: "herdr_tabs_invalid"}
	if a.Observed != want || len(a.Deviations) != 0 {
		t.Fatalf("agent %+v", a)
	}
}

func TestMergeOrdersNamedAgentsFirstByNameThenActor(t *testing.T) {
	herdr := Herdr{Agents: []LiveAgent{
		live("codex", "z", "w1:p9", "w1:t9", ""), live("claude", "y", "w1:p8", "w1:t8", ""),
		live("claude", "b", "w1:p2", "w1:t2", ""), live("claude", "a", "w1:p1", "w1:t1", ""),
	}}
	agents := Merge([]Record{registered("claude:b", "beta", "/work/x"), registered("claude:a", "alpha", "/work/x")}, herdr, nil, underWork)
	var order []string
	for _, a := range agents {
		order = append(order, a.Actor)
	}
	if want := []string{"claude:a", "claude:b", "claude:y", "codex:z"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("order %v, want %v", order, want)
	}
}

func TestMergeWithoutAWorkspaceJudgesNoDirectory(t *testing.T) {
	herdr := Herdr{Agents: []LiveAgent{live("claude", "a", "w1:p1", "w1:t1", "/backup/ply"), live("codex", "x", "w1:p2", "w1:t2", "/backup/ply")}}
	agents := Merge([]Record{registered("claude:a", "planner", "/backup/ply")}, herdr, nil, nil)
	if got := byActor(t, agents, "claude:a").Deviations; len(got) != 0 {
		t.Fatalf("registered agent deviations %v", got)
	}
	if got := byActor(t, agents, "codex:x").Deviations; !reflect.DeepEqual(got, []string{DeviationUnregistered}) {
		t.Fatalf("unregistered agent deviations %v", got)
	}
}
