package agentwork

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestTabsReadsTheLabelOfEveryTab(t *testing.T) {
	var calls [][]string
	h := fakeHerdr(func(_ context.Context, args []string) (string, error) {
		calls = append(calls, args)
		return `{"id":"cli:tab:list","result":{"type":"tab_list","tabs":[` +
			`{"agent_status":"working","focused":false,"label":"plybuild","number":249,"pane_count":1,"tab_id":"wM:t7S","workspace_id":"wM"},` +
			`{"label":"review go","pane_count":2,"tab_id":"w7:t1","workspace_id":"w7"}]}}`, nil
	})
	tabs, err := h.Tabs()
	if err != nil {
		t.Fatal(err)
	}
	want := []Tab{{Workspace: "wM", ID: "wM:t7S", Label: "plybuild"}, {Workspace: "w7", ID: "w7:t1", Label: "review go"}}
	if !reflect.DeepEqual(tabs, want) {
		t.Fatalf("tabs %+v, want %+v", tabs, want)
	}
	if !reflect.DeepEqual(calls, [][]string{{"tab", "list"}}) {
		t.Fatalf("calls %v", calls)
	}
}

func TestTabsFailsWithoutSourceTextWhenHerdrDoesNotAnswer(t *testing.T) {
	for name, answer := range map[string]func(context.Context, []string) (string, error){
		"unavailable": func(context.Context, []string) (string, error) { return "", fmt.Errorf("synthetic-private-error") },
		"error reply": func(context.Context, []string) (string, error) {
			return `{"error":{"code":"x","message":"synthetic-private"}}`, nil
		},
		"no tabs": func(context.Context, []string) (string, error) { return `{"result":{"type":"tab_list"}}`, nil },
	} {
		t.Run(name, func(t *testing.T) {
			if tabs, err := fakeHerdr(answer).Tabs(); err == nil || tabs != nil || strings.Contains(err.Error(), "synthetic-private") {
				t.Fatalf("tabs %+v error %v", tabs, err)
			}
		})
	}
}

func TestPanesReadsTheTerminalOfEveryPane(t *testing.T) {
	var calls [][]string
	h := fakeHerdr(func(_ context.Context, args []string) (string, error) {
		calls = append(calls, args)
		return `{"id":"cli:pane:list","result":{"panes":[` +
			`{"agent_status":"unknown","cwd":"/work","pane_id":"wX:p5","tab_id":"wX:t4","terminal_id":"term_66207ff3f5b971df","workspace_id":"wX"},` +
			`{"agent":"claude","pane_id":"w7:p1","tab_id":"w7:t1","terminal_id":"term_2","workspace_id":"w7"}]}}`, nil
	})
	panes, err := h.Panes()
	if err != nil {
		t.Fatal(err)
	}
	want := []Pane{{ID: "wX:p5", Terminal: "term_66207ff3f5b971df", Tab: "wX:t4"}, {ID: "w7:p1", Terminal: "term_2", Tab: "w7:t1"}}
	if !reflect.DeepEqual(panes, want) {
		t.Fatalf("panes %+v, want %+v", panes, want)
	}
	if !reflect.DeepEqual(calls, [][]string{{"pane", "list"}}) {
		t.Fatalf("calls %v", calls)
	}
}

func TestPanesFailsWithoutSourceTextWhenHerdrDoesNotAnswer(t *testing.T) {
	for name, answer := range map[string]func(context.Context, []string) (string, error){
		"unavailable": func(context.Context, []string) (string, error) { return "", fmt.Errorf("synthetic-private-error") },
		"error reply": func(context.Context, []string) (string, error) {
			return `{"error":{"code":"x","message":"synthetic-private"}}`, nil
		},
		"no panes": func(context.Context, []string) (string, error) { return `{"result":{"ok":true}}`, nil },
	} {
		t.Run(name, func(t *testing.T) {
			if panes, err := fakeHerdr(answer).Panes(); err == nil || panes != nil || strings.Contains(err.Error(), "synthetic-private") {
				t.Fatalf("panes %+v error %v", panes, err)
			}
		})
	}
}

func TestListCarriesTheForegroundDirectoryOfEachAgent(t *testing.T) {
	h := fakeHerdr(func(context.Context, []string) (string, error) {
		return `{"result":{"agents":[` +
			`{"agent":"claude","agent_status":"idle","workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1","terminal_id":"term","cwd":"/start","foreground_cwd":"/work/ply/main","agent_session":{"agent":"claude","kind":"id","value":"s-1"}},` +
			`{"agent":"codex","agent_status":"working","workspace_id":"w1","tab_id":"w1:t2","pane_id":"w1:p2","terminal_id":"term2"}]}}`, nil
	})
	agents, err := h.List()
	if err != nil || len(agents) != 2 {
		t.Fatal(agents, err)
	}
	if agents[0].ForegroundCwd != "/work/ply/main" || agents[0].Session != "s-1" || agents[1].ForegroundCwd != "" || agents[1].Session != "" {
		t.Fatalf("agents %+v", agents)
	}
}

// Herdr gives an agent a name with herdr agent rename and null without one.
func TestListCarriesTheHerdrNameOfEachAgent(t *testing.T) {
	h := fakeHerdr(func(context.Context, []string) (string, error) {
		return `{"result":{"agents":[` +
			`{"agent":"claude","agent_status":"idle","workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1","terminal_id":"term","name":"plybuild-plan"},` +
			`{"agent":"codex","agent_status":"idle","workspace_id":"w1","tab_id":"w1:t2","pane_id":"w1:p2","terminal_id":"term2","name":null}]}}`, nil
	})
	agents, err := h.List()
	if err != nil || len(agents) != 2 || agents[0].Name != "plybuild-plan" || agents[1].Name != "" {
		t.Fatalf("agents %+v, %v", agents, err)
	}
}

// Ply's display agent is Herdr pane metadata of source ply, limited to the
// agent's provider; a report with a time limit carries it in milliseconds.
func TestDisplayAgentIsPaneMetadataOfSourcePly(t *testing.T) {
	var calls [][]string
	h := fakeHerdr(func(_ context.Context, args []string) (string, error) {
		calls = append(calls, args)
		return "", nil
	})
	if err := h.ReportDisplayAgent("w1:p1", "claude", "🤖 dev", 90*time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := h.ReportDisplayAgent("w1:p1", "codex", "🌱 plan", 0); err != nil {
		t.Fatal(err)
	}
	if err := h.ClearDisplayAgent("w1:p2", "claude"); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"pane", "report-metadata", "w1:p1", "--source", "ply", "--agent", "claude", "--display-agent", "🤖 dev", "--ttl-ms", "5400000"},
		{"pane", "report-metadata", "w1:p1", "--source", "ply", "--agent", "codex", "--display-agent", "🌱 plan"},
		{"pane", "report-metadata", "w1:p2", "--source", "ply", "--agent", "claude", "--clear-display-agent"},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %q, want %q", calls, want)
	}
}

func TestDisplayAgentFailsWithoutSourceTextWhenHerdrRefuses(t *testing.T) {
	h := fakeHerdr(func(context.Context, []string) (string, error) { return "", fmt.Errorf("synthetic-private-error") })
	if err := h.ReportDisplayAgent("w1:p1", "claude", "🤖 dev", time.Hour); err == nil || strings.Contains(err.Error(), "synthetic-private") {
		t.Fatalf("report error %v", err)
	}
	if err := h.ClearDisplayAgent("w1:p1", "claude"); err == nil || strings.Contains(err.Error(), "synthetic-private") {
		t.Fatalf("clear error %v", err)
	}
}
