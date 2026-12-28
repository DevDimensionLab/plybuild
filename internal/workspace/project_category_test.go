package workspace

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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

// categoryOnly is the properties that set only the category.
func categoryOnly(category string) workspacedef.NodeProperties {
	return workspacedef.NodeProperties{Category: &category}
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
func TestSetProjectRepoCategoryChangesOnlyTheCategory(t *testing.T) {
	t.Parallel()
	d, root := categoryFixture(t)
	out, err := SetProjectRepo(d, "trip", "web", categoryOnly("ui"))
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
	if again, err := SetProjectRepo(d, "trip", "web", categoryOnly("ui")); err != nil || again.Changed {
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
		if _, err := SetProjectRepo(d, test.project, test.repo, categoryOnly(test.category)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, DefinitionsFile)); string(after) != string(before) {
		t.Fatal("an unchanged or refused category rewrote the definitions")
	}

	if err := os.RemoveAll(filepath.Join(root, "api")); err != nil {
		t.Fatal(err)
	}
	out, err = SetProjectRepo(d, "trip", "api", categoryOnly("contract"))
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
	if _, err := SetProjectRepo(d, "trip", "api", categoryOnly("contract")); err != nil {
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
	out, err := SetProjectPart(d, "trip", "api", "spec/openapi", categoryOnly("contract"))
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
		if again, err := SetProjectPart(d, "trip", "api", alias, categoryOnly("contract")); err != nil || again.Changed {
			t.Fatalf("same part as %q = %#v, %v", alias, again, err)
		}
	}
	if out, err = SetProjectPart(d, "trip", "api", "spec/openapi", categoryOnly("docs")); err != nil || !out.Changed {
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
		if _, err := SetProjectPart(d, "trip", test.repo, test.path, categoryOnly(test.category)); err == nil || !strings.Contains(err.Error(), test.want) {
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
	out, err = SetProjectPart(d, "trip", "web", "contract", categoryOnly("contract"))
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
		if _, err := SetProjectPart(d, "trip", RepoID(part[0]), part[1], categoryOnly("contract")); err != nil {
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
		"unknown type":        {ProjectRelation{Type: "docs_of", From: node("web", ""), To: node("api", "")}, `relation type "docs_of" must be one of backend, contract_for, client_for, infra_for, copy_of, runs, reads, shows, tests_with, installs`},
		"no type":             {ProjectRelation{Type: "", From: node("web", ""), To: node("api", "")}, "a relation type is required: one of backend,"},
		"unknown repository":  {ProjectRelation{Type: "backend", From: node("cli", ""), To: node("api", "")}, "cli is no repository or registered part of Project trip"},
		"unknown part":        {ProjectRelation{Type: "copy_of", From: node("web", "contract"), To: node("api", "spec")}, "api:spec is no repository or registered part of Project trip"},
		"unknown strength":    {ProjectRelation{Type: "backend", Strength: "weak", From: node("web", ""), To: node("api", "")}, `strength "weak" must be one of strong, loose`},
		"long label":          {ProjectRelation{Type: "backend", Label: strings.Repeat("å", 41), From: node("web", ""), To: node("api", "")}, "label must be one line of at most 40 characters"},
		"label of two lines":  {ProjectRelation{Type: "backend", Label: "REST\nAPI", From: node("web", ""), To: node("api", "")}, "label must be one line of at most 40 characters"},
		"label with control":  {ProjectRelation{Type: "backend", Label: "REST\tAPI", From: node("web", ""), To: node("api", "")}, "label must be one line of at most 40 characters"},
		"line separator":      {ProjectRelation{Type: "backend", Label: "REST\u2028API", From: node("web", ""), To: node("api", "")}, "label must be one line of at most 40 characters"},
		"paragraph separator": {ProjectRelation{Type: "backend", Label: "REST\u2029API", From: node("web", ""), To: node("api", "")}, "label must be one line of at most 40 characters"},
	} {
		if _, err := AddProjectRelation(d, "trip", test.relation); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		} else {
			assertProjectErrorClass(t, err, ErrorProjectInvalidArguments)
		}
	}
	if absent, err := RemoveProjectRelation(d, "trip", ProjectRelation{Type: "backend", From: node("api", ""), To: node("web", "")}); err != nil || absent.Changed {
		t.Fatalf("remove of a relation that is not there = %#v, %v", absent, err)
	}
	if after, _ := os.ReadFile(filepath.Join(root, DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused or absent relation rewrote the definitions")
	}
	out, err := RemoveProjectRelation(d, "trip", relations[1])
	if err != nil || !out.Changed || !reflect.DeepEqual(out.Project.Relations, []ProjectRelation{relations[0], relations[2]}) {
		t.Fatalf("remove = %#v, %v", out, err)
	}

	// add expresses the whole relation: the same type and nodes take the
	// strength and label given, and a flag left out clears them.
	labelled := relations[0]
	labelled.Strength, labelled.Label = "loose", strings.Repeat("å", 40)
	if out, err = AddProjectRelation(d, "trip", labelled); err != nil || !out.Changed || !reflect.DeepEqual(out.Project.Relations, []ProjectRelation{labelled, relations[2]}) {
		t.Fatalf("add with strength and label = %#v, %v", out.Project.Relations, err)
	}
	if out, err = AddProjectRelation(d, "trip", relations[0]); err != nil || !out.Changed || !reflect.DeepEqual(out.Project.Relations, []ProjectRelation{relations[0], relations[2]}) {
		t.Fatalf("add without them = %#v, %v", out.Project.Relations, err)
	}
	removed, err := RemoveProjectRelation(d, "trip", labelled)
	if err != nil || !removed.Changed || len(removed.Project.Relations) != 1 {
		t.Fatalf("remove by type and nodes = %#v, %v", removed.Project.Relations, err)
	}
}

// group set expresses the whole group, and project show gives the groups in
// the order they were registered, with their members in the order given.
func TestProjectGroupSetAndRemove(t *testing.T) {
	t.Parallel()
	d, root, _ := relationFixture(t)
	node := func(repo RepoID, path string) ProjectNode { return ProjectNode{Repo: repo, Path: path} }
	system := ProjectGroup{ID: "app", Name: "Trip", Area: "system", Kind: "app", Members: []ProjectNode{node("web", ""), node("api", "")}}
	support := ProjectGroup{ID: "contracts", Area: "support", Members: []ProjectNode{node("api", "openapi")}}
	for _, group := range []ProjectGroup{system, support} {
		if out, err := SetProjectGroup(d, "trip", group); err != nil || !out.Changed {
			t.Fatalf("set %s = %#v, %v", group.ID, out, err)
		}
	}
	if again, err := SetProjectGroup(d, "trip", system); err != nil || again.Changed {
		t.Fatalf("same group = %#v, %v", again, err)
	}
	system.Name, system.Kind, system.Members = "", "", []ProjectNode{node("api", ""), node("web", "contract"), node("web", "")}
	out, err := SetProjectGroup(d, "trip", system)
	if err != nil || !out.Changed || !reflect.DeepEqual(out.Project.Groups, []ProjectGroup{system, support}) {
		t.Fatalf("changed group = %#v, %v", out.Project.Groups, err)
	}
	before, _ := os.ReadFile(filepath.Join(root, DefinitionsFile))
	for name, test := range map[string]struct {
		group ProjectGroup
		want  string
	}{
		"no area":                       {ProjectGroup{ID: "x", Members: []ProjectNode{node("api", "")}}, "an area is required: one of system, support"},
		"unknown area":                  {ProjectGroup{ID: "x", Area: "core", Members: []ProjectNode{node("api", "")}}, `area "core" must be one of system, support`},
		"unknown kind":                  {ProjectGroup{ID: "x", Area: "system", Kind: "lib", Members: []ProjectNode{node("api", "")}}, `kind "lib" must be one of app`},
		"bad ID":                        {ProjectGroup{ID: "X y", Area: "system", Members: []ProjectNode{node("api", "")}}, `group ID "X y" must match`},
		"name of two rows":              {ProjectGroup{ID: "x", Name: "a\nb", Area: "system", Members: []ProjectNode{node("api", "")}}, "group name must be one line"},
		"name with line separator":      {ProjectGroup{ID: "x", Name: "a\u2028b", Area: "system", Members: []ProjectNode{node("api", "")}}, "group name must be one line"},
		"name with paragraph separator": {ProjectGroup{ID: "x", Name: "a\u2029b", Area: "system", Members: []ProjectNode{node("api", "")}}, "group name must be one line"},
		"no members":                    {ProjectGroup{ID: "x", Area: "system"}, "a group needs at least one member"},
		"unknown node":                  {ProjectGroup{ID: "x", Area: "system", Members: []ProjectNode{node("cli", "")}}, "cli is no repository or registered part of Project trip"},
		"node twice":                    {ProjectGroup{ID: "app", Area: "system", Members: []ProjectNode{node("api", ""), node("api", "")}}, "api is named twice in group app"},
	} {
		if _, err := SetProjectGroup(d, "trip", test.group); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		} else {
			assertProjectErrorClass(t, err, ErrorProjectInvalidArguments)
		}
	}
	if _, err := SetProjectGroup(d, "trip", ProjectGroup{ID: "x", Area: "system", Members: []ProjectNode{node("api", "openapi")}}); err == nil || !strings.Contains(err.Error(), "api:openapi is in group contracts; a node is in at most one group") {
		t.Errorf("node in another group: %v", err)
	}
	if absent, err := RemoveProjectGroup(d, "trip", "absent"); err != nil || absent.Changed {
		t.Fatalf("remove of a group that is not there = %#v, %v", absent, err)
	}
	if after, _ := os.ReadFile(filepath.Join(root, DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused or absent group rewrote the definitions")
	}
	if out, err = RemoveProjectGroup(d, "trip", "app"); err != nil || !out.Changed || !reflect.DeepEqual(out.Project.Groups, []ProjectGroup{support}) {
		t.Fatalf("remove = %#v, %v", out.Project.Groups, err)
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
	group := ProjectGroup{ID: "contracts", Area: "support", Members: []ProjectNode{{Repo: "api", Path: "openapi"}, {Repo: "web", Path: "contract"}}}
	if _, err := SetProjectGroup(d, "trip", group); err != nil {
		t.Fatal(err)
	}
	out, err := RemoveProjectPart(d, "trip", "api", "openapi")
	if err != nil || !out.Changed || !reflect.DeepEqual(out.Relations, relations[1:]) || !reflect.DeepEqual(out.Project.Relations, relations[:1]) {
		t.Fatalf("remove = %#v, %v", out, err)
	}
	group.Members = group.Members[1:]
	if want := []ProjectGroupMember{{Group: "contracts", Node: ProjectNode{Repo: "api", Path: "openapi"}}}; !reflect.DeepEqual(out.Members, want) || !reflect.DeepEqual(out.Project.Groups, []ProjectGroup{group}) {
		t.Fatalf("group members after remove = %#v, %#v", out.Members, out.Project.Groups)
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
		!reflect.DeepEqual(decoded.Repositories[0].Parts, []map[string]any{{"path": "openapi", "category": "contract", "purpose": nil, "under_construction": false}}) ||
		!reflect.DeepEqual(decoded.Repositories[1].Parts, []map[string]any{{"path": "contract", "category": "contract", "purpose": nil, "under_construction": false}}) {
		t.Fatalf("repositories in %s", out)
	}
	node := func(repo string, path any) map[string]any {
		return map[string]any{"repo": repo, "path": path, "external": nil, "project": nil}
	}
	want := []map[string]any{
		{"type": "backend", "strength": "strong", "label": nil, "from": node("web", nil), "to": node("api", nil)},
		{"type": "contract_for", "strength": "loose", "label": nil, "from": node("api", "openapi"), "to": node("api", nil)},
		{"type": "copy_of", "strength": "loose", "label": nil, "from": node("web", "contract"), "to": node("api", "openapi")},
		{"type": "future_type", "strength": nil, "label": nil, "from": node("gone", "x"), "to": node("web", nil)},
	}
	if !reflect.DeepEqual(decoded.Relations, want) {
		t.Fatalf("relations in %s", out)
	}

	bare, _ := categoryFixture(t)
	shown, err = ShowProject(bare, "trip")
	if err != nil {
		t.Fatal(err)
	}
	if out, err = MarshalProject(shown); err != nil || strings.Count(string(out), `"parts":[]`) != 2 || !strings.Contains(string(out), `"relations":[],"groups":[],"externals":[]}`) {
		t.Fatalf("without parts and relations: %s %v", out, err)
	}
}

// A Project without strength, label or groups is shown as before, except that
// each relation has its strength and label null, and groups is an empty list.
// A stored strength goes before the default, and a group's members have the
// form of relation nodes.
func TestProjectShowJSONHasStrengthLabelAndGroups(t *testing.T) {
	t.Parallel()
	d, _, _ := relationFixture(t)
	shown, err := ShowProject(d, "trip")
	if err != nil {
		t.Fatal(err)
	}
	out, err := MarshalProject(shown)
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	var relations []map[string]any
	if err := json.Unmarshal(out, &top); err != nil || json.Unmarshal(top["relations"], &relations) != nil {
		t.Fatalf("%s %v", out, err)
	}
	keys := func(m any) []string {
		var out []string
		switch m := m.(type) {
		case map[string]json.RawMessage:
			for k := range m {
				out = append(out, k)
			}
		case map[string]any:
			for k := range m {
				out = append(out, k)
			}
		}
		slices.Sort(out)
		return out
	}
	if got := keys(top); !reflect.DeepEqual(got, []string{"externals", "groups", "kind", "project", "relations", "repositories", "schema_version", "scope", "workspace"}) || string(top["groups"]) != "[]" {
		t.Fatalf("top-level members %v in %s", got, out)
	}
	for _, r := range relations {
		if got := keys(r); !reflect.DeepEqual(got, []string{"from", "label", "strength", "to", "type"}) || r["label"] != nil {
			t.Fatalf("relation %v", r)
		}
	}

	if _, err := AddProjectRelation(d, "trip", ProjectRelation{Type: "backend", Strength: "loose", Label: "REST", From: ProjectNode{Repo: "web"}, To: ProjectNode{Repo: "api"}}); err != nil {
		t.Fatal(err)
	}
	for _, group := range []ProjectGroup{
		{ID: "trip", Name: "Trip", Area: "system", Kind: "app", Members: []ProjectNode{{Repo: "web"}, {Repo: "api", Path: "openapi"}}},
		{ID: "base", Area: "support", Members: []ProjectNode{{Repo: "api"}}},
	} {
		if _, err := SetProjectGroup(d, "trip", group); err != nil {
			t.Fatal(err)
		}
	}
	if shown, err = ShowProject(d, "trip"); err != nil {
		t.Fatal(err)
	}
	out, _ = MarshalProject(shown)
	var decoded struct {
		Relations []map[string]any `json:"relations"`
		Groups    []map[string]any `json:"groups"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatal(err)
	}
	node := func(repo string, path any) any {
		return map[string]any{"repo": repo, "path": path, "external": nil, "project": nil}
	}
	if r := decoded.Relations[0]; r["type"] != "backend" || r["strength"] != "loose" || r["label"] != "REST" {
		t.Fatalf("stored strength and label: %v", r)
	}
	want := []map[string]any{
		{"group_id": "trip", "name": "Trip", "area": "system", "kind": "app", "members": []any{node("web", nil), node("api", "openapi")}, "under_construction": false},
		{"group_id": "base", "name": nil, "area": "support", "kind": nil, "members": []any{node("api", nil)}, "under_construction": false},
	}
	if !reflect.DeepEqual(decoded.Groups, want) {
		t.Fatalf("groups in %s", out)
	}
}

// stepOneReadback is project show for relationFixture with group trip, as
// stage 1 gave it, with ROOT for the workspace root.
const stepOneReadback = `{"kind":"WorkspaceProjectReadback@1","schema_version":1,"workspace":{"root":"ROOT"},"scope":{"project_id":"trip"},"project":{"project_id":"trip","name":"trip","wrapper":"ROOT","repo_count":2,"companions":[]},"repositories":[{"repo_id":"api","status":"present","diagnostic":null,"locator":"ROOT/api","git_common_dir":"ROOT/api/.git","wrapper":null,"remote":null,"github_url":null,"category":null,"parts":[{"path":"openapi","category":"contract"}]},{"repo_id":"web","status":"present","diagnostic":null,"locator":"ROOT/web","git_common_dir":"ROOT/web/.git","wrapper":null,"remote":"git@example.invalid:web.git","github_url":null,"category":null,"parts":[{"path":"contract","category":"contract"}]}],"relations":[{"type":"backend","strength":"strong","label":null,"from":{"repo":"web","path":null},"to":{"repo":"api","path":null}},{"type":"contract_for","strength":"loose","label":null,"from":{"repo":"api","path":"openapi"},"to":{"repo":"api","path":null}},{"type":"copy_of","strength":"loose","label":null,"from":{"repo":"web","path":"contract"},"to":{"repo":"api","path":"openapi"}}],"groups":[{"group_id":"trip","name":"Trip","area":"system","kind":"app","members":[{"repo":"web","path":null},{"repo":"api","path":"openapi"}]}]}`

// take removes key from m and fails unless it held want.
func take(t *testing.T, m map[string]any, key string, want any) {
	t.Helper()
	got, present := m[key]
	if !present || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %#v (present %v) in %v, want %#v", key, got, present, m, want)
	}
	delete(m, key)
}

// A Project without purpose, externals or under construction is shown as in
// stage 1, except that each repository and part has purpose null and
// under_construction false, each group under_construction false, each node
// external and project null, externals is an empty list and the owner of the project
// null.
func TestProjectShowJSONWithoutStepTwoDataIsStepOneWithDefaults(t *testing.T) {
	t.Parallel()
	d, root, _ := relationFixture(t)
	if _, err := SetProjectGroup(d, "trip", ProjectGroup{ID: "trip", Name: "Trip", Area: "system", Kind: "app", Members: []ProjectNode{{Repo: "web"}, {Repo: "api", Path: "openapi"}}}); err != nil {
		t.Fatal(err)
	}
	shown, err := ShowProject(d, "trip")
	if err != nil {
		t.Fatal(err)
	}
	out, err := MarshalProject(shown)
	if err != nil {
		t.Fatal(err)
	}
	var got, want map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(stepOneReadback, "ROOT", root)), &want); err != nil {
		t.Fatal(err)
	}
	take(t, got, "externals", []any{})
	take(t, got["project"].(map[string]any), "owner", nil)
	for _, r := range got["repositories"].([]any) {
		take(t, r.(map[string]any), "purpose", nil)
		take(t, r.(map[string]any), "under_construction", false)
		for _, part := range r.(map[string]any)["parts"].([]any) {
			take(t, part.(map[string]any), "purpose", nil)
			take(t, part.(map[string]any), "under_construction", false)
		}
	}
	for _, r := range got["relations"].([]any) {
		take(t, r.(map[string]any)["from"].(map[string]any), "project", nil)
		take(t, r.(map[string]any)["to"].(map[string]any), "project", nil)
		take(t, r.(map[string]any)["from"].(map[string]any), "external", nil)
		take(t, r.(map[string]any)["to"].(map[string]any), "external", nil)
	}
	for _, g := range got["groups"].([]any) {
		take(t, g.(map[string]any), "under_construction", false)
		for _, n := range g.(map[string]any)["members"].([]any) {
			take(t, n.(map[string]any), "project", nil)
			take(t, n.(map[string]any), "external", nil)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("without the new fields:\n%v\nwant\n%v", got, want)
	}
}

// purpose and under_construction are shown on repositories, parts and
// groups, externals in their order, and an end in an external as
// {"repo": null, "path": null, "external": <id>, "project": null}.
func TestProjectShowJSONHasPurposeExternalsAndUnderConstruction(t *testing.T) {
	t.Parallel()
	d, _, _ := relationFixture(t)
	purpose, yes := "Plans trips", true
	steps := []func() (ProjectMetadataMutation, error){
		func() (ProjectMetadataMutation, error) {
			return SetProjectRepo(d, "trip", "api", workspacedef.NodeProperties{Purpose: &purpose, UnderConstruction: &yes})
		},
		func() (ProjectMetadataMutation, error) {
			return SetProjectPart(d, "trip", "api", "openapi", workspacedef.NodeProperties{Purpose: &purpose})
		},
		func() (ProjectMetadataMutation, error) {
			return SetProjectExternal(d, "trip", ProjectExternal{ID: "maps", Name: "Map service"})
		},
		func() (ProjectMetadataMutation, error) {
			return SetProjectExternal(d, "trip", ProjectExternal{ID: "pay", Name: "Payments"})
		},
		func() (ProjectMetadataMutation, error) {
			return AddProjectRelation(d, "trip", ProjectRelation{Type: "reads", Strength: "strong", From: ProjectNode{Repo: "api"}, To: ProjectNode{External: "maps"}})
		},
		func() (ProjectMetadataMutation, error) {
			return SetProjectGroup(d, "trip", ProjectGroup{ID: "trip", Area: "system", UnderConstruction: true, Members: []ProjectNode{{Repo: "web"}}})
		},
	}
	for i, step := range steps {
		if out, err := step(); err != nil || !out.Changed {
			t.Fatalf("step %d = %v, %v", i, out.Changed, err)
		}
	}
	shown, err := ShowProject(d, "trip")
	if err != nil {
		t.Fatal(err)
	}
	out, _ := MarshalProject(shown)
	var decoded struct {
		Repositories []map[string]any `json:"repositories"`
		Relations    []map[string]any `json:"relations"`
		Groups       []map[string]any `json:"groups"`
		Externals    []map[string]any `json:"externals"`
	}
	if err := json.Unmarshal(out, &decoded); err != nil {
		t.Fatal(err)
	}
	api := decoded.Repositories[0]
	if api["purpose"] != purpose || api["under_construction"] != true || decoded.Repositories[1]["purpose"] != nil ||
		!reflect.DeepEqual(api["parts"], []any{map[string]any{"path": "openapi", "category": "contract", "purpose": purpose, "under_construction": false}}) {
		t.Fatalf("repositories in %s", out)
	}
	if want := []map[string]any{{"id": "maps", "name": "Map service"}, {"id": "pay", "name": "Payments"}}; !reflect.DeepEqual(decoded.Externals, want) {
		t.Fatalf("externals in %s", out)
	}
	want := map[string]any{"type": "reads", "strength": "strong", "label": nil, "from": map[string]any{"repo": "api", "path": nil, "external": nil, "project": nil}, "to": map[string]any{"repo": nil, "path": nil, "external": "maps", "project": nil}}
	if !slices.ContainsFunc(decoded.Relations, func(r map[string]any) bool { return reflect.DeepEqual(r, want) }) {
		t.Fatalf("relation to an external in %s", out)
	}
	if g := decoded.Groups[0]; g["under_construction"] != true {
		t.Fatalf("group in %s", out)
	}
}

// A purpose is one line of at most 120 characters, an external has an ID and
// a one-line name, and a relation to an external that is not defined is
// refused, as is the removal of an external a relation ends in.
func TestProjectPurposeAndExternalsAreChecked(t *testing.T) {
	t.Parallel()
	d, root, _ := relationFixture(t)
	before, _ := os.ReadFile(filepath.Join(root, DefinitionsFile))
	props := func(purpose string) workspacedef.NodeProperties {
		return workspacedef.NodeProperties{Purpose: &purpose}
	}
	for name, test := range map[string]struct {
		err  error
		want string
	}{
		"long purpose":          {second(SetProjectRepo(d, "trip", "api", props(strings.Repeat("x", 121)))), "purpose must be one line of at most 120 characters"},
		"purpose with line":     {second(SetProjectRepo(d, "trip", "api", props("a\nb"))), "purpose must be one line"},
		"line separator":        {second(SetProjectPart(d, "trip", "api", "openapi", props("a b"))), "purpose must be one line"},
		"nothing to set":        {second(SetProjectRepo(d, "trip", "api", workspacedef.NodeProperties{})), "nothing to set: give --category, --purpose or --under-construction"},
		"external without name": {second(SetProjectExternal(d, "trip", ProjectExternal{ID: "maps"})), "an external needs a name"},
		"external name lines":   {second(SetProjectExternal(d, "trip", ProjectExternal{ID: "maps", Name: "a b"})), "external name must be one line"},
		"external ID":           {second(SetProjectExternal(d, "trip", ProjectExternal{ID: "Not valid", Name: "x"})), `external ID "Not valid"`},
		"unknown external":      {second(AddProjectRelation(d, "trip", ProjectRelation{Type: "reads", From: ProjectNode{Repo: "api"}, To: ProjectNode{External: "maps"}})), "external maps is not defined in Project trip"},
	} {
		if test.err == nil || !strings.Contains(test.err.Error(), test.want) {
			t.Errorf("%s: %v", name, test.err)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused change rewrote the definitions")
	}
	exactly := strings.Repeat("é", 120)
	if _, err := SetProjectRepo(d, "trip", "api", props(exactly)); err != nil {
		t.Fatalf("120 characters: %v", err)
	}
	if _, err := SetProjectExternal(d, "trip", ProjectExternal{ID: "maps", Name: "Maps"}); err != nil {
		t.Fatal(err)
	}
	relation := ProjectRelation{Type: "reads", From: ProjectNode{Repo: "api"}, To: ProjectNode{External: "maps"}}
	if _, err := AddProjectRelation(d, "trip", relation); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveProjectExternal(d, "trip", "maps"); err == nil || !strings.Contains(err.Error(), "external maps has relations: reads api -> external maps") {
		t.Fatalf("remove with a relation: %v", err)
	}
	if _, err := RemoveProjectRelation(d, "trip", relation); err != nil {
		t.Fatal(err)
	}
	if out, err := RemoveProjectExternal(d, "trip", "maps"); err != nil || !out.Changed || len(out.Project.Externals) != 0 {
		t.Fatalf("remove = %#v, %v", out, err)
	}
}

func second[T any](_ T, err error) error { return err }

func TestSetProjectRepoEmptyCategoryIsOnlyForAPlanningRepository(t *testing.T) {
	t.Parallel()
	d, root := categoryFixture(t)
	for _, repo := range []RepoID{"api", "web"} {
		if _, err := SetProjectRepo(d, "trip", repo, categoryOnly("docs")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := AddPlanningCompanionAt(d, root, "trip", filepath.Join(root, "api"), "api"); err != nil {
		t.Fatal(err)
	}
	if _, err := SetProjectRepo(d, "trip", "web", categoryOnly("")); err == nil || !strings.Contains(err.Error(), "a category is required") {
		t.Fatalf("repository that is no planning repository: %v", err)
	}
	out, err := SetProjectRepo(d, "trip", "api", categoryOnly(""))
	if err != nil || !out.Changed {
		t.Fatalf("planning repository = %#v, %v", out, err)
	}
	if got := definedRepos(t, root); got[0].Category != "" || got[1].Category != "docs" {
		t.Fatalf("repos %#v", got)
	}
	if again, err := SetProjectRepo(d, "trip", "api", categoryOnly("")); err != nil || again.Changed {
		t.Fatalf("again = %#v, %v", again, err)
	}
}
