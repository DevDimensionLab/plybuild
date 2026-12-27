package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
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

func runDataUsage(t *testing.T, cwd, state string, args ...string) (string, error) {
	t.Helper()
	return runDataUsageWith(context.Background(), workspace.SystemDependenciesAt(cwd), fixedStateDirectory(state), args...)
}

// runDataUsageWith runs in the current directory and may run in a goroutine.
func runDataUsageWith(ctx context.Context, d workspace.Dependencies, state stateDirectory, args ...string) (string, error) {
	command := newDataCommand(d, state)
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	err := command.ExecuteContext(ctx)
	return stdout.String(), err
}

func TestDataUsageCountsEveryFileOnceByCategory(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	state := t.TempDir()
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
	out, err := runDataUsage(t, root, state, "usage", "--format", "json")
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

	out, err = runDataUsage(t, root, state, "usage", "--project", "b", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || len(r.Items) != 1 || r.Items[0].Category != "inbox" || r.Total.Bytes != 8 {
		t.Fatalf("project b %s %v", out, err)
	}
	if _, err := runDataUsage(t, root, state, "usage", "--project", "zz"); err == nil {
		t.Fatal("unknown project")
	}
	if text, err := runDataUsage(t, root, state, "usage"); err != nil || !strings.Contains(text, "publications/code-map") || !strings.Contains(text, "total") {
		t.Fatalf("text %q %v", text, err)
	}
}

// dataUsageHerdr is a herdr on PATH whose pane list answers from the file
// <socket base name>.panes for the socket in HERDR_SOCKET_PATH, and fails
// without one. Each call adds its socket to calls.
func dataUsageHerdr(t *testing.T, sockets map[string][]string) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\necho \"$HERDR_SOCKET_PATH\" >> " + dir + "/calls\n[ \"$1 $2\" = \"pane list\" ] || exit 1\n" +
		"cat \"" + dir + "/$(basename \"$HERDR_SOCKET_PATH\").panes\" || exit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for socket, terminals := range sockets {
		list := []map[string]string{}
		for i, terminal := range terminals {
			list = append(list, map[string]string{"pane_id": "w1:p" + string(rune('1'+i)), "terminal_id": terminal})
		}
		raw, _ := json.Marshal(map[string]any{"result": map[string]any{"panes": list}})
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(socket)+".panes"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func TestDataUsageShowsTheTempDirOfEachAgent(t *testing.T) {
	root := newAssignmentWorkspace(t)
	state := t.TempDir()
	tmp := filepath.Join(root, ".build", "tmp")
	// The marker's socket is asked, not this process' own.
	t.Setenv("HERDR_SOCKET_PATH", "/herdr/process.sock")
	herdr := dataUsageHerdr(t, map[string][]string{"/herdr/live.sock": {"term-1"}, "/herdr/process.sock": {"term-gone"}})
	writeSized(t, filepath.Join(root, "a", "data", "plans", "PLAN-1.json"), 10)
	if err := os.MkdirAll(filepath.Join(tmp, "0000aaaa"), 0o700); err != nil { // empty
		t.Fatal(err)
	}
	writeSized(t, filepath.Join(tmp, "0000bbbb", "f"), 5) // no marker
	writeSized(t, filepath.Join(tmp, "0000cccc", "x"), 3)
	writeSized(t, filepath.Join(tmp, "0000dddd", "sub", "y"), 4)
	writeSized(t, filepath.Join(tmp, "0000eeee", "z"), 2)
	if err := os.MkdirAll(filepath.Join(tmp, "0000ffff"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeSized(t, filepath.Join(tmp, ".lock"), 0)
	writeSized(t, filepath.Join(tmp, "stray.txt"), 6)
	writeSized(t, filepath.Join(tmp, "notid", "w"), 1)
	markers := map[string]string{
		"0000cccc": agentTempMarkerJSON("term-1", "/herdr/live.sock", ""),
		"0000dddd": agentTempMarkerJSON("term-gone", "/herdr/live.sock", "planner"),
		"0000eeee": agentTempMarkerJSON("term-1", "/herdr/down.sock", "ASSIGNMENT-7"),
		"0000ffff": "{",
	}
	var otherBytes int64 = 7
	for id, raw := range markers {
		if err := os.WriteFile(filepath.Join(tmp, id+".json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		otherBytes += int64(len(raw))
	}

	out, err := runDataUsage(t, root, state, "usage", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var r struct {
		Total struct {
			Bytes int64 `json:"bytes"`
			Files int   `json:"files"`
		} `json:"total"`
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]any{}
	var bytesSum int64
	files := 0
	for _, item := range r.Items {
		bytesSum += int64(item["bytes"].(float64))
		files += int(item["files"].(float64))
		if category := item["category"].(string); strings.HasPrefix(category, "agent-tmp/") {
			if item["project"] != nil {
				t.Fatalf("project of %v", item)
			}
			delete(item, "project")
			delete(item, "category")
			got[category] = item
		}
	}
	row := func(bytes, files int64, fields ...string) map[string]any {
		r := map[string]any{"bytes": float64(bytes), "files": float64(files)}
		for i := 0; i < len(fields); i += 2 {
			r[fields[i]] = fields[i+1]
		}
		return r
	}
	want := map[string]map[string]any{
		"agent-tmp/0000aaaa": row(0, 0, "agent_state", "unknown"),
		"agent-tmp/0000bbbb": row(5, 1, "agent_state", "unknown"),
		"agent-tmp/0000cccc": row(3, 1, "agent_state", "present"),
		"agent-tmp/0000dddd": row(4, 1, "agent_state", "gone", "agent", "planner"),
		"agent-tmp/0000eeee": row(2, 1, "agent_state", "unknown", "agent", "ASSIGNMENT-7"),
		"agent-tmp/0000ffff": row(0, 0, "agent_state", "unknown"),
		"agent-tmp/other":    row(otherBytes, 7),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("rows %v\nwant %v", got, want)
	}
	if r.Total.Bytes != bytesSum || r.Total.Files != files || r.Total.Bytes != 10+5+3+4+2+otherBytes {
		t.Fatalf("total %+v, items %d/%d", r.Total, bytesSum, files)
	}
	if calls, _ := os.ReadFile(filepath.Join(herdr, "calls")); strings.Contains(string(calls), "process.sock") || !strings.Contains(string(calls), "live.sock") {
		t.Fatalf("Herdr asked on %q", calls)
	}
	if strings.Contains(out, root) {
		t.Fatalf("paths in %s", out)
	}

	text, err := runDataUsage(t, root, state, "usage")
	if err != nil || !regexp.MustCompile(`\(machine\) +agent-tmp/0000dddd +4 bytes +1 files +planner +gone\n`).MatchString(text) {
		t.Fatalf("text %q %v", text, err)
	}

	out, err = runDataUsage(t, root, state, "usage", "--project", "a", "--format", "json")
	if err != nil || strings.Contains(out, "agent-tmp") || !strings.Contains(out, `"bytes": 10,`) {
		t.Fatalf("--project %s %v", out, err)
	}
}

// agentTempRows is the agent_state of each agent-tmp row of a JSON report.
func agentTempRows(t *testing.T, out string) map[string]string {
	t.Helper()
	var r struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%s: %v", out, err)
	}
	rows := map[string]string{}
	for _, item := range r.Items {
		if category := item["category"].(string); strings.HasPrefix(category, "agent-tmp/") {
			state, _ := item["agent_state"].(string)
			rows[category] = state
		}
	}
	return rows
}

// failingGetwd answers Getwd once and then fails, as a workspace that becomes
// unreadable after the first read.
type failingGetwd struct {
	workspace.FileSystem
	calls *int
}

func (f failingGetwd) Getwd() (string, error) {
	if *f.calls++; *f.calls > 1 {
		return "", errors.New("gone")
	}
	return f.FileSystem.Getwd()
}

func TestDataUsageReadsTheProjectRegisterOnce(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	state := t.TempDir()
	writeSized(t, filepath.Join(root, ".build", "tmp", "0000aaaa", "f"), 3)
	d := workspace.SystemDependenciesAt(root)
	calls := 0
	d.Files = failingGetwd{FileSystem: d.Files, calls: &calls}
	out, err := runDataUsageWith(context.Background(), d, fixedStateDirectory(state), "usage", "--format", "json")
	if err != nil || agentTempRows(t, out)["agent-tmp/0000aaaa"] != "unknown" {
		t.Fatalf("%s %v", out, err)
	}
}
