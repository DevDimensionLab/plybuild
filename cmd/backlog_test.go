package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

type backlogFixture struct {
	roots     map[string]string
	workspace string
}

const backlogTestAgent = "ply-planner"

func newBacklogFixture(t *testing.T, projects ...string) backlogFixture {
	t.Helper()
	f := backlogFixture{roots: map[string]string{}, workspace: t.TempDir()}
	definitions := workspacedef.Definitions{FormatVersion: 1}
	for _, project := range projects {
		f.roots[project] = t.TempDir()
		definitions.Projects = append(definitions.Projects, workspacedef.Project{
			ID: project, Name: project, Wrapper: ".",
			Repos: []workspacedef.Repo{{ID: "code", Path: "code"}},
			Agents: []workspacedef.Agent{
				{Name: backlogTestAgent, Repo: "code", Role: "planner", Work: "standard"},
				{Name: "other", Repo: "code", Role: "planner", Work: "standard"},
				{Name: project + "-only", Repo: "code", Role: "planner", Work: "standard"},
			},
		})
	}
	raw, err := json.Marshal(definitions)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.workspace, workspace.DefinitionsFile), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// show stands in for workspace.ShowProject so the real data path resolution runs.
func (f backlogFixture) show(id workspace.ProjectID) (workspace.ProjectResult, error) {
	if root, ok := f.roots[string(id)]; ok {
		return workspace.ProjectResult{Workspace: f.workspace, Project: workspace.ProjectRecord{ID: id, Wrapper: root}}, nil
	}
	return workspace.ProjectResult{}, &workspace.ProjectError{Class: workspace.ErrorProjectNotFound, Detail: "project " + string(id) + " is not registered in Ply workspace /ws"}
}

func (f backlogFixture) run(stdin string, args ...string) (string, error) {
	command := newBacklogCommandWithDirectory(backlogDirectory(f.show))
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

func (f backlogFixture) success(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	out, err := f.run(stdin, args...)
	if err != nil {
		t.Fatalf("backlog %v: %v", args, err)
	}
	return out
}

func snapshotTree(t *testing.T, roots map[string]string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				out[path] = "dir"
				return nil
			}
			b, err := os.ReadFile(path)
			out[path] = string(b)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func decodeBacklogItem(t *testing.T, raw string) backlog.Item {
	t.Helper()
	var item backlog.Item
	if err := json.Unmarshal([]byte(raw), &item); err != nil {
		t.Fatalf("invalid item JSON %q: %v", raw, err)
	}
	return item
}

type backlogListOutput struct {
	Project string                `json:"project"`
	Items   []backlog.Summary     `json:"items"`
	Invalid []backlog.InvalidFile `json:"invalid"`
}

func decodeBacklogList(t *testing.T, raw string) backlogListOutput {
	t.Helper()
	var list backlogListOutput
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		t.Fatalf("invalid list JSON %q: %v", raw, err)
	}
	return list
}

func TestBacklogListWithoutDirectoryIsEmptyAndCreatesNothing(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	out := f.success(t, "", "list", "--project", "ply", "--format", "json")
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["project"]) != `"ply"` || string(raw["items"]) != "[]" || string(raw["invalid"]) != "[]" || len(raw) != 3 {
		t.Fatalf("list = %s", out)
	}
	if _, err := os.Stat(filepath.Join(f.roots["ply"], "data", "backlog")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("list created backlog directory: %v", err)
	}
}

func TestBacklogAddShowNoteListUseSelectedProjectRoot(t *testing.T) {
	f := newBacklogFixture(t, "ply", "other")
	text := "  a\n\n## b\n---\n"
	added := f.success(t, text, "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "  Scheduler: kjør nattlig opprydding ", "--format", "json")
	item := decodeBacklogItem(t, added)
	if item.Title != "Scheduler: kjør nattlig opprydding" || item.Text != text || item.Status != backlog.StatusOpen || len(item.Notes) != 0 {
		t.Fatalf("added item = %#v", item)
	}
	file, err := os.ReadFile(filepath.Join(f.roots["ply"], "data", "backlog", item.ID+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if added != string(file) {
		t.Fatalf("add stdout differs from item file:\n%s\n%s", added, file)
	}
	if shown := f.success(t, "", "show", "--project", "ply", item.ID, "--format", "json"); shown != string(file) {
		t.Fatalf("show = %s, want %s", shown, file)
	}
	if _, err := os.Stat(filepath.Join(f.roots["other"], "data", "backlog")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("add wrote outside selected project: %v", err)
	}
	if other := decodeBacklogList(t, f.success(t, "", "list", "--project", "other", "--format", "json")); other.Project != "other" || len(other.Items) != 0 {
		t.Fatalf("other list = %#v", other)
	}

	first := decodeBacklogItem(t, f.success(t, "første\n", "note", "--project", "ply", item.ID, "--format", "json"))
	second := f.success(t, "andre", "note", "--project", "ply", item.ID, "--format", "json")
	noted := decodeBacklogItem(t, second)
	if len(first.Notes) != 1 || len(noted.Notes) != 2 || noted.Notes[0].Text != "første\n" || noted.Notes[1].Text != "andre" ||
		noted.Text != item.Text || noted.CreatedAt != item.CreatedAt || noted.Title != item.Title {
		t.Fatalf("noted item = %#v", noted)
	}
	if file, _ := os.ReadFile(filepath.Join(f.roots["ply"], "data", "backlog", item.ID+".json")); second != string(file) {
		t.Fatalf("note stdout differs from item file:\n%s\n%s", second, file)
	}
	list := decodeBacklogList(t, f.success(t, "", "list", "--project", "ply", "--format", "json"))
	want := []backlog.Summary{{ID: item.ID, Title: item.Title, CreatedAt: item.CreatedAt, UpdatedAt: noted.Notes[1].At, NoteCount: 2, Status: backlog.StatusOpen, Agent: backlogTestAgent}}
	if list.Project != "ply" || !reflect.DeepEqual(list.Items, want) || len(list.Invalid) != 0 {
		t.Fatalf("list = %#v", list)
	}
}

func TestBacklogTextFormatIsDefault(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	if out := f.success(t, "", "list", "--project", "ply"); out != "No backlog items in project ply.\n" {
		t.Fatalf("empty list text = %q", out)
	}
	item := decodeBacklogItem(t, f.success(t, "Tekst\n", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "Tittel", "--format", "json"))
	f.success(t, "Note\n", "note", "--project", "ply", item.ID)
	shown := f.success(t, "", "show", "--project", "ply", item.ID)
	noted := decodeBacklogItem(t, f.success(t, "", "show", "--project", "ply", item.ID, "--format", "json"))
	wantShow := item.ID + "  Tittel\nCreated: " + item.CreatedAt + "\nStatus: open\nagent: " + backlogTestAgent + "\n\nTekst\n\nNote 1 " + noted.Notes[0].At + ":\nNote\n"
	if shown != wantShow {
		t.Fatalf("show text = %q, want %q", shown, wantShow)
	}
	if listed := f.success(t, "", "list", "--project", "ply"); listed != item.ID+"  "+noted.Notes[0].At+"  1 notes  open  Tittel  agent: "+backlogTestAgent+"\n" {
		t.Fatalf("list text = %q", listed)
	}
	wantDone := strings.Replace(wantShow, "Status: open\n", "Status: done\n", 1)
	if done := f.success(t, "", "status", "--project", "ply", "--value", "done", item.ID); done != wantDone {
		t.Fatalf("status text = %q, want %q", done, wantDone)
	}
	if listed := f.success(t, "", "list", "--project", "ply"); listed != item.ID+"  "+noted.Notes[0].At+"  1 notes  done  Tittel  agent: "+backlogTestAgent+"\n" {
		t.Fatalf("done list text = %q", listed)
	}
	if listed := f.success(t, "", "list", "--project", "ply", "--status", "open"); listed != "No open backlog items in project ply.\n" {
		t.Fatalf("empty filtered list text = %q", listed)
	}
}

func TestBacklogJSONOutputContainsStatusAndNoReady(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	added := f.success(t, "Tekst\n", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "Tittel", "--format", "json")
	item := decodeBacklogItem(t, added)
	noted := f.success(t, "Note\n", "note", "--project", "ply", item.ID, "--format", "json")
	shown := f.success(t, "", "show", "--project", "ply", item.ID, "--format", "json")
	status := f.success(t, "", "status", "--project", "ply", "--value", "open", item.ID, "--format", "json")
	for name, out := range map[string]string{"add": added, "note": noted, "show": shown, "status": status} {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["ready"]; ok || string(raw["status"]) != `"open"` {
			t.Fatalf("%s output = %s", name, out)
		}
	}
	var list struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(f.success(t, "", "list", "--project", "ply", "--format", "json")), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Items) != 1 || string(list.Items[0]["status"]) != `"open"` {
		t.Fatalf("list items = %v", list.Items)
	}
	if _, ok := list.Items[0]["ready"]; ok {
		t.Fatalf("list item has ready: %v", list.Items[0])
	}
}

func TestBacklogStatusSetsEveryValueAndRepeatsWithoutWriting(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	item := decodeBacklogItem(t, f.success(t, "Tekst\n", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "Tittel", "--format", "json"))
	f.success(t, "Note\n", "note", "--project", "ply", item.ID)
	path := filepath.Join(f.roots["ply"], "data", "backlog", item.ID+".json")
	before := decodeBacklogItem(t, f.success(t, "", "show", "--project", "ply", item.ID, "--format", "json"))
	for _, step := range []struct {
		value backlog.Status
		write bool
	}{
		{backlog.StatusOpen, false},
		{backlog.StatusDone, true}, {backlog.StatusDone, false},
		{backlog.StatusOpen, true}, {backlog.StatusOpen, false},
	} {
		file, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		out := f.success(t, "", "status", "--project", "ply", "--value", string(step.value), item.ID, "--format", "json")
		if shown := f.success(t, "", "show", "--project", "ply", item.ID, "--format", "json"); out != shown {
			t.Fatalf("status %s stdout = %s, want show %s", step.value, out, shown)
		}
		got := decodeBacklogItem(t, out)
		want := before
		want.Status = step.value
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("status %s item = %#v, want %#v", step.value, got, want)
		}
		after, _ := os.ReadFile(path)
		afterInfo, _ := os.Stat(path)
		if step.write && out != string(after) {
			t.Fatalf("status %s file = %s, want %s", step.value, after, out)
		}
		if !step.write && (string(after) != string(file) || !afterInfo.ModTime().Equal(info.ModTime())) {
			t.Fatalf("no-op status %s rewrote the item file", step.value)
		}
	}
}

func TestBacklogNoteKeepsEveryStatus(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	item := decodeBacklogItem(t, f.success(t, "Tekst\n", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "Tittel", "--format", "json"))
	for _, status := range []backlog.Status{backlog.StatusDone, backlog.StatusOpen} {
		f.success(t, "", "status", "--project", "ply", "--value", string(status), item.ID)
		noted := decodeBacklogItem(t, f.success(t, "Note\n", "note", "--project", "ply", item.ID, "--format", "json"))
		if noted.Status != status {
			t.Fatalf("note changed status %s to %s", status, noted.Status)
		}
	}
}

func TestBacklogListFiltersByStatusAndKeepsInvalidFiles(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	ids := map[backlog.Status]string{}
	for _, status := range []backlog.Status{backlog.StatusOpen, backlog.StatusDone} {
		item := decodeBacklogItem(t, f.success(t, "x", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", string(status), "--format", "json"))
		f.success(t, "", "status", "--project", "ply", "--value", string(status), item.ID)
		ids[status] = item.ID
	}
	writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), "20261103-0badf00d", "{")

	all := decodeBacklogList(t, f.success(t, "", "list", "--project", "ply", "--format", "json"))
	if len(all.Items) != len(ids) || len(all.Invalid) != 1 {
		t.Fatalf("unfiltered list = %#v", all)
	}
	for status, id := range ids {
		list := decodeBacklogList(t, f.success(t, "", "list", "--project", "ply", "--status", string(status), "--format", "json"))
		if list.Project != "ply" || len(list.Items) != 1 || list.Items[0].ID != id || list.Items[0].Status != status ||
			len(list.Invalid) != 1 || list.Invalid[0].File != "20261103-0badf00d.json" {
			t.Fatalf("list --status %s = %#v", status, list)
		}
		text := f.success(t, "", "list", "--project", "ply", "--status", string(status))
		if !strings.HasPrefix(text, id+"  ") || strings.Count(text, "\n") != 2 || !strings.Contains(text, "invalid: 20261103-0badf00d.json: ") {
			t.Fatalf("list text --status %s = %q", status, text)
		}
	}
}

func TestBacklogItemWithoutValidStatusIsInvalidAndNeverRewritten(t *testing.T) {
	const id = "20261104-47530e79"
	for name, status := range map[string]string{
		"missing":              "",
		"null":                 "  \"status\": null,\n",
		"unknown":              "  \"status\": \"closed\",\n",
		"removed ready status": "  \"status\": \"ready\",\n",
		"legacy ready":         "  \"ready\": true,\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newBacklogFixture(t, "ply")
			contents := "{\n  \"id\": \"" + id + "\",\n  \"title\": \"Gammel\",\n  \"text\": \"tekst\\n\",\n  \"created_at\": \"2026-11-04T10:00:00Z\",\n" + status + "  \"notes\": []\n}\n"
			path := writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), id, contents)
			for _, args := range [][]string{
				{"list", "--project", "ply", "--format", "json"},
				{"list", "--project", "ply", "--status", "open", "--format", "json"},
			} {
				list := decodeBacklogList(t, f.success(t, "", args...))
				if len(list.Items) != 0 || len(list.Invalid) != 1 || list.Invalid[0].File != id+".json" {
					t.Fatalf("backlog %v = %#v", args, list)
				}
			}
			for _, args := range [][]string{
				{"show", "--project", "ply", id},
				{"note", "--project", "ply", id},
				{"status", "--project", "ply", "--value", "open", id},
			} {
				if out, err := f.run("x", args...); err == nil || out != "" || !strings.HasPrefix(err.Error(), backlog.ClassItemInvalid+": ") {
					t.Fatalf("backlog %v: stdout=%q err=%v", args, out, err)
				}
			}
			if file, _ := os.ReadFile(path); string(file) != contents {
				t.Fatalf("invalid file rewritten: %s", file)
			}
		})
	}
}

func TestBacklogRemovedReadyCommandIsRejected(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	item := decodeBacklogItem(t, f.success(t, "x", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "T", "--format", "json"))
	before := snapshotTree(t, f.roots)
	// Nested as under RootCmd, where Cobra does not report unknown subcommands itself.
	parent := &cobra.Command{Use: "ply"}
	parent.AddCommand(newBacklogCommandWithDirectory(backlogDirectory(f.show)))
	parent.SilenceUsage, parent.SilenceErrors = true, true
	for _, args := range [][]string{
		{"backlog", "ready", "--project", "ply", "--value", "true", item.ID},
		{"backlog", "ready", item.ID},
	} {
		var stdout bytes.Buffer
		parent.SetOut(&stdout)
		parent.SetErr(&bytes.Buffer{})
		parent.SetArgs(args)
		if err := parent.Execute(); err == nil || stdout.Len() != 0 || !strings.HasPrefix(err.Error(), backlog.ClassInvalidArguments+": ") {
			t.Fatalf("%v: stdout=%q err=%v", args, stdout.String(), err)
		}
	}
	if after := snapshotTree(t, f.roots); !reflect.DeepEqual(after, before) {
		t.Fatalf("files changed:\nbefore %v\nafter  %v", before, after)
	}
}

func TestBacklogInvalidItemFileIsListedAndRejectedByShow(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	item := decodeBacklogItem(t, f.success(t, "gyldig\n", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "Gyldig", "--format", "json"))
	if err := os.WriteFile(filepath.Join(f.roots["ply"], "data", "backlog", "20261103-0badf00d.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	list := decodeBacklogList(t, f.success(t, "", "list", "--project", "ply", "--format", "json"))
	if len(list.Items) != 1 || list.Items[0].ID != item.ID || len(list.Invalid) != 1 || list.Invalid[0].File != "20261103-0badf00d.json" {
		t.Fatalf("list = %#v", list)
	}
	if text := f.success(t, "", "list", "--project", "ply"); !strings.Contains(text, "invalid: 20261103-0badf00d.json: ") {
		t.Fatalf("list text = %q", text)
	}
	if _, err := f.run("", "show", "--project", "ply", "20261103-0badf00d"); err == nil || !strings.HasPrefix(err.Error(), backlog.ClassItemInvalid+": ") {
		t.Fatalf("show invalid = %v", err)
	}
}

func TestBacklogRejectedInputWritesNothing(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	item := decodeBacklogItem(t, f.success(t, "eksisterende\n", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "Eksisterende", "--format", "json"))
	before := snapshotTree(t, f.roots)
	tests := []struct {
		name  string
		stdin string
		args  []string
		class string
	}{
		{"empty text", "", []string{"add", "--agent", backlogTestAgent, "--project", "ply", "--title", "T"}, backlog.ClassInvalidArguments},
		{"blank text", " \n\t", []string{"add", "--agent", backlogTestAgent, "--project", "ply", "--title", "T"}, backlog.ClassInvalidArguments},
		{"too large text", strings.Repeat("x", 64*1024+1), []string{"add", "--agent", backlogTestAgent, "--project", "ply", "--title", "T"}, backlog.ClassInvalidArguments},
		{"invalid UTF-8", "\xff\n", []string{"add", "--agent", backlogTestAgent, "--project", "ply", "--title", "T"}, backlog.ClassInvalidArguments},
		{"multiline title", "tekst", []string{"add", "--agent", backlogTestAgent, "--project", "ply", "--title", "a\nb"}, backlog.ClassInvalidArguments},
		{"missing title", "tekst", []string{"add", "--agent", backlogTestAgent, "--project", "ply"}, backlog.ClassInvalidArguments},
		{"blank note", "  ", []string{"note", "--project", "ply", item.ID}, backlog.ClassInvalidArguments},
		{"unknown item note", "tekst", []string{"note", "--project", "ply", "20261104-00000000"}, backlog.ClassItemNotFound},
		{"unknown item show", "", []string{"show", "--project", "ply", "20261104-00000000"}, backlog.ClassItemNotFound},
		{"invalid item id", "", []string{"show", "--project", "ply", "../x"}, backlog.ClassInvalidArguments},
		{"unknown project add", "tekst", []string{"add", "--agent", backlogTestAgent, "--project", "ghost", "--title", "T"}, string(workspace.ErrorProjectNotFound)},
		{"unknown project list", "", []string{"list", "--project", "ghost"}, string(workspace.ErrorProjectNotFound)},
		{"missing project", "", []string{"list"}, backlog.ClassInvalidArguments},
		{"bad format", "", []string{"list", "--project", "ply", "--format", "yaml"}, backlog.ClassInvalidArguments},
		{"unknown flag", "", []string{"list", "--project", "ply", "--ready"}, backlog.ClassInvalidArguments},
		{"unknown status filter", "", []string{"list", "--project", "ply", "--status", "closed"}, backlog.ClassInvalidArguments},
		{"empty status filter", "", []string{"list", "--project", "ply", "--status="}, backlog.ClassInvalidArguments},
		{"uppercase status filter", "", []string{"list", "--project", "ply", "--status", "Ready"}, backlog.ClassInvalidArguments},
		{"missing item id", "tekst", []string{"note", "--project", "ply"}, backlog.ClassInvalidArguments},
		{"extra argument", "", []string{"list", "--project", "ply", "x"}, backlog.ClassInvalidArguments},
		{"status missing value", "", []string{"status", "--project", "ply", item.ID}, backlog.ClassInvalidArguments},
		{"status empty value", "", []string{"status", "--project", "ply", "--value=", item.ID}, backlog.ClassInvalidArguments},
		{"status uppercase value", "", []string{"status", "--project", "ply", "--value=Done", item.ID}, backlog.ClassInvalidArguments},
		{"status unknown value", "", []string{"status", "--project", "ply", "--value=closed", item.ID}, backlog.ClassInvalidArguments},
		{"status old boolean value", "", []string{"status", "--project", "ply", "--value=true", item.ID}, backlog.ClassInvalidArguments},
		{"status extra argument", "", []string{"status", "--project", "ply", "--value", "done", item.ID, "x"}, backlog.ClassInvalidArguments},
		{"status missing item id", "", []string{"status", "--project", "ply", "--value", "done"}, backlog.ClassInvalidArguments},
		{"status invalid item id", "", []string{"status", "--project", "ply", "--value", "done", "../x"}, backlog.ClassInvalidArguments},
		{"status unknown item", "", []string{"status", "--project", "ply", "--value", "done", "20261104-00000000"}, backlog.ClassItemNotFound},
		{"status unknown project", "", []string{"status", "--project", "ghost", "--value", "done", item.ID}, string(workspace.ErrorProjectNotFound)},
		{"status bare value flag", "", []string{"status", "--project", "ply", "--value", item.ID}, backlog.ClassInvalidArguments},
		{"status on show", "", []string{"show", "--project", "ply", "--status", "done", item.ID}, backlog.ClassInvalidArguments},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out, err := f.run(test.stdin, test.args...)
			if err == nil || out != "" || !strings.HasPrefix(err.Error(), test.class+": ") || strings.Contains(err.Error(), "\n") {
				t.Fatalf("stdout=%q err=%v, want class %s", out, err, test.class)
			}
			for _, root := range f.roots {
				if strings.Contains(err.Error(), root) {
					t.Fatalf("error leaks project root: %v", err)
				}
			}
			if after := snapshotTree(t, f.roots); !reflect.DeepEqual(after, before) {
				t.Fatalf("files changed:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

func TestBacklogStatusValuesAreValidatedBeforeProjectLookup(t *testing.T) {
	resolved := false
	command := newBacklogCommandWithDirectory(func(string) (backlogPaths, error) {
		resolved = true
		return backlogPaths{}, &workspace.ProjectError{Class: workspace.ErrorProjectNotFound, Detail: "project ghost is not registered"}
	})
	command.SilenceUsage, command.SilenceErrors = true, true
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"status", "--project", "ghost", "20261104-47530e79"}, "--value must be open or done"},
		{[]string{"status", "--project", "ghost", "--value", "true", "20261104-47530e79"}, "--value must be open or done"},
		{[]string{"status", "--project", "ghost", "--value", "", "20261104-47530e79"}, "--value must be open or done"},
		{[]string{"list", "--project", "ghost", "--status", "closed"}, "--status must be open or done"},
		{[]string{"list", "--project", "ghost", "--status", ""}, "--status must be open or done"},
	} {
		command.SetArgs(test.args)
		if err := command.Execute(); err == nil || err.Error() != backlog.ClassInvalidArguments+": "+test.want {
			t.Fatalf("backlog %v: err = %v", test.args, err)
		}
	}
	if resolved {
		t.Fatal("project resolved before status was validated")
	}
}

func TestBacklogFlagErrorsDoNotRepeatFlagInput(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	for _, args := range [][]string{
		{"list", "--project", "ply", "--secret=/abs/hemmelig-tekst"},
		{"add", "--project", "ply", "--title"},
		{"list", "--project", "ply", "-/abs/hemmelig-tekst"},
	} {
		if _, err := f.run("", args...); err == nil || err.Error() != backlog.ClassInvalidArguments+": invalid flag" {
			t.Fatalf("backlog %v: err = %v", args, err)
		}
	}
}

func TestBacklogDirectoryUsesProjectDataPathAndHidesWorkspacePaths(t *testing.T) {
	wrapper := t.TempDir()
	show := func(id workspace.ProjectID) (workspace.ProjectResult, error) {
		switch id {
		case "ply":
			return workspace.ProjectResult{Workspace: "/ws", Project: workspace.ProjectRecord{ID: "ply", Wrapper: wrapper}}, nil
		case "broken":
			return workspace.ProjectResult{}, &workspace.ProjectError{Class: workspace.ErrorWorkspaceNotFound, Detail: "no Ply workspace contains /secret/cwd"}
		}
		return workspace.ProjectResult{}, &workspace.ProjectError{Class: workspace.ErrorProjectNotFound, Detail: "project " + string(id) + " is not registered in Ply workspace /ws"}
	}
	resolve := backlogDirectory(show)
	if paths, err := resolve("ply"); err != nil || paths.directory != filepath.Join(wrapper, "data", "backlog") ||
		paths.archive != filepath.Join(wrapper, "data", "backlog-archive") || paths.wrapper != wrapper {
		t.Fatalf("resolve ply = %+v, %v", paths, err)
	}
	if _, err := resolve("ghost"); err == nil || err.Error() != "workspace_project_not_found: project ghost is not registered" {
		t.Fatalf("resolve ghost = %v", err)
	}
	if _, err := resolve("broken"); err == nil || err.Error() != "workspace_not_found: could not resolve project broken" {
		t.Fatalf("resolve broken = %v", err)
	}
	if _, err := resolve("Not Valid"); err == nil || !strings.HasPrefix(err.Error(), backlog.ClassInvalidArguments+": ") {
		t.Fatalf("resolve invalid id = %v", err)
	}
}

// writeBacklogItem places an existing item file the way an earlier Ply wrote it.
func writeBacklogItem(t *testing.T, directory, id, contents string) string {
	t.Helper()
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, id+".json")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBacklogCommandsUseConfiguredDataPath(t *testing.T) {
	const existingID = "20261101-0a0b0c0d"
	const existing = `{
  "id": "20261101-0a0b0c0d",
  "title": "Eksisterende",
  "text": "Tekst æøå\n",
  "created_at": "2026-11-01T10:00:00Z",
  "status": "open",
  "notes": [
    {
      "at": "2026-11-02T10:00:00Z",
      "text": "Notat"
    }
  ]
}
`
	for _, effective := range []string{"data/backlog"} {
		t.Run("data-path="+effective, func(t *testing.T) {
			f := newBacklogFixture(t, "ply", "empty")
			directory := filepath.Join(f.roots["ply"], filepath.FromSlash(effective))
			path := writeBacklogItem(t, directory, existingID, existing)

			if out := f.success(t, "", "show", "--project", "ply", existingID, "--format", "json"); out != existing {
				t.Fatalf("show = %s", out)
			}
			list := decodeBacklogList(t, f.success(t, "", "list", "--project", "ply", "--format", "json"))
			want := []backlog.Summary{{ID: existingID, Title: "Eksisterende", CreatedAt: "2026-11-01T10:00:00Z", UpdatedAt: "2026-11-02T10:00:00Z", NoteCount: 1, Status: backlog.StatusOpen}}
			if !reflect.DeepEqual(list.Items, want) || len(list.Invalid) != 0 {
				t.Fatalf("list = %#v", list)
			}
			if file, _ := os.ReadFile(path); string(file) != existing {
				t.Fatalf("read changed item file: %s", file)
			}

			noted := decodeBacklogItem(t, f.success(t, "Nytt", "note", "--project", "ply", existingID, "--format", "json"))
			if noted.ID != existingID || noted.Text != "Tekst æøå\n" || noted.Status != backlog.StatusOpen || len(noted.Notes) != 2 || noted.Notes[0].Text != "Notat" || noted.Notes[1].Text != "Nytt" {
				t.Fatalf("noted = %#v", noted)
			}
			done := decodeBacklogItem(t, f.success(t, "", "status", "--project", "ply", "--value", "done", existingID, "--format", "json"))
			if done.Status != backlog.StatusDone || len(done.Notes) != 2 {
				t.Fatalf("done = %#v", done)
			}
			if file, _ := os.ReadFile(path); !strings.Contains(string(file), "\"status\": \"done\"") || strings.Contains(string(file), `"status": "open"`) {
				t.Fatalf("status file = %s", file)
			}

			emptyRoot := f.roots["empty"]
			if out := f.success(t, "", "list", "--project", "empty"); out != "No backlog items in project empty.\n" {
				t.Fatalf("empty list = %q", out)
			}
			if entries, err := os.ReadDir(emptyRoot); err != nil || len(entries) != 0 {
				t.Fatalf("list created %v, %v", entries, err)
			}
			added := decodeBacklogItem(t, f.success(t, "x", "add", "--agent", backlogTestAgent, "--project", "empty", "--title", "Ny", "--format", "json"))
			if _, err := os.Stat(filepath.Join(emptyRoot, filepath.FromSlash(effective), added.ID+".json")); err != nil {
				t.Fatalf("add did not create the configured directory: %v", err)
			}
			if effective != "backlog" {
				for _, root := range []string{emptyRoot, f.roots["ply"]} {
					if _, err := os.Stat(filepath.Join(root, "backlog")); !errors.Is(err, fs.ErrNotExist) {
						t.Fatalf("default backlog directory used: %v", err)
					}
				}
			}
		})
	}
}

func TestBacklogDataPathKeepsErrors(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	directory := filepath.Join(f.roots["ply"], "data", "backlog")
	writeBacklogItem(t, directory, "20261103-0badf00d", "{")

	if _, err := f.run("", "list", "--project", "ghost"); err == nil || err.Error() != "workspace_project_not_found: project ghost is not registered" {
		t.Fatalf("unknown project = %v", err)
	}
	if _, err := f.run("", "show", "--project", "ply", "not-an-id"); err == nil || err.Error() != backlog.ClassInvalidArguments+": invalid item id" {
		t.Fatalf("invalid id = %v", err)
	}
	if _, err := f.run("", "show", "--project", "ply", "20261103-0badf00d"); err == nil || !strings.HasPrefix(err.Error(), backlog.ClassItemInvalid+": ") {
		t.Fatalf("unreadable item = %v", err)
	}
	list := decodeBacklogList(t, f.success(t, "", "list", "--project", "ply", "--format", "json"))
	if len(list.Invalid) != 1 || list.Invalid[0].File != "20261103-0badf00d.json" {
		t.Fatalf("list = %#v", list)
	}
}

func TestBacklogRejectsDataPathOutsideWrapperBeforeAccess(t *testing.T) {
	outside := t.TempDir()
	for _, name := range []string{"symlink"} {
		t.Run(name, func(t *testing.T) {
			f := newBacklogFixture(t, "ply")
			if err := os.Symlink(outside, filepath.Join(f.roots["ply"], "data")); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{
				{"list", "--project", "ply"},
				{"add", "--agent", backlogTestAgent, "--project", "ply", "--title", "t"},
				{"note", "--project", "ply", "20261104-47530e79"},
				{"status", "--project", "ply", "--value", "done", "20261104-47530e79"},
			} {
				_, err := f.run("x", args...)
				if err == nil || !strings.HasPrefix(err.Error(), string(workspace.ErrorProjectPath)+": ") || strings.Contains(err.Error(), outside) || strings.Contains(err.Error(), f.roots["ply"]) {
					t.Fatalf("backlog %v: err = %v", args, err)
				}
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("outside touched: %v, %v", entries, err)
			}
		})
	}
}

func TestBacklogAddRequiresDefinedAgent(t *testing.T) {
	f := newBacklogFixture(t, "ply", "neighbor")
	source := filepath.Join(t.TempDir(), "spec.md")
	if err := os.WriteFile(source, []byte("spec"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct {
		name  string
		stdin string
		flags []string
	}{
		{name: "stdin", stdin: "details"},
		{name: "file", flags: []string{"--file", source}},
	} {
		t.Run(input.name, func(t *testing.T) {
			args := append([]string{"add", "--project", "ply", "--title", "Owner", "--format", "json"}, input.flags...)
			before := snapshotTree(t, f.roots)
			for _, rejected := range []struct {
				flags []string
				want  []string
			}{
				{nil, []string{"--agent", "ply agent definition list --project ply"}},
				{[]string{"--agent", ""}, []string{"--agent", "ply agent definition list --project ply"}},
				{[]string{"--agent", "undefined"}, []string{"undefined", "ply-planner", "other"}},
				{[]string{"--agent", "neighbor-only"}, []string{"unknown agent", "Valid names are other, ply-only, ply-planner"}},
			} {
				_, err := f.run(input.stdin, append(args, rejected.flags...)...)
				var failure *backlog.Error
				if !errors.As(err, &failure) || failure.Class != backlog.ClassInvalidArguments {
					t.Errorf("add %v: got %v, want backlog_invalid_arguments", rejected.flags, err)
					continue
				}
				for _, fragment := range rejected.want {
					if !strings.Contains(failure.Detail, fragment) {
						t.Errorf("add %v: error %q lacks %q", rejected.flags, failure.Detail, fragment)
					}
				}
			}
			if after := snapshotTree(t, f.roots); !reflect.DeepEqual(after, before) {
				t.Error("rejected adds changed the backlog")
			}
			item := decodeBacklogItem(t, f.success(t, input.stdin, append(args, "--agent", "ply-planner")...))
			if item.Agent != "ply-planner" {
				t.Fatalf("add stored agent %q", item.Agent)
			}
		})
	}
}

func TestBacklogAgentSetAndValidation(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	const id = "20261101-0a0b0c0d"
	writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), id,
		`{"id":"20261101-0a0b0c0d","title":"Owner","text":"details","created_at":"2026-11-01T10:00:00Z","status":"open","notes":[]}`)
	const agentJSON = `"agent": "ply-planner"`

	set := f.success(t, "", "agent", id, "ply-planner", "--project", "ply", "--format", "json")
	if !strings.Contains(set, agentJSON) {
		t.Fatalf("agent set = %s", set)
	}
	for _, args := range [][]string{{}, {"--clear"}, {""}, {"  "}, {"a\nb"}, {strings.Repeat("ø", 101)}} {
		_, err := f.run("", append([]string{"agent", id, "--project", "ply"}, args...)...)
		var failure *backlog.Error
		if !errors.As(err, &failure) || failure.Class != backlog.ClassInvalidArguments {
			t.Errorf("agent %q error = %v", args, err)
		}
	}
	_, err := f.run("", "agent", id, "--project", "ply", "undefined")
	var failure *backlog.Error
	if !errors.As(err, &failure) || failure.Class != backlog.ClassInvalidArguments ||
		!strings.Contains(failure.Detail, "ply-planner") || !strings.Contains(failure.Detail, "other") {
		t.Errorf("set undefined agent = %v", err)
	}
	if shown := f.success(t, "", "show", id, "--project", "ply", "--format", "json"); shown != set {
		t.Fatalf("show after rejected changes = %s, want %s", shown, set)
	}
	for _, args := range [][]string{{"show", id}, {"list"}} {
		if out := f.success(t, "", append(args, "--project", "ply")...); !strings.Contains(out, "agent: ply-planner") {
			t.Errorf("%v = %s", args, out)
		}
	}
	if out := f.success(t, "", "tags", id, "--clear", "--project", "ply", "--format", "json"); out != set {
		t.Fatalf("tags --clear = %s, want %s", out, set)
	}
	if help := f.success(t, "", "agent", "--help"); strings.Contains(help, "--clear") {
		t.Fatalf("agent help includes --clear: %s", help)
	}
}

func TestBacklogAddAgentAndListExactAgentWithOtherFilters(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	backlogDir := filepath.Join(f.roots["ply"], "data", "backlog")
	source := filepath.Join(t.TempDir(), "spec.md")
	if err := os.WriteFile(source, []byte("spec"), 0o600); err != nil {
		t.Fatal(err)
	}

	add := func(stdin, agent string, extra ...string) string {
		t.Helper()
		args := []string{"add", "--project", "ply", "--title", "Owner", "--format", "json", "--agent", agent}
		out := f.success(t, stdin, append(args, extra...)...)
		if !strings.Contains(out, `"agent": "`+agent+`"`) {
			t.Fatalf("add --agent = %s", out)
		}
		return decodeBacklogItem(t, out).ID
	}
	first := add("details", "ply-planner")
	file := add("", "ply-planner", "--file", source)
	caseDifferent := add("details", "other")
	for _, id := range []string{first, caseDifferent} {
		itemPath := filepath.Join(backlogDir, id+".json")
		data, err := os.ReadFile(itemPath)
		if err != nil {
			t.Fatal(err)
		}
		tagged := strings.Replace(string(data), `"status": "open",`, `"status": "done", "repos": ["ply"], "topics": ["Backlog"],`, 1)
		if id == caseDifferent {
			tagged = strings.Replace(tagged, `"agent": "other"`, `"agent": "Ply-Planner"`, 1)
		}
		if err := os.WriteFile(itemPath, []byte(tagged), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	listed := f.success(t, "", "list", "--project", "ply", "--format", "json",
		"--agent", "ply-planner", "--repo", "ply", "--status", "done", "--topic", "backlog")
	if items := decodeBacklogList(t, listed).Items; len(items) != 1 || items[0].ID != first || !strings.Contains(listed, `"agent": "ply-planner"`) {
		t.Fatalf("filtered list = %s", listed)
	}
	for _, id := range []string{first, file} {
		if out := f.success(t, "", "show", id, "--project", "ply", "--format", "json"); !strings.Contains(out, `"agent": "ply-planner"`) {
			t.Fatalf("show %s = %s", id, out)
		}
	}

	before := snapshotTree(t, f.roots)
	for _, extra := range [][]string{nil, {"--file", source}} {
		_, err := f.run("details", append([]string{"add", "--project", "ply", "--title", "Invalid", "--agent", "a\nb"}, extra...)...)
		var failure *backlog.Error
		if !errors.As(err, &failure) || failure.Class != backlog.ClassInvalidArguments {
			t.Errorf("invalid add --agent %v error = %v", extra, err)
		}
	}
	if after := snapshotTree(t, f.roots); !reflect.DeepEqual(after, before) {
		t.Fatal("invalid add wrote to the backlog")
	}
}

func TestBacklogPrioritySetClearAndValidation(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	flags := []string{"--project", "ply", "--format", "json"}
	added := f.success(t, "details", append([]string{"add", "--agent", backlogTestAgent, "--title", "Prioritize"}, flags...)...)
	id := decodeBacklogItem(t, added).ID
	if strings.Contains(added, `"priority"`) {
		t.Fatalf("new item without priority = %s", added)
	}

	for _, edge := range []string{"1", "10"} {
		if out := f.success(t, "", append([]string{"priority", id, edge}, flags...)...); !strings.Contains(out, `"priority": "`+edge+`"`) {
			t.Fatalf("priority %s = %s", edge, out)
		}
	}
	set := f.success(t, "", append([]string{"priority", id, "7"}, flags...)...)
	if !strings.Contains(set, `"priority": "7"`) {
		t.Fatalf("priority set = %s", set)
	}
	path := filepath.Join(f.roots["ply"], "data", "backlog", id+".json")
	oldTime := time.Unix(123456789, 0)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	f.success(t, "", append([]string{"priority", id, "7"}, flags...)...)
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatalf("setting the same priority rewrote the item: %v, %v", info, err)
	}
	for _, args := range [][]string{
		{"priority", id}, {"priority", id, "7", "--clear"}, {"priority", id, ""},
		{"priority", id, "0"}, {"priority", id, "11"}, {"priority", id, "07"}, {"priority", id, " 7"},
		{"priority", id, "7.0"}, {"priority", id, "+7"}, {"priority", id, "p1"}, {"priority", id, "P1"},
		{"add", "--agent", backlogTestAgent, "--title", "Invalid", "--priority", "p1"}, {"add", "--agent", backlogTestAgent, "--title", "Invalid", "--priority", "11"},
		{"list", "--priority", "0"}, {"list", "--priority", "07"}, {"list", "--priority", "p4"},
	} {
		_, err := f.run("details", append(args, flags...)...)
		var failure *backlog.Error
		if !errors.As(err, &failure) || failure.Class != backlog.ClassInvalidArguments {
			t.Errorf("%q error = %v, want invalid_arguments", args, err)
		}
	}
	if shown := f.success(t, "", append([]string{"show", id}, flags...)...); shown != set {
		t.Fatalf("show after rejected changes = %s, want %s", shown, set)
	}
	for _, change := range [][]string{{"tags", id, "--topic", "backlog"}, {"agent", id, "other"}} {
		f.success(t, "", append(change, flags...)...)
		restore := []string{change[0], id, "--clear"}
		if change[0] == "agent" {
			restore[2] = backlogTestAgent
		}
		if out := f.success(t, "", append(restore, flags...)...); out != set {
			t.Errorf("%v = %s, want %s", restore, out, set)
		}
	}
	for _, args := range [][]string{{"show", id}, {"list"}} {
		if out := f.success(t, "", append(args, "--project", "ply")...); !strings.Contains(out, "priority: 7\n") {
			t.Errorf("%v = %s", args, out)
		}
	}
	if out := f.success(t, "", append([]string{"priority", id, "--clear"}, flags...)...); out != added {
		t.Fatalf("priority --clear = %s, want %s", out, added)
	}
	if out := f.success(t, "", append([]string{"list"}, flags...)...); strings.Contains(out, `"priority"`) {
		t.Fatalf("list after clear = %s", out)
	}
}

func TestBacklogAddPriorityAndListWithAgentFilter(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	source := filepath.Join(t.TempDir(), "spec.md")
	if err := os.WriteFile(source, []byte("spec"), 0o600); err != nil {
		t.Fatal(err)
	}
	add := func(agent, priority string, extra ...string) string {
		t.Helper()
		args := []string{"add", "--project", "ply", "--title", "Prioritize", "--format", "json",
			"--agent", agent, "--priority", priority}
		out := f.success(t, "details", append(args, extra...)...)
		id := decodeBacklogItem(t, out).ID
		shown := f.success(t, "", "show", id, "--project", "ply", "--format", "json")
		if !strings.Contains(out, `"priority": "`+priority+`"`) || !strings.Contains(shown, `"priority": "`+priority+`"`) {
			t.Fatalf("add = %s, show = %s", out, shown)
		}
		return id
	}
	first := add("ply-planner", "7")
	add("ply-planner", "3", "--file", source)
	add("other", "7")

	out := f.success(t, "", "list", "--project", "ply", "--format", "json", "--agent", "ply-planner", "--priority", "7")
	items := decodeBacklogList(t, out).Items
	if len(items) != 1 || items[0].ID != first || !strings.Contains(out, `"priority": "7"`) {
		t.Fatalf("filtered list = %s", out)
	}
}

// Items stored with p1, p2 or p3 before the 1 to 10 scale are read, shown and
// found unchanged; Ply never rewrites them to the new scale.
func TestBacklogStoredLegacyPriorityIsShownUnchanged(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	const id = "20261101-0000000b"
	stored := "{\n  \"id\": \"" + id + "\",\n  \"title\": \"Old\",\n  \"text\": \"Old text\\n\",\n  \"created_at\": \"2026-11-01T10:00:00Z\",\n  \"status\": \"open\",\n  \"notes\": [],\n  \"priority\": \"p1\"\n}\n"
	path := writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), id, stored)
	flags := []string{"--project", "ply"}
	if out := f.success(t, "", append([]string{"show", id, "--format", "json"}, flags...)...); out != stored {
		t.Fatalf("show json = %s, want %s", out, stored)
	}
	for _, args := range [][]string{{"show", id}, {"list"}, {"list", "--priority", "p1"}} {
		if out := f.success(t, "", append(args, flags...)...); !strings.Contains(out, "priority: p1") {
			t.Errorf("%v = %s", args, out)
		}
	}
	list := f.success(t, "", append([]string{"list", "--format", "json"}, flags...)...)
	if items := decodeBacklogList(t, list).Items; len(items) != 1 || items[0].Priority != "p1" || !strings.Contains(list, `"priority": "p1"`) {
		t.Fatalf("list json = %s", list)
	}
	if out := f.success(t, "", append([]string{"list", "--priority", "1"}, flags...)...); strings.Contains(out, id) {
		t.Fatalf("list --priority 1 = %s", out)
	}
	if _, err := f.run("", append([]string{"priority", id, "p2"}, flags...)...); err == nil || err.Error() != backlog.ClassInvalidArguments+": priority must be 1 to 10" {
		t.Fatalf("priority p2 error = %v", err)
	}
	if written, _ := os.ReadFile(path); string(written) != stored {
		t.Fatalf("item file = %s", written)
	}
}

// show --format json gives the path and state of the copy of an item added with
// --file, as the text form does; add keeps the stored item as its answer.
func TestBacklogShowJSONGivesFilePathAndState(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	source := filepath.Join(t.TempDir(), "spec.md")
	if err := os.WriteFile(source, []byte("spec"), 0o600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(f.roots["ply"], "data", "backlog")
	added := f.success(t, "", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "Spec", "--file", source, "--format", "json")
	item := decodeBacklogItem(t, added)
	if stored, err := os.ReadFile(filepath.Join(directory, item.ID+".json")); err != nil || string(stored) != added {
		t.Fatalf("add json = %s, stored %s: %v", added, stored, err)
	}
	copied := filepath.Join(directory, "files", item.ID, "spec.md")
	var shown struct {
		backlog.Item
		File struct {
			Name  string `json:"name"`
			Size  int64  `json:"size"`
			Path  string `json:"path"`
			State string `json:"state"`
		} `json:"file"`
	}
	show := func(want string) {
		t.Helper()
		out := f.success(t, "", "show", item.ID, "--project", "ply", "--format", "json")
		if err := json.Unmarshal([]byte(out), &shown); err != nil {
			t.Fatal(err)
		}
		if shown.ID != item.ID || shown.File.Name != "spec.md" || shown.File.Size != 4 || shown.File.Path != copied || shown.File.State != want || strings.Contains(out, `"spec"`) {
			t.Fatalf("show json = %s", out)
		}
	}
	show(string(backlog.FilePresent))
	if err := os.Remove(copied); err != nil {
		t.Fatal(err)
	}
	show(string(backlog.FileMissing))
}

func TestBacklogTypeSetChangeAndClear(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	flags := []string{"--project", "ply", "--format", "json"}
	added := f.success(t, "details", append([]string{"add", "--agent", backlogTestAgent, "--title", "Classify"}, flags...)...)
	id := decodeBacklogItem(t, added).ID
	if strings.Contains(added, `"type"`) {
		t.Fatalf("new item without type = %s", added)
	}

	for _, value := range []string{"feil-drift", "feil", "ustabil-test", "funksjon", "ide", "prosess", "samlesak", "uklar"} {
		out := f.success(t, "", append([]string{"type", id, value}, flags...)...)
		if !strings.Contains(out, `"type": "`+value+`"`) {
			t.Fatalf("type %s = %s", value, out)
		}
	}
	path := filepath.Join(f.roots["ply"], "data", "backlog", id+".json")
	oldTime := time.Unix(123456789, 0)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	f.success(t, "", append([]string{"type", id, "uklar"}, flags...)...)
	info, err := os.Stat(path)
	if err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatalf("setting the same type rewrote the item: %v, %v", info, err)
	}

	for _, args := range [][]string{
		{"type", id}, {"type", id, "feil", "--clear"}, {"type", id, ""},
		{"type", id, "Feil"}, {"add", "--agent", backlogTestAgent, "--title", "Invalid", "--type", "future"},
	} {
		_, err := f.run("details", append(args, flags...)...)
		var failure *backlog.Error
		if !errors.As(err, &failure) || failure.Class != backlog.ClassInvalidArguments {
			t.Errorf("%q error = %v, want invalid_arguments", args, err)
		}
	}
	for _, args := range [][]string{{"type", id, "Feil"}, {"add", "--agent", backlogTestAgent, "--title", "Invalid", "--type", "future"}} {
		_, err := f.run("details", append(args, flags...)...)
		const want = backlog.ClassInvalidArguments + ": type must be one of feil-drift, feil, ustabil-test, funksjon, ide, prosess, samlesak, uklar"
		if err == nil || err.Error() != want {
			t.Errorf("%q error = %v, want %s", args, err, want)
		}
	}
	_, err = f.run("", append([]string{"type", "20261101-0000000b", "feil"}, flags...)...)
	var failure *backlog.Error
	if !errors.As(err, &failure) || failure.Class != backlog.ClassItemNotFound {
		t.Errorf("type for unknown item = %v, want item_not_found", err)
	}
	if out := f.success(t, "", append([]string{"type", id, "--clear"}, flags...)...); out != added {
		t.Fatalf("type --clear = %s, want %s", out, added)
	}
}

func TestBacklogAddAndFilterByType(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	flags := []string{"--project", "ply", "--format", "json"}
	source := filepath.Join(t.TempDir(), "spec.md")
	if err := os.WriteFile(source, []byte("spec"), 0o600); err != nil {
		t.Fatal(err)
	}
	add := func(value string, extra ...string) string {
		t.Helper()
		args := []string{"add", "--agent", backlogTestAgent, "--title", "Classify", "--type", value, "--priority", "7"}
		out := f.success(t, "details", append(append(args, extra...), flags...)...)
		id := decodeBacklogItem(t, out).ID
		shown := f.success(t, "", append([]string{"show", id}, flags...)...)
		for _, result := range []string{out, shown} {
			hasType := strings.Contains(result, `"type"`)
			if (value == "" && hasType) || (value != "" && !strings.Contains(result, `"type": "`+value+`"`)) {
				t.Fatalf("type %q in %s", value, result)
			}
		}
		return id
	}
	defect := add("feil")
	feature := add("funksjon", "--file", source)
	untyped := add("")
	for value, id := range map[string]string{"feil": defect, "funksjon": feature, "": untyped} {
		out := f.success(t, "", append([]string{"list", "--type", value, "--priority", "7"}, flags...)...)
		items := decodeBacklogList(t, out).Items
		if len(items) != 1 || items[0].ID != id || (value == "") == strings.Contains(out, `"type"`) {
			t.Errorf("list --type %q = %s, want %s", value, out, id)
		}
	}
	shown := f.success(t, "", "show", defect, "--project", "ply")
	list := f.success(t, "", "list", "--project", "ply", "--type", "feil")
	if !strings.Contains(shown, "priority: 7\ntype: feil\n") || !strings.Contains(list, "priority: 7  type: feil\n") {
		t.Fatalf("show = %s, list = %s", shown, list)
	}
}

func TestBacklogStoredUnknownTypeCanBeReadReplacedAndCleared(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	const id = "20261101-0000000b"
	stored := `{"id":"` + id + `","title":"Old","text":"details","created_at":"2026-11-01T10:00:00Z","status":"open","notes":[],"type":"future"}`
	path := writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), id, stored)
	for _, args := range [][]string{{"show", id}, {"list"}, {"list", "--type", "future"}} {
		textOutput := f.success(t, "", append(args, "--project", "ply")...)
		jsonOutput := f.success(t, "", append(args, "--project", "ply", "--format", "json")...)
		if !strings.Contains(textOutput, "type: future\n") || !strings.Contains(jsonOutput, `"type": "future"`) {
			t.Errorf("%v = %s / %s", args, textOutput, jsonOutput)
		}
	}
	flags := []string{"--project", "ply", "--format", "json"}
	if out := f.success(t, "", append([]string{"list", "--type", "Future"}, flags...)...); len(decodeBacklogList(t, out).Items) != 0 {
		t.Errorf("non-exact type filter matched: %s", out)
	}

	replaced := f.success(t, "", append([]string{"type", id, "ide"}, flags...)...)
	if !strings.Contains(replaced, `"type": "ide"`) {
		t.Errorf("type replace = %s", replaced)
	}
	if err := os.WriteFile(path, []byte(stored), 0o600); err != nil {
		t.Fatal(err)
	}
	f.success(t, "", append([]string{"type", id, "--clear"}, flags...)...)
	shown := f.success(t, "", append([]string{"show", id}, flags...)...)
	if strings.Contains(shown, `"type"`) {
		t.Errorf("show after clearing unknown type = %s", shown)
	}
}

func TestBacklogShowsArchivedUnknownType(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	const id = "20261101-0000000b"
	stored := `{"id":"` + id + `","title":"Old","text":"details","created_at":"2026-11-01T10:00:00Z","status":"done","notes":[],"type":"future"}`
	writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), id, stored)
	f.success(t, "", "archive", id, "--group", "g", "--new-group", "--project", "ply")

	for _, args := range [][]string{{"show", id}, {"group", "g"}} {
		textOutput := f.success(t, "", append(args, "--project", "ply")...)
		jsonOutput := f.success(t, "", append(args, "--project", "ply", "--format", "json")...)
		if !strings.Contains(textOutput, "type: future\n") || !strings.Contains(jsonOutput, `"type": "future"`) {
			t.Errorf("%v = %s / %s", args, textOutput, jsonOutput)
		}
	}
}

func TestBacklogAutomationSetChangeFilterAndClear(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	flags := []string{"--project", "ply", "--format", "json"}
	add := func(title string) backlog.Item {
		t.Helper()
		return decodeBacklogItem(t, f.success(t, "details", append([]string{"add", "--agent", backlogTestAgent, "--title", title}, flags...)...))
	}
	target, unset := add("Scheduled"), add("Unscheduled")
	id := target.ID
	path := filepath.Join(f.roots["ply"], "data", "backlog", id+".json")
	for _, args := range [][]string{{"show", unset.ID}, {"list", "--automation", ""}} {
		textOutput := f.success(t, "", append(args, "--project", "ply")...)
		jsonOutput := f.success(t, "", append(args, "--project", "ply", "--format", "json")...)
		if strings.Contains(textOutput, "automation:") || strings.Contains(jsonOutput, `"automation"`) {
			t.Errorf("empty automation was shown for %v: %s / %s", args, textOutput, jsonOutput)
		}
	}
	checkFilter := func(value, wantID string) {
		t.Helper()
		out := f.success(t, "", append([]string{"list", "--automation", value}, flags...)...)
		items := decodeBacklogList(t, out).Items
		if len(items) != 1 || items[0].ID != wantID {
			t.Fatalf("list --automation %q = %s, want %s", value, out, wantID)
		}
		if value != "" && !strings.Contains(out, `"automation": "`+value+`"`) {
			t.Fatalf("list --automation %q omitted automation: %s", value, out)
		}
	}
	for _, value := range []string{"yes", "no"} {
		out := f.success(t, "", append([]string{"automation", id, value}, flags...)...)
		shown := f.success(t, "", append([]string{"show", id}, flags...)...)
		stored, err := os.ReadFile(path)
		if err != nil || !strings.Contains(out, `"automation": "`+value+`"`) || out != shown || out != string(stored) {
			t.Fatalf("automation %s = %s, show = %s, stored = %s, err = %v", value, out, shown, stored, err)
		}
		checkFilter(value, id)
		for _, args := range [][]string{{"show", id}, {"list", "--automation", value}} {
			if out := f.success(t, "", append(args, "--project", "ply")...); !strings.Contains(out, "automation: "+value+"\n") {
				t.Errorf("%v = %s", args, out)
			}
		}
	}
	checkFilter("", unset.ID)
	if out := f.success(t, "", append([]string{"list", "--automation", "night"}, flags...)...); len(decodeBacklogList(t, out).Items) != 0 {
		t.Fatalf("unexpected automation result: %s", out)
	}

	oldTime := time.Unix(123456789, 0)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	f.success(t, "", append([]string{"automation", id, "no"}, flags...)...)
	for _, value := range []string{"", "Yes", "yes,no"} {
		_, err := f.run("", append([]string{"automation", id, value}, flags...)...)
		if err == nil || err.Error() != backlog.ClassInvalidArguments+": automation must be yes or no" {
			t.Errorf("automation %q error = %v", value, err)
		}
	}
	if info, err := os.Stat(path); err != nil || !info.ModTime().Equal(oldTime) {
		t.Fatalf("repeated or rejected automation rewrote the item: %v, %v", info, err)
	}
	done := f.success(t, "", append([]string{"status", id, "--value", "done"}, flags...)...)
	if !strings.Contains(done, `"automation": "no"`) {
		t.Fatalf("status done lost automation: %s", done)
	}
	cleared := f.success(t, "", append([]string{"automation", id, "--clear"}, flags...)...)
	stored, err := os.ReadFile(path)
	if err != nil || strings.Contains(cleared, `"automation"`) || cleared != string(stored) {
		t.Fatalf("automation --clear = %s, stored = %s, err = %v", cleared, stored, err)
	}
}

func TestBacklogStoredUnknownAutomationIsVisibleAndFilterable(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	const id = "20261101-0000000b"
	const stored = `{"id":"` + id + `","title":"Old","text":"details","created_at":"2026-11-01T10:00:00Z","status":"done","notes":[],"automation":"future"}`
	writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), id, stored)
	for _, args := range [][]string{{"show", id}, {"list"}, {"list", "--automation", "future"}} {
		textOutput := f.success(t, "", append(args, "--project", "ply")...)
		jsonOutput := f.success(t, "", append(args, "--project", "ply", "--format", "json")...)
		if !strings.Contains(textOutput, "automation: future\n") || !strings.Contains(jsonOutput, `"automation": "future"`) {
			t.Errorf("%v = %s / %s", args, textOutput, jsonOutput)
		}
	}
	f.success(t, "", "archive", "--project", "ply", "--group", "test", "--new-group", id)
	if out := f.success(t, "", "group", "--project", "ply", "--format", "json", "test"); strings.Contains(out, `"automation"`) {
		t.Fatalf("archived item retained automation: %s", out)
	}
}

func TestBacklogLegacyWhenCommandAndFlagAreRejected(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	for _, test := range []struct {
		args []string
		want string
	}{{[]string{"when"}, "unknown backlog command"}, {[]string{"list", "--when", "night", "--project", "ply"}, "invalid flag"}} {
		_, err := f.run("", test.args...)
		if err == nil {
			t.Errorf("%v was accepted", test.args)
		} else if !strings.Contains(err.Error(), test.want) {
			t.Errorf("%v error = %v, want %q", test.args, err, test.want)
		}
	}
}

func TestBacklogRemovedReadyStatusIsRejected(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	item := decodeBacklogItem(t, f.success(t, "x", "add", "--agent", backlogTestAgent, "--project", "ply", "--title", "T", "--format", "json"))
	before := snapshotTree(t, f.roots)
	for _, test := range []struct {
		args []string
		flag string
	}{
		{[]string{"status", "--project", "ply", "--value", "ready", item.ID}, "--value"},
		{[]string{"list", "--project", "ply", "--status", "ready"}, "--status"},
	} {
		out, err := f.run("", test.args...)
		want := backlog.ClassInvalidArguments + ": " + test.flag + " must be open or done"
		if out != "" || err == nil || err.Error() != want {
			t.Errorf("%v = %q, %v; want %s", test.args, out, err, want)
		}
	}
	if after := snapshotTree(t, f.roots); !reflect.DeepEqual(after, before) {
		t.Fatal("rejected ready status changed the backlog")
	}
}
