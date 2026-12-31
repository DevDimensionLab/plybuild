package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type backlogDirectionsOutput struct {
	Kind    string                `json:"kind"`
	Project string                `json:"project"`
	Items   []backlog.Direction   `json:"items"`
	Invalid []backlog.InvalidFile `json:"invalid"`
}

func decodeBacklogDirection(t *testing.T, raw string) backlog.Direction {
	t.Helper()
	var direction backlog.Direction
	if err := json.Unmarshal([]byte(raw), &direction); err != nil || direction.ID == "" {
		t.Fatalf("direction JSON %q: %v", raw, err)
	}
	return direction
}

func (f backlogFixture) directions(t *testing.T, args ...string) backlogDirectionsOutput {
	t.Helper()
	var list backlogDirectionsOutput
	raw := f.success(t, "", append([]string{"direction", "list", "--project", "ply", "--format", "json"}, args...)...)
	if err := json.Unmarshal([]byte(raw), &list); err != nil || list.Kind != backlog.DirectionsKind || list.Project != "ply" || list.Items == nil || list.Invalid == nil {
		t.Fatalf("direction list %q: %v", raw, err)
	}
	return list
}

func directionIDs(directions []backlog.Direction) []string {
	ids := []string{}
	for _, direction := range directions {
		ids = append(ids, direction.ID)
	}
	return ids
}

func TestBacklogDirectionAddShowAndListGiveTheStoredDirection(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	added := f.success(t, "Agents finish work alone.\nMore detail.\n", "direction", "add", "--project", "ply", "--name", "Fewer manual steps", "--example", "Deliver without asking", "--example", "Install by itself", "--format", "json")
	direction := decodeBacklogDirection(t, added)
	if len(direction.Log) != 1 {
		t.Fatalf("added = %s", added)
	}
	want := `{
  "id": "` + direction.ID + `",
  "name": "Fewer manual steps",
  "description": "Agents finish work alone.\nMore detail.\n",
  "examples": [
    "Deliver without asking",
    "Install by itself"
  ],
  "active": true,
  "log": [
    {
      "at": "` + direction.Log[0].At + `",
      "active": true
    }
  ]
}
`
	if added != want {
		t.Fatalf("added =\n%s\nwant\n%s", added, want)
	}
	stored, err := os.ReadFile(filepath.Join(f.roots["ply"], "data", "backlog-directions", direction.ID+".json"))
	if err != nil || string(stored) != want {
		t.Fatalf("stored = %s, %v", stored, err)
	}
	if shown := f.success(t, "", "direction", "show", direction.ID, "--project", "ply", "--format", "json"); shown != want {
		t.Fatalf("show = %s", shown)
	}
	if list := f.directions(t); !slices.Equal(directionIDs(list.Items), []string{direction.ID}) || len(list.Invalid) != 0 {
		t.Fatalf("list = %+v", list)
	}
	wantText := direction.ID + "  Fewer manual steps\nStatus: active\nExamples:\n  Deliver without asking\n  Install by itself\nLog:\n  " + direction.Log[0].At + " activated\n\nAgents finish work alone.\nMore detail.\n"
	if text := f.success(t, "", "direction", "show", direction.ID, "--project", "ply"); text != wantText {
		t.Fatalf("show text =\n%s\nwant\n%s", text, wantText)
	}
	if text := f.success(t, "", "direction", "list", "--project", "ply"); text != direction.ID+"  active  Fewer manual steps\n" {
		t.Fatalf("list text = %q", text)
	}
}

func TestBacklogDirectionListWithoutDirectionsIsEmptyAndCreatesNothing(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	if list := f.directions(t); len(list.Items) != 0 {
		t.Fatalf("list = %+v", list)
	}
	if text := f.success(t, "", "direction", "list", "--project", "ply"); text != "No backlog directions in project ply.\n" {
		t.Fatalf("list text = %q", text)
	}
	if _, err := os.Stat(filepath.Join(f.roots["ply"], "data")); !os.IsNotExist(err) {
		t.Fatalf("data directory = %v", err)
	}
}

func TestBacklogDirectionEditReadsTheDescriptionOnlyWhenStdinHasText(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	id := decodeBacklogDirection(t, f.success(t, "First text\n", "direction", "add", "--project", "ply", "--name", "Name", "--example", "One", "--format", "json")).ID
	edit := func(stdin string, args ...string) backlog.Direction {
		t.Helper()
		return decodeBacklogDirection(t, f.success(t, stdin, append([]string{"direction", "edit", id, "--project", "ply", "--format", "json"}, args...)...))
	}
	if got := edit("", "--name", "New name"); got.Name != "New name" || got.Description != "First text\n" || !slices.Equal(got.Examples, []string{"One"}) {
		t.Fatalf("edit name = %+v", got)
	}
	if got := edit("Second text\n"); got.Name != "New name" || got.Description != "Second text\n" {
		t.Fatalf("edit description = %+v", got)
	}
	if got := edit("", "--example", "Two", "--example", "Three"); !slices.Equal(got.Examples, []string{"Two", "Three"}) || got.Description != "Second text\n" {
		t.Fatalf("edit examples = %+v", got)
	}
	if got := edit("", "--clear-examples"); len(got.Examples) != 0 || got.Examples == nil {
		t.Fatalf("clear examples = %+v", got)
	}
	for _, args := range [][]string{{}, {"--example", "One", "--clear-examples"}, {"--name", ""}} {
		_, err := f.run("", append([]string{"direction", "edit", id, "--project", "ply"}, args...)...)
		requireBacklogClass(t, err, backlog.ClassInvalidArguments)
	}
	_, err := f.run("", "direction", "edit", "20261104-00000000", "--project", "ply", "--name", "Name")
	requireBacklogClass(t, err, backlog.ClassItemNotFound)
}

func TestBacklogDirectionActivateAndDeactivateLogTheChangeAndRefuseARepeat(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	add := func(name string) string {
		return decodeBacklogDirection(t, f.success(t, "Text", "direction", "add", "--project", "ply", "--name", name, "--format", "json")).ID
	}
	first, second := add("First"), add("Second")
	set := func(command, id string) backlog.Direction {
		t.Helper()
		return decodeBacklogDirection(t, f.success(t, "", "direction", command, id, "--project", "ply", "--format", "json"))
	}
	if got := set("deactivate", first); got.Active || len(got.Log) != 2 || got.Log[1].Active {
		t.Fatalf("deactivate = %+v", got)
	}
	_, err := f.run("", "direction", "deactivate", first, "--project", "ply")
	requireBacklogClass(t, err, backlog.ClassInvalidArguments)
	if err == nil || err.Error() != backlog.ClassInvalidArguments+": direction "+first+" is already inactive" {
		t.Fatalf("repeated deactivate = %v", err)
	}
	_, err = f.run("", "direction", "activate", second, "--project", "ply")
	requireBacklogClass(t, err, backlog.ClassInvalidArguments)
	if list := f.directions(t, "--active"); !slices.Equal(directionIDs(list.Items), []string{second}) {
		t.Fatalf("active = %+v", list)
	}
	if list := f.directions(t); len(list.Items) != 2 {
		t.Fatalf("all = %+v", list)
	}
	if got := set("activate", first); !got.Active || len(got.Log) != 3 || !got.Log[2].Active {
		t.Fatalf("activate = %+v", got)
	}
	if text := f.success(t, "", "direction", "show", first, "--project", "ply"); !strings.Contains(text, " deactivated\n") || !strings.Contains(text, "Status: active\n") {
		t.Fatalf("show text = %s", text)
	}
	_, err = f.run("", "direction", "activate", "20261104-00000000", "--project", "ply")
	requireBacklogClass(t, err, backlog.ClassItemNotFound)
}

func TestBacklogDirectionCommandsRefuseInvalidArguments(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	for _, args := range [][]string{
		{"direction", "add", "--name", "Name"},
		{"direction", "add", "--project", "ply"},
		{"direction", "add", "--project", "ply", "--name", "Two\nlines"},
		{"direction", "add", "--project", "ply", "--name", "Name", "--example", ""},
		{"direction", "add", "--project", "ply", "--name", "Name", "--format", "yaml"},
		{"direction", "show", "--project", "ply"},
		{"direction", "show", "bad", "--project", "ply"},
		{"direction", "activate", "--project", "ply"},
		{"direction", "take", "--project", "ply"},
	} {
		_, err := f.run("Text", args...)
		requireBacklogClass(t, err, backlog.ClassInvalidArguments)
	}
	_, err := f.run("", "direction", "add", "--project", "ply", "--name", "Name")
	requireBacklogClass(t, err, backlog.ClassInvalidArguments)
	if _, err := os.Stat(filepath.Join(f.roots["ply"], "data", "backlog-directions")); !os.IsNotExist(err) {
		t.Fatalf("directions directory = %v", err)
	}
}

func TestBacklogItemDirectionsAreReplacedFilteredAndShownInEveryView(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	flags := []string{"--project", "ply", "--format", "json"}
	addItem := func(title string) string {
		return decodeBacklogItem(t, f.success(t, "details", append([]string{"add", "--no-repo", "--agent", backlogTestAgent, "--title", title}, flags...)...)).ID
	}
	addDirection := func(name string) string {
		return decodeBacklogDirection(t, f.success(t, "Text", append([]string{"direction", "add", "--name", name}, flags...)...)).ID
	}
	item, other := addItem("Item"), addItem("Other")
	a, b, inactive := addDirection("A"), addDirection("B"), addDirection("Inactive")
	f.success(t, "", "direction", "deactivate", inactive, "--project", "ply")
	shown := func(id string) []string {
		t.Helper()
		raw := f.success(t, "", append([]string{"show", id}, flags...)...)
		if !strings.Contains(raw, `"directions": [`) {
			t.Fatalf("show without directions: %s", raw)
		}
		return decodeBacklogItem(t, raw).Directions
	}
	if got := shown(item); got == nil || len(got) != 0 {
		t.Fatalf("new item directions = %q", got)
	}

	set := decodeBacklogItem(t, f.success(t, "", append([]string{"directions", item, b, a}, flags...)...))
	if !slices.Equal(set.Directions, []string{b, a}) {
		t.Fatalf("directions = %+v", set)
	}
	for _, args := range [][]string{{"directions", item, inactive}, {"directions", item, "20261104-0000ffff"}, {"directions", item}, {"directions", item, a, "--clear"}, {"directions", item, a, a}} {
		_, err := f.run("", append(args, flags...)...)
		requireBacklogClass(t, err, backlog.ClassInvalidArguments)
	}
	f.success(t, "", "direction", "deactivate", a, "--project", "ply")
	if got := shown(item); !slices.Equal(got, []string{b, a}) {
		t.Fatalf("after deactivation = %q", got)
	}

	listed := decodeBacklogList(t, f.success(t, "", append([]string{"list", "--direction", a}, flags...)...))
	if len(listed.Items) != 1 || listed.Items[0].ID != item || !slices.Equal(listed.Items[0].Directions, []string{b, a}) {
		t.Fatalf("list --direction = %+v", listed)
	}
	all := decodeBacklogList(t, f.success(t, "", append([]string{"list"}, flags...)...))
	for _, summary := range all.Items {
		if summary.Directions == nil {
			t.Fatalf("list item without directions: %+v", summary)
		}
	}
	_, err := f.run("", append([]string{"list", "--direction", "bad"}, flags...)...)
	requireBacklogClass(t, err, backlog.ClassInvalidArguments)

	var export struct {
		Items []backlog.Item `json:"items"`
	}
	raw := f.success(t, "", append([]string{"export"}, flags...)...)
	if err := json.Unmarshal([]byte(raw), &export); err != nil || len(export.Items) != 2 {
		t.Fatalf("export = %s, %v", raw, err)
	}
	for _, exported := range export.Items {
		want := map[string][]string{item: {b, a}, other: {}}[exported.ID]
		if exported.Directions == nil || !slices.Equal(exported.Directions, want) {
			t.Fatalf("exported %s directions = %q, want %q", exported.ID, exported.Directions, want)
		}
	}
	if text := f.success(t, "", "show", item, "--project", "ply"); !strings.Contains(text, "directions: "+b+", "+a+"\n") {
		t.Fatalf("show text = %s", text)
	}

	if cleared := decodeBacklogItem(t, f.success(t, "", append([]string{"directions", item, "--clear"}, flags...)...)); len(cleared.Directions) != 0 {
		t.Fatalf("cleared = %+v", cleared)
	}
	if got := shown(item); got == nil || len(got) != 0 {
		t.Fatalf("directions after clear = %q", got)
	}
	if listed := decodeBacklogList(t, f.success(t, "", append([]string{"list", "--direction", a}, flags...)...)); len(listed.Items) != 0 {
		t.Fatalf("list after clear = %+v", listed)
	}
}

func TestPlannerStartAndBacklogRoundNameTheActiveDirections(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	without, err := runPlanAgent(t, d, "planner", "--project", "a", "--print-prompt")
	if err != nil || strings.Contains(without, "directions") {
		t.Fatalf("prompt without directions = %s, %v", without, err)
	}
	text, err := backlogRoundText(workspace.SystemDependenciesAt(root), "a", "20261104-47530e79")
	if err != nil || text != "Ta backlogsak 20261104-47530e79 fra køen etter ply-backlog-review, Woken with a backlog item" {
		t.Fatalf("round without directions = %q, %v", text, err)
	}

	add := func(stdin, name string) string {
		t.Helper()
		out, err := runProjectBacklog(t, stdin, "direction", "add", "--project", "a", "--name", name, "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		return decodeBacklogDirection(t, out).ID
	}
	add("Agents finish work alone.\nMore detail.\n", "Fewer manual steps")
	inactive := add("Hidden", "Inactive")
	add("\n  Faster start  \n", "Speed")
	if _, err := runProjectBacklog(t, "", "direction", "deactivate", inactive, "--project", "a"); err != nil {
		t.Fatal(err)
	}

	// Directions added in the same second have no order among them.
	lines := []string{"\n- Fewer manual steps: Agents finish work alone.", "\n- Speed: Faster start"}
	prompt, err := runPlanAgent(t, d, "planner", "--project", "a", "--print-prompt")
	if err != nil {
		t.Fatal(err)
	}
	const header = "Follow the ply-backlog-review skill at start or with no selected work.\nPrioritize by the project's active directions:"
	text, err = backlogRoundText(workspace.SystemDependenciesAt(root), "a", "20261104-47530e79")
	const round = "Ta backlogsak 20261104-47530e79 fra køen etter ply-backlog-review, Woken with a backlog item\nPrioriter etter prosjektets aktive utviklingsmål:"
	for _, order := range [][]string{lines, {lines[1], lines[0]}} {
		joined := strings.Join(order, "")
		if strings.Contains(prompt, header+joined+"\nRepository-specific instructions.") {
			if err != nil || text != round+joined {
				t.Fatalf("round = %q, %v; want %q", text, err, round+joined)
			}
			return
		}
	}
	t.Fatalf("prompt = %s; want %q with %q", prompt, header, lines)
}
