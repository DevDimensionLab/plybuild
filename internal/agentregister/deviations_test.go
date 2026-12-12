package agentregister

import (
	"reflect"
	"slices"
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
	want := Observed{Pane: "w1:p1", TabID: "w1:t1", TabLabel: "ply-planner", TabName: "ply-planner", ForegroundCwd: "/work/ply/main", State: "working"}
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

// inPane is a Claude post registered from pane at the minute of 18:mm.
func inPane(session, name, pane, minute string) Record {
	r := registered("claude:"+session, name, "/work/ply/main")
	r.RegisteredPane, r.RegisteredAt = pane, "2026-12-06T18:"+minute+":00Z"
	return r
}

// requireBound checks the deviations of each actor and the pane Herdr shows
// it in ("" for none).
func requireBound(t *testing.T, agents []Agent, want map[string][]string, panes map[string]string) {
	t.Helper()
	for actor, deviations := range want {
		a := byActor(t, agents, actor)
		if !reflect.DeepEqual(a.Deviations, deviations) || a.Observed.Pane != panes[actor] {
			t.Errorf("%s deviations %v in pane %q, want %v in %q", actor, a.Deviations, a.Observed.Pane, deviations, panes[actor])
		}
	}
}

// Herdr 0.9.5 keeps the session of an earlier agent in a pane when a new one
// starts there without the pane's own shell in between, so it shows the dead
// session O where the live session N runs (backlog 20261210-ee35fa46).
func TestMergeGivesAPaneWhereHerdrShowsAnOlderSessionToTheNewestPostFromThePane(t *testing.T) {
	stale := []string{DeviationHerdrSessionStale}
	for name, tc := range map[string]struct {
		records []Record
		herdr   []LiveAgent
		want    map[string][]string
		panes   map[string]string
	}{
		"new post from the pane, old post without one": {
			records: []Record{inPane("o", "planner", "", "00"), inPane("n", "planner", "w1:p1", "05")},
			herdr:   []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main")},
			want:    map[string][]string{"claude:n": stale, "claude:o": {DeviationGone}},
			panes:   map[string]string{"claude:n": "w1:p1"},
		},
		"chain of three in the pane": {
			records: []Record{inPane("o", "planner", "w1:p1", "00"), inPane("n", "planner", "w1:p1", "05"), inPane("m", "planner", "w1:p1", "10")},
			herdr:   []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main")},
			want:    map[string][]string{"claude:m": stale, "claude:n": {DeviationGone}, "claude:o": {DeviationGone}},
			panes:   map[string]string{"claude:m": "w1:p1"},
		},
		"older session also shown in another pane": {
			records: []Record{inPane("o", "planner", "w1:p2", "00"), inPane("n", "planner", "w1:p1", "05")},
			herdr:   []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main"), live("claude", "o", "w1:p2", "w1:t2", "/work/ply/main")},
			want:    map[string][]string{"claude:n": {DeviationGone}, "claude:o": {}},
			panes:   map[string]string{"claude:o": "w1:p1"},
		},
		"session in the pane has no post": {
			records: []Record{inPane("n", "planner", "w1:p1", "05")},
			herdr:   []LiveAgent{live("claude", "x", "w1:p1", "w1:t1", "/work/ply/main")},
			want:    map[string][]string{"claude:n": {DeviationGone}, "claude:x": {DeviationUnregistered}},
			panes:   map[string]string{"claude:x": "w1:p1"},
		},
		"registered in the same second": {
			records: []Record{inPane("o", "planner", "", "05"), inPane("n", "planner", "w1:p1", "05")},
			herdr:   []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main")},
			want:    map[string][]string{"claude:n": {DeviationGone}, "claude:o": {}},
			panes:   map[string]string{"claude:o": "w1:p1"},
		},
		"another provider in the pane": {
			records: []Record{registered("codex:o", "planner", "/work/ply/main"), inPane("n", "planner", "w1:p1", "05")},
			herdr:   []LiveAgent{live("codex", "o", "w1:p1", "w1:t1", "/work/ply/main")},
			want:    map[string][]string{"claude:n": {DeviationGone}, "codex:o": {}},
			panes:   map[string]string{"codex:o": "w1:p1"},
		},
		// The normal restart: Herdr shows the new session in the pane an
		// older post registered from.
		"older post from the pane, newer session shown": {
			records: []Record{inPane("n", "planner", "w1:p1", "00"), inPane("o", "planner", "", "05")},
			herdr:   []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main")},
			want:    map[string][]string{"claude:n": {DeviationGone}, "claude:o": {}},
			panes:   map[string]string{"claude:o": "w1:p1"},
		},
		"two newest posts from the pane in the same second": {
			records: []Record{inPane("o", "planner", "", "00"), inPane("n", "planner", "w1:p1", "05"), inPane("m", "planner", "w1:p1", "05")},
			herdr:   []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main")},
			want:    map[string][]string{"claude:m": {DeviationGone}, "claude:n": {DeviationGone}, "claude:o": {}},
			panes:   map[string]string{"claude:o": "w1:p1"},
		},
		"post from the pane that Herdr shows elsewhere": {
			records: []Record{inPane("o", "planner", "", "00"), inPane("n", "reviewer", "w1:p1", "05")},
			herdr:   []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main"), live("claude", "n", "w1:p3", "w1:t3", "/work/ply/main")},
			want:    map[string][]string{"claude:n": {}, "claude:o": {}},
			panes:   map[string]string{"claude:n": "w1:p3", "claude:o": "w1:p1"},
		},
	} {
		// The order of the posts never decides the pane.
		reversed := slices.Clone(tc.records)
		slices.Reverse(reversed)
		for order, records := range map[string][]Record{"in order": tc.records, "reversed": reversed} {
			t.Run(name+" "+order, func(t *testing.T) {
				agents := Merge(records, Herdr{Agents: tc.herdr}, nil, underWork)
				requireBound(t, agents, tc.want, tc.panes)
				if len(agents) != len(tc.want) {
					t.Fatalf("agents %+v, want one per actor in %v", agents, tc.want)
				}
			})
		}
	}
}

func TestBindWhenHerdrShowsASessionWithoutAPost(t *testing.T) {
	const pane = "wM:p9V"
	old := live("claude", "65f2320c", pane, "wM:t1", "/work/ply/main")
	earlier := inPane("caded587", "planner", pane, "08")
	current := inPane("ac981a29", "planner", pane, "09")
	withSession := func(r Record, session string) Record {
		r.HerdrSessionAtRegister = session
		return r
	}
	shownAs := "claude:65f2320c"
	candidate := withSession(current, shownAs)
	newerShown := inPane("65f2320c", "planner", pane, "10")
	tied := inPane("another", "planner", pane, "09")
	otherPane := old
	otherPane.Pane = "wM:pA"
	for _, tc := range []struct {
		name    string
		records []Record
		live    []LiveAgent
		want    map[string]Binding
	}{
		{"newest saw the shown session", []Record{earlier, candidate}, []LiveAgent{old},
			map[string]Binding{candidate.Actor: {Indexes: []int{0}, Stale: true}}},
		{"shown session has a newer post", []Record{earlier, candidate, newerShown}, []LiveAgent{old},
			map[string]Binding{shownAs: {Indexes: []int{0}}}},
		{"newest saw a different session", []Record{withSession(earlier, shownAs), withSession(current, "claude:another")}, []LiveAgent{old}, nil},
		{"shown session appears in two panes", []Record{earlier, candidate}, []LiveAgent{old, otherPane}, nil},
		{"newest candidates are tied", []Record{candidate, tied}, []LiveAgent{old}, nil},
		{"no candidate recorded the shown session", []Record{earlier, current}, []LiveAgent{old}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Bind(tc.records, tc.live)
			if len(got) == 0 && tc.want == nil {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("bindings %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMergeShowsOnlyThePostThatTookThePane(t *testing.T) {
	const pane = "wM:p9V"
	earlier := inPane("caded587", "planner", pane, "08")
	current := inPane("ac981a29", "planner", pane, "09")
	current.HerdrSessionAtRegister = "claude:65f2320c"
	herdr := Herdr{Agents: []LiveAgent{live("claude", "65f2320c", pane, "wM:t1", "/work/ply/main")}}
	agents := Merge([]Record{earlier, current}, herdr, nil, underWork)
	if len(agents) != 2 {
		t.Fatalf("agents %+v, want only the two registered posts", agents)
	}
	requireBound(t, agents, map[string][]string{
		earlier.Actor: {DeviationGone},
		current.Actor: {DeviationHerdrSessionStale},
	}, map[string]string{current.Actor: pane})
}

func TestMergeWithoutAnAnswerFromHerdrTakesNoPane(t *testing.T) {
	records := []Record{inPane("o", "planner", "", "00"), inPane("n", "planner", "w1:p1", "05")}
	agents := Merge(records, Herdr{Error: "herdr_source_unavailable"}, nil, underWork)
	requireBound(t, agents, map[string][]string{"claude:n": {}, "claude:o": {}}, nil)
}

func TestMergeGivesThePlannerConversationToThePostThatTookThePane(t *testing.T) {
	planner := func(session, pane, minute string) Record {
		r := inPane(session, "ply-planner", pane, minute)
		r.Role, r.Repo = RolePlanner, "ply-planner"
		return r
	}
	herdr := Herdr{Agents: []LiveAgent{live("claude", "o", "w1:p1", "w1:t1", "/work/ply/main")}}
	agents := Merge([]Record{planner("o", "", "00"), planner("n", "w1:p1", "05")}, herdr, nil, underWork)
	conversation := plannerConversationID("ply", "ply-planner")
	if n, o := byActor(t, agents, "claude:n"), byActor(t, agents, "claude:o"); n.ConversationID != conversation || o.ConversationID == conversation ||
		!reflect.DeepEqual(n.Deviations, []string{DeviationHerdrSessionStale}) {
		t.Fatalf("new %+v\nold %+v", n, o)
	}

	// A second live planner elsewhere makes the one that took the pane a
	// duplicate, and the gone one none.
	herdr.Agents = append(herdr.Agents, live("claude", "q", "w1:p2", "w1:t2", "/work/ply/main"))
	agents = Merge([]Record{planner("o", "", "00"), planner("n", "w1:p1", "05"), planner("q", "w1:p2", "01")}, herdr, nil, underWork)
	requireBound(t, agents, map[string][]string{
		"claude:n": {DeviationDuplicateName, DeviationDuplicatePlanner, DeviationHerdrSessionStale},
		"claude:q": {DeviationDuplicateName, DeviationDuplicatePlanner},
		"claude:o": {DeviationGone},
	}, map[string]string{"claude:n": "w1:p1", "claude:q": "w1:p2"})
	for _, a := range agents {
		if a.ConversationID == conversation {
			t.Fatalf("%s has the planner conversation of a duplicate", a.Actor)
		}
	}
}

// tab_name is the label without Ply's status prefix; tab_label is kept.
func TestMergeGivesTheTabNameWithoutTheStatusPrefix(t *testing.T) {
	herdr := Herdr{Agents: []LiveAgent{live("claude", "s-1", "w1:p1", "w1:t1", "/work/ply/main")},
		Tabs: map[string]string{"w1:t1": "🏁 ply-planner"}}
	a := Merge([]Record{registered("claude:s-1", "ply-planner", "/work/ply/main")}, herdr, nil, underWork)[0]
	if a.Observed.TabLabel != "🏁 ply-planner" || a.Observed.TabName != "ply-planner" {
		t.Fatalf("observed %+v", a.Observed)
	}
}
