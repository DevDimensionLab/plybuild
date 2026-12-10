package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func writeSized(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), size), 0o644); err != nil {
		t.Fatal(err)
	}
}

type usageReport struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Total         struct {
		Bytes int64 `json:"bytes"`
		Files int   `json:"files"`
	} `json:"total"`
	Items []struct {
		Project  *string `json:"project"`
		Category string  `json:"category"`
		Bytes    int64   `json:"bytes"`
		Files    int     `json:"files"`
	} `json:"items"`
}

func runDataUsage(t *testing.T, cwd string, args ...string) (string, error) {
	t.Helper()
	t.Chdir(cwd)
	command := newDataCommand(workspace.SystemDependencies())
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

func TestDataUsageCountsEveryFileOnceByCategory(t *testing.T) {
	root := newAssignmentWorkspace(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	a := filepath.Join(root, "a", "data")
	writeSized(t, filepath.Join(a, "plans", "PLAN-1.json"), 10)
	writeSized(t, filepath.Join(a, "backlog", "items", "x.md"), 20)
	writeSized(t, filepath.Join(a, "backlog", "attachments", "x.png"), 30)
	writeSized(t, filepath.Join(a, "publications", ".lock"), 0)
	writeSized(t, filepath.Join(a, "publications", "a-app", "code-map", "20261128T000000000Z-00000001", "index.html"), 40)
	writeSized(t, filepath.Join(a, "publications", "_project", "workflow", "ply-epic", "20261128T000000000Z-00000002", "index.html"), 50)
	writeSized(t, filepath.Join(a, "publications", "a-app", "_modules", "dom%2Fapp", "code-map", "20261128T000000000Z-00000003", "index.html"), 60)
	writeSized(t, filepath.Join(a, "publications", "a-app", "code-map", "share.json"), 5)
	writeSized(t, filepath.Join(a, "stray.txt"), 7)
	writeSized(t, filepath.Join(a, "agent-choice", "2026-12-10.jsonl"), 12)
	writeSized(t, filepath.Join(root, "b", "data", "inbox", "owner", "m.json"), 8)
	writeSized(t, filepath.Join(state, "ply", "quota-history", "claude.weekly", "2026-11.jsonl"), 9)
	writeSized(t, filepath.Join(state, "ply", "gcp-billing.json.lock"), 0)
	writeSized(t, filepath.Join(state, "ply", "gcp-billing.json"), 11)
	writeSized(t, filepath.Join(state, "other-tool", "x"), 99) // not Ply's
	out, err := runDataUsage(t, root, "usage", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, root) || strings.Contains(out, state) {
		t.Fatalf("paths in %s", out)
	}
	var r usageReport
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Kind != "PlyDataUsage@1" || r.SchemaVersion != 1 {
		t.Fatalf("%s %v", out, err)
	}
	got := map[string][2]int64{}
	var bytesSum int64
	files := 0
	for _, item := range r.Items {
		project := "-"
		if item.Project != nil {
			project = *item.Project
		}
		got[project+" "+item.Category] = [2]int64{item.Bytes, int64(item.Files)}
		bytesSum += item.Bytes
		files += item.Files
	}
	want := map[string][2]int64{
		"a plans": {10, 1}, "a backlog": {50, 2}, "a publications": {0, 1}, "a publications/code-map": {105, 3},
		"a publications/workflow": {50, 1}, "a other": {7, 1}, "a agent-choice": {12, 1}, "b inbox": {8, 1},
		"- quota-history": {9, 1}, "- gcp-billing.json": {11, 2},
	}
	if len(got) != len(want) {
		t.Fatalf("items %v", got)
	}
	for key, value := range want {
		if got[key] != value {
			t.Fatalf("%s = %v, want %v (all %v)", key, got[key], value, got)
		}
	}
	if r.Total.Bytes != bytesSum || r.Total.Files != files || r.Total.Bytes != 262 {
		t.Fatalf("total %+v, items %d/%d", r.Total, bytesSum, files)
	}
	if r.Items[len(r.Items)-1].Project != nil || *r.Items[0].Project != "a" {
		t.Fatalf("order %s", out)
	}

	out, err = runDataUsage(t, root, "usage", "--project", "b", "--format", "json")
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Items) != 1 || r.Items[0].Category != "inbox" || r.Total.Bytes != 8 {
		t.Fatalf("project b %s %v", out, err)
	}
	if _, err := runDataUsage(t, root, "usage", "--project", "zz"); err == nil {
		t.Fatal("unknown project")
	}
	if text, err := runDataUsage(t, root, "usage"); err != nil || !strings.Contains(text, "publications/code-map") || !strings.Contains(text, "total") {
		t.Fatalf("text %q %v", text, err)
	}
}
