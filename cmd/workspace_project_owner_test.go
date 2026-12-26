package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// defineAgents gives Project project of the workspace at root the agents
// names, each a developer in repo.
func defineAgents(t *testing.T, root, project, repo string, names ...string) {
	t.Helper()
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		for i := range defs.Projects {
			if defs.Projects[i].ID == project {
				for _, name := range names {
					defs.Projects[i].Agents = append(defs.Projects[i].Agents, workspacedef.Agent{Name: name, Role: "developer", Repo: repo, Work: "repo", Read: []string{}, Enabled: true})
				}
			}
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

// shownOwner is project.owner of project show --format json: nil for null,
// and absent fails.
func shownOwner(t *testing.T, d taskwork.Dependencies, project string) *string {
	t.Helper()
	out, err := runWorkspaceView(t, d, "project", "show", project, "--format", "json")
	var shown struct {
		Project map[string]json.RawMessage `json:"project"`
	}
	if err != nil || json.Unmarshal([]byte(out), &shown) != nil {
		t.Fatalf("project show = %s, %v", out, err)
	}
	var owner *string
	if raw, found := shown.Project["owner"]; !found || json.Unmarshal(raw, &owner) != nil {
		t.Fatalf("project show has no project.owner: %s", out)
	}
	return owner
}

func TestWorkspaceProjectOwnerSetAndRemove(t *testing.T) {
	t.Parallel()
	d, root, _ := categoryCommandFixture(t)
	if owner := shownOwner(t, d, "trip"); owner != nil {
		t.Fatalf("owner before set = %q", *owner)
	}
	definitions := filepath.Join(root, workspace.DefinitionsFile)
	before, _ := os.ReadFile(definitions)
	for want, args := range map[string][]string{
		"agent trip-plan is not defined in Project trip; it defines no agents": {"set", "trip", "--agent", "trip-plan"},
		"an owner is required: --agent <name>":                                 {"set", "trip"},
		"expected exactly one Project ID":                                      {"remove"},
	} {
		out, err := runWorkspaceView(t, d, append([]string{"project", "owner"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), string(workspace.ErrorProjectInvalidArguments)+":") || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	defineAgents(t, root, "trip", "api", "trip-plan", "trip-dev")
	if out, err := runWorkspaceView(t, d, "project", "owner", "set", "trip", "--agent", "other-plan"); err == nil || !strings.Contains(err.Error(), "agent other-plan is not defined in Project trip; defined agents: trip-plan, trip-dev") || out != "" {
		t.Fatalf("unknown agent: %q %v", out, err)
	}
	if after, _ := os.ReadFile(definitions); strings.Contains(string(after), `"owner"`) || len(after) == len(before) {
		t.Fatalf("definitions after refused sets: %s", after)
	}

	const updated, kept = "Updated Project trip metadata in ply-workspace.json.\n", "Kept Project trip metadata in ply-workspace.json.\n"
	if out, err := runWorkspaceView(t, d, "project", "owner", "set", "trip", "--agent", "trip-plan"); err != nil || out != updated {
		t.Fatalf("set = %q, %v", out, err)
	}
	if owner := shownOwner(t, d, "trip"); owner == nil || *owner != "trip-plan" {
		t.Fatalf("owner after set = %v", owner)
	}
	written, _ := os.ReadFile(definitions)
	out, err := runWorkspaceView(t, d, "project", "owner", "set", "trip", "--agent", "trip-plan", "--format", "json")
	var mutation struct {
		Changed *bool             `json:"changed"`
		Project map[string]any    `json:"project"`
		Fixes   map[string]string `json:"fixes"`
	}
	if err != nil || json.Unmarshal([]byte(out), &mutation) != nil || mutation.Changed == nil || *mutation.Changed || mutation.Project["owner"] != "trip-plan" {
		t.Fatalf("unchanged set = %s, %v", out, err)
	}
	if again, _ := os.ReadFile(definitions); string(again) != string(written) {
		t.Fatal("an unchanged owner rewrote the definitions")
	}
	if out, err := runWorkspaceView(t, d, "project", "owner", "remove", "trip"); err != nil || out != updated {
		t.Fatalf("remove = %q, %v", out, err)
	}
	if owner := shownOwner(t, d, "trip"); owner != nil {
		t.Fatalf("owner after remove = %q", *owner)
	}
	if out, err := runWorkspaceView(t, d, "project", "owner", "remove", "trip"); err != nil || out != kept {
		t.Fatalf("second remove = %q, %v", out, err)
	}
}

// An owner whose definition is gone stays in the file and is a deviation of
// the Project in repo check, with the command that sets another; nothing is
// stopped by it.
func TestWorkspaceRepoCheckReportsAnOwnerWithoutDefinition(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"api", ".build/\n"}})
	defineAgents(t, root, "project", "api", "a-plan", "b-plan")
	if _, err := runWorkspaceView(t, d, "project", "owner", "set", "project", "--agent", "a-plan"); err != nil {
		t.Fatal(err)
	}
	if out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json"); err != nil || strings.Contains(out, "deviations") {
		t.Fatalf("repo check with a defined owner = %s, %v", out, err)
	}
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Agents = defs.Projects[0].Agents[1:]
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if owner := shownOwner(t, d, "project"); owner == nil || *owner != "a-plan" {
		t.Fatalf("owner without definition = %v", owner)
	}
	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	var v struct {
		Status     string            `json:"status"`
		Deviations []string          `json:"deviations"`
		Fixes      map[string]string `json:"fixes"`
	}
	if err == nil || ExitCode(err) != 1 || json.Unmarshal([]byte(out), &v) != nil {
		t.Fatalf("repo check = %s, %v", out, err)
	}
	fix := "ply workspace project owner set project --agent <b-plan>"
	if v.Status != "findings" || !reflect.DeepEqual(v.Deviations, []string{"project_owner_unknown"}) || !reflect.DeepEqual(v.Fixes, map[string]string{"project_owner_unknown": fix}) {
		t.Fatalf("repo check output %s", out)
	}
	if text, _ := runWorkspaceView(t, d, "repo", "check", "--project", "project"); !strings.Contains(text, "owner: project_owner_unknown: "+fix+"\n") {
		t.Fatalf("repo check text %q", text)
	}
	if _, err := runWorkspaceView(t, d, "project", "repo-category", "set", "project", "--repo", "api", "--purpose", "API"); err != nil {
		t.Fatalf("a change beside an owner without definition: %v", err)
	}
	if _, err := runWorkspaceView(t, d, "project", "owner", "set", "project", "--agent", "b-plan"); err != nil {
		t.Fatal(err)
	}
	if out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json"); err != nil || strings.Contains(out, "deviations") {
		t.Fatalf("repo check after the fix = %s, %v", out, err)
	}
}
