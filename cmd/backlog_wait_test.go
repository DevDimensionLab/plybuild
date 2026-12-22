package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestBacklogWaitTracksAnOpenItem(t *testing.T) {
	f := newBacklogFixture(t, "ply", "other")
	add := func(project, title string) string {
		return decodeBacklogItem(t, f.success(t, "details", "add", "--project", project, "--no-repo", "--agent", backlogTestAgent, "--title", title, "--format", "json")).ID
	}
	item, target, elsewhere := add("ply", "Dependent"), add("ply", "Target"), add("other", "Outside the project")
	command := func(args ...string) string {
		return f.success(t, "", append(args, "--project", "ply", "--format", "json")...)
	}
	for _, args := range [][]string{
		{"wait", item, "--on", item},
		{"wait", item, "--on", elsewhere},
		{"wait", item, "--on", strings.Repeat("x", 20)},
		{"wait", item},
		{"wait", item, "--on", target, "--clear"},
	} {
		if _, err := f.run("", append(args, "--project", "ply")...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	command("wait", item, "--on", target)
	for _, args := range [][]string{{"show", item}, {"list", "--phase", "waiting_on_item"}, {"history"}, {"export"}} {
		var out struct {
			ID    string            `json:"id"`
			Items []json.RawMessage `json:"items"`
		}
		raw := command(args...)
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		matched := out.ID == item && strings.Contains(raw, `"waits_on"`) && strings.Contains(raw, target)
		for _, row := range out.Items {
			text := string(row)
			matched = matched || strings.Contains(text, item) && strings.Contains(text, `"waits_on"`) && strings.Contains(text, target)
		}
		if !matched || !strings.Contains(raw, `"waiting_on_item"`) {
			t.Fatalf("%v = %s", args, raw)
		}
	}
	f.inWork = func() (map[string]bool, error) { return map[string]bool{item: true}, nil }
	if got := decodeBacklogItemOutput(t, command("show", item)).Phase; got != "in_work" {
		t.Fatal(got)
	}
	f.questions = func() (map[string]bool, error) { return map[string]bool{item: true}, nil }
	if got := decodeBacklogItemOutput(t, command("show", item)).Phase; got != "waiting_on_owner" {
		t.Fatal(got)
	}
	f.inWork, f.questions = nil, nil

	command("status", target, "--value", "done")
	raw := command("show", item)
	if decodeBacklogItemOutput(t, raw).Phase != "new" || !strings.Contains(raw, target) {
		t.Fatal(raw)
	}
	if _, err := f.run("", "wait", item, "--on", target, "--project", "ply"); err == nil {
		t.Fatal("accepted a closed prerequisite")
	}
	command("status", target, "--value", "open")
	command("wait", item, "--clear")
	if raw := command("show", item); decodeBacklogItemOutput(t, raw).Phase != "new" || strings.Contains(raw, `"waits_on"`) {
		t.Fatal(raw)
	}
}

func TestWakeBacklogSkipsItemsWaitingOnAnotherItem(t *testing.T) {
	root, _ := messageWorld(t)
	item := addBacklogItem(t, "b-plan", backlog.StatusOpen)
	target := addBacklogItem(t, "other", backlog.StatusOpen)
	t.Chdir(root)
	d := agentMessageDependencies{register: agentRegisterDependencies{workspace: workspace.SystemDependenciesAt(root)}}
	owner := agentregister.Record{Project: "b", Name: "b-plan"}
	if _, err := runProjectBacklog(t, "", "wait", item, "--on", target, "--project", "b"); err != nil {
		t.Fatal(err)
	}
	if got, err := d.wakeBacklog(owner); err != nil || got != loop.BacklogWaitingOnOwner {
		t.Fatalf("wakeBacklog = %q, %v", got, err)
	}
	if _, err := runProjectBacklog(t, "", "status", target, "--value", "done", "--project", "b"); err != nil {
		t.Fatal(err)
	}
	if got, err := d.wakeBacklog(owner); err != nil || got != "" {
		t.Fatalf("wakeBacklog after closure = %q, %v", got, err)
	}
}
