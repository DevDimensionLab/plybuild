package agentwork

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// originHerdr answers the origin lookup: the current pane, the agent panes,
// each pane's shell, and the labels of tab w1:t1 and workspace w1.
func originHerdr(current string, shells map[string]int, agents string) HerdrRuntime {
	return fakeHerdr(func(_ context.Context, args []string) (string, error) {
		switch strings.Join(args[:2], " ") {
		case "pane current":
			if current == "" {
				return "", errors.New("no current pane")
			}
			return `{"result":{"pane":{"pane_id":"` + current + `","tab_id":"w1:t1","workspace_id":"w1"}}}`, nil
		case "pane process-info":
			pid, known := shells[args[3]]
			if !known {
				return `{"error":{"code":"pane_not_found"}}`, nil
			}
			return `{"result":{"process_info":{"shell_pid":` + strconv.Itoa(pid) + `,"foreground_processes":[{"argv":["private"]}]}}}`, nil
		case "agent list":
			return `{"result":{"agents":[` + agents + `]}}`, nil
		case "tab get":
			return `{"result":{"tab":{"label":"tab of ` + args[2] + `","tab_id":"` + args[2] + `"}}}`, nil
		case "workspace get":
			return `{"result":{"workspace":{"label":"workspace of ` + args[2] + `"}}}`, nil
		}
		return "", errors.New("unexpected call")
	})
}

func agentPane(provider, pane, tab string) string {
	return `{"agent":"` + provider + `","pane_id":"` + pane + `","tab_id":"` + tab + `","workspace_id":"w1"}`
}

// The origin is proven only when the pane's shell is an ancestor of the process.
func TestOriginLabelsRequireThePaneShellAmongTheAncestors(t *testing.T) {
	chain := []int{900, 800, 700}
	labels := [2]string{"workspace of w1", "tab of w1:t1"}
	for name, c := range map[string]struct {
		current string
		shells  map[string]int
		agents  string
		want    [2]string
	}{
		"current pane":                 {"w1:p1", map[string]int{"w1:p1": 700}, "", labels},
		"current pane of another tree": {"w1:p1", map[string]int{"w1:p1": 55}, "", [2]string{}},
		"current pane without a shell": {"w1:p1", map[string]int{"w1:p1": 1}, "", [2]string{}},
		"agent pane when the current pane is stale": {"w9:p9", map[string]int{"w1:p2": 800},
			agentPane("claude", "w1:p2", "w1:t1"), labels},
		"agent pane of another provider": {"", map[string]int{"w1:p2": 800}, agentPane("codex", "w1:p2", "w1:t1"), [2]string{}},
		"nearest agent pane": {"", map[string]int{"w1:p2": 700, "w1:p3": 800, "w1:p4": 55},
			agentPane("claude", "w1:p2", "w1:t2") + "," + agentPane("claude", "w1:p3", "w1:t3") + "," + agentPane("claude", "w1:p4", "w1:t4"),
			[2]string{"workspace of w1", "tab of w1:t3"}},
		"two agent panes at the same distance": {"", map[string]int{"w1:p2": 800, "w1:p3": 800},
			agentPane("claude", "w1:p2", "w1:t2") + "," + agentPane("claude", "w1:p3", "w1:t3"), [2]string{}},
		// An unknown distance leaves the nearest pane undecided.
		"agent pane whose shell is unknown": {"", map[string]int{"w1:p2": 800},
			agentPane("claude", "w1:p2", "w1:t2") + "," + agentPane("claude", "w1:p3", "w1:t3"), [2]string{}},
		"no proven pane": {"", map[string]int{"w1:p2": 55}, agentPane("claude", "w1:p2", "w1:t1"), [2]string{}},
	} {
		t.Run(name, func(t *testing.T) {
			workspace, tab := originHerdr(c.current, c.shells, c.agents).originLabels(context.Background(), "claude", chain)
			if got := [2]string{workspace, tab}; got != c.want {
				t.Fatalf("labels %q, want %q", got, c.want)
			}
		})
	}
}

func TestAncestorsFollowParentsFromTheProcess(t *testing.T) {
	ps := "    1     0\n  700     1\n  800   700\n  900   800\n  950   900\n   55     1\nnoise\n"
	if got := ancestors(ps, 900); !reflect.DeepEqual(got, []int{900, 800, 700}) {
		t.Fatalf("ancestors %v", got)
	}
	if got := ancestors("7 7\n", 7); len(got) > originAncestors {
		t.Fatalf("a parent loop is unbounded: %d", len(got))
	}
}
