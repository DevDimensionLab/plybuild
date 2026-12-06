package agentwork

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestTabsReadsLabelAndPaneCountOfEveryTab(t *testing.T) {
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
	want := []Tab{{Workspace: "wM", ID: "wM:t7S", Label: "plybuild", PaneCount: 1}, {Workspace: "w7", ID: "w7:t1", Label: "review go", PaneCount: 2}}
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

func TestRenameTabSendsTheTabAndTheLabel(t *testing.T) {
	var calls [][]string
	h := fakeHerdr(func(_ context.Context, args []string) (string, error) {
		calls = append(calls, args)
		return `{"id":"cli:tab:rename","result":{"type":"tab_info","tab":{"tab_id":"wM:t84","label":"ply-planner"}}}`, nil
	})
	if err := h.RenameTab("wM:t84", "ply-planner"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, [][]string{{"tab", "rename", "wM:t84", "ply-planner"}}) {
		t.Fatalf("calls %v", calls)
	}
}

func TestRenameTabFailsWhenHerdrRefuses(t *testing.T) {
	h := fakeHerdr(func(context.Context, []string) (string, error) {
		return `{"error":{"code":"tab_not_found","message":"synthetic-private"}}`, nil
	})
	if err := h.RenameTab("wM:t84", "ply-planner"); err == nil || strings.Contains(err.Error(), "synthetic-private") {
		t.Fatalf("error %v", err)
	}
}

func TestRenameTabRefusesAnIDOrLabelHerdrWouldReadAsAnOption(t *testing.T) {
	h := fakeHerdr(func(context.Context, []string) (string, error) {
		t.Fatal("Herdr was called")
		return "", nil
	})
	for _, c := range [][2]string{{"", "name"}, {"-t", "name"}, {"wM:t84", ""}, {"wM:t84", "--help"}} {
		if err := h.RenameTab(c[0], c[1]); err == nil {
			t.Fatalf("accepted %q", c)
		}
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

func TestPaneTabResolvesShellPaneAndRejectsUnverifiedIdentity(t *testing.T) {
	for name, reply := range map[string]string{
		"shell":        `{"result":{"pane":{"pane_id":"w1:p2","tab_id":"w1:t2","agent":null}}}`,
		"missing pane": `{"result":{}}`,
		"wrong pane":   `{"result":{"pane":{"pane_id":"w1:p3","tab_id":"w1:t2"}}}`,
		"missing tab":  `{"result":{"pane":{"pane_id":"w1:p2"}}}`,
		"unavailable":  `{"error":{"code":"pane_not_found"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			h := fakeHerdr(func(_ context.Context, args []string) (string, error) {
				if !reflect.DeepEqual(args, []string{"pane", "get", "w1:p2"}) {
					t.Fatalf("args %v", args)
				}
				return reply, nil
			})
			tab, err := h.PaneTab("w1:p2")
			if name == "shell" {
				if err != nil || tab != "w1:t2" {
					t.Fatalf("tab %q: %v", tab, err)
				}
			} else if err == nil || tab != "" {
				t.Fatalf("accepted unverified pane: %q %v", tab, err)
			}
		})
	}
}
