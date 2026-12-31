package workspace

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func TestProjectMemberAddPreservesIdentityAndDirtyRepository(t *testing.T) {
	t.Parallel()
	deps, root := discoverFixture(t)
	first, extra, owned := filepath.Join(root, "first"), filepath.Join(root, "extra"), filepath.Join(root, "owned")
	discoverRepo(t, first, "")
	discoverRepo(t, extra, "")
	discoverRepo(t, owned, "")
	if _, err := Init(deps); err != nil {
		t.Fatal(err)
	}
	original, err := AddProject(deps, ProjectAddInput{ProjectID: "shared", Name: "Shared", Wrapper: ".", Repos: []RepoInput{{RepoID: "first", Path: first}}})
	if err != nil {
		t.Fatal(err)
	}
	// Project shared's wrapper is the workspace root; wrappers may not overlap.
	other := filepath.Join(physicalPath(t, t.TempDir()), "other")
	if err := os.Mkdir(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err = AddProject(deps, ProjectAddInput{ProjectID: "other", Name: "Other", Wrapper: other, Repos: []RepoInput{{RepoID: "owned", Path: owned}}}); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(extra, "dirty"), "untracked source")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(extra, alias); err != nil {
		t.Fatal(err)
	}
	result, err := AddProjectMember(deps, "shared", RepoInput{RepoID: "extra", Path: alias, Category: "service"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created || result.Project.Name != original.Project.Name || result.Project.Wrapper != original.Project.Wrapper || !reflect.DeepEqual(result.Project.RepoIDs, []RepoID{"extra", "first"}) || result.Repos[0].Locator != extra {
		t.Fatalf("result = %#v", result)
	}
	path := filepath.Join(root, DefinitionsFile)
	before, _ := os.ReadFile(path)
	retry, err := AddProjectMember(deps, "shared", RepoInput{RepoID: "extra", Path: extra, Category: "service"})
	if err != nil || retry.Created {
		t.Fatalf("retry = %#v, %v", retry, err)
	}
	dirty, err := os.ReadFile(filepath.Join(extra, "dirty"))
	if err != nil || string(dirty) != "untracked source" {
		t.Fatalf("dirty source changed: %q %v", dirty, err)
	}
	shown, err := ShowProject(deps, "other")
	if err != nil || !reflect.DeepEqual(shown.Project.RepoIDs, []RepoID{"owned"}) {
		t.Fatalf("other = %#v %v", shown, err)
	}
	for _, test := range []struct {
		id    ProjectID
		repo  RepoInput
		check func(error)
	}{
		{"shared", RepoInput{RepoID: "alias", Path: alias, Category: "service"}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectConflict) }},
		{"shared", RepoInput{RepoID: "extra", Path: first, Category: "service"}, func(err error) { assertWorkErrorClass(t, err, ErrorWorkIdentityConflict) }},
		{"missing", RepoInput{RepoID: "extra", Path: extra, Category: "service"}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectInvalidArguments) }},
		// A repository belongs to exactly one Project.
		{"other", RepoInput{RepoID: "extra", Path: extra, Category: "service"}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectDuplicateRepo) }},
		{"shared", RepoInput{RepoID: "missing", Path: filepath.Join(root, "absent"), Category: "service"}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectPath) }},
	} {
		_, err := AddProjectMember(deps, test.id, test.repo)
		test.check(err)
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Fatal("retry or failure changed the definitions")
		}
	}
}

func TestProjectMemberConcurrentAppendAndIdentityConflict(t *testing.T) {
	t.Parallel()
	deps, root := discoverFixture(t)
	for _, name := range []string{"first", "a", "b", "c"} {
		discoverRepo(t, filepath.Join(root, name), "")
	}
	if _, err := Init(deps); err != nil {
		t.Fatal(err)
	}
	if _, err := AddProject(deps, ProjectAddInput{ProjectID: "shared", Name: "Shared", Wrapper: ".", Repos: []RepoInput{{RepoID: "first", Path: "first"}}}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, id := range []RepoID{"a", "b"} {
		wg.Add(1)
		go func(id RepoID) {
			defer wg.Done()
			_, err := AddProjectMember(deps, "shared", RepoInput{RepoID: id, Path: string(id), Category: "service"})
			errs <- err
		}(id)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	shown, err := ShowProject(deps, "shared")
	if err != nil || !reflect.DeepEqual(shown.Project.RepoIDs, []RepoID{"a", "b", "first"}) {
		t.Fatalf("show = %#v %v", shown, err)
	}
	// Competing IDs for the same new Git identity: exactly one can publish.
	errs = make(chan error, 2)
	for _, id := range []RepoID{"c", "d"} {
		wg.Add(1)
		go func(id RepoID) {
			defer wg.Done()
			_, err := AddProjectMember(deps, "shared", RepoInput{RepoID: id, Path: "c", Category: "service"})
			errs <- err
		}(id)
	}
	wg.Wait()
	close(errs)
	conflicts := 0
	for err := range errs {
		if err != nil {
			assertProjectErrorClass(t, err, ErrorProjectConflict)
			conflicts++
		}
	}
	if conflicts != 1 {
		t.Fatalf("conflicts = %d", conflicts)
	}
}

func TestProjectMemberMoveChangesIDPathAndRemote(t *testing.T) {
	t.Parallel()
	deps, root := discoverFixture(t)
	deps.RepoUses = historyUses{}
	first, old := filepath.Join(root, "first"), filepath.Join(root, "old")
	discoverRepo(t, first, "")
	discoverRepo(t, old, "git@github.com:o/old.git")
	if _, err := Init(deps); err != nil {
		t.Fatal(err)
	}
	if _, err := AddProject(deps, ProjectAddInput{ProjectID: "shared", Name: "Shared", Wrapper: ".", Repos: []RepoInput{{RepoID: "first", Path: first}, {RepoID: "old", Path: old}}}); err != nil {
		t.Fatal(err)
	}

	if _, err := updateDefinitions(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Agents = []workspacedef.Agent{{Name: "planner", Repo: "old"}, {Name: "other", Repo: "first"}}
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "group", "moved")
	if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(old, moved); err != nil {
		t.Fatal(err)
	}
	runGitForTest(t, moved, "remote", "set-url", "origin", "git@github.com:o/moved.git")
	result, err := MoveProjectMember(deps, "shared", "old", RepoInput{RepoID: "moved", Path: moved})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created || !reflect.DeepEqual(result.Project.RepoIDs, []RepoID{"first", "moved"}) {
		t.Fatalf("result = %#v", result)
	}
	for _, repo := range result.Repos {
		if repo.ID == "moved" && (repo.Locator != moved || repo.Remote != "git@github.com:o/moved.git") {
			t.Fatalf("moved = %#v", repo)
		}
	}

	defs, _, err := workspacedef.Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if defs.Projects[0].Agents[0].Repo != "moved" || defs.Projects[0].Agents[1].Repo != "first" {
		t.Fatalf("agent repo references: %+v", defs.Projects[0].Agents)
	}
	// The same ID with a new path is a move too.
	setWrapper := func(wrapper string) {
		t.Helper()
		if _, err := updateDefinitions(root, func(defs *workspacedef.Definitions) (bool, error) {
			defs.Projects[0].Repos[1].Wrapper = wrapper
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setWrapper("group")
	inside := filepath.Join(root, "group", "inside")
	if err := os.Rename(moved, inside); err != nil {
		t.Fatal(err)
	}
	if result, err := MoveProjectMember(deps, "shared", "moved", RepoInput{RepoID: "moved", Path: inside}); err != nil || !result.Created {
		t.Fatalf("path move = %#v, %v", result, err)
	}
	path := filepath.Join(root, DefinitionsFile)
	before, _ := os.ReadFile(path)
	if retry, err := MoveProjectMember(deps, "shared", "moved", RepoInput{RepoID: "moved", Path: inside}); err != nil || retry.Created {
		t.Fatalf("retry = %#v, %v", retry, err)
	}
	outside, plain := filepath.Join(root, "outside"), filepath.Join(root, "group", "plain")
	discoverRepo(t, outside, "")
	if err := os.Mkdir(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	bound := deps
	bound.RepoUses = registrationsStore{uses: []RepoUse{{Live: true, Kind: RepoUseTask, ID: "k", RepoID: "moved"}}}
	for name, test := range map[string]struct {
		deps  Dependencies
		repo  RepoID
		to    RepoInput
		check func(error)
	}{
		"taken ID":           {deps, "moved", RepoInput{RepoID: "first", Path: inside}, func(err error) { assertWorkErrorClass(t, err, ErrorWorkIdentityConflict) }},
		"unknown repository": {deps, "absent", RepoInput{RepoID: "absent", Path: inside}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectInvalidArguments) }},
		"not a repository":   {deps, "moved", RepoInput{RepoID: "moved", Path: plain}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectRepoInvalid) }},
		"outside wrapper":    {deps, "moved", RepoInput{RepoID: "moved", Path: outside}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectInvalidArguments) }},
		"bound old ID":       {bound, "moved", RepoInput{RepoID: "renamed", Path: inside}, func(err error) { assertProjectErrorClass(t, err, ErrorProjectConflict) }},
	} {
		_, err := MoveProjectMember(test.deps, "shared", test.repo, test.to)
		test.check(err)
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Fatalf("%s changed the definitions", name)
		}
	}
	// Bindings keep the old Git location, so they stop a move that keeps the ID too.
	if err := os.Rename(inside, moved); err != nil {
		t.Fatal(err)
	}
	_, err = MoveProjectMember(bound, "shared", "moved", RepoInput{RepoID: "moved", Path: moved})
	assertProjectErrorClass(t, err, ErrorProjectConflict)
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("bound move changed the definitions")
	}
	// Finished work keeps its old Git location as history and stops nothing.
	finished := deps
	finished.RepoUses = registrationsStore{uses: []RepoUse{{Kind: RepoUseTask, ID: "k", RepoID: "moved", GitCommonDir: "/old/.git"}}}
	if result, err := MoveProjectMember(finished, "shared", "moved", RepoInput{RepoID: "moved", Path: moved}); err != nil || !result.Created {
		t.Fatalf("move with finished work = %#v, %v", result, err)
	}
}

func TestProjectMemberRemoveLeavesDirectories(t *testing.T) {
	t.Parallel()
	deps, root := discoverFixture(t)
	deps.RepoUses = historyUses{}
	first, kept, gone := filepath.Join(root, "first"), filepath.Join(root, "kept"), filepath.Join(root, "gone")
	discoverRepo(t, first, "")
	discoverRepo(t, kept, "")
	discoverRepo(t, gone, "")
	if _, err := Init(deps); err != nil {
		t.Fatal(err)
	}
	if _, err := AddProject(deps, ProjectAddInput{ProjectID: "shared", Name: "Shared", Wrapper: ".", Repos: []RepoInput{{RepoID: "first", Path: first}, {RepoID: "kept", Path: kept}, {RepoID: "gone", Path: gone}}}); err != nil {
		t.Fatal(err)
	}
	members := func() []string {
		t.Helper()
		defs, _, err := workspacedef.Read(root)
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, r := range defs.Projects[0].Repos {
			ids = append(ids, r.ID)
		}
		return ids
	}
	result, err := RemoveProjectMember(deps, "shared", "kept")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed || result.RepoID != "kept" || result.Path != "kept" || !reflect.DeepEqual(members(), []string{"first", "gone"}) {
		t.Fatalf("result = %#v, members = %v", result, members())
	}
	if _, err := os.Stat(filepath.Join(kept, ".git")); err != nil {
		t.Fatalf("directory changed: %v", err)
	}
	// Missing directories, of the member or of the others, do not stop a removal.
	if _, err := AddProjectMember(deps, "shared", RepoInput{RepoID: "kept", Path: kept, Category: "service"}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{gone, kept} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	if result, err := RemoveProjectMember(deps, "shared", "gone"); err != nil || !result.Changed || !reflect.DeepEqual(members(), []string{"first", "kept"}) {
		t.Fatalf("gone = %#v, %v", result, err)
	}
	if _, err := RemoveProjectMember(deps, "shared", "kept"); err != nil {
		t.Fatal(err)
	}
	discoverRepo(t, kept, "")
	if _, err := AddProjectMember(deps, "shared", RepoInput{RepoID: "kept", Path: kept, Category: "service"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, DefinitionsFile)
	bound := deps
	bound.RepoUses = registrationsStore{uses: []RepoUse{{Live: true, Kind: RepoUseTask, ID: "k", RepoID: "first"}}}
	refused := func(deps Dependencies, repo RepoID, class ErrorClass, text string) {
		t.Helper()
		before, _ := os.ReadFile(path)
		_, err := RemoveProjectMember(deps, "shared", repo)
		assertProjectErrorClass(t, err, class)
		if !strings.Contains(err.Error(), text) {
			t.Fatalf("error = %v", err)
		}
		if after, _ := os.ReadFile(path); string(after) != string(before) {
			t.Fatalf("refused removal of %s changed the definitions", repo)
		}
	}
	refused(deps, "gone", ErrorProjectInvalidArguments, "not a member")
	refused(bound, "first", ErrorProjectConflict, "Task k")
	if _, err := RemoveProjectMember(deps, "shared", "kept"); err != nil {
		t.Fatal(err)
	}
	refused(deps, "first", ErrorProjectInvalidArguments, "last member")
}

// remove-member removes the relations that touch the member or one of its
// parts and lists them; move-member carries the parts and rewrites the
// relations to the new ID.
func TestProjectMemberRemoveAndMoveFollowPartsAndRelations(t *testing.T) {
	t.Parallel()
	d, root, relations := relationFixture(t)
	d.RepoUses = historyUses{}
	discoverRepo(t, filepath.Join(root, "cli"), "")
	if _, err := AddProjectMember(d, "trip", RepoInput{RepoID: "cli", Path: "cli", Category: "cli"}); err != nil {
		t.Fatal(err)
	}
	extra := ProjectRelation{Type: "backend", From: ProjectNode{Repo: "cli"}, To: ProjectNode{Repo: "api"}}
	if _, err := AddProjectRelation(d, "trip", extra); err != nil {
		t.Fatal(err)
	}
	group := ProjectGroup{ID: "app", Area: "system", Members: []ProjectNode{{Repo: "web", Path: "contract"}, {Repo: "api"}, {Repo: "web"}}}
	if _, err := SetProjectGroup(d, "trip", group); err != nil {
		t.Fatal(err)
	}

	moved := filepath.Join(root, "service")
	if err := os.Rename(filepath.Join(root, "api"), moved); err != nil {
		t.Fatal(err)
	}
	result, err := MoveProjectMember(d, "trip", "api", RepoInput{RepoID: "service", Path: moved})
	if err != nil || !result.Created {
		t.Fatalf("move = %#v, %v", result, err)
	}
	rename := func(n ProjectNode) ProjectNode {
		if n.Repo == "api" {
			n.Repo = "service"
		}
		return n
	}
	var want []ProjectRelation
	for _, r := range append(append([]ProjectRelation{}, relations...), extra) {
		want = append(want, ProjectRelation{Type: r.Type, From: rename(r.From), To: rename(r.To)})
	}
	sortProjectRelations(want)
	var service RepoRecord
	for _, repo := range result.Repos {
		if repo.ID == "service" {
			service = repo
		}
	}
	if !reflect.DeepEqual(result.Project.Relations, want) || !reflect.DeepEqual(service.Parts, []RepoPart{{Path: "openapi", Category: "contract"}}) {
		t.Fatalf("moved = %#v, %#v", result.Project.Relations, service)
	}

	removed, err := RemoveProjectMember(d, "trip", "web")
	if err != nil || !removed.Changed {
		t.Fatalf("remove = %#v, %v", removed, err)
	}
	wantRemoved := []ProjectRelation{
		{Type: "backend", From: ProjectNode{Repo: "web"}, To: ProjectNode{Repo: "service"}},
		{Type: "copy_of", From: ProjectNode{Repo: "web", Path: "contract"}, To: ProjectNode{Repo: "service", Path: "openapi"}},
	}
	wantMembers := []ProjectGroupMember{{Group: "app", Node: ProjectNode{Repo: "web", Path: "contract"}}, {Group: "app", Node: ProjectNode{Repo: "web"}}}
	if !reflect.DeepEqual(removed.Relations, wantRemoved) || !reflect.DeepEqual(removed.Members, wantMembers) {
		t.Fatalf("removed relations %#v, group members %#v", removed.Relations, removed.Members)
	}
	shown, err := ShowProject(d, "trip")
	wantKept := []ProjectRelation{
		{Type: "backend", From: ProjectNode{Repo: "cli"}, To: ProjectNode{Repo: "service"}},
		{Type: "contract_for", From: ProjectNode{Repo: "service", Path: "openapi"}, To: ProjectNode{Repo: "service"}},
	}
	group.Members = []ProjectNode{{Repo: "service"}}
	if err != nil || !reflect.DeepEqual(shown.Project.Relations, wantKept) || !reflect.DeepEqual(shown.Project.Groups, []ProjectGroup{group}) {
		t.Fatalf("show = %#v, %#v, %v", shown.Project.Relations, shown.Project.Groups, err)
	}
}

// remove-member takes the member out of the repositories a planning companion
// plans for, and move-member gives it its new ID there.
func TestProjectMemberRemoveAndMoveFollowCompanionRepos(t *testing.T) {
	t.Parallel()
	d, root := categoryFixture(t)
	d.RepoUses = historyUses{}
	plan := physicalPath(t, t.TempDir())
	if _, err := UpdateProjectMetadata(d, ProjectMetadataInput{Operation: ProjectCompanionAdd, ProjectID: "trip", Role: CompanionPlanning, Locator: plan, Targets: []string{"api", "web"}}); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "service")
	if err := os.Rename(filepath.Join(root, "api"), moved); err != nil {
		t.Fatal(err)
	}
	result, err := MoveProjectMember(d, "trip", "api", RepoInput{RepoID: "service", Path: moved})
	if want := []ProjectCompanion{{Role: CompanionPlanning, Locator: plan, Targets: []ProjectNode{{Repo: "service"}, {Repo: "web"}}}}; err != nil || !reflect.DeepEqual(result.Project.Companions, want) {
		t.Fatalf("move = %#v, %v", result.Project.Companions, err)
	}
	if _, err := RemoveProjectMember(d, "trip", "web"); err != nil {
		t.Fatal(err)
	}
	shown, err := ShowProject(d, "trip")
	if want := []ProjectCompanion{{Role: CompanionPlanning, Locator: plan, Targets: []ProjectNode{{Repo: "service"}}}}; err != nil || !reflect.DeepEqual(shown.Project.Companions, want) {
		t.Fatalf("remove = %#v, %v", shown.Project.Companions, err)
	}
}

func TestProjectMemberWithoutACategoryMustBeAPlanningCompanion(t *testing.T) {
	t.Parallel()
	d, root := discoverFixture(t)
	discoverRepo(t, filepath.Join(root, "api"), "")
	discoverRepo(t, filepath.Join(root, "plan"), "git@example.invalid:plan.git")
	if _, err := Init(d); err != nil {
		t.Fatal(err)
	}
	if _, err := AddProject(d, ProjectAddInput{ProjectID: "trip", Name: "Trip", Wrapper: ".", Repos: []RepoInput{{RepoID: "api", Path: "api", Category: "service"}}}); err != nil {
		t.Fatal(err)
	}
	plan := RepoInput{RepoID: "trip-plan", Path: "plan"}
	if _, err := AddProjectMember(d, "trip", plan); err == nil || !strings.Contains(err.Error(), "repository trip-plan has no category; add --category") {
		t.Fatalf("a member without a category that is no planning companion: %v", err)
	}
	if _, err := UpdateProjectMetadata(d, ProjectMetadataInput{Operation: ProjectCompanionAdd, ProjectID: "trip", Role: CompanionPlanning, Locator: filepath.Join(root, "plan")}); err != nil {
		t.Fatal(err)
	}
	result, err := AddProjectMember(d, "trip", plan)
	if err != nil || !result.Created {
		t.Fatalf("a planning companion without a category: %#v, %v", result, err)
	}
	defs, _, err := workspacedef.Read(root)
	if err != nil || defs.Projects[0].Repos[1].Category != "" {
		t.Fatalf("definitions %#v, %v", defs, err)
	}
}
