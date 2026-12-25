package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// categoryFixture is a workspace with Project trip and the members api and
// web, both without category.
func categoryFixture(t *testing.T) (Dependencies, string) {
	t.Helper()
	d, root := discoverFixture(t)
	discoverRepo(t, filepath.Join(root, "api"), "")
	discoverRepo(t, filepath.Join(root, "web"), "git@example.invalid:web.git")
	if _, err := InitDiscover(d, ""); err != nil {
		t.Fatal(err)
	}
	return d, root
}

func definedRepos(t *testing.T, root string) []workspacedef.Repo {
	t.Helper()
	defs, _, err := workspacedef.Read(root)
	if err != nil || defs == nil {
		t.Fatalf("definitions %v %v", defs, err)
	}
	return defs.Projects[0].Repos
}

// repo-category set changes the category of one member and nothing else, also
// when the member is not cloned.
func TestSetRepoCategoryChangesOnlyTheCategory(t *testing.T) {
	t.Parallel()
	d, root := categoryFixture(t)
	out, err := SetRepoCategory(d, "trip", "web", "ui")
	if err != nil || !out.Changed {
		t.Fatalf("set = %#v, %v", out, err)
	}
	want := []workspacedef.Repo{{ID: "api", Path: "api"}, {ID: "web", Path: "web", Remote: "git@example.invalid:web.git", Category: "ui"}}
	if got := definedRepos(t, root); !reflect.DeepEqual(got, want) {
		t.Fatalf("repos %#v", got)
	}
	if out.Repos[1].ID != "web" || out.Repos[1].Category != "ui" || out.Repos[0].Category != "" {
		t.Fatalf("readback %#v", out.Repos)
	}
	before, _ := os.ReadFile(filepath.Join(root, DefinitionsFile))
	if again, err := SetRepoCategory(d, "trip", "web", "ui"); err != nil || again.Changed {
		t.Fatalf("same category = %#v, %v", again, err)
	}
	for name, test := range map[string]struct {
		project  ProjectID
		repo     RepoID
		category string
		want     string
	}{
		"unknown category": {"trip", "web", "analysis", `category "analysis" must be one of ui, service, batch, library, contract, cli, infra, docs, other`},
		"no category":      {"trip", "web", "", "a category is required: one of ui, service,"},
		"unknown member":   {"trip", "cli", "cli", "repository cli is not a member of Project trip"},
		"unknown Project":  {"other", "web", "ui", "Project other is not defined"},
	} {
		if _, err := SetRepoCategory(d, test.project, test.repo, test.category); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, DefinitionsFile)); string(after) != string(before) {
		t.Fatal("an unchanged or refused category rewrote the definitions")
	}

	if err := os.RemoveAll(filepath.Join(root, "api")); err != nil {
		t.Fatal(err)
	}
	out, err = SetRepoCategory(d, "trip", "api", "contract")
	if err != nil || !out.Changed || out.Repos[0].Category != "contract" || out.Repos[0].Unavailable != RepoMissing {
		t.Fatalf("member that is not cloned = %#v, %v", out, err)
	}
	want[0].Category = "contract"
	if got := definedRepos(t, root); !reflect.DeepEqual(got, want) {
		t.Fatalf("repos %#v", got)
	}
}

// plyapp-server reads repositories[].category (string or null) from project
// show. A value outside the list is shown as written, and repo_count counts
// the repositories.
func TestProjectShowJSONHasCategoryAsWritten(t *testing.T) {
	t.Parallel()
	d, root := categoryFixture(t)
	path := filepath.Join(root, DefinitionsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const web = `"id": "web"`
	edited := strings.Replace(string(raw), web, web+`, "category": "future-kind"`, 1)
	if edited == string(raw) {
		t.Fatal("repository missing from test fixture")
	}
	mustWriteFile(t, path, edited)
	if _, err := SetRepoCategory(d, "trip", "api", "contract"); err != nil {
		t.Fatalf("a write beside an unknown category: %v", err)
	}
	shown, err := ShowProject(d, "trip")
	if err != nil {
		t.Fatal(err)
	}
	out, err := MarshalProject(shown)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Project struct {
			RepoCount int `json:"repo_count"`
		} `json:"project"`
		Repositories []map[string]any `json:"repositories"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatal(err)
	}
	categories := map[any]any{}
	for _, r := range decoded.Repositories {
		value, present := r["category"]
		if !present {
			t.Fatalf("repository without category key in %s", out)
		}
		categories[r["repo_id"]] = value
	}
	if want := map[any]any{"api": "contract", "web": "future-kind"}; !reflect.DeepEqual(categories, want) || decoded.Project.RepoCount != 2 {
		t.Fatalf("categories %v in %s", categories, out)
	}

	mustWriteFile(t, path, string(raw))
	shown, err = ShowProject(d, "trip")
	if err != nil {
		t.Fatal(err)
	}
	if out, err = MarshalProject(shown); err != nil || strings.Count(string(out), `"category":null`) != 2 {
		t.Fatalf("without categories: %s %v", out, err)
	}
}

// part set creates a part or changes its category and nothing else. The part
// must be a directory of a cloned repository; a repository that is not cloned
// takes any part.
func TestProjectPartSetChangesOnlyThePart(t *testing.T) {
	t.Parallel()
	d, root := categoryFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "api", "spec", "openapi"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(root, "api", "README.md"), "fixture\n")
	out, err := SetProjectPart(d, "trip", "api", "spec/openapi", "contract")
	if err != nil || !out.Changed {
		t.Fatalf("set = %#v, %v", out, err)
	}
	want := []workspacedef.Repo{
		{ID: "api", Path: "api", Parts: []workspacedef.Part{{Path: "spec/openapi", Category: "contract"}}},
		{ID: "web", Path: "web", Remote: "git@example.invalid:web.git"},
	}
	if got := definedRepos(t, root); !reflect.DeepEqual(got, want) {
		t.Fatalf("repos %#v", got)
	}
	if got := out.Repos[0].Parts; !reflect.DeepEqual(got, []RepoPart{{Path: "spec/openapi", Category: "contract"}}) || out.Repos[1].Parts != nil {
		t.Fatalf("readback %#v", out.Repos)
	}
	for _, alias := range []string{"spec/openapi", "./spec/openapi/", "spec//openapi", filepath.Join("spec", "openapi")} {
		if again, err := SetProjectPart(d, "trip", "api", alias, "contract"); err != nil || again.Changed {
			t.Fatalf("same part as %q = %#v, %v", alias, again, err)
		}
	}
	if out, err = SetProjectPart(d, "trip", "api", "spec/openapi", "docs"); err != nil || !out.Changed {
		t.Fatalf("other category = %#v, %v", out, err)
	}
	want[0].Parts[0].Category = "docs"
	if got := definedRepos(t, root); !reflect.DeepEqual(got, want) {
		t.Fatalf("repos %#v", got)
	}

	before, _ := os.ReadFile(filepath.Join(root, DefinitionsFile))
	for name, test := range map[string]struct {
		repo           RepoID
		path, category string
		want           string
	}{
		"a file":            {"api", "README.md", "docs", "part README.md is not a directory of repository api (" + filepath.Join(root, "api", "README.md") + ")"},
		"no such directory": {"api", "spec/absent", "docs", "part spec/absent is not a directory of repository api"},
		"the repository":    {"api", ".", "docs", `part path "." must be a directory below the repository`},
		"no path":           {"api", "", "docs", `part path "" must be a directory below the repository`},
		"outside":           {"api", "../web", "docs", `part path "../web" must be a directory below the repository`},
		"absolute":          {"api", filepath.Join(root, "api", "spec"), "docs", "must be a directory below the repository"},
		"unknown category":  {"api", "spec", "analysis", `category "analysis" must be one of ui, service,`},
		"unknown member":    {"cli", "spec", "docs", "repository cli is not a member of Project trip"},
	} {
		if _, err := SetProjectPart(d, "trip", test.repo, test.path, test.category); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		} else {
			assertProjectErrorClass(t, err, ErrorProjectInvalidArguments)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused part rewrote the definitions")
	}

	if err := os.RemoveAll(filepath.Join(root, "web")); err != nil {
		t.Fatal(err)
	}
	out, err = SetProjectPart(d, "trip", "web", "contract", "contract")
	if err != nil || !out.Changed || !reflect.DeepEqual(out.Repos[1].Parts, []RepoPart{{Path: "contract", Category: "contract"}}) {
		t.Fatalf("part of a repository that is not cloned = %#v, %v", out, err)
	}
}

// relationFixture is categoryFixture with the parts api:openapi and
// web:contract and the three relations between the four nodes.
func relationFixture(t *testing.T) (Dependencies, string, []ProjectRelation) {
	t.Helper()
	d, root := categoryFixture(t)
	for _, part := range [][2]string{{"api", "openapi"}, {"web", "contract"}} {
		if err := os.Mkdir(filepath.Join(root, part[0], part[1]), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, err := SetProjectPart(d, "trip", RepoID(part[0]), part[1], "contract"); err != nil {
			t.Fatal(err)
		}
	}
	relations := []ProjectRelation{
		{Type: "backend", From: ProjectNode{Repo: "web"}, To: ProjectNode{Repo: "api"}},
		{Type: "contract_for", From: ProjectNode{Repo: "api", Path: "openapi"}, To: ProjectNode{Repo: "api"}},
		{Type: "copy_of", From: ProjectNode{Repo: "web", Path: "contract"}, To: ProjectNode{Repo: "api", Path: "openapi"}},
	}
	for _, relation := range relations {
		if out, err := AddProjectRelation(d, "trip", relation); err != nil || !out.Changed {
			t.Fatalf("%v = %#v, %v", relation, out, err)
		}
	}
	return d, root, relations
}

// A relation joins two nodes of the Project and has a type of the fixed list.
func TestProjectRelationAddAndRemove(t *testing.T) {
	t.Parallel()
	d, root, relations := relationFixture(t)
	shown, err := ShowProject(d, "trip")
	if err != nil || !reflect.DeepEqual(shown.Project.Relations, relations) {
		t.Fatalf("show = %#v, %v", shown.Project.Relations, err)
	}
	if again, err := AddProjectRelation(d, "trip", relations[0]); err != nil || again.Changed {
		t.Fatalf("same relation = %#v, %v", again, err)
	}
	before, _ := os.ReadFile(filepath.Join(root, DefinitionsFile))
	node := func(repo RepoID, path string) ProjectNode { return ProjectNode{Repo: repo, Path: path} }
	for name, test := range map[string]struct {
		relation ProjectRelation
		want     string
	}{
		"unknown type":       {ProjectRelation{"docs_of", node("web", ""), node("api", "")}, `relation type "docs_of" must be one of backend, contract_for, client_for, infra_for, copy_of`},
		"no type":            {ProjectRelation{"", node("web", ""), node("api", "")}, "a relation type is required: one of backend,"},
		"unknown repository": {ProjectRelation{"backend", node("cli", ""), node("api", "")}, "cli is no repository or registered part of Project trip"},
		"unknown part":       {ProjectRelation{"copy_of", node("web", "contract"), node("api", "spec")}, "api:spec is no repository or registered part of Project trip"},
	} {
		if _, err := AddProjectRelation(d, "trip", test.relation); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		} else {
			assertProjectErrorClass(t, err, ErrorProjectInvalidArguments)
		}
	}
	if absent, err := RemoveProjectRelation(d, "trip", ProjectRelation{"backend", node("api", ""), node("web", "")}); err != nil || absent.Changed {
		t.Fatalf("remove of a relation that is not there = %#v, %v", absent, err)
	}
	if after, _ := os.ReadFile(filepath.Join(root, DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused or absent relation rewrote the definitions")
	}
	out, err := RemoveProjectRelation(d, "trip", relations[1])
	if err != nil || !out.Changed || !reflect.DeepEqual(out.Project.Relations, []ProjectRelation{relations[0], relations[2]}) {
		t.Fatalf("remove = %#v, %v", out, err)
	}
}

// part remove removes the relations that touch the part and lists them.
func TestProjectPartRemoveRemovesItsRelations(t *testing.T) {
	t.Parallel()
	d, root, relations := relationFixture(t)
	if absent, err := RemoveProjectPart(d, "trip", "api", "spec"); err != nil || absent.Changed || len(absent.Relations) != 0 {
		t.Fatalf("part that is not registered = %#v, %v", absent, err)
	}
	// The directory of a part need not exist when the part is removed.
	if err := os.RemoveAll(filepath.Join(root, "api", "openapi")); err != nil {
		t.Fatal(err)
	}
	out, err := RemoveProjectPart(d, "trip", "api", "openapi")
	if err != nil || !out.Changed || !reflect.DeepEqual(out.Relations, relations[1:]) || !reflect.DeepEqual(out.Project.Relations, relations[:1]) {
		t.Fatalf("remove = %#v, %v", out, err)
	}
	want := []workspacedef.Repo{
		{ID: "api", Path: "api"},
		{ID: "web", Path: "web", Remote: "git@example.invalid:web.git", Parts: []workspacedef.Part{{Path: "contract", Category: "contract"}}},
	}
	if got := definedRepos(t, root); !reflect.DeepEqual(got, want) {
		t.Fatalf("repos %#v", got)
	}
}

// plyapp-server reads repositories[].parts (always an array of {path,
// category}) and relations (beside repositories; path is null for a
// repository) from project show. A part is never a repository, and a relation
// to a node that is gone is shown as written.
func TestProjectShowJSONHasPartsAndRelations(t *testing.T) {
	t.Parallel()
	d, root, _ := relationFixture(t)
	path := filepath.Join(root, DefinitionsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const first = `"relations": [`
	edited := strings.Replace(string(raw), first, first+`{"type": "future_type", "from": {"repo": "gone", "path": "x"}, "to": {"repo": "web"}},`, 1)
	if edited == string(raw) {
		t.Fatal("relations missing from test fixture")
	}
	mustWriteFile(t, path, edited)
	shown, err := ShowProject(d, "trip")
	if err != nil {
		t.Fatal(err)
	}
	out, err := MarshalProject(shown)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Project struct {
			RepoCount int `json:"repo_count"`
		} `json:"project"`
		Repositories []struct {
			ID    string           `json:"repo_id"`
			Parts []map[string]any `json:"parts"`
		} `json:"repositories"`
		Relations []map[string]any `json:"relations"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Project.RepoCount != 2 || len(decoded.Repositories) != 2 ||
		!reflect.DeepEqual(decoded.Repositories[0].Parts, []map[string]any{{"path": "openapi", "category": "contract"}}) ||
		!reflect.DeepEqual(decoded.Repositories[1].Parts, []map[string]any{{"path": "contract", "category": "contract"}}) {
		t.Fatalf("repositories in %s", out)
	}
	node := func(repo string, path any) map[string]any { return map[string]any{"repo": repo, "path": path} }
	want := []map[string]any{
		{"type": "backend", "from": node("web", nil), "to": node("api", nil)},
		{"type": "contract_for", "from": node("api", "openapi"), "to": node("api", nil)},
		{"type": "copy_of", "from": node("web", "contract"), "to": node("api", "openapi")},
		{"type": "future_type", "from": node("gone", "x"), "to": node("web", nil)},
	}
	if !reflect.DeepEqual(decoded.Relations, want) {
		t.Fatalf("relations in %s", out)
	}

	bare, _ := categoryFixture(t)
	shown, err = ShowProject(bare, "trip")
	if err != nil {
		t.Fatal(err)
	}
	if out, err = MarshalProject(shown); err != nil || strings.Count(string(out), `"parts":[]`) != 2 || !strings.Contains(string(out), `"relations":[]`) {
		t.Fatalf("without parts and relations: %s %v", out, err)
	}
}
