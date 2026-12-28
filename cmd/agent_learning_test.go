package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentlearning"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func runAgentLearning(t *testing.T, args ...string) (string, error) {
	t.Helper()
	readers := systemAgentQuotaReaders()
	readers.now = func() time.Time { return registerNow }
	c := newAgentCommand(readers)
	c.SilenceErrors, c.SilenceUsage = true, true
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SetArgs(append([]string{"learning"}, args...))
	err := c.Execute()
	return out.String(), err
}

func TestAgentLearningRemove(t *testing.T) {
	planAgentFixture(t)
	var ids []string
	for _, what := range []string{"first", "second", "keep"} {
		out, err := runAgentLearning(t, "add", "planner", "--what", what, "--evidence", "test", "--next", "act", "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		var record agentlearning.Record
		if err := json.Unmarshal([]byte(out), &record); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, record.ID)
	}
	list := func() string {
		t.Helper()
		out, err := runAgentLearning(t, "list", "planner", "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	before := list()
	missing := "lrn-00000000-0000-0000-0000-000000000000"
	if _, err := runAgentLearning(t, "remove", "planner", ids[0], missing); err == nil || !strings.Contains(err.Error(), "learning record not found: "+missing) {
		t.Fatalf("remove with unknown ID: %v", err)
	}
	if after := list(); after != before {
		t.Fatalf("remove with unknown ID changed learning: %s", after)
	}
	if _, err := runAgentLearning(t, "remove", "planner", ids[0], "../other"); err == nil {
		t.Fatal("remove accepted invalid ID")
	}
	if after := list(); after != before {
		t.Fatalf("remove with invalid ID changed learning: %s", after)
	}
	if _, err := runAgentLearning(t, "remove", "planner", ids[0], ids[1]); err != nil {
		t.Fatal(err)
	}
	var remaining agentlearning.ListResult
	if err := json.Unmarshal([]byte(list()), &remaining); err != nil {
		t.Fatal(err)
	}
	if len(remaining.Items) != 1 || remaining.Items[0].ID != ids[2] || len(remaining.Invalid) != 0 {
		t.Fatalf("remaining learning: %+v", remaining)
	}
}

func TestAgentLearningCommandsPreserveLearningAfterDefinitionRemoval(t *testing.T) {
	root, _, _ := planAgentFixture(t)
	out, err := runAgentLearning(t, "add", "planner", "--what", "correction\nmore", "--evidence", "test", "--next", "act", "--format", "json")
	if err != nil {
		t.Fatalf("add: %s %v", out, err)
	}
	var record struct{ ID, Kind, What string }
	if err := json.Unmarshal([]byte(out), &record); err != nil {
		t.Fatal(err)
	}
	if record.Kind != "PlyAgentLearning@1" || record.What != "correction\nmore" {
		t.Fatalf("record: %+v", record)
	}
	if _, err := os.Stat(filepath.Join(root, "agent-data", "a", "planner", "learning", record.ID+".json")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"list", "planner", "--format", "json"}, {"list", "planner", "--project", "a"}} {
		out, err = runAgentLearning(t, args...)
		if err != nil || !strings.Contains(out, record.ID) {
			t.Fatalf("list: %s %v", out, err)
		}
	}
	if _, err := runAgentDefinition(t, "definition", "remove", "planner"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"list", "planner", "--format", "json"}, {"list", "planner", "--project", "a", "--format", "json"}} {
		out, err = runAgentLearning(t, args...)
		if err != nil || !strings.Contains(out, record.ID) || !strings.Contains(out, "PlyAgentLearningList@1") {
			t.Fatalf("removed list: %s %v", out, err)
		}
	}
	if _, err := runAgentLearning(t, "add", "planner", "--project", "a", "--what", "w", "--evidence", "e", "--next", "n"); err == nil {
		t.Fatal("add without definition accepted")
	}
	if _, err := runAgentLearning(t, "remove", "planner", record.ID, "--project", "a"); err == nil {
		t.Fatal("remove without definition accepted")
	}
	file := filepath.Join(root, "redefined-agent.json")
	if err := os.WriteFile(file, []byte(`{"name":"planner","role":"planner","repo":"a-app","work":"expert","enabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgentDefinition(t, "define", "--file", file); err != nil {
		t.Fatal(err)
	}
	out, err = runAgentLearning(t, "list", "planner", "--format", "json")
	if err != nil || !strings.Contains(out, record.ID) {
		t.Fatalf("redefined list: %s %v", out, err)
	}
	out, err = runAgentLearning(t, "list", "new-name", "--project", "a", "--format", "json")
	if err != nil || !strings.Contains(out, `"items": []`) {
		t.Fatalf("new name: %s %v", out, err)
	}
}

func TestAgentLearningListResolvesStoredAgentInRegisteredProjects(t *testing.T) {
	for _, tc := range []struct {
		name           string
		projects       []string
		keepDefinition bool
		wantErr        string
	}{
		{name: "unique", projects: []string{"a"}},
		{name: "ambiguous", projects: []string{"a", "b"}, wantErr: "agent name planner is ambiguous; select --project"},
		{name: "missing", wantErr: "agent planner not found"},
		{name: "unregistered", projects: []string{"unknown"}, wantErr: "agent planner not found"},
		{name: "definition takes precedence", projects: []string{"a", "b"}, keepDefinition: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, _, _ := planAgentFixture(t)
			if !tc.keepDefinition {
				if _, err := runAgentDefinition(t, "definition", "remove", "planner"); err != nil {
					t.Fatal(err)
				}
			}
			for _, project := range tc.projects {
				if err := os.MkdirAll(filepath.Join(root, "agent-data", project, "planner"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runAgentLearning(t, "list", "planner", "--format", "json")
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("got %v, want %s", err, tc.wantErr)
				}
			} else if err != nil || !strings.Contains(out, `"items": []`) {
				t.Fatalf("list: %s %v", out, err)
			}
			if !tc.keepDefinition {
				if _, err := runAgentLearning(t, "add", "planner", "--what", "w", "--evidence", "e", "--next", "n"); err == nil {
					t.Fatal("write resolved removed definition")
				}
			}
		})
	}
}

func TestAgentLearningRejectsProjectPathTraversalWithoutWriting(t *testing.T) {
	for _, id := range []string{"", ".", "..", "../../escaped", "nested/project", `nested\project`} {
		t.Run(id, func(t *testing.T) {
			outer, _, _ := planAgentFixture(t)
			defs, _, err := workspacedef.Read(outer)
			if err != nil {
				t.Fatal(err)
			}
			defs.Projects[0].ID = id
			root := filepath.Join(outer, "nested")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(root)
			if _, err := workspace.Init(workspace.SystemDependencies()); err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(defs)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, workspacedef.File), raw, 0600); err != nil {
				t.Fatal(err)
			}
			_, err = runAgentLearning(t, "add", "planner", "--what", "w", "--evidence", "e", "--next", "n")
			if err == nil {
				t.Error("accepted invalid registered project ID")
			}
			for _, path := range []string{filepath.Join(root, "agent-data"), filepath.Join(root, "planner"), filepath.Join(outer, "escaped")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("invalid project wrote %s: %v", path, err)
				}
			}
		})
	}
}

func TestAgentLearningCommandRejectsInvalidInputWithoutWriting(t *testing.T) {
	root, _, _ := planAgentFixture(t)
	for _, args := range [][]string{
		{"add", "planner", "--what", "w", "--evidence", "e"},
		{"add", "planner", "--what", " ", "--evidence", "e", "--next", "n"},
		{"add", "planner", "--what", strings.Repeat("x", 32768), "--evidence", "e", "--next", "n"},
		{"add", "planner", "--what", "w", "--evidence", "e", "--next", "n", "--format", "bad"},
		{"list", "../planner", "--project", "a"},
		{"list", "planner", "--limit", "0"},
		{"list", "planner", "--limit", "-1"},
	} {
		if _, err := runAgentLearning(t, args...); err == nil {
			t.Fatalf("accepted %s", args[0])
		}
	}
	if _, err := os.Stat(filepath.Join(root, "agent-data")); !os.IsNotExist(err) {
		t.Fatalf("invalid commands wrote data: %v", err)
	}
}

func TestAgentLearningListDefaultAndExplicitLimit(t *testing.T) {
	root, _, _ := planAgentFixture(t)
	now := registerNow
	store := agentlearning.Open(filepath.Join(root, "agent-data", "a", "planner", "learning"), func() time.Time { return now })
	var newest agentlearning.Record
	for i := 0; i < 21; i++ {
		now = now.Add(time.Second)
		var err error
		newest, err = store.Add(io.Discard, "what", "evidence", "next")
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		args  []string
		count int
	}{
		{[]string{"list", "planner", "--format", "json"}, 20},
		{[]string{"list", "planner", "--format", "json", "--limit", "2"}, 2},
	} {
		out, err := runAgentLearning(t, tc.args...)
		if err != nil {
			t.Fatal(err)
		}
		var result agentlearning.ListResult
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		if len(result.Items) != tc.count || result.Items[0].ID != newest.ID {
			t.Fatalf("limit: %+v", result)
		}
	}
}

func TestAgentLearningHelpNamesStorageDirectory(t *testing.T) {
	out, err := runAgentLearning(t, "--help")
	if err != nil || !strings.Contains(out, "<workspace>/agent-data/<project>/<name>/learning/<id>.json") {
		t.Fatalf("storage help: %s %v", out, err)
	}
}

func TestAgentLearningAddReportsStoredIDWhenLockReleaseFails(t *testing.T) {
	root, _, _ := planAgentFixture(t)
	lockOptions := filelock.Options{Fail: func(op string) error {
		if op == "lock-close" {
			return errors.New("injected learning lock close failure")
		}
		return nil
	}}
	command := newAgentLearningCommand(workspace.SystemDependencies(), func() time.Time { return registerNow }, lockOptions)
	command.SilenceErrors, command.SilenceUsage = true, true
	var out, stderr bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&stderr)
	command.SetArgs([]string{"add", "planner", "--what", "observed", "--evidence", "fixture", "--next", "act", "--format", "json"})
	err := command.Execute()
	store, openErr := openAgentLearning(root, "a", "planner", time.Now)
	if openErr != nil {
		t.Fatal(openErr)
	}
	stored, listErr := store.List(20)
	if listErr != nil || len(stored.Items) != 1 {
		t.Fatalf("stored: %+v, %v", stored, listErr)
	}
	if err != nil {
		t.Fatalf("add failed after storing %s: %v", stored.Items[0].ID, err)
	}
	var record agentlearning.Record
	if err := json.Unmarshal(out.Bytes(), &record); err != nil || record.ID != stored.Items[0].ID {
		t.Fatalf("add output %q, want ID %s, decode error %v", out.String(), stored.Items[0].ID, err)
	}
	if warning := stderr.String(); strings.Count(warning, "\n") != 1 || !strings.HasPrefix(warning, "warning: ") || !strings.Contains(warning, "injected learning lock close failure") {
		t.Fatalf("stderr %q, want one release warning", warning)
	}
}

func TestAgentLearningShowReadsOneRecordByID(t *testing.T) {
	planAgentFixture(t)
	var ids []string
	for _, what := range []string{"first", "second"} {
		out, err := runAgentLearning(t, "add", "planner", "--what", what, "--evidence", "test", "--next", "act", "--format", "json")
		if err != nil {
			t.Fatal(err)
		}
		var record agentlearning.Record
		if err := json.Unmarshal([]byte(out), &record); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, record.ID)
	}
	out, err := runAgentLearning(t, "show", "planner", ids[1], "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var shown agentlearning.Record
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatal(err)
	}
	if shown.ID != ids[1] || shown.What != "second" {
		t.Fatalf("shown learning: %+v", shown)
	}
	text, err := runAgentLearning(t, "show", "planner", ids[0])
	if err != nil || !strings.HasPrefix(text, ids[0]+" ") || !strings.Contains(text, "What: first\n") {
		t.Fatalf("show text: %q, %v", text, err)
	}
	missing := "lrn-00000000-0000-0000-0000-000000000000"
	if _, err := runAgentLearning(t, "show", "planner", missing); err == nil || !strings.Contains(err.Error(), "learning record not found: "+missing) {
		t.Fatalf("show unknown ID: %v", err)
	}
	if _, err := runAgentLearning(t, "show", "planner", "../other"); err == nil || !strings.Contains(err.Error(), "learning record ID must be lrn-<uuid>") {
		t.Fatalf("show invalid ID: %v", err)
	}
}
