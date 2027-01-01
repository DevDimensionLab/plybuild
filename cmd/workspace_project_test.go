package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

func TestWorkspaceProjectCommandShape(t *testing.T) {
	command := newWorkspaceProjectCommand(taskwork.Dependencies{})
	root := &cobra.Command{Use: "ply"}
	workspaceParent := &cobra.Command{Use: "workspace"}
	root.AddCommand(workspaceParent)
	workspaceParent.AddCommand(command)

	if command.Use != "project" || command.Short != "Manage projects in a Ply workspace" ||
		command.Long != "Register and inspect projects owned by the containing Ply workspace." ||
		command.Example != "  ply workspace project add ply --name Ply --wrapper ../ply --repo ply=../ply/main --category ply=cli\n  ply workspace project list" ||
		command.CommandPath() != "ply workspace project" || command.Runnable() {
		t.Fatalf("project metadata = %#v", command)
	}

	tests := []struct {
		name    string
		use     string
		short   string
		long    string
		example string
	}{
		{name: "add", use: "add <project-id>", short: "Register a project and any explicit repository members", long: "Register one project, its wrapper, and any explicit Git repository members in the containing Ply workspace.\nWithout --repo the project has no repositories. Each repository needs its category as --category <repo-id>=<category>: ui, service, batch, library, contract, cli, infra, docs, other.", example: "  ply workspace project add ply --name Ply --wrapper ../ply --repo ply=../ply/main --category ply=cli"},
		{name: "show", use: "show <project-id>", short: "Show a registered project", long: "Show the stored wrapper and repository members for one project in the containing Ply workspace, each with its category and registered parts, the companions with the repositories a planning companion plans for, and the relations between repositories and parts.", example: "  ply workspace project show ply\n  ply workspace project show --format json -- ply"},
		{name: "list", use: "list", short: "List registered projects", long: "List projects registered in the containing Ply workspace.", example: "  ply workspace project list\n  ply workspace project list --format json"},
	}
	for _, test := range tests {
		child, _, err := command.Find([]string{test.name})
		if err != nil {
			t.Fatal(err)
		}
		if child == command || child.Use != test.use || child.Short != test.short || child.Long != test.long || child.Example != test.example || !child.Runnable() || child.Args == nil {
			t.Fatalf("%s metadata = Use %q Short %q Long %q Example %q runnable %t", test.name, child.Use, child.Short, child.Long, child.Example, child.Runnable())
		}
	}

	add, _, _ := command.Find([]string{"add"})
	add.InitDefaultHelpFlag()
	flags := map[string]*pflag.Flag{}
	add.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) { flags[flag.Name] = flag })
	if len(flags) != 5 || flags["name"].Shorthand != "n" || flags["name"].Usage != "project display name" ||
		flags["wrapper"].Shorthand != "w" || flags["wrapper"].Usage != "project wrapper directory" ||
		flags["repo"].Shorthand != "r" || flags["repo"].Value.Type() != "stringArray" || flags["repo"].Usage != "repository member as <repo-id>=<path>" ||
		flags["category"].Value.Type() != "stringArray" || flags["category"].Usage != "category of a repository member as <repo-id>=<category>: ui, service, batch, library, contract, cli, infra, docs, other" {
		t.Fatalf("add flags = %#v", flags)
	}
	for _, name := range []string{"name", "wrapper"} {
		if !reflect.DeepEqual(flags[name].Annotations[cobra.BashCompOneRequiredFlag], []string{"true"}) {
			t.Fatalf("flag %s is not required: %#v", name, flags[name].Annotations)
		}
	}
	if len(flags["repo"].Annotations) != 0 {
		t.Fatalf("flag repo is required: %#v", flags["repo"].Annotations)
	}
	for _, name := range []string{"show", "list"} {
		child, _, _ := command.Find([]string{name})
		child.InitDefaultHelpFlag()
		count := 0
		child.LocalNonPersistentFlags().VisitAll(func(flag *pflag.Flag) { count++ })
		if count != 2 || child.Flags().Lookup("format").DefValue != "text" {
			t.Fatalf("%s local flag count = %d", name, count)
		}
	}
}

func TestWorkspaceProjectCommandsCallUseCasesAndRenderSortedOutput(t *testing.T) {
	addCalls := 0
	showCalls := 0
	listCalls := 0
	services := workspaceProjectServices{
		add: func(input workspace.ProjectAddInput) (workspace.ProjectResult, error) {
			addCalls++
			if input.ProjectID != "trip" || input.Name != "Trip" || input.Wrapper != "../trip" || !reflect.DeepEqual(input.Repos, []workspace.RepoInput{{RepoID: "service", Path: "../service", Category: "service"}, {RepoID: "api", Path: "../api,mirror", Category: "contract"}}) {
				t.Fatalf("add input = %#v", input)
			}
			return workspace.ProjectResult{
				Workspace: "/workspace",
				Project:   workspace.ProjectRecord{ID: "trip", Name: "Trip", Wrapper: "/trip", RepoIDs: []workspace.RepoID{"api", "service"}},
				Repos: []workspace.RepoRecord{
					{ID: "service", Locator: "/service", GitCommonDir: "/service/.git", Category: "service"},
					{ID: "api", Locator: "/api", GitCommonDir: "/api/.git", Category: "contract"},
				},
				Created: true,
			}, nil
		},
		show: func(id workspace.ProjectID) (workspace.ProjectResult, error) {
			showCalls++
			if id != "trip" {
				t.Fatalf("show ID = %s", id)
			}
			return workspace.ProjectResult{Workspace: "/workspace", Project: workspace.ProjectRecord{ID: "trip", Name: "Trip", Wrapper: "/trip", RepoIDs: []workspace.RepoID{"api"}}, Repos: []workspace.RepoRecord{{ID: "api", Locator: "/api", GitCommonDir: "/api/.git"}}}, nil
		},
		list: func() (workspace.ProjectListResult, error) {
			listCalls++
			return workspace.ProjectListResult{Workspace: "/workspace", Projects: []workspace.ProjectRecord{
				{ID: "trip", Name: "Trip", Wrapper: "/trip", RepoIDs: []workspace.RepoID{"api", "service"}},
				{ID: "ply", Name: "Ply", Wrapper: "/ply", RepoIDs: []workspace.RepoID{"ply"}},
			}}, nil
		},
	}

	stdout, stderr, err := executeProjectCommand(t, services, "add", "trip", "--name", "Trip", "--wrapper", "../trip", "--repo", "service=../service", "--repo", "api=../api,mirror", "--category", "api=contract", "--category", "service=service")
	if err != nil || stderr != "" {
		t.Fatalf("add error = %v, stderr = %q", err, stderr)
	}
	wantAdd := "Added project trip (Trip) to Ply workspace /workspace.\nWrapper: /trip\nRepositories:\n  api:\n    locator: /api\n    git common directory: /api/.git\n    category: contract\n  service:\n    locator: /service\n    git common directory: /service/.git\n    category: service\n"
	if stdout != wantAdd {
		t.Fatalf("add stdout = %q, want %q", stdout, wantAdd)
	}

	stdout, stderr, err = executeProjectCommand(t, services, "show", "trip")
	if err != nil || stderr != "" {
		t.Fatalf("show error = %v, stderr = %q", err, stderr)
	}
	wantShow := "Project trip (Trip) in Ply workspace /workspace.\nWrapper: /trip\nRepositories:\n  api:\n    locator: /api\n    git common directory: /api/.git\n    category: not set\n"
	if stdout != wantShow {
		t.Fatalf("show stdout = %q, want %q", stdout, wantShow)
	}

	stdout, stderr, err = executeProjectCommand(t, services, "list")
	if err != nil || stderr != "" {
		t.Fatalf("list error = %v, stderr = %q", err, stderr)
	}
	wantList := "Projects in Ply workspace /workspace:\n  ply: Ply (1 repository) /ply\n  trip: Trip (2 repositories) /trip\n"
	if stdout != wantList {
		t.Fatalf("list stdout = %q, want %q", stdout, wantList)
	}
	if addCalls != 1 || showCalls != 1 || listCalls != 1 {
		t.Fatalf("calls = add %d, show %d, list %d", addCalls, showCalls, listCalls)
	}
}

func TestWorkspaceProjectEmptyListAndIdempotentAddOutput(t *testing.T) {
	services := workspaceProjectServices{
		add: func(input workspace.ProjectAddInput) (workspace.ProjectResult, error) {
			return workspace.ProjectResult{Workspace: "/workspace", Project: workspace.ProjectRecord{ID: "ply", Name: "Ply", Wrapper: "/ply", RepoIDs: []workspace.RepoID{"ply"}}, Repos: []workspace.RepoRecord{{ID: "ply", Locator: "/ply/main", GitCommonDir: "/ply/.git"}}}, nil
		},
		show: func(workspace.ProjectID) (workspace.ProjectResult, error) {
			return workspace.ProjectResult{}, errors.New("unused")
		},
		list: func() (workspace.ProjectListResult, error) {
			return workspace.ProjectListResult{Workspace: "/workspace"}, nil
		},
	}
	stdout, _, err := executeProjectCommand(t, services, "add", "ply", "-n", "Ply", "-w", "/ply", "-r", "ply=/ply/main", "--category", "ply=cli")
	if err != nil || !strings.HasPrefix(stdout, "Project ply (Ply) is already registered in Ply workspace /workspace.\n") {
		t.Fatalf("idempotent stdout = %q, error = %v", stdout, err)
	}
	stdout, _, err = executeProjectCommand(t, services, "list")
	if err != nil || stdout != "No projects are registered in Ply workspace /workspace.\n" {
		t.Fatalf("empty stdout = %q, error = %v", stdout, err)
	}
}

func TestWorkspaceProjectAddWithoutRepoRegistersAProjectWithoutRepositories(t *testing.T) {
	services := workspaceProjectServices{
		add: func(input workspace.ProjectAddInput) (workspace.ProjectResult, error) {
			if input.ProjectID != "trip" || input.Name != "Trip" || input.Wrapper != "/trip" || len(input.Repos) != 0 {
				t.Fatalf("add input = %#v", input)
			}
			return workspace.ProjectResult{Workspace: "/workspace", Project: workspace.ProjectRecord{ID: "trip", Name: "Trip", Wrapper: "/trip"}, Created: true}, nil
		},
	}
	stdout, stderr, err := executeProjectCommand(t, services, "add", "trip", "--name", "Trip", "--wrapper", "/trip")
	if want := "Added project trip (Trip) to Ply workspace /workspace.\nWrapper: /trip\nRepositories:\n"; err != nil || stderr != "" || stdout != want {
		t.Fatalf("stdout %q, stderr %q, error %v", stdout, stderr, err)
	}
}

func TestWorkspaceProjectRejectsArgumentsAndFlagsBeforeUseCase(t *testing.T) {
	calls := 0
	services := workspaceProjectServices{
		add: func(workspace.ProjectAddInput) (workspace.ProjectResult, error) {
			calls++
			return workspace.ProjectResult{}, nil
		},
		show: func(workspace.ProjectID) (workspace.ProjectResult, error) {
			calls++
			return workspace.ProjectResult{}, nil
		},
		list: func() (workspace.ProjectListResult, error) { calls++; return workspace.ProjectListResult{}, nil },
	}
	tests := [][]string{
		{"add"},
		{"add", "Trip", "--name", "Trip", "--wrapper", "/trip", "--repo", "repo=/repo", "--category", "repo=cli"},
		{"add", "trip", "--name", "Trip", "--wrapper", "/trip", "--repo", "malformed", "--category", "malformed=cli"},
		{"add", "trip", "--name", "Trip", "--wrapper", "/trip", "--repo", "repo=/repo"},
		{"add", "trip", "--name", "Trip", "--wrapper", "/trip", "--repo", "repo=/repo", "--category", "repo=analysis"},
		{"add", "trip", "--name", "Trip", "--wrapper", "/trip", "--repo", "repo=/repo", "--category", "other=cli"},
		{"add", "trip", "--unknown"},
		{"show"},
		{"show", "Trip"},
		{"show", "trip", "extra"},
		{"list", "extra"},
		{"list", "--unknown"},
	}
	for _, arguments := range tests {
		stdout, _, err := executeProjectCommand(t, services, arguments...)
		if err == nil || !strings.HasPrefix(err.Error(), string(workspace.ErrorProjectInvalidArguments)+":") {
			t.Fatalf("args %v error = %v", arguments, err)
		}
		if stdout != "" {
			t.Fatalf("args %v stdout = %q", arguments, stdout)
		}
	}
	if calls != 0 {
		t.Fatalf("use cases called %d times", calls)
	}
}

func TestWorkspaceProjectUseCaseErrorWritesNoSuccessOutput(t *testing.T) {
	want := errors.New("workspace_project_conflict: injected")
	services := workspaceProjectServices{
		add: func(workspace.ProjectAddInput) (workspace.ProjectResult, error) {
			return workspace.ProjectResult{}, want
		},
		show: func(workspace.ProjectID) (workspace.ProjectResult, error) { return workspace.ProjectResult{}, want },
		list: func() (workspace.ProjectListResult, error) { return workspace.ProjectListResult{}, want },
	}
	for _, arguments := range [][]string{{"add", "ply", "-n", "Ply", "-w", "/ply", "-r", "ply=/repo", "--category", "ply=cli"}, {"show", "ply"}, {"list"}} {
		stdout, _, err := executeProjectCommand(t, services, arguments...)
		if !errors.Is(err, want) || stdout != "" {
			t.Fatalf("args %v = stdout %q, error %v", arguments, stdout, err)
		}
	}
}

func executeProjectCommand(t *testing.T, services workspaceProjectServices, args ...string) (string, string, error) {
	t.Helper()
	command := newWorkspaceProjectCommandWithServices(services)
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	command.SetOut(stdout)
	command.SetErr(stderr)
	command.SetArgs(args)
	command.SilenceErrors = true
	command.SilenceUsage = true
	err := command.Execute()
	return stdout.String(), stderr.String(), err
}

func TestWorkspaceProjectMemberDispatchAndValidation(t *testing.T) {
	calls := 0
	services := workspaceProjectServices{addMember: func(id workspace.ProjectID, repo workspace.RepoInput) (workspace.ProjectResult, error) {
		calls++
		if id != "shared" || repo != (workspace.RepoInput{RepoID: "extra", Path: "../external=repo", Category: "library"}) {
			t.Fatalf("input = %s %#v", id, repo)
		}
		return workspace.ProjectResult{Workspace: "/workspace", Project: workspace.ProjectRecord{ID: id, Name: "Shared", Wrapper: "/wrapper"}, Repos: []workspace.RepoRecord{{ID: "extra", Locator: "/external", GitCommonDir: "/external/.git"}}, Created: calls == 1}, nil
	}}
	for _, want := range []string{"Added repository member", "Already registered repository member"} {
		out, _, err := executeProjectCommand(t, services, "add-member", "shared", "--repo", "extra=../external=repo", "--category", "library")
		if err != nil || !strings.Contains(out, want) || !strings.Contains(out, "git common directory: /external/.git") {
			t.Fatalf("out = %q err = %v", out, err)
		}
	}
	category := []string{"--category", "library"}
	for _, args := range [][]string{{"add-member"}, {"add-member", "shared", "--repo", "extra="}, {"add-member", "shared", "--repo", "extra"}, {"add-member", "BAD", "--repo", "extra=path"}, {"add-member", "shared", "--repo", "BAD=path"}, {"add-member", "shared", "--repo", "extra=path", "unexpected"}, {"add-member", "shared", "--repo", "extra=path", "--repo", "other=path"}} {
		if _, _, err := executeProjectCommand(t, services, append(args, category...)...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if _, _, err := executeProjectCommand(t, services, "add-member", "shared", "--repo", "extra=path", "--category", "analysis"); err == nil || !strings.Contains(err.Error(), `category "analysis" must be one of ui, service, batch, library, contract, cli, infra, docs, other`) {
		t.Fatalf("unknown category: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
	// A member without a category is left to the Project to accept: only a planning companion may be one.
	var forwarded []workspace.RepoInput
	services.addMember = func(id workspace.ProjectID, repo workspace.RepoInput) (workspace.ProjectResult, error) {
		forwarded = append(forwarded, repo)
		return workspace.ProjectResult{Project: workspace.ProjectRecord{ID: id}}, nil
	}
	for _, args := range [][]string{{"add-member", "shared", "--repo", "plan=path"}, {"add-member", "shared", "--repo", "plan=path", "--category", ""}} {
		if _, _, err := executeProjectCommand(t, services, args...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if want := []workspace.RepoInput{{RepoID: "plan", Path: "path"}, {RepoID: "plan", Path: "path"}}; !reflect.DeepEqual(forwarded, want) {
		t.Fatalf("forwarded %#v", forwarded)
	}
}

func TestWorkspaceProjectMoveMemberCommand(t *testing.T) {
	calls := 0
	services := workspaceProjectServices{moveMember: func(id workspace.ProjectID, repo workspace.RepoID, to workspace.RepoInput) (workspace.ProjectResult, error) {
		calls++
		if id != "ply" || repo != "old" || to.RepoID != "new" || to.Path != "../ply/new" {
			t.Fatalf("input = %s %s %#v", id, repo, to)
		}
		return workspace.ProjectResult{Workspace: "/workspace", Project: workspace.ProjectRecord{ID: id, Name: "Ply", Wrapper: "/wrapper"}, Repos: []workspace.RepoRecord{{ID: "new", Locator: "/ply/new", GitCommonDir: "/ply/new/.git"}}, Created: calls == 1}, nil
	}}
	for _, want := range []string{"Moved repository member old to new", "Repository member new is already at"} {
		out, _, err := executeProjectCommand(t, services, "move-member", "ply", "--repo", "old", "--to", "new=../ply/new")
		if err != nil || !strings.Contains(out, want) || !strings.Contains(out, "locator: /ply/new") {
			t.Fatalf("out = %q err = %v", out, err)
		}
	}
	for _, args := range [][]string{{"move-member", "ply", "--to", "new=path"}, {"move-member", "ply", "--repo", "old"}, {"move-member", "ply", "--repo", "BAD", "--to", "new=path"}, {"move-member", "ply", "--repo", "old", "--to", "new"}, {"move-member", "ply", "--repo", "old", "--to", "new=path", "unexpected"}} {
		if _, _, err := executeProjectCommand(t, services, args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if calls != 2 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestWorkspaceProjectRemoveMemberCommand(t *testing.T) {
	calls := 0
	var relations []workspace.ProjectRelation
	services := workspaceProjectServices{removeMember: func(id workspace.ProjectID, repo workspace.RepoID) (removedMember, error) {
		calls++
		if id != "ply" || repo != "old" {
			t.Fatalf("input = %s %s", id, repo)
		}
		return removedMember{MemberRemoval: workspace.MemberRemoval{DefinitionRepoResult: workspace.DefinitionRepoResult{Workspace: "/workspace", ProjectID: id, RepoID: repo, Path: "ply/old", Changed: true}, Relations: relations}}, nil
	}}
	out, _, err := executeProjectCommand(t, services, "remove-member", "ply", "--repo", "old")
	if err != nil || out != "Removed repository member old (ply/old) from project ply in Ply workspace /workspace.\n" {
		t.Fatalf("out = %q err = %v", out, err)
	}
	// The relations that left with the member are listed.
	relations = []workspace.ProjectRelation{
		{Type: "backend", From: workspace.ProjectNode{Repo: "old"}, To: workspace.ProjectNode{Repo: "core"}},
		{Type: "copy_of", From: workspace.ProjectNode{Repo: "old", Path: "contract"}, To: workspace.ProjectNode{Repo: "core", Path: "openapi"}},
	}
	out, _, err = executeProjectCommand(t, services, "remove-member", "ply", "--repo", "old")
	if want := "Removed repository member old (ply/old) from project ply in Ply workspace /workspace.\n" +
		"Removed relation backend: old -> core\nRemoved relation copy_of: old:contract -> core:openapi\n"; err != nil || out != want {
		t.Fatalf("out = %q err = %v", out, err)
	}
	calls--
	for _, args := range [][]string{{"remove-member", "ply"}, {"remove-member", "--repo", "old"}, {"remove-member", "ply", "--repo", "BAD"}, {"remove-member", "BAD", "--repo", "old"}, {"remove-member", "ply", "--repo", "old", "unexpected"}} {
		if _, _, err := executeProjectCommand(t, services, args...); err == nil {
			t.Fatalf("accepted %v", args)
		}
	}
	if calls != 1 {
		t.Fatalf("calls = %d", calls)
	}
}

func TestWorkspaceProjectRemoveAllowsRegisteringRepoInAnotherProject(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	d, root := viewFixture(t)
	run := func(args ...string) string {
		t.Helper()
		out, err := runWorkspaceView(t, d, args...)
		if err != nil {
			t.Fatalf("workspace %v: %v", args, err)
		}
		return out
	}
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	repo := filepath.Join(source, "code", "main")
	for _, dir := range []string{repo, target, filepath.Join(source, "docs"), filepath.Join(source, "data")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	loopGit(t, repo, "init", "-q", "-b", "main")
	run("project", "add", "source", "--name", "Source", "--wrapper", source, "--repo", "code="+repo, "--category", "code=library")
	run("project", "companion", "add", "source", "--role", "docs", "--path", filepath.Join(source, "docs"))
	run("project", "repo-wrapper", "set", "source", "--repo", "code", "--wrapper", filepath.Dir(repo))
	run("project", "add", "target", "--name", "Target", "--wrapper", target)
	if _, err := runWorkspaceView(t, d, "project", "add-member", "target", "--repo", "code="+repo, "--category", "library"); err == nil {
		t.Fatal("added a repo already registered in source")
	}
	out := run("project", "remove", "source")
	if !strings.Contains(out, "Removed project source") {
		t.Fatalf("remove = %q", out)
	}
	if got := run("project", "list", "--format", "json"); strings.Contains(got, `"source"`) || !strings.Contains(got, `"target"`) {
		t.Fatalf("remaining Projects = %s", got)
	}
	run("project", "add-member", "target", "--repo", "code="+repo, "--category", "library")
	for _, path := range []string{filepath.Join(repo, ".git"), filepath.Join(source, "docs"), filepath.Join(source, "data")} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("remove changed %s: %v", path, err)
		}
	}
}

func TestWorkspaceProjectRemoveRejectsUnknownProject(t *testing.T) {
	d, _ := viewFixture(t)
	out, err := runWorkspaceView(t, d, "project", "remove", "unknown")
	var projectErr *workspace.ProjectError
	if !errors.As(err, &projectErr) || projectErr.Class != workspace.ErrorProjectNotFound || !strings.Contains(err.Error(), "unknown") || out != "" {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

func TestWorkspaceProjectRemoveListsEveryBlockingRegistration(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	w := newInWorkWorld(t)
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	plans, err := project.Project.Data().Plans()
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Open(plans).Add([]byte(`{
		"title":"Plan", "goal":"Goal", "scope":"Project", "owner":"fixture",
		"selection":"selected", "status":"active", "summary":"In progress", "next_action":"Work",
		"steps":[{"id":"work","title":"Work","outcome":"Done","owner":"fixture","status":"active","next_action":"Work"}]
	}`), "fixture", "Start plan")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := w.createEpic("epic"); err != nil {
		t.Fatalf("create Epic: %s %v", out, err)
	}
	if _, err := taskwork.CreateTask(w.d, taskwork.TaskCreateInput{
		TaskID: "task", Title: "Task", Description: "Fixture", ParentEpicID: "epic", ProjectID: "example", RepoID: "code",
	}); err != nil {
		t.Fatal(err)
	}
	agents := agentregister.Open(filepath.Join(state, "ply", "agents"), time.Now)
	agent, err := agents.Put(agentregister.Record{
		Actor: "codex:fixture", Name: "fixture", Role: "developer", Project: "example", Repo: "code", Cwd: w.repo, Provider: "codex",
		StartedBy: agentregister.StartedByAgent,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(w.root, workspace.DefinitionsFile)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertBlocked := func(want ...string) {
		t.Helper()
		out, err := runWorkspaceView(t, w.d, "project", "remove", "example")
		var projectErr *workspace.ProjectError
		if out != "" || !errors.As(err, &projectErr) || projectErr.Class != workspace.ErrorProjectConflict {
			t.Fatalf("out = %q, err = %v", out, err)
		}
		for _, text := range want {
			if !strings.Contains(projectErr.Detail, text) {
				t.Errorf("error missing %q: %v", text, err)
			}
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
			t.Fatalf("definitions changed after refusal: %v", err)
		}
	}
	assertBlocked("Open backlog:", w.first, w.second, "Unfinished plans: "+p.ID, "Epics: epic", "Tasks: task", "Registered agents: "+agent.Actor)

	setLifecycle := func(kind, id string, state taskwork.LifecycleState) {
		t.Helper()
		if _, err := taskwork.SetWorkItemLifecycle(w.d, taskwork.WorkItemLifecycleInput{
			SubjectKind: kind, SubjectID: id, State: state, ActorClaim: "fixture",
		}); err != nil {
			t.Fatal(err)
		}
	}
	setLifecycle("epic", "epic", taskwork.LifecycleParked)
	setLifecycle("task", "task", taskwork.LifecycleFrozen)
	assertBlocked("Epics: epic", "Tasks: task")

	setLifecycle("task", "task", taskwork.LifecycleArchived)
	setLifecycle("epic", "epic", taskwork.LifecycleArchived)
	if _, err := agents.Forget(agent.Actor); err != nil {
		t.Fatal(err)
	}
	p.Plan.Status, p.Plan.Steps[0].Status = plan.StatusDone, plan.StatusDone
	raw, err := json.Marshal(p.Plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Open(plans).Update(p.ID, p.Revision, raw, "fixture", "Finish plan"); err != nil {
		t.Fatal(err)
	}
	backlogDir, err := project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{w.first, w.second} {
		if _, err := backlog.Open(backlogDir).SetStatus(id, backlog.StatusDone); err != nil {
			t.Fatal(err)
		}
	}
	w.workspace(t, "project", "remove", "example")
	if _, err := backlog.Open(backlogDir).Read(w.first); err != nil {
		t.Fatalf("closed backlog item was not preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.root, "epic", ".git")); err != nil {
		t.Fatalf("archived Epic worktree was not preserved: %v", err)
	}
}

type projectRemovalNoCreateGit struct {
	taskwork.WorkItemGit
}

func (projectRemovalNoCreateGit) CreateBranchAndWorktree(taskwork.GitCreateInput) taskwork.GitCommandOutcome {
	return taskwork.GitCommandOutcome{Exit: 1, Err: errors.New("worktree creation failed in fixture")}
}

func TestWorkspaceProjectRemoveRejectsPendingEpicCreation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	w := newInWorkWorld(t)
	d := w.d
	d.WorkGit = projectRemovalNoCreateGit{d.WorkGit}
	created, err := taskwork.CreateEpic(d, taskwork.EpicCreateInput{
		EpicID: "pending", Title: "Pending", ProjectID: "example", RepoID: "code", Branch: "pending",
		ParentRef: "refs/heads/main", ExpectedParentOID: w.oid, Path: filepath.Join(w.root, "pending"),
	})
	if err == nil || created.Epic != nil || created.Operation.ID == "" {
		t.Fatalf("expected recorded intent without Epic: %+v, %v", created, err)
	}
	out, err := runWorkspaceView(t, w.d, "project", "remove", "example")
	if err == nil || out != "" || !strings.Contains(err.Error(), "Epic creations: "+string(created.Operation.ID)+" (pending)") {
		t.Fatalf("out = %q, err = %v", out, err)
	}
}

// project show lists the companions after the repositories, a planning
// companion with the repositories it plans for.
func TestWorkspaceProjectShowListsCompanionsWithTheirRepositories(t *testing.T) {
	services := workspaceProjectServices{show: func(workspace.ProjectID) (workspace.ProjectResult, error) {
		return workspace.ProjectResult{Workspace: "/workspace",
			Project: workspace.ProjectRecord{ID: "trip", Name: "Trip", Wrapper: "/trip", RepoIDs: []workspace.RepoID{"api"},
				Companions: []workspace.ProjectCompanion{
					{Role: workspace.CompanionPlanning, Locator: "/trip/plan", Targets: []workspace.ProjectNode{{Repo: "api"}, {Repo: "web"}}},
					{Role: workspace.CompanionPlanning, Locator: "/plans/all"},
					{Role: workspace.CompanionDocs, Locator: "/trip/docs"},
				},
				Relations: []workspace.ProjectRelation{{Type: "backend", From: workspace.ProjectNode{Repo: "web"}, To: workspace.ProjectNode{Repo: "api"}}}},
			Repos: []workspace.RepoRecord{{ID: "api", Locator: "/api", GitCommonDir: "/api/.git", Category: "service"}}}, nil
	}}
	stdout, _, err := executeProjectCommand(t, services, "show", "trip")
	want := "Project trip (Trip) in Ply workspace /workspace.\nWrapper: /trip\nRepositories:\n  api:\n    locator: /api\n    git common directory: /api/.git\n    category: service\n" +
		"Companions:\n  docs: /trip/docs\n  planning: /plans/all\n  planning: /trip/plan (repos: api, web)\n" +
		"Relations:\n  backend: web -> api\n"
	if err != nil || stdout != want {
		t.Fatalf("show stdout = %q, want %q, error %v", stdout, want, err)
	}
}
