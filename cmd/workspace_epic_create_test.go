package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestWorkspaceEpicCreateRendersEffectsOfEarlyRejection(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(old) })
	if err = os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	for format, want := range map[string]string{"text": "Epic creation new-epic: rejected\nEffects: worktree not_attempted\n", "json": `"effects":{"worktree":"not_attempted"}`} {
		command := newWorkspaceEpicCreateCommand(taskwork.SystemDependencies())
		output := &bytes.Buffer{}
		command.SetOut(output)
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"new-epic", "--title", "New", "--project", "ply", "--repo", "ply", "--parent-ref", "refs/heads/main", "--expected-parent-oid", strings.Repeat("a", 40), "--branch", "new-epic", "--path", filepath.Join(root, "new-epic"), "--format", format})
		command.SilenceErrors = true
		command.SilenceUsage = true
		if err = command.Execute(); err == nil || !strings.Contains(output.String(), want) {
			t.Fatalf("%s stdout=%q error=%v", format, output.String(), err)
		}
	}
}

func TestWorkspaceEpicCreateHelpPromisesOnlyWhatItWrites(t *testing.T) {
	long := newWorkspaceEpicCreateCommand(taskwork.SystemDependencies()).Long
	for _, absent := range []string{"definition is added", "config effect"} {
		if strings.Contains(long, absent) {
			t.Errorf("help promises %q, which create does not do: %s", absent, long)
		}
	}
	for _, present := range []string{"ply-workspace.json is not changed", "observed worktree effect"} {
		if !strings.Contains(long, present) {
			t.Errorf("help lacks %q: %s", present, long)
		}
	}
}

func writeDeliveryRecordName(t *testing.T, root string, project workspace.ProjectID, id string) {
	t.Helper()
	projects, err := workspace.DefinedProjects(workspace.SystemDependenciesAt(root), root)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects.Projects {
		if p.ID != project {
			continue
		}
		dir, err := p.Data().Deliveries()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("Project %s is not defined", project)
}
