package agentwork

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Bounds of the origin lookup: each call, the whole lookup, the ancestors
// followed and the agent panes tried.
const (
	originCallTimeout = time.Second
	originDeadline    = 2500 * time.Millisecond
	originAncestors   = 64
	originCandidates  = 8
)

// OriginLabels returns the workspace and tab labels of the Herdr pane this
// process runs in. The pane is proven only when its shell is an ancestor of
// this process: first the pane Herdr reports as current, otherwise the one
// agent pane of the provider nearest in the ancestry. Without proof, or when
// Herdr does not answer within the bounds, both labels are empty.
func (h HerdrRuntime) OriginLabels(provider string) (workspace, tab string) {
	ctx, cancel := context.WithTimeout(context.Background(), originDeadline)
	defer cancel()
	call, stop := context.WithTimeout(ctx, originCallTimeout)
	defer stop()
	ps, err := exec.CommandContext(call, "ps", "-A", "-o", "pid=,ppid=").Output()
	if err != nil {
		return "", ""
	}
	return h.originLabels(ctx, provider, ancestors(string(ps), os.Getpid()))
}

// ancestors lists pid and its ancestors, nearest first, from "pid ppid" lines.
func ancestors(ps string, pid int) []int {
	parent := map[int]int{}
	for line := range strings.Lines(ps) {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		child, childErr := strconv.Atoi(fields[0])
		of, parentErr := strconv.Atoi(fields[1])
		if childErr == nil && parentErr == nil {
			parent[child] = of
		}
	}
	chain := []int{pid}
	for len(chain) < originAncestors && parent[chain[len(chain)-1]] > 1 {
		chain = append(chain, parent[chain[len(chain)-1]])
	}
	return chain
}

func (h HerdrRuntime) originLabels(ctx context.Context, provider string, chain []int) (workspace, tab string) {
	ask := func(out any, args ...string) bool {
		call, stop := context.WithTimeout(ctx, originCallTimeout)
		defer stop()
		raw, err := result(h.runBytes(call, time.Second, false, args...))
		return err == nil && json.Unmarshal(raw, out) == nil
	}
	// distance is the place of the pane's shell among the ancestors, or -1
	// when it is not one. known is false when Herdr did not report the shell.
	// Only shell_pid is read; process-info also holds argv.
	distance := func(pane string) (at int, known bool) {
		var got struct {
			Info struct {
				ShellPID *int `json:"shell_pid"`
			} `json:"process_info"`
		}
		if pane == "" || !ask(&got, "pane", "process-info", "--pane", pane) || got.Info.ShellPID == nil {
			return -1, false
		}
		if *got.Info.ShellPID <= 1 {
			return -1, true
		}
		return slices.Index(chain, *got.Info.ShellPID), true
	}
	var current struct {
		Pane wireAgent `json:"pane"`
	}
	origin, proven := current.Pane, false
	if ask(&current, "pane", "current", "--current") {
		at, _ := distance(current.Pane.Pane)
		origin, proven = current.Pane, at >= 0
	}
	// A stale inherited pane, or one that fails the proof, moves to the agent list.
	if !proven {
		var list struct {
			Agents []wireAgent `json:"agents"`
		}
		if !ask(&list, "agent", "list") {
			return "", ""
		}
		nearest, panes := -1, 0
		candidates := slices.DeleteFunc(list.Agents, func(agent wireAgent) bool { return agent.Provider != provider })
		for _, agent := range candidates[:min(len(candidates), originCandidates)] {
			at, known := distance(agent.Pane)
			// An unknown distance leaves the nearest pane undecided.
			if !known {
				return "", ""
			}
			switch {
			case at < 0:
			case nearest < 0 || at < nearest:
				nearest, panes, origin = at, 1, agent
			case at == nearest:
				panes++
			}
		}
		if panes != 1 {
			return "", ""
		}
	}
	var tabInfo struct {
		Tab struct {
			Label string `json:"label"`
		} `json:"tab"`
	}
	var workspaceInfo struct {
		Workspace struct {
			Label string `json:"label"`
		} `json:"workspace"`
	}
	// One label without the other would be ambiguous.
	if !ask(&tabInfo, "tab", "get", origin.Tab) || !ask(&workspaceInfo, "workspace", "get", origin.Workspace) {
		return "", ""
	}
	return workspaceInfo.Workspace.Label, tabInfo.Tab.Label
}
