package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

func TestBacklogExportMatchesShowListAndGroup(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	const project = "ply"
	activeDir := filepath.Join(f.roots[project], "data", "backlog")
	const openID = "20261103-0a0b0c0d"
	writeBacklogItem(t, activeDir, openID, `{"id":"`+openID+`","title":"Open","text":"Body","created_at":"2026-11-03T10:00:00Z","status":"open","type":"feil","agent":"ply-planner","repos":["code"],"notes":[{"at":"2026-11-03T10:00:00Z","text":"Note"}],"assessments":[{"at":"2026-11-03T11:00:00Z","agent":"ply-planner","outcome":"ready","why":"Known fix"}]}`)
	source := filepath.Join(t.TempDir(), "evidence.txt")
	if err := os.WriteFile(source, []byte("evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.success(t, "", "attach", openID, source, "--project", project)
	fileItem := decodeBacklogItem(t, f.success(t, "", "add", "--no-repo", "--agent", backlogTestAgent, "--title", "File item", "--file", source, "--project", project, "--format", "json"))
	f.success(t, "", "status", fileItem.ID, "--value", "done", "--project", project)
	writeBacklogItem(t, activeDir, "20261105-0a0b0c0d", "{")

	archiveDir := filepath.Join(f.roots[project], "data", "backlog-archive")
	writeBacklogItem(t, archiveDir, "history", `{"format":"ply-backlog-archive-group/v1","group":"history","items":[{"id":"20261101-0a0b0c0e","title":"Archived","text":"<body>","created_at":"2026-11-01T10:00:00Z","notes":null,"archived_at":"2026-11-02T10:00:00Z"}]}`)
	writeBacklogItem(t, archiveDir, "broken", "{")

	questionReads, epicReads := 0, 0
	f.questions = func() (map[string]bool, error) {
		questionReads++
		return map[string]bool{openID: true, fileItem.ID: true}, nil
	}
	f.inWork = func() (map[string]bool, error) {
		epicReads++
		return map[string]bool{openID: true}, nil
	}
	exported := f.success(t, "", "export", "--project", project, "--format", "json")
	if questionReads != 1 || epicReads != 1 {
		t.Fatalf("export read questions %d times and Epics %d times", questionReads, epicReads)
	}
	var got struct {
		Kind          string           `json:"kind"`
		SchemaVersion int              `json:"schema_version"`
		Items         []map[string]any `json:"items"`
		Archive       []map[string]any `json:"archive"`
		Invalid       []map[string]any `json:"invalid"`
	}
	if err := json.Unmarshal([]byte(exported), &got); err != nil {
		t.Fatal(err)
	}
	if got.Kind != backlog.ExportKind || got.SchemaVersion != 1 || len(got.Items) != 2 || len(got.Archive) != 1 {
		t.Fatalf("export = %s", exported)
	}
	var list struct {
		Items   []map[string]any `json:"items"`
		Invalid []map[string]any `json:"invalid"`
	}
	if err := json.Unmarshal([]byte(f.success(t, "", "list", "--project", project, "--format", "json")), &list); err != nil {
		t.Fatal(err)
	}
	decodeObject := func(out string) map[string]any {
		t.Helper()
		var value map[string]any
		if err := json.Unmarshal([]byte(out), &value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	for i, summary := range list.Items {
		show := decodeObject(f.success(t, "", "show", summary["id"].(string), "--project", project, "--format", "json"))
		if !reflect.DeepEqual(got.Items[i], show) || got.Items[i]["phase"] != summary["phase"] {
			t.Fatalf("export item %d = %+v, show = %+v, list phase = %v", i, got.Items[i], show, summary["phase"])
		}
	}
	group := decodeObject(f.success(t, "", "group", "history", "--project", project, "--format", "json"))
	if !reflect.DeepEqual(got.Archive[0], group) {
		t.Fatalf("export group = %+v, group = %+v", got.Archive[0], group)
	}
	var groups struct {
		Invalid []map[string]any `json:"invalid"`
	}
	if err := json.Unmarshal([]byte(f.success(t, "", "groups", "--project", project, "--format", "json")), &groups); err != nil {
		t.Fatal(err)
	}
	if want := append(list.Invalid, groups.Invalid...); !reflect.DeepEqual(got.Invalid, want) {
		t.Fatalf("export invalid = %+v, want %+v", got.Invalid, want)
	}
}

func TestBacklogExportEmptyProject(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	if got := f.success(t, "", "export", "--project", "ply", "--format", "json"); got != "{\n  \"kind\": \"BacklogExport@1\",\n  \"schema_version\": 1,\n  \"items\": [],\n  \"archive\": [],\n  \"invalid\": []\n}\n" {
		t.Fatalf("empty export = %s", got)
	}
	if got := f.success(t, "", "export", "--project", "ply"); got != "0 backlog items, 0 archive groups, 0 invalid files.\n" {
		t.Fatalf("empty export summary = %s", got)
	}
}
