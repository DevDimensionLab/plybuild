package cmd

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// gitInitDir makes dir a Git repository with an empty work tree, and with a
// .gitignore holding ignore when it is not empty.
func gitInitDir(t *testing.T, dir, ignore string) {
	t.Helper()
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if b, err := exec.Command("git", "-c", "core.hooksPath=/dev/null", "-C", dir, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("fixture Git: %v: %s", err, b)
	}
	if ignore != "" {
		if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(ignore), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// repoCheckFixture is a workspace with Project project and the repos given
// by ID and .gitignore content, each with category library.
func repoCheckFixture(t *testing.T, repos [][2]string) (taskwork.Dependencies, string) {
	t.Helper()
	d, root := viewFixture(t)
	inputs := []workspace.RepoInput{}
	for _, r := range repos {
		gitInitDir(t, filepath.Join(root, r[0]), r[1])
		inputs = append(inputs, workspace.RepoInput{RepoID: workspace.RepoID(r[0]), Path: filepath.Join(root, r[0]), Category: "library"})
	}
	if _, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "project", Name: "Repo check", Wrapper: root, Repos: inputs}); err != nil {
		t.Fatal(err)
	}
	return d, root
}

type repoCheckOutput struct {
	Kind    string `json:"kind"`
	Project string `json:"project"`
	Status  string `json:"status"`
	Repos   []struct {
		Repo    *string `json:"repo"`
		Locator string  `json:"locator"`
		Status  string  `json:"status"`
	} `json:"repos"`
}

func TestWorkspaceRepoCheckReportsBuildNotIgnored(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"ignored", ".build/\n"}, {"plain", "*.log\n"}, {"gone", ""}})
	// A planning repository that is no registered repository is checked too;
	// one that is, is checked once.
	gitInitDir(t, filepath.Join(root, "plan"), "")
	for _, locator := range []string{filepath.Join(root, "plan"), filepath.Join(root, "ignored")} {
		if _, err := workspace.UpdateProjectMetadata(d.Dependencies, workspace.ProjectMetadataInput{Operation: workspace.ProjectCompanionAdd, ProjectID: "project", Role: workspace.CompanionPlanning, Locator: locator}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("repo check with findings: err %v", err)
	}
	var v repoCheckOutput
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Kind != "PlyRepoCheck@1" || v.Project != "project" || v.Status != "findings" {
		t.Fatalf("repo check output %q: %v", out, err)
	}
	got := []string{}
	for _, r := range v.Repos {
		id := "-"
		if r.Repo != nil {
			id = *r.Repo
		}
		got = append(got, id+" "+strings.TrimPrefix(r.Locator, root)+" "+r.Status)
	}
	want := []string{"gone /gone missing", "ignored /ignored ok", "plain /plain build_not_ignored", "- /plan build_not_ignored"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("repo check rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestWorkspaceRepoCheckReportsAPlannerRepoThatIsNoPlanningCompanion(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"app", ".build/\n"}, {"plan", ".build/\n"}, {"marked", ".build/\n"}})
	if _, err := workspace.UpdateProjectMetadata(d.Dependencies, workspace.ProjectMetadataInput{Operation: workspace.ProjectCompanionAdd, ProjectID: "project", Role: workspace.CompanionPlanning, Locator: filepath.Join(root, "marked")}); err != nil {
		t.Fatal(err)
	}
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Agents = []workspacedef.Agent{
			{Name: "dev", Role: "developer", Repo: "app", Work: "standard"},
			{Name: "plan", Role: "planner", Repo: "plan", Work: "standard"},
			{Name: "marked", Role: "planner", Repo: "marked", Work: "standard"},
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	fix := "ply workspace project companion add project --role planning --path " + filepath.Join(root, "plan")

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("repo check with a planner repo outside the planning companions: err %v", err)
	}
	var v struct {
		Status string `json:"status"`
		Repos  []struct {
			Repo       string            `json:"repo"`
			Status     string            `json:"status"`
			Deviations []string          `json:"deviations"`
			Fixes      map[string]string `json:"fixes"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Status != "findings" || len(v.Repos) != 3 {
		t.Fatalf("repo check output %q: %v", out, err)
	}
	for _, r := range v.Repos {
		var wantDeviations []string
		var wantFixes map[string]string
		if r.Repo == "plan" {
			wantDeviations, wantFixes = []string{"planning_companion_missing"}, map[string]string{"planning_companion_missing": fix}
		}
		if r.Status != "ok" || !reflect.DeepEqual(r.Deviations, wantDeviations) || !reflect.DeepEqual(r.Fixes, wantFixes) {
			t.Fatalf("repo %s: %+v", r.Repo, r)
		}
	}

	text, _ := runWorkspaceView(t, d, "repo", "check", "--project", "project")
	if !strings.Contains(text, "plan: ok; planning_companion_missing: "+fix+"\n") || !strings.Contains(text, "app: ok\n") {
		t.Fatalf("repo check text %q", text)
	}
}

func TestWorkspaceRepoCheckPassesWhenEveryRepoIgnoresBuild(t *testing.T) {
	t.Parallel()
	d, _ := repoCheckFixture(t, [][2]string{{"one", ".build/\n"}, {"two", "/.build\n"}})

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project")
	if err != nil {
		t.Fatalf("repo check without findings: %v\n%s", err, out)
	}
	if !strings.Contains(out, "one: ok") || !strings.Contains(out, "two: ok") {
		t.Fatalf("repo check text %q", out)
	}
}

// A repository without category, or with one outside the fixed list, is a
// finding with the command that sets it. A planning repository needs none:
// its role is planning companion.
func TestWorkspaceRepoCheckReportsMissingAndUnknownCategory(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"bare", ".build/\n"}, {"odd", ".build/\n"}, {"plan", ".build/\n"}, {"set", ".build/\n"}})
	if _, err := workspace.UpdateProjectMetadata(d.Dependencies, workspace.ProjectMetadataInput{Operation: workspace.ProjectCompanionAdd, ProjectID: "project", Role: workspace.CompanionPlanning, Locator: filepath.Join(root, "plan")}); err != nil {
		t.Fatal(err)
	}
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		for i, category := range []string{"", "future-kind", "", "cli"} {
			defs.Projects[0].Repos[i].Category = category
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	fix := func(repo string) string {
		return "ply workspace project repo-category set project --repo " + repo + " --category <ui|service|batch|library|contract|cli|infra|docs|other>"
	}

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("repo check with repositories without a known category: err %v", err)
	}
	var v struct {
		Status string `json:"status"`
		Repos  []struct {
			Repo       string            `json:"repo"`
			Status     string            `json:"status"`
			Deviations []string          `json:"deviations"`
			Fixes      map[string]string `json:"fixes"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Status != "findings" || len(v.Repos) != 4 {
		t.Fatalf("repo check output %q: %v", out, err)
	}
	want := map[string]string{"bare": "category_missing", "odd": "category_unknown"}
	for _, r := range v.Repos {
		var wantDeviations []string
		var wantFixes map[string]string
		if deviation := want[r.Repo]; deviation != "" {
			wantDeviations, wantFixes = []string{deviation}, map[string]string{deviation: fix(r.Repo)}
		}
		if r.Status != "ok" || !reflect.DeepEqual(r.Deviations, wantDeviations) || !reflect.DeepEqual(r.Fixes, wantFixes) {
			t.Fatalf("repo %s: %+v", r.Repo, r)
		}
	}

	text, _ := runWorkspaceView(t, d, "repo", "check", "--project", "project")
	for _, line := range []string{"bare: ok; category_missing: " + fix("bare") + "\n", "odd: ok; category_unknown: " + fix("odd") + "\n", "plan: ok\n", "set: ok\n"} {
		if !strings.Contains(text, line) {
			t.Fatalf("repo check text %q lacks %q", text, line)
		}
	}
}

// A part with a category outside the fixed list is a finding of its
// repository, and a relation with a type outside the fixed list a finding of
// the Project, each with the command that corrects it.
func TestWorkspaceRepoCheckReportsUnknownPartCategoryAndRelationType(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"api", ".build/\n"}, {"web", ".build/\n"}})
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		p := &defs.Projects[0]
		p.Repos[0].Parts = []workspacedef.Part{{Path: "spec", Category: "future-kind"}, {Path: "openapi", Category: "contract"}, {Path: "my docs", Category: "weird"}}
		p.Relations = []workspacedef.Relation{
			{Type: "backend", From: workspacedef.Node{Repo: "web"}, To: workspacedef.Node{Repo: "api"}},
			{Type: "other type", From: workspacedef.Node{Repo: "api", Path: "spec"}, To: workspacedef.Node{Repo: "gone"}},
			{Type: "future_type", From: workspacedef.Node{Repo: "web"}, To: workspacedef.Node{Repo: "api"}},
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	const categories = " --category <ui|service|batch|library|contract|cli|infra|docs|other>"
	parts := "ply workspace project part set project --repo api --path 'my docs'" + categories + "; ply workspace project part set project --repo api --path spec" + categories
	relations := "ply workspace project relation remove project --type future_type --from web --to api; ply workspace project relation remove project --type 'other type' --from api:spec --to gone"

	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("repo check with unknown values: err %v", err)
	}
	var v struct {
		Status     string            `json:"status"`
		Deviations []string          `json:"deviations"`
		Fixes      map[string]string `json:"fixes"`
		Repos      []struct {
			Repo       string            `json:"repo"`
			Status     string            `json:"status"`
			Deviations []string          `json:"deviations"`
			Fixes      map[string]string `json:"fixes"`
		} `json:"repos"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Status != "findings" || len(v.Repos) != 2 {
		t.Fatalf("repo check output %q: %v", out, err)
	}
	missing := "ply workspace project relation remove project --type 'other type' --from api:spec --to gone"
	if !reflect.DeepEqual(v.Deviations, []string{"relation_type_unknown", "relation_node_missing"}) || !reflect.DeepEqual(v.Fixes, map[string]string{"relation_type_unknown": relations, "relation_node_missing": missing}) {
		t.Fatalf("Project findings %v %v", v.Deviations, v.Fixes)
	}
	if api := v.Repos[0]; api.Repo != "api" || api.Status != "ok" || !reflect.DeepEqual(api.Deviations, []string{"part_category_unknown"}) || !reflect.DeepEqual(api.Fixes, map[string]string{"part_category_unknown": parts}) {
		t.Fatalf("repo api: %+v", api)
	}
	if web := v.Repos[1]; web.Repo != "web" || web.Deviations != nil || web.Fixes != nil {
		t.Fatalf("repo web: %+v", web)
	}

	text, _ := runWorkspaceView(t, d, "repo", "check", "--project", "project")
	for _, line := range []string{"api: ok; part_category_unknown: " + parts + "\n", "web: ok\n", "relations: relation_type_unknown: " + relations + "\n"} {
		if !strings.Contains(text, line) {
			t.Fatalf("repo check text %q lacks %q", text, line)
		}
	}

	// Without unknown values the result has no Project findings.
	clean, _ := repoCheckFixture(t, [][2]string{{"one", ".build/\n"}})
	out, err = runWorkspaceView(t, clean, "repo", "check", "--project", "project", "--format", "json")
	if err != nil || strings.Contains(out, `"deviations"`) || strings.Contains(out, `"fixes"`) {
		t.Fatalf("repo check without findings: %s %v", out, err)
	}
}

// A relation end or group member that is no node of the Project, a node in two
// groups, and a strength, area or kind outside its list are findings of the
// Project, each with the command that corrects it. Reading keeps the values.
func TestWorkspaceRepoCheckReportsMissingNodesGroupsAndUnknownValues(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"api", ".build/\n"}, {"web", ".build/\n"}})
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		p := &defs.Projects[0]
		p.Repos[0].Parts = []workspacedef.Part{{Path: "openapi", Category: "contract"}}
		p.Relations = []workspacedef.Relation{
			{Type: "backend", From: workspacedef.Node{Repo: "web"}, To: workspacedef.Node{Repo: "api"}},
			{Type: "runs", Strength: "tight", Label: "ply cli", From: workspacedef.Node{Repo: "web"}, To: workspacedef.Node{Repo: "api", Path: "openapi"}},
			{Type: "reads", From: workspacedef.Node{Repo: "web"}, To: workspacedef.Node{Repo: "api", Path: "gone"}},
		}
		p.Groups = []workspacedef.Group{
			{ID: "app", Name: "The app", Area: "system", Kind: "app", Members: []workspacedef.Node{{Repo: "web"}, {Repo: "gone"}}},
			{ID: "base", Area: "core", Kind: "lib", Members: []workspacedef.Node{{Repo: "api"}, {Repo: "web"}}},
			{ID: "empty", Area: "support", Members: []workspacedef.Node{{Repo: "gone"}}},
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	const group = "ply workspace project group set project --group "
	want := map[string]string{
		"relation_node_missing":     "ply workspace project relation remove project --type reads --from web --to api:gone",
		"relation_strength_unknown": "ply workspace project relation add project --type runs --from web --to api:openapi --strength <strong|loose> --label 'ply cli'",
		"group_member_missing":      group + "app --name 'The app' --area system --kind app --member web; ply workspace project group remove project --group empty",
		"group_member_duplicated":   group + "base --area <system|support> --kind <app> --member api",
		"group_area_unknown":        group + "base --area <system|support> --kind <app> --member api",
		"group_kind_unknown":        group + "base --area <system|support> --kind <app> --member api",
	}
	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	if err == nil || ExitCode(err) != 1 {
		t.Fatalf("repo check with findings: err %v", err)
	}
	var v struct {
		Status     string            `json:"status"`
		Deviations []string          `json:"deviations"`
		Fixes      map[string]string `json:"fixes"`
	}
	wantDeviations := []string{"relation_node_missing", "relation_strength_unknown", "group_member_missing", "group_member_duplicated", "group_area_unknown", "group_kind_unknown"}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Status != "findings" || !reflect.DeepEqual(v.Deviations, wantDeviations) || !reflect.DeepEqual(v.Fixes, want) {
		t.Fatalf("repo check output %s: %v", out, err)
	}
	text, _ := runWorkspaceView(t, d, "repo", "check", "--project", "project")
	for _, line := range []string{"relations: relation_node_missing: " + want["relation_node_missing"] + "\n", "groups: group_area_unknown: " + want["group_area_unknown"] + "\n"} {
		if !strings.Contains(text, line) {
			t.Fatalf("repo check text %q lacks %q", text, line)
		}
	}
	shown, err := runWorkspaceView(t, d, "project", "show", "project", "--format", "json")
	if err != nil || !strings.Contains(shown, `"strength":"tight"`) || !strings.Contains(shown, `"area":"core","kind":"lib"`) || !strings.Contains(shown, `{"repo":"gone","path":null,"external":null,"project":null}`) {
		t.Fatalf("project show keeps the values as written: %s %v", shown, err)
	}
}

// The fixes repo check gives for the members of a group are one command per
// group without both its missing and its duplicated members, so that running
// them corrects the Project and keeps the rest of the group.
func TestWorkspaceRepoCheckGroupFixesSucceed(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"api", ".build/\n"}, {"web", ".build/\n"}})
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Groups = []workspacedef.Group{
			{ID: "one", Area: "system", Members: []workspacedef.Node{{Repo: "web"}}},
			{ID: "two", Area: "support", UnderConstruction: true, Members: []workspacedef.Node{{Repo: "api"}, {Repo: "web"}, {Repo: "gone"}}},
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	var v struct {
		Fixes map[string]string `json:"fixes"`
	}
	if err == nil || json.Unmarshal([]byte(out), &v) != nil {
		t.Fatalf("repo check = %s, %v", out, err)
	}
	const fix = "ply workspace project group set project --group two --area support --under-construction --member api"
	if want := map[string]string{"group_member_missing": fix, "group_member_duplicated": fix}; !reflect.DeepEqual(v.Fixes, want) {
		t.Fatalf("fixes %v", v.Fixes)
	}
	if _, err := runWorkspaceView(t, d, strings.Fields(strings.TrimPrefix(fix, "ply workspace "))...); err != nil {
		t.Fatalf("%s: %v", fix, err)
	}
	if out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json"); err != nil || strings.Contains(out, `"deviations"`) {
		t.Fatalf("repo check after the fix = %s, %v", out, err)
	}
	if out, err := runWorkspaceView(t, d, "project", "show", "project", "--format", "json"); err != nil || !strings.Contains(out, `"group_id":"two"`) || !strings.Contains(out, `"under_construction":true}`) {
		t.Fatalf("the fix keeps the group under construction: %s %v", out, err)
	}
}

// A relation to an external of the Project is no finding; one to an external
// that is not defined gives the Project relation_external_missing, with the
// command that registers the external once for all its relations. A fix that
// names a relation to an external names it with --to-external.
func TestWorkspaceRepoCheckReportsMissingExternals(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"api", ".build/\n"}, {"web", ".build/\n"}})
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		p := &defs.Projects[0]
		p.Externals = []workspacedef.External{{ID: "maps", Name: "Maps"}}
		p.Relations = []workspacedef.Relation{
			{Type: "reads", From: workspacedef.Node{Repo: "api"}, To: workspacedef.Node{External: "maps"}},
			{Type: "shows", Strength: "tight", From: workspacedef.Node{Repo: "web"}, To: workspacedef.Node{External: "maps"}},
			{Type: "reads", From: workspacedef.Node{Repo: "api"}, To: workspacedef.Node{External: "pay"}},
			{Type: "runs", From: workspacedef.Node{Repo: "web"}, To: workspacedef.Node{External: "pay"}},
		}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json")
	var v struct {
		Deviations []string          `json:"deviations"`
		Fixes      map[string]string `json:"fixes"`
	}
	if err == nil || json.Unmarshal([]byte(out), &v) != nil {
		t.Fatalf("repo check = %s, %v", out, err)
	}
	want := map[string]string{
		"relation_external_missing": "ply workspace project external set project --external pay --name <name>",
		"relation_strength_unknown": "ply workspace project relation add project --type shows --from web --to-external maps --strength <strong|loose>",
	}
	if !reflect.DeepEqual(v.Deviations, []string{"relation_external_missing", "relation_strength_unknown"}) || !reflect.DeepEqual(v.Fixes, want) {
		t.Fatalf("repo check output %s", out)
	}
	for _, fix := range []string{"project external set project --external pay --name Payments", "project relation add project --type shows --from web --to-external maps --strength loose"} {
		if _, err := runWorkspaceView(t, d, strings.Fields(fix)...); err != nil {
			t.Fatalf("%s: %v", fix, err)
		}
	}
	if out, err := runWorkspaceView(t, d, "repo", "check", "--project", "project", "--format", "json"); err != nil || strings.Contains(out, `"deviations"`) {
		t.Fatalf("repo check after the fix = %s, %v", out, err)
	}
}
