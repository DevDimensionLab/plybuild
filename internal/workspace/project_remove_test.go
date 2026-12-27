package workspace

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func TestRemoveLastProjectLeavesAnEmptyDefinitionAndPreservesData(t *testing.T) {
	t.Parallel()
	deps, root := discoverFixture(t)
	if _, err := Init(deps); err != nil {
		t.Fatal(err)
	}
	if _, err := AddProject(deps, ProjectAddInput{ProjectID: "empty", Name: "Empty", Wrapper: "."}); err != nil {
		t.Fatal(err)
	}
	work, err := DefinedProjectWork(root, "empty")
	if err != nil {
		t.Fatal(err)
	}
	if err := work.Create(); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(work.Dir, "closed-work")
	if err := os.WriteFile(kept, []byte("preserved"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err = workspacedef.Apply(root, func(d *workspacedef.Definitions) (bool, error) {
		d.Projects[0].Agents = []workspacedef.Agent{{Name: "agent"}}
		return d.SaveProfile(workspacedef.Profile{ID: "day", Name: "Day", Agents: []string{"agent"}})
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	checked := false
	gotRoot, err := RemoveProject(deps, "empty", func(project ProjectRecord, got ProjectWork) ([]string, error) {
		checked = true
		if project.ID != "empty" || got != work {
			t.Fatalf("checked Project %v, work %#v", project.ID, got)
		}
		return nil, nil
	})
	if err != nil || gotRoot != root || !checked {
		t.Fatalf("remove = %q, %v, checked = %t", gotRoot, err, checked)
	}
	defs, _, err := workspacedef.Read(root)
	if err != nil || defs == nil || defs.Projects == nil || len(defs.Projects) != 0 || len(defs.Profiles) != 1 || len(defs.Profiles[0].Agents) != 0 {
		t.Fatalf("remaining definitions = %#v, %v", defs, err)
	}
	if contents, err := os.ReadFile(kept); err != nil || string(contents) != "preserved" {
		t.Fatalf("Project data = %q, %v", contents, err)
	}
}
