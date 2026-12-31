package cmd

import (
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestWorkspaceProjectKnowledgeSetAndRemove(t *testing.T) {
	t.Parallel()
	root := knowledgeWorkspace(t, "")
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	for want, args := range map[string][]string{
		"repository b-app is not a member of Project a":                             {"set", "a", "--repo", "b-app", "--path", "knowledge"},
		"knowledge path ../app must be a relative path inside repository a-lib":     {"set", "a", "--repo", "a-lib", "--path", "../app"},
		"knowledge path /knowledge must be a relative path inside repository a-lib": {"set", "a", "--repo", "a-lib", "--path", "/knowledge"},
		"a knowledge repository is required: --repo <id>":                           {"set", "a", "--path", "knowledge"},
		"a knowledge path is required: --path <path>":                               {"set", "a", "--repo", "a-lib"},
		"expected exactly one Project ID":                                           {"remove"},
	} {
		out, err := runWorkspaceView(t, d, append([]string{"project", "knowledge"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), string(workspace.ErrorProjectInvalidArguments)+":") || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if source := runKnowledgeJSON(t, root, "chrome").Source; source.Status != "not_configured" {
		t.Fatalf("source after refused sets %+v", source)
	}

	const updated, kept = "Updated Project a metadata in ply-workspace.json.\n", "Kept Project a metadata in ply-workspace.json.\n"
	if out, err := runWorkspaceView(t, d, "project", "knowledge", "set", "a", "--repo", "a-lib", "--path", "knowledge"); err != nil || out != updated {
		t.Fatalf("set = %q, %v", out, err)
	}
	found := runKnowledgeJSON(t, root, "chrome")
	if found.Source.Repo != "a-lib" || found.Source.Path != "knowledge" || found.Source.Status != "ok" || len(found.Items) == 0 {
		t.Fatalf("knowledge after set %+v", found)
	}
	if out, err := runWorkspaceView(t, d, "project", "knowledge", "set", "a", "--repo", "a-lib", "--path", "knowledge"); err != nil || out != kept {
		t.Fatalf("unchanged set = %q, %v", out, err)
	}
	if out, err := runWorkspaceView(t, d, "project", "knowledge", "remove", "a"); err != nil || out != updated {
		t.Fatalf("remove = %q, %v", out, err)
	}
	if source := runKnowledgeJSON(t, root, "chrome").Source; source.Status != "not_configured" {
		t.Fatalf("source after remove %+v", source)
	}
	if out, err := runWorkspaceView(t, d, "project", "knowledge", "remove", "a"); err != nil || out != kept {
		t.Fatalf("second remove = %q, %v", out, err)
	}
}
