package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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
	if got, items, err := d.wakeBacklog(owner); err != nil || got != loop.BacklogWaitingOnOwner || items != nil {
		t.Fatalf("wakeBacklog = %q, %v", got, err)
	}
	if _, err := runProjectBacklog(t, "", "status", target, "--value", "done", "--project", "b"); err != nil {
		t.Fatal(err)
	}
	if got, items, err := d.wakeBacklog(owner); err != nil || got != "" || !slices.Equal(items, []string{item}) {
		t.Fatalf("wakeBacklog after closure = %q, %q, %v", got, items, err)
	}
}

func TestBacklogWaitOnAnItemInAnotherProject(t *testing.T) {
	f := newBacklogFixture(t, "ply", "other")
	add := func(project, title string) string {
		return decodeBacklogItem(t, f.success(t, "details", "add", "--project", project, "--no-repo", "--agent", backlogTestAgent, "--title", title, "--format", "json")).ID
	}
	item, target, elsewhere := add("ply", "Dependent"), add("ply", "Target"), add("other", "Outside the project")
	command := func(args ...string) string {
		return f.success(t, "", append(args, "--project", "ply", "--format", "json")...)
	}
	waitsOn := func(raw string) map[string]string {
		var out struct {
			WaitsOn map[string]string `json:"waits_on"`
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out.WaitsOn
	}
	phase := func() string { return decodeBacklogItemOutput(t, command("show", item)).Phase }
	for on, want := range map[string]string{
		"missing:" + elsewhere:             string(workspace.ErrorProjectNotFound) + ": project missing is not registered",
		"other:20261104-ffffffff":          backlog.ClassItemNotFound + ": other:20261104-ffffffff",
		"other:" + strings.Repeat("x", 20): backlog.ClassInvalidArguments + ": invalid item id",
		"Other Project:" + elsewhere:       backlog.ClassInvalidArguments + ": invalid project ID",
		"other:":                           backlog.ClassInvalidArguments + ": invalid item id",
		":" + elsewhere:                    backlog.ClassInvalidArguments + ": invalid project ID",
	} {
		if _, err := f.run("", "wait", item, "--on", on, "--project", "ply"); err == nil || err.Error() != want {
			t.Errorf("--on %s: error = %v, want %s", on, err, want)
		}
	}

	if got := waitsOn(command("wait", item, "--on", "other:"+elsewhere)); got["project"] != "other" || got["item"] != elsewhere {
		t.Fatalf("waits_on = %v", got)
	}
	if got := phase(); got != "waiting_on_item" {
		t.Fatalf("show phase = %s", got)
	}
	if text := f.success(t, "", "show", item, "--project", "ply"); !strings.Contains(text, "waits on: other:"+elsewhere+"\n") {
		t.Fatalf("text = %s", text)
	}
	for _, args := range [][]string{{"list", "--phase", "waiting_on_item"}, {"search", "Dependent"}} {
		if items := decodeBacklogList(t, command(args...)).Items; len(items) != 1 || items[0].ID != item || items[0].Phase != "waiting_on_item" {
			t.Fatalf("%v = %+v", args, items)
		}
	}
	if raw := command("export"); !strings.Contains(raw, `"waiting_on_item"`) {
		t.Fatalf("export = %s", raw)
	}
	if raw := command("history"); strings.Contains(raw, `"waiting_on_item"`) {
		t.Fatalf("history = %s", raw)
	}

	f.success(t, "", "status", elsewhere, "--value", "done", "--project", "other")
	if got := phase(); got != "new" {
		t.Fatalf("phase after the other item closed = %s", got)
	}
	if _, err := f.run("", "wait", item, "--on", "other:"+elsewhere, "--project", "ply"); err == nil {
		t.Fatal("accepted a closed prerequisite in another project")
	}
	f.success(t, "", "status", elsewhere, "--value", "open", "--project", "other")
	if got := phase(); got != "waiting_on_item" {
		t.Fatalf("phase after reopening = %s", got)
	}
	delete(f.roots, "other")
	if got := phase(); got != "new" {
		t.Fatalf("phase without the other project = %s", got)
	}
	if items := decodeBacklogList(t, command("list", "--phase", "new")).Items; !slices.ContainsFunc(items, func(s backlog.Summary) bool { return s.ID == item }) {
		t.Fatalf("list without the other project = %+v", items)
	}

	if got := waitsOn(command("wait", item, "--on", "ply:"+target)); got["item"] != target || len(got) != 2 {
		t.Fatalf("same-project waits_on = %v", got)
	}
}

func TestWakeBacklogSkipsItemsWaitingOnAnItemInAnotherProject(t *testing.T) {
	root, _ := messageWorld(t)
	item := addBacklogItem(t, "b-plan", backlog.StatusOpen)
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	target, err := backlog.Open(dir).Add("Item in a", "Work", "a-plan")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	d := agentMessageDependencies{register: agentRegisterDependencies{workspace: workspace.SystemDependenciesAt(root)}}
	owner := agentregister.Record{Project: "b", Name: "b-plan"}
	if _, err := runProjectBacklog(t, "", "wait", item, "--on", "a:"+target.ID, "--project", "b"); err != nil {
		t.Fatal(err)
	}
	if got, items, err := d.wakeBacklog(owner); err != nil || got != loop.BacklogWaitingOnOwner || items != nil {
		t.Fatalf("wakeBacklog = %q, %v", got, err)
	}
	if _, err := backlog.Open(dir).SetStatus(target.ID, backlog.StatusDone); err != nil {
		t.Fatal(err)
	}
	if got, items, err := d.wakeBacklog(owner); err != nil || got != "" || !slices.Equal(items, []string{item}) {
		t.Fatalf("wakeBacklog after closure = %q, %q, %v", got, items, err)
	}
}

func TestBacklogWaitReadsOnlyTheActiveBacklogOfTheOtherProject(t *testing.T) {
	f := newBacklogFixture(t, "ply", "other")
	add := func(project, title string) string {
		return decodeBacklogItem(t, f.success(t, "details", "add", "--project", project, "--no-repo", "--agent", backlogTestAgent, "--title", title, "--format", "json")).ID
	}
	item, elsewhere := add("ply", "Dependent"), add("other", "Outside the project")
	if err := os.Symlink(filepath.Join(f.roots["other"], "missing"), filepath.Join(f.roots["other"], "data", "backlog-archive")); err != nil {
		t.Fatal(err)
	}
	f.success(t, "", "wait", item, "--on", "other:"+elsewhere, "--project", "ply")
	if got := decodeBacklogItemOutput(t, f.success(t, "", "show", item, "--project", "ply", "--format", "json")).Phase; got != "waiting_on_item" {
		t.Fatalf("phase = %s", got)
	}
}
