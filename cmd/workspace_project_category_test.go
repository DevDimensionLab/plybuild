package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

// categoryCommandFixture is a workspace whose Project trip has the members
// api and web without category, defined by ply workspace init --discover.
func categoryCommandFixture(t *testing.T) (taskwork.Dependencies, string, string) {
	t.Helper()
	d, root := viewFixture(t)
	for _, repo := range []string{"api", "web"} {
		fixtureRepo(t, filepath.Join(root, repo))
	}
	out, err := runWorkspaceView(t, d, "init", "--discover", "--project", "trip")
	if err != nil {
		t.Fatalf("init --discover: %v", err)
	}
	return d, root, out
}

// init --discover registers the repositories without category and prints the
// command that sets it, one line per repository.
func TestWorkspaceInitDiscoverNamesTheRepositoriesWithoutCategory(t *testing.T) {
	t.Parallel()
	d, root, out := categoryCommandFixture(t)
	const set = "ply workspace project repo-category set trip --repo %s --category <ui|service|batch|library|contract|cli|infra|docs|other>\n"
	want := "Ply workspace " + root + ": Project trip defined in ply-workspace.json with 2 repositories.\n" +
		"  api  api  no origin\n  web  web  no origin\n" +
		"  no category: " + strings.Replace(set, "%s", "api", 1) + "  no category: " + strings.Replace(set, "%s", "web", 1)
	if out != want {
		t.Fatalf("init --discover = %q, want %q", out, want)
	}
	raw, err := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	if err != nil || strings.Contains(string(raw), "category") {
		t.Fatalf("definitions %s %v", raw, err)
	}
	if _, err := runWorkspaceView(t, d, "project", "repo-category", "set", "trip", "--repo", "api", "--category", "contract"); err != nil {
		t.Fatal(err)
	}
	out, err = runWorkspaceView(t, d, "init", "--discover", "--project", "trip")
	if err != nil || strings.Contains(out, "--repo api") || !strings.Contains(out, "  no category: "+strings.Replace(set, "%s", "web", 1)) {
		t.Fatalf("rerun = %q, %v", out, err)
	}
}

func TestWorkspaceProjectRepoCategorySetCommand(t *testing.T) {
	t.Parallel()
	d, root, _ := categoryCommandFixture(t)
	out, err := runWorkspaceView(t, d, "project", "repo-category", "set", "trip", "--repo", "web", "--category", "ui")
	if err != nil || out != "Updated Project trip metadata in ply-workspace.json.\n" {
		t.Fatalf("set = %q, %v", out, err)
	}
	out, err = runWorkspaceView(t, d, "project", "repo-category", "set", "trip", "--repo", "web", "--category", "ui", "--format", "json")
	var decoded struct {
		Kind         string `json:"kind"`
		Changed      *bool  `json:"changed"`
		Repositories []struct {
			ID       string  `json:"repo_id"`
			Category *string `json:"category"`
		} `json:"repositories"`
	}
	if err != nil || json.Unmarshal([]byte(out), &decoded) != nil || decoded.Kind != workspace.ProjectReadbackKind || decoded.Changed == nil || *decoded.Changed ||
		len(decoded.Repositories) != 2 || decoded.Repositories[0].Category != nil || decoded.Repositories[1].Category == nil || *decoded.Repositories[1].Category != "ui" {
		t.Fatalf("unchanged set = %q, %v", out, err)
	}
	before, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	for want, args := range map[string][]string{
		`category "analysis" must be one of ui, service, batch, library, contract, cli, infra, docs, other`: {"trip", "--repo", "web", "--category", "analysis"},
		"nothing to set: give --category, --purpose or --under-construction":                                {"trip", "--repo", "web"},
		`repository ID "" must match`:     {"trip", "--category", "ui"},
		"repository cli is not a member":  {"trip", "--repo", "cli", "--category", "cli"},
		"expected exactly one Project ID": {"--repo", "web", "--category", "ui"},
		"--format must be text or json":   {"trip", "--repo", "web", "--category", "ui", "--format", "yaml"},
	} {
		out, err := runWorkspaceView(t, d, append([]string{"project", "repo-category", "set"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), string(workspace.ErrorProjectInvalidArguments)+":") || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused or unchanged category rewrote the definitions")
	}

	text, err := runWorkspaceView(t, d, "project", "show", "trip")
	if err != nil || !strings.Contains(text, "  api:\n    locator: "+filepath.Join(root, "api")+"\n    git common directory: "+filepath.Join(root, "api", ".git")+"\n    category: not set\n") ||
		!strings.Contains(text, "    git common directory: "+filepath.Join(root, "web", ".git")+"\n    category: ui\n") {
		t.Fatalf("project show = %q, %v", text, err)
	}
}

func TestWorkspaceProjectPartAndRelationCommands(t *testing.T) {
	t.Parallel()
	d, root, _ := categoryCommandFixture(t)
	for _, dir := range []string{filepath.Join(root, "api", "openapi"), filepath.Join(root, "web", "contract")} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	const updated, kept = "Updated Project trip metadata in ply-workspace.json.\n", "Kept Project trip metadata in ply-workspace.json.\n"
	for _, step := range []struct {
		want string
		args []string
	}{
		{updated, []string{"part", "set", "trip", "--repo", "api", "--path", "openapi", "--category", "contract"}},
		{kept, []string{"part", "set", "trip", "--repo", "api", "--path", "./openapi/", "--category", "contract"}},
		{updated, []string{"part", "set", "trip", "--repo", "web", "--path", "contract", "--category", "contract"}},
		{updated, []string{"relation", "add", "trip", "--type", "contract_for", "--from", "api:openapi", "--to", "api"}},
		{updated, []string{"relation", "add", "trip", "--type", "copy_of", "--from", "web:contract", "--to", "api:openapi"}},
		{updated, []string{"relation", "add", "trip", "--type", "backend", "--from", "web", "--to", "api"}},
		{kept, []string{"relation", "add", "trip", "--type", "backend", "--from", "web", "--to", "api"}},
		{updated, []string{"relation", "add", "trip", "--type", "client_for", "--from", "web", "--to", "api"}},
		{updated, []string{"relation", "remove", "trip", "--type", "client_for", "--from", "web", "--to", "api"}},
		{kept, []string{"relation", "remove", "trip", "--type", "client_for", "--from", "web", "--to", "api"}},
		{updated, []string{"relation", "add", "trip", "--type", "runs", "--from", "web", "--to", "api", "--strength", "strong", "--label", "ply commands"}},
		{kept, []string{"relation", "add", "trip", "--type", "runs", "--from", "web", "--to", "api", "--strength", "strong", "--label", "ply commands"}},
		{updated, []string{"relation", "add", "trip", "--type", "runs", "--from", "web", "--to", "api", "--label", "ply commands"}},
		{updated, []string{"group", "set", "trip", "--group", "app", "--name", "Trip app", "--area", "system", "--kind", "app", "--member", "web", "--member", "api"}},
		{kept, []string{"group", "set", "trip", "--group", "app", "--name", "Trip app", "--area", "system", "--kind", "app", "--member", "web", "--member", "api"}},
		{updated, []string{"group", "set", "trip", "--group", "contracts", "--area", "support", "--member", "api:openapi", "--member", "web:contract"}},
	} {
		if out := run(step.args...); out != step.want {
			t.Fatalf("%v = %q, want %q", step.args, out, step.want)
		}
	}

	text := run("show", "trip")
	want := "Repositories:\n" +
		"  api:\n    locator: " + filepath.Join(root, "api") + "\n    git common directory: " + filepath.Join(root, "api", ".git") + "\n    category: not set\n    parts:\n      openapi: contract\n" +
		"  web:\n    locator: " + filepath.Join(root, "web") + "\n    git common directory: " + filepath.Join(root, "web", ".git") + "\n    category: not set\n    parts:\n      contract: contract\n" +
		"Relations:\n  backend: web -> api\n  contract_for: api:openapi -> api\n  copy_of: web:contract -> api:openapi\n  runs: web -> api (label \"ply commands\")\n" +
		"Groups:\n  app (system, app, name \"Trip app\"): web, api\n  contracts (support): api:openapi, web:contract\n"
	if !strings.HasSuffix(text, want) {
		t.Fatalf("project show = %q, want the end %q", text, want)
	}

	before, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	for want, args := range map[string][]string{
		"part spec is not a directory of repository api":                         {"part", "set", "trip", "--repo", "api", "--path", "spec", "--category", "contract"},
		`part path "../web" must be a directory below the repository`:            {"part", "set", "trip", "--repo", "api", "--path", "../web", "--category", "contract"},
		`category "analysis" must be one of ui, service,`:                        {"part", "set", "trip", "--repo", "api", "--path", "openapi", "--category", "analysis"},
		"nothing to set: give --category, --purpose or --under-construction":     {"part", "set", "trip", "--repo", "api", "--path", "openapi"},
		`part path "" must be a directory below the repository`:                  {"part", "remove", "trip", "--repo", "api"},
		`relation type "docs_of" must be one of ` + workspace.RelationTypeList(): {"relation", "add", "trip", "--type", "docs_of", "--from", "web", "--to", "api"},
		`strength "weak" must be one of strong, loose`:                           {"relation", "add", "trip", "--type", "backend", "--from", "web", "--to", "api", "--strength", "weak"},
		"label must be one line of at most 40 characters":                        {"relation", "add", "trip", "--type", "backend", "--from", "web", "--to", "api", "--label", strings.Repeat("x", 41)},
		"an area is required: one of system, support":                            {"group", "set", "trip", "--group", "x", "--member", "web"},
		`area "core" must be one of system, support`:                             {"group", "set", "trip", "--group", "x", "--area", "core", "--member", "web"},
		`kind "lib" must be one of app`:                                          {"group", "set", "trip", "--group", "x", "--area", "system", "--kind", "lib", "--member", "web"},
		"a group needs at least one member":                                      {"group", "set", "trip", "--group", "x", "--area", "system"},
		`group ID "" must match`:                                                 {"group", "set", "trip", "--area", "system", "--member", "web"},
		"cli:x is no repository or registered part of Project trip":              {"group", "set", "trip", "--group", "x", "--area", "system", "--member", "cli:x"},
		`repository ID "Web" must match`:                                         {"group", "set", "trip", "--group", "x", "--area", "system", "--member", "Web"},
		`group ID "X" must match`:                                                {"group", "remove", "trip", "--group", "X"},
		"a relation type is required: one of backend,":                           {"relation", "add", "trip", "--from", "web", "--to", "api"},
		"cli is no repository or registered part of Project trip":                {"relation", "add", "trip", "--type", "backend", "--from", "cli", "--to", "api"},
		"api:spec is no repository or registered part of Project trip":           {"relation", "add", "trip", "--type", "copy_of", "--from", "web:contract", "--to", "api:spec"},
		"a relation ends in --to <node> or --to-external <id>":                   {"relation", "add", "trip", "--type", "backend", "--from", "web"},
		`repository ID "API" must match`:                                         {"relation", "remove", "trip", "--type", "backend", "--from", "web", "--to", "API:openapi"},
	} {
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), string(workspace.ErrorProjectInvalidArguments)+":") || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if out, err := runWorkspaceView(t, d, "project", "group", "set", "trip", "--group", "x", "--area", "system", "--member", "web"); err == nil || !strings.Contains(err.Error(), "web is in group app (Trip app); a node is in at most one group") || out != "" {
		t.Errorf("node in another group: %q %v", out, err)
	}
	if after, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused part, relation or group rewrote the definitions")
	}

	// part remove lists the relations and group members that left with the
	// part, in text and JSON.
	if out := run("part", "remove", "trip", "--repo", "web", "--path", "contract"); out != updated+"Removed relation copy_of: web:contract -> api:openapi\nRemoved group member contracts: web:contract\n" {
		t.Fatalf("part remove = %q", out)
	}
	var removal struct {
		Kind           string           `json:"kind"`
		Changed        *bool            `json:"changed"`
		Removed        []map[string]any `json:"removed_relations"`
		RemovedMembers []map[string]any `json:"removed_group_members"`
		Relations      []map[string]any `json:"relations"`
		Groups         []map[string]any `json:"groups"`
		Repositories   []struct {
			Parts []map[string]any `json:"parts"`
		} `json:"repositories"`
	}
	out := run("part", "remove", "trip", "--repo", "api", "--path", "openapi", "--format", "json")
	node := func(repo string, path any) map[string]any {
		return map[string]any{"repo": repo, "path": path, "external": nil, "project": nil}
	}
	if err := json.Unmarshal([]byte(out), &removal); err != nil || removal.Kind != workspace.ProjectReadbackKind || removal.Changed == nil || !*removal.Changed ||
		!reflect.DeepEqual(removal.Removed, []map[string]any{{"type": "contract_for", "strength": "loose", "label": nil, "from": node("api", "openapi"), "to": node("api", nil)}}) ||
		!reflect.DeepEqual(removal.RemovedMembers, []map[string]any{{"group_id": "contracts", "member": node("api", "openapi")}}) ||
		len(removal.Relations) != 2 || len(removal.Groups) != 2 || len(removal.Groups[1]["members"].([]any)) != 0 ||
		len(removal.Repositories) != 2 || len(removal.Repositories[0].Parts) != 0 {
		t.Fatalf("part remove JSON = %s, %v", out, err)
	}
	if out := run("part", "remove", "trip", "--repo", "api", "--path", "openapi", "--format", "json"); !strings.Contains(out, `"changed":false`) || !strings.Contains(out, `"removed_relations":[],"removed_group_members":[]`) {
		t.Fatalf("part remove of a part that is not registered = %s", out)
	}
	if out := run("group", "remove", "trip", "--group", "contracts"); out != updated {
		t.Fatalf("group remove = %q", out)
	}
	if out := run("group", "remove", "trip", "--group", "contracts"); out != kept {
		t.Fatalf("group remove of a group that is not there = %q", out)
	}
	if out := run("remove-member", "trip", "--repo", "web"); out != "Removed repository member web (web) from project trip in Ply workspace "+root+".\nRemoved relation backend: web -> api\nRemoved relation runs: web -> api\nRemoved group member app: web\n" {
		t.Fatalf("remove-member = %q", out)
	}
}

// graphNode is one row of the owner's table of 2026-12-25: a repository
// (<repo-id>) or a part of one (<repo-id>:<path>), its category and its
// relations as "<type> <node>".
type graphNode struct {
	node, category string
	relations      []string
}

// The repositories of the Projects trainloop and trip, as the model must hold
// them: a service with its contract as a part, clients with copies of it, a
// documentation repository with the deployment as a part, and a contract that
// is a repository of its own.
var graphProjects = map[string][]graphNode{
	"library-demo": {
		{"shared", "other", nil},
		{"shared:app", "ui", []string{"uses_library shared:text"}},
		{"shared:text", "library", nil},
		{"desktop", "ui", []string{"uses_library shared:text"}},
	},
	"trainloop": {
		{"trainloop-core", "service", nil},
		{"trainloop-core:openapi", "contract", []string{"contract_for trainloop-core"}},
		{"trainloop-web", "ui", []string{"backend trainloop-core"}},
		{"trainloop-web:contract", "contract", []string{"copy_of trainloop-core:openapi"}},
		{"trainloop-cli", "cli", []string{"backend trainloop-core"}},
		{"trainloop-cli:contract", "contract", []string{"copy_of trainloop-core:openapi"}},
		{"trainloop", "docs", nil},
		{"trainloop:deploy", "infra", []string{"infra_for trainloop-core", "infra_for trainloop-web"}},
	},
	"trip": {
		{"trip-service", "service", nil},
		{"trip-openapi", "contract", []string{"contract_for trip-service"}},
		{"trip-service:modules/tripos-api-contract", "contract", []string{"copy_of trip-openapi"}},
		{"trip-frontend", "ui", []string{"backend trip-service"}},
		{"trip-ios", "ui", []string{"backend trip-service"}},
		{"trip-cli", "cli", []string{"backend trip-service"}},
		{"trip-ios:OpenAPI", "contract", []string{"copy_of trip-openapi"}},
		{"trip-systemdoc", "docs", nil},
		{"trip-roadtrip-europa-2026", "docs", nil},
		{"trip-workflow", "cli", nil},
	},
}

// The whole table is registered with the commands in one workspace and read
// back from project show: every repository with its category and parts, every
// relation, and repo_count as the number of repositories.
func TestWorkspaceProjectShowsTheRegisteredGraph(t *testing.T) {
	t.Parallel()
	d, root := viewFixture(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	type shownNode struct {
		Repo string  `json:"repo"`
		Path *string `json:"path"`
	}
	type shownProject struct {
		Project struct {
			RepoCount int `json:"repo_count"`
		} `json:"project"`
		Repositories []struct {
			ID       string  `json:"repo_id"`
			Category *string `json:"category"`
			Parts    []struct {
				Path     string `json:"path"`
				Category string `json:"category"`
			} `json:"parts"`
		} `json:"repositories"`
		Relations []struct {
			Type string    `json:"type"`
			From shownNode `json:"from"`
			To   shownNode `json:"to"`
		} `json:"relations"`
	}
	for project, nodes := range graphProjects {
		wrapper := filepath.Join(root, project)
		var repos []string
		for _, n := range nodes {
			repo, part, isPart := strings.Cut(n.node, ":")
			if !isPart {
				fixtureRepo(t, filepath.Join(wrapper, repo))
				repos = append(repos, repo)
			} else if err := os.MkdirAll(filepath.Join(wrapper, repo, filepath.FromSlash(part)), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		category := func(node string) string {
			for _, n := range nodes {
				if n.node == node {
					return n.category
				}
			}
			t.Fatalf("no node %s", node)
			return ""
		}
		// The first two repositories come with the Project, the rest as members.
		run("add", project, "--name", project, "--wrapper", wrapper,
			"--repo", repos[0]+"="+filepath.Join(wrapper, repos[0]), "--category", repos[0]+"="+category(repos[0]),
			"--repo", repos[1]+"="+filepath.Join(wrapper, repos[1]), "--category", repos[1]+"="+category(repos[1]))
		for _, repo := range repos[2:] {
			run("add-member", project, "--repo", repo+"="+filepath.Join(wrapper, repo), "--category", category(repo))
		}
		wantRepos, wantRelations := map[string]string{}, []string{}
		for _, n := range nodes {
			repo, part, isPart := strings.Cut(n.node, ":")
			if isPart {
				run("part", "set", project, "--repo", repo, "--path", part, "--category", n.category)
				wantRepos[repo] += " " + part + "=" + n.category
			} else {
				wantRepos[repo] = n.category + wantRepos[repo]
			}
		}
		for _, n := range nodes {
			for _, relation := range n.relations {
				relationType, target, _ := strings.Cut(relation, " ")
				run("relation", "add", project, "--type", relationType, "--from", n.node, "--to", target)
				wantRelations = append(wantRelations, relationType+" "+n.node+" "+target)
			}
		}

		var shown shownProject
		out := run("show", "--format", "json", "--", project)
		if err := json.Unmarshal([]byte(out), &shown); err != nil {
			t.Fatalf("project show %s: %v", out, err)
		}
		gotRepos := map[string]string{}
		for _, r := range shown.Repositories {
			if r.Category == nil {
				t.Fatalf("repository %s has no category in %s", r.ID, out)
			}
			gotRepos[r.ID] = *r.Category
			for _, part := range r.Parts {
				gotRepos[r.ID] += " " + part.Path + "=" + part.Category
			}
		}
		node := func(n shownNode) string {
			if n.Path == nil {
				return n.Repo
			}
			return n.Repo + ":" + *n.Path
		}
		gotRelations := []string{}
		for _, r := range shown.Relations {
			gotRelations = append(gotRelations, r.Type+" "+node(r.From)+" "+node(r.To))
		}
		sort.Strings(gotRelations)
		sort.Strings(wantRelations)
		if !reflect.DeepEqual(gotRepos, wantRepos) || !reflect.DeepEqual(gotRelations, wantRelations) || shown.Project.RepoCount != len(repos) || len(shown.Repositories) != len(repos) {
			t.Fatalf("Project %s:\nrepositories %v\nwant         %v\nrelations %v\nwant      %v\nrepo_count %d of %d", project, gotRepos, wantRepos, gotRelations, wantRelations, shown.Project.RepoCount, len(repos))
		}
	}
	// Each Project has what the table gives it and nothing else.
	if len(graphProjects["trainloop"]) != 8 || len(graphProjects["trip"]) != 10 {
		t.Fatal("the table lost rows")
	}
}

// companion add --repo names the repositories a planning companion plans for.
// project show gives them, and the repository registered at the companion's
// path, in JSON and text.
func TestWorkspaceProjectCompanionAddStoresTheRepositoriesItPlansFor(t *testing.T) {
	t.Parallel()
	d, root, _ := categoryCommandFixture(t)
	plans := filepath.Join(root, "plans")
	if err := os.Mkdir(plans, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	const updated = "Updated Project trip metadata in ply-workspace.json.\n"
	if out := run("companion", "add", "trip", "--role", "planning", "--path", "plans", "--repo", "web", "--repo", "api"); out != updated {
		t.Fatalf("companion add = %q", out)
	}
	if out := run("companion", "add", "trip", "--role", "planning", "--path", "api"); out != updated {
		t.Fatalf("companion add of a repository = %q", out)
	}
	var shown struct {
		Project struct {
			Companions []map[string]any `json:"companions"`
		} `json:"project"`
	}
	out := run("show", "--format", "json", "--", "trip")
	want := []map[string]any{
		{"role": "planning", "locator": filepath.Join(root, "api"), "repos": []any{}, "targets": []any{}, "repo_id": "api"},
		{"role": "planning", "locator": plans, "repos": []any{"api", "web"}, "targets": []any{map[string]any{"repo": "api", "path": nil}, map[string]any{"repo": "web", "path": nil}}, "repo_id": nil},
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil || !reflect.DeepEqual(shown.Project.Companions, want) {
		t.Fatalf("project show = %s, %v", out, err)
	}
	if text := run("show", "trip"); !strings.HasSuffix(text, "Companions:\n  planning: "+filepath.Join(root, "api")+"\n  planning: "+plans+" (repos: api, web)\n") {
		t.Fatalf("project show = %q", text)
	}
	before, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	for want, args := range map[string][]string{
		"repository cli is not a member of Project trip":     {"companion", "add", "trip", "--role", "planning", "--path", "plans", "--repo", "cli"},
		"only companion add or set --role planning takes it": {"companion", "add", "trip", "--role", "docs", "--path", "plans", "--repo", "api"},
		"unknown flag: --repo":                               {"companion", "remove", "trip", "--role", "planning", "--path", "plans", "--repo", "api"},
	} {
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if after, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused companion rewrote the definitions")
	}
}

// repo-category set and part set change only the flags given, external set and
// remove register the nodes outside the Project, relation add and remove take
// --to-external in place of --to, and group set takes --under-construction.
func TestWorkspaceProjectPurposeExternalAndUnderConstructionCommands(t *testing.T) {
	t.Parallel()
	d, root, _ := categoryCommandFixture(t)
	if err := os.Mkdir(filepath.Join(root, "api", "openapi"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	const updated, kept = "Updated Project trip metadata in ply-workspace.json.\n", "Kept Project trip metadata in ply-workspace.json.\n"
	for _, step := range []struct {
		want string
		args []string
	}{
		{updated, []string{"repo-category", "set", "trip", "--repo", "api", "--category", "service"}},
		{updated, []string{"repo-category", "set", "trip", "--repo", "api", "--purpose", "Plans trips", "--under-construction"}},
		{kept, []string{"repo-category", "set", "trip", "--repo", "api", "--under-construction=true"}},
		{updated, []string{"repo-category", "set", "trip", "--repo", "web", "--purpose", "Shows trips", "--under-construction"}},
		{updated, []string{"repo-category", "set", "trip", "--repo", "web", "--purpose", "", "--under-construction=false"}},
		{updated, []string{"part", "set", "trip", "--repo", "api", "--path", "openapi", "--category", "contract"}},
		{updated, []string{"part", "set", "trip", "--repo", "api", "--path", "openapi", "--purpose", "Trip API", "--under-construction"}},
		{updated, []string{"external", "set", "trip", "--external", "maps", "--name", "Map service"}},
		{kept, []string{"external", "set", "trip", "--external", "maps", "--name", "Map service"}},
		{updated, []string{"relation", "add", "trip", "--type", "reads", "--from", "api", "--to-external", "maps", "--strength", "strong"}},
		{updated, []string{"group", "set", "trip", "--group", "app", "--area", "system", "--member", "web", "--under-construction"}},
	} {
		if out := run(step.args...); out != step.want {
			t.Fatalf("%v = %q, want %q", step.args, out, step.want)
		}
	}
	var shown struct {
		Repositories []map[string]any `json:"repositories"`
		Relations    []map[string]any `json:"relations"`
		Groups       []map[string]any `json:"groups"`
		Externals    []map[string]any `json:"externals"`
	}
	out := run("show", "trip", "--format", "json")
	if err := json.Unmarshal([]byte(out), &shown); err != nil {
		t.Fatal(err)
	}
	api, web := shown.Repositories[0], shown.Repositories[1]
	if api["category"] != "service" || api["purpose"] != "Plans trips" || api["under_construction"] != true || web["purpose"] != nil || web["under_construction"] != false ||
		!reflect.DeepEqual(api["parts"], []any{map[string]any{"path": "openapi", "category": "contract", "purpose": "Trip API", "under_construction": true}}) {
		t.Fatalf("repositories in %s", out)
	}
	wantRelation := map[string]any{"type": "reads", "strength": "strong", "label": nil, "from": map[string]any{"repo": "api", "path": nil, "external": nil, "project": nil}, "to": map[string]any{"repo": nil, "path": nil, "external": "maps", "project": nil}}
	if !reflect.DeepEqual(shown.Relations, []map[string]any{wantRelation}) || !reflect.DeepEqual(shown.Externals, []map[string]any{{"id": "maps", "name": "Map service"}}) ||
		shown.Groups[0]["under_construction"] != true {
		t.Fatalf("relations, externals and groups in %s", out)
	}
	if text := run("show", "trip"); !strings.Contains(text, "Relations:\n  reads: api -> external maps (strength strong)\n") {
		t.Fatalf("project show = %q", text)
	}

	before, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	for want, args := range map[string][]string{
		"purpose must be one line of at most 120 characters":          {"repo-category", "set", "trip", "--repo", "api", "--purpose", strings.Repeat("x", 121)},
		"purpose must be one line":                                    {"part", "set", "trip", "--repo", "api", "--path", "openapi", "--purpose", "a\u2028b"},
		"api:spec is no registered part; a new part needs a category": {"part", "set", "trip", "--repo", "api", "--path", "spec", "--purpose", "Spec"},
		`invalid argument "maybe" for "--under-construction"`:         {"group", "set", "trip", "--group", "app", "--area", "system", "--member", "web", "--under-construction=maybe"},
		"an external needs a name":                                    {"external", "set", "trip", "--external", "pay"},
		`external ID "" must match`:                                   {"external", "remove", "trip"},
		"give --to or --to-external, not both":                        {"relation", "add", "trip", "--type", "reads", "--from", "api", "--to", "web", "--to-external", "maps"},
		"a relation ends in --to <node> or --to-external <id>":        {"relation", "remove", "trip", "--type", "reads", "--from", "api"},
		"external pay is not defined in Project trip":                 {"relation", "add", "trip", "--type", "reads", "--from", "api", "--to-external", "pay"},
	} {
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), want) || !strings.HasPrefix(err.Error(), string(workspace.ErrorProjectInvalidArguments)+":") || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	// --to given empty still counts as given.
	for _, command := range []string{"add", "remove"} {
		args := []string{"project", "relation", command, "trip", "--type", "reads", "--from", "api", "--to=", "--to-external", "maps"}
		if out, err := runWorkspaceView(t, d, args...); err == nil || !strings.Contains(err.Error(), "give --to or --to-external, not both") || out != "" {
			t.Errorf("%v: %q %v", args, out, err)
		}
	}
	if out, err := runWorkspaceView(t, d, "project", "external", "remove", "trip", "--external", "maps"); err == nil || !strings.Contains(err.Error(), "external maps has relations: reads api -> external maps") || out != "" {
		t.Errorf("remove of an external with a relation: %q %v", out, err)
	}
	if after, _ := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile)); string(after) != string(before) {
		t.Fatal("a refused change rewrote the definitions")
	}
	if out := run("relation", "remove", "trip", "--type", "reads", "--from", "api", "--to-external", "maps"); out != updated {
		t.Fatalf("relation remove = %q", out)
	}
	if out := run("external", "remove", "trip", "--external", "maps", "--format", "json"); !strings.Contains(out, `"externals":[]`) || !strings.Contains(out, `"changed":true`) {
		t.Fatalf("external remove = %s", out)
	}
}

// relation help says, for every relation type, what --from is to --to.
func TestWorkspaceProjectRelationHelpGivesTheDirectionOfEveryType(t *testing.T) {
	var relation *cobra.Command
	for _, c := range newWorkspaceProjectCategoryCommands(workspace.SystemDependencies()) {
		if c.Name() == "relation" {
			relation = c
		}
	}
	if relation == nil {
		t.Fatal("relation command missing")
	}
	sentences := strings.Split(relation.Long, ". ")
	for _, relationType := range workspacedef.RelationTypes() {
		found := false
		for _, s := range sentences {
			if strings.HasPrefix(s, relationType+": ") && strings.Contains(s, "--from") && strings.Contains(s, "--to") {
				found = true
			}
		}
		if !found {
			t.Errorf("no sentence %q gives the direction of --from and --to in:\n%s", relationType+": …", relation.Long)
		}
	}
}

func TestWorkspaceProjectRelationToAnotherProject(t *testing.T) {
	t.Parallel()
	d, root := viewFixture(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, args...)
		if err != nil {
			t.Fatalf("workspace %v: %v\n%s", args, err, out)
		}
		return out
	}
	web := filepath.Join(root, "client", "web")
	fixtureRepo(t, web)
	if err := os.WriteFile(filepath.Join(web, ".gitignore"), []byte(".build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("project", "add", "project", "--name", "Client", "--wrapper", filepath.Dir(web), "--repo", "web="+web, "--category", "web=ui")
	repo := filepath.Join(root, "services", "api")
	fixtureRepo(t, repo)
	if err := os.Mkdir(filepath.Join(repo, "spec"), 0o755); err != nil {
		t.Fatal(err)
	}
	run("project", "add", "services", "--name", "Services", "--wrapper", filepath.Dir(repo), "--repo", "api="+repo, "--category", "api=service")
	run("project", "part", "set", "services", "--repo", "api", "--path", "spec", "--category", "contract")
	run("project", "relation", "add", "project", "--type", "reads", "--from", "web", "--to", "api:spec", "--to-project", "services")
	if got := run("project", "show", "project"); !strings.Contains(got, "  reads: web -> api:spec (Project services)\n") {
		t.Fatal(got)
	}
	var shown struct {
		Relations []struct{ To map[string]any }
	}
	got := run("project", "show", "project", "--format", "json")
	if err := json.Unmarshal([]byte(got), &shown); err != nil || len(shown.Relations) != 1 || !reflect.DeepEqual(shown.Relations[0].To, map[string]any{"repo": "api", "path": "spec", "external": nil, "project": "services"}) {
		t.Fatalf("project show: %s, %v", got, err)
	}
	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{[]string{"--to", "api", "--to-project", "absent"}, "Project absent is not defined"},
		{[]string{"--to", "web", "--to-project", "services"}, "no repository or registered part of Project services"},
		{[]string{"--to", "api:other", "--to-project", "services"}, "no repository or registered part of Project services"},
		{[]string{"--to-external", "maps", "--to-project", "services"}, "--to-project"},
	} {
		args := append([]string{"project", "relation", "add", "project", "--type", "reads", "--from", "web"}, tc.flags...)
		if _, err := runWorkspaceView(t, d, args...); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("workspace %v: %v, want %q", args, err, tc.want)
		}
	}
	run("project", "move-member", "services", "--repo", "api", "--to", "backend="+repo)
	if got := run("project", "show", "project"); !strings.Contains(got, "  reads: web -> backend:spec (Project services)\n") {
		t.Fatal(got)
	}
	run("repo", "check", "--project", "project")
	run("project", "part", "remove", "services", "--repo", "backend", "--path", "spec")
	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	var check struct{ Fixes map[string]string }
	if err == nil || json.Unmarshal([]byte(out), &check) != nil {
		t.Fatalf("repo check: %s, %v", out, err)
	}
	fix := check.Fixes["relation_node_missing"]
	if fix != "ply workspace project relation remove project --type reads --from web --to backend:spec --to-project services" {
		t.Fatalf("unexpected removal command %q", fix)
	}
	run(strings.Fields(fix)[2:]...)
	run("repo", "check", "--project", "project")
}

func TestPlanningCompanionReplacesRegisteredTargets(t *testing.T) {
	t.Parallel()
	d, root, _ := categoryCommandFixture(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, append([]string{"project"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	if err := os.Mkdir(filepath.Join(root, "api", "forms"), 0755); err != nil {
		t.Fatal(err)
	}
	run("part", "set", "trip", "--repo", "api", "--path", "forms", "--category", "ui")
	companion := func(op string, flags ...string) string {
		t.Helper()
		return run(append([]string{"companion", op, "trip", "--role", "planning", "--path", "web"}, flags...)...)
	}
	companion("add")
	companion("set", "--repo", "api:forms")
	var shown struct {
		Project struct {
			Companions []struct {
				Repos   []string
				Targets []map[string]any
			}
		}
	}
	check := func(targets []map[string]any) {
		t.Helper()
		raw := run("show", "trip", "--format", "json")
		if err := json.Unmarshal([]byte(raw), &shown); err != nil || len(shown.Project.Companions) != 1 {
			t.Fatalf("show: %s, %v", raw, err)
		}
		c := shown.Project.Companions[0]
		if !reflect.DeepEqual(c.Repos, []string{"api"}) || !reflect.DeepEqual(c.Targets, targets) {
			t.Fatalf("companion: %+v", c)
		}
	}
	part := []map[string]any{{"repo": "api", "path": "forms"}}
	check(part)
	if got := companion("add", "--repo", "api:forms"); !strings.HasPrefix(got, "Kept") {
		t.Fatal(got)
	}
	before, err := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--path", "web", "--role", "planning", "--repo", "web", "--repo", "api:missing"},
		{"--path", "api", "--role", "planning", "--repo", "web"},
		{"--path", "web", "--role", "docs"},
	} {
		if _, err := runWorkspaceView(t, d, append([]string{"project", "companion", "set", "trip"}, args...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	after, err := os.ReadFile(filepath.Join(root, workspace.DefinitionsFile))
	if err != nil || string(after) != string(before) {
		t.Fatal("failed set changed definitions", err)
	}
	check(part)
	companion("add", "--repo", "api")
	check([]map[string]any{{"repo": "api", "path": nil}})
	if got := companion("add", "--repo", "api:forms"); !strings.HasPrefix(got, "Kept") {
		t.Fatal(got)
	}
	companion("set")
	if got := companion("add", "--repo", "api:forms"); !strings.HasPrefix(got, "Kept") {
		t.Fatal(got)
	}
}
