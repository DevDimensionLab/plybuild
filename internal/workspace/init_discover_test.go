package workspace

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// A directory of repositories becomes a workspace whose ply-workspace.json
// defines one Project named after the directory, with direct-child and
// <name>/main repositories and their origin remotes.
func TestInitDiscoverDefinesProjectFromRepositories(t *testing.T) {
	t.Parallel()
	d, root := discoverFixture(t)
	discoverRepo(t, filepath.Join(root, "api"), "git@example.invalid:api.git")
	discoverRepo(t, filepath.Join(root, "web", "main"), "git@example.invalid:web.git")
	discoverRepo(t, filepath.Join(root, "notes"), "")
	if err := os.Mkdir(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	discoverRepo(t, filepath.Join(root, ".hidden-repo"), "")
	for _, name := range []string{"README.md", ".hidden-file"} {
		if err := os.WriteFile(filepath.Join(root, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"linked-repo", ".hidden-link"} {
		if err := os.Symlink("api", filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}

	result, err := InitDiscover(d, "")
	if err != nil {
		t.Fatal(err)
	}
	if result.Root != root || result.ProjectID != "trip" || !result.Changed {
		t.Fatalf("result %#v", result)
	}
	defs, _, err := workspacedef.Read(root)
	if err != nil || defs == nil {
		t.Fatalf("definitions %v %v", defs, err)
	}
	want := []workspacedef.Project{{ID: "trip", Name: "trip", Wrapper: ".", Repos: []workspacedef.Repo{
		{ID: "api", Path: "api", Remote: "git@example.invalid:api.git"},
		{ID: "notes", Path: "notes"},
		{ID: "web", Path: "web/main", Remote: "git@example.invalid:web.git"},
	}}}
	if !reflect.DeepEqual(defs.Projects, want) {
		t.Fatalf("projects %#v", defs.Projects)
	}
	wantOmissions := []DiscoveryOmission{
		{filepath.Join(root, "docs"), "no Git repository in docs or docs/main"},
		{filepath.Join(root, "linked-repo"), "symlink; target not inspected"},
	}
	if !reflect.DeepEqual(result.Omissions, wantOmissions) {
		t.Fatalf("omissions %#v", result.Omissions)
	}
	if want := []RepoID{"api", "notes", "web"}; !reflect.DeepEqual(result.Uncategorized, want) {
		t.Fatalf("uncategorized %v", result.Uncategorized)
	}
	shown, err := ShowProject(d, "trip")
	if err != nil || len(shown.Repos) != 3 {
		t.Fatalf("show %#v %v", shown, err)
	}
	// A category, purpose and under construction set afterwards are kept by a
	// rerun, which then names only the repositories without category.
	purpose, yes := "Notes on trips", true
	if _, err := SetProjectRepo(d, "trip", "notes", workspacedef.NodeProperties{Category: &purpose, Purpose: &purpose, UnderConstruction: &yes}); err == nil {
		t.Fatal("a purpose as category accepted")
	}
	docs := "docs"
	if _, err := SetProjectRepo(d, "trip", "notes", workspacedef.NodeProperties{Category: &docs, Purpose: &purpose, UnderConstruction: &yes}); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(filepath.Join(root, workspacedef.File))
	if err != nil {
		t.Fatal(err)
	}
	again, err := InitDiscover(d, "")
	if err != nil || again.Changed || !reflect.DeepEqual(again.Uncategorized, []RepoID{"api", "web"}) {
		t.Fatalf("retry %#v %v", again, err)
	}
	if after, _ := os.ReadFile(filepath.Join(root, workspacedef.File)); string(after) != string(before) {
		t.Fatal("retry rewrote the definitions")
	}

	discoverRepo(t, filepath.Join(root, "extra"), "")
	if _, err := InitDiscover(d, ""); err == nil || !strings.Contains(err.Error(), "already defined") {
		t.Fatalf("changed repositories: %v", err)
	}
}

// Without any repository nothing is initialized.
func TestInitDiscoverWithoutRepositoriesWritesNothing(t *testing.T) {
	t.Parallel()
	d, root := discoverFixture(t)
	if _, err := InitDiscover(d, ""); err == nil || !strings.Contains(err.Error(), "no Git repositories") {
		t.Fatalf("empty directory: %v", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}
