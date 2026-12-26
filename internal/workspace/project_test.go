package workspace

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

type fakeRepoObserver struct {
	observations map[string]RepoObservation
	errors       map[string]error
	calls        []string
}

func (observer *fakeRepoObserver) Remote(string) (string, error) { return "", nil }

func (observer *fakeRepoObserver) Observe(path string) (RepoObservation, error) {
	observer.calls = append(observer.calls, path)
	if err := observer.errors[path]; err != nil {
		return RepoObservation{}, err
	}
	observation, found := observer.observations[path]
	if !found {
		return RepoObservation{}, fmt.Errorf("unexpected repository %s", path)
	}
	return observation, nil
}

func TestParseProjectAddInputValidatesIdentifiersNamesAndRepositories(t *testing.T) {
	t.Parallel()
	input, err := ParseProjectAddInput("trip", "Trip", "../trip", []string{
		"service=../trip-service",
		"api=../trip-openapi=mirror",
	}, []string{"api=contract", "service=service"})
	if err != nil {
		t.Fatal(err)
	}
	if input.ProjectID != ProjectID("trip") || input.Name != "Trip" || len(input.Repos) != 2 {
		t.Fatalf("input = %#v", input)
	}
	if input.Repos[0] != (RepoInput{RepoID: RepoID("service"), Path: "../trip-service", Category: "service"}) {
		t.Fatalf("first repository = %#v", input.Repos[0])
	}
	if input.Repos[1] != (RepoInput{RepoID: RepoID("api"), Path: "../trip-openapi=mirror", Category: "contract"}) {
		t.Fatalf("second repository = %#v", input.Repos[1])
	}

	if input, err := ParseProjectAddInput("trip", "Trip", "../trip", nil, nil); err != nil || len(input.Repos) != 0 {
		t.Fatalf("without repositories: %#v, %v", input, err)
	}

	valid63 := "a" + strings.Repeat("1", 62)
	for _, value := range []string{"a", "repo-1", valid63} {
		if _, err := ParseProjectID(value); err != nil {
			t.Fatalf("valid ID %q: %v", value, err)
		}
	}
	for _, value := range []string{"", "A", "1repo", "repo-", "repo--one", "repo_one", "répo", "a" + strings.Repeat("1", 63)} {
		if _, err := ParseProjectID(value); err == nil || !strings.HasPrefix(err.Error(), string(ErrorProjectInvalidArguments)+":") {
			t.Fatalf("invalid ID %q error = %v", value, err)
		}
	}

	for _, test := range []struct {
		name      string
		id        string
		label     string
		noWrapper bool
		repos     []string
		class     ErrorClass
	}{
		{name: "invalid project ID", id: "Trip", label: "Trip", repos: []string{"repo=path"}, class: ErrorProjectInvalidArguments},
		{name: "empty name", id: "trip", repos: []string{"repo=path"}, class: ErrorProjectInvalidArguments},
		{name: "trimmed name", id: "trip", label: " Trip", repos: []string{"repo=path"}, class: ErrorProjectInvalidArguments},
		{name: "multiline name", id: "trip", label: "Trip\nApp", repos: []string{"repo=path"}, class: ErrorProjectInvalidArguments},
		{name: "control name", id: "trip", label: "Trip\u007f", repos: []string{"repo=path"}, class: ErrorProjectInvalidArguments},
		{name: "long name", id: "trip", label: strings.Repeat("ø", 129), repos: []string{"repo=path"}, class: ErrorProjectInvalidArguments},
		{name: "missing wrapper", id: "trip", label: "Trip", noWrapper: true, repos: []string{"repo=path"}, class: ErrorProjectInvalidArguments},
		{name: "missing separator", id: "trip", label: "Trip", repos: []string{"repo"}, class: ErrorProjectInvalidArguments},
		{name: "empty path", id: "trip", label: "Trip", repos: []string{"repo="}, class: ErrorProjectInvalidArguments},
		{name: "duplicate repository ID", id: "trip", label: "Trip", repos: []string{"repo=one", "repo=two"}, class: ErrorProjectDuplicateRepo},
	} {
		t.Run(test.name, func(t *testing.T) {
			wrapper := "wrapper"
			if test.noWrapper {
				wrapper = ""
			}
			_, err := ParseProjectAddInput(test.id, test.label, wrapper, test.repos, []string{"repo=service"})
			assertProjectErrorClass(t, err, test.class)
		})
	}
}

// project add takes one category per repository, as --category <repo-id>=<c>.
func TestParseProjectAddInputRequiresOneKnownCategoryPerRepository(t *testing.T) {
	t.Parallel()
	repos := []string{"api=api", "web=web"}
	for name, test := range map[string]struct {
		categories []string
		want       string
	}{
		"none":               {nil, "repository api has no category; add --category api=<category>"},
		"one missing":        {[]string{"api=contract"}, "repository web has no category; add --category web=<category>"},
		"unknown value":      {[]string{"api=contract", "web=analysis"}, `category "analysis" must be one of ui, service, batch, library, contract, cli, infra, docs, other`},
		"empty value":        {[]string{"api=contract", "web="}, `category "web=" must be <repo-id>=<category>`},
		"missing separator":  {[]string{"api=contract", "web"}, `category "web" must be <repo-id>=<category>`},
		"unknown repository": {[]string{"api=contract", "web=ui", "cli=cli"}, "category cli=cli names no repository given with --repo"},
		"twice":              {[]string{"api=contract", "web=ui", "web=docs"}, "repository web has more than one category"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseProjectAddInput("trip", "Trip", "wrapper", repos, test.categories)
			assertProjectErrorClass(t, err, ErrorProjectInvalidArguments)
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %s", err, test.want)
			}
		})
	}
	if _, err := ParseProjectAddInput("trip", "Trip", "wrapper", nil, []string{"api=contract"}); err == nil {
		t.Fatal("a category without repositories was accepted")
	}
}

func TestLocateContainingWorkspaceFromRootChildAndSymlink(t *testing.T) {
	t.Parallel()
	root := createProjectWorkspace(t)
	child := filepath.Join(root, "one", "two")
	if err := os.MkdirAll(child, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "workspace-link")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	deps := SystemDependencies()
	for _, cwd := range []string{root, child, filepath.Join(alias, "one", "two")} {
		physical, err := CanonicalDirectory(deps.Files, "", cwd, "working directory")
		if err != nil {
			t.Fatal(err)
		}
		got, err := deps.LocateContainingWorkspace(physical)
		if err != nil || got != root {
			t.Fatalf("locate(%s) = %q, %v; want %q", cwd, got, err, root)
		}
	}
}

func TestLocateContainingWorkspaceStopsAtFirstInvalidCandidate(t *testing.T) {
	t.Parallel()
	outer := createProjectWorkspace(t)
	child := filepath.Join(outer, "child")
	if err := os.Mkdir(child, 0o755); err != nil {
		t.Fatal(err)
	}
	deps := SystemDependencies()

	t.Run("ordinary marker directory without marker is skipped", func(t *testing.T) {
		cwd := filepath.Join(child, "missing-marker", "leaf")
		if err := os.MkdirAll(filepath.Join(child, "missing-marker", MarkerDirectory), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(cwd, 0o755); err != nil {
			t.Fatal(err)
		}
		got, err := deps.LocateContainingWorkspace(cwd)
		if err != nil || got != outer {
			t.Fatalf("root = %q, error = %v", got, err)
		}
	})

	for _, test := range []struct {
		name  string
		setup func(string)
	}{
		{name: "reserved file", setup: func(cwd string) { mustWriteFile(t, filepath.Join(cwd, MarkerDirectory), "reserved") }},
		{name: "reserved symlink", setup: func(cwd string) {
			if err := os.Symlink(outer, filepath.Join(cwd, MarkerDirectory)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "marker directory", setup: func(cwd string) {
			if err := os.MkdirAll(filepath.Join(cwd, MarkerDirectory, MarkerFile), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "invalid marker", setup: func(cwd string) {
			if err := os.Mkdir(filepath.Join(cwd, MarkerDirectory), 0o755); err != nil {
				t.Fatal(err)
			}
			mustWriteFile(t, filepath.Join(cwd, MarkerDirectory, MarkerFile), "format_version: 2\nroot: /wrong\n")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cwd := filepath.Join(child, strings.ReplaceAll(test.name, " ", "-"))
			if err := os.Mkdir(cwd, 0o755); err != nil {
				t.Fatal(err)
			}
			test.setup(cwd)
			_, err := deps.LocateContainingWorkspace(cwd)
			assertProjectErrorClass(t, err, ErrorProjectWorkspace)
		})
	}

	missing := t.TempDir()
	_, err := deps.LocateContainingWorkspace(missing)
	assertProjectErrorClass(t, err, ErrorWorkspaceNotFound)
	if !strings.Contains(err.Error(), "no Ply workspace contains "+missing) {
		t.Fatalf("missing error = %v", err)
	}
}

func TestAddProjectRejectsDuplicateObservedCommonDirectoryBeforeStore(t *testing.T) {
	t.Parallel()
	root := createProjectWorkspace(t)
	repoA := filepath.Join(root, "repo-a")
	repoB := filepath.Join(root, "repo-b")
	for _, path := range []string{repoA, repoB} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	repoA = physicalPath(t, repoA)
	repoB = physicalPath(t, repoB)
	common := filepath.Join(root, "common")
	observer := &fakeRepoObserver{observations: map[string]RepoObservation{
		repoA: {Locator: repoA, GitCommonDir: common},
		repoB: {Locator: repoB, GitCommonDir: common},
	}, errors: map[string]error{}}
	dependencies := SystemDependencies()
	dependencies.Files = projectCwdFileSystem{FileSystem: dependencies.Files, cwd: root}
	dependencies.Repos = observer
	_, err := AddProject(dependencies, ProjectAddInput{ProjectID: "trip", Name: "Trip", Wrapper: root, Repos: []RepoInput{{RepoID: "a", Path: repoA}, {RepoID: "b", Path: repoB}}})
	assertProjectErrorClass(t, err, ErrorProjectDuplicateRepo)
}

func TestSystemRepoObserverUsesOnlyLocalIdentityCommands(t *testing.T) {
	t.Parallel()
	repository := filepath.Join(t.TempDir(), "repository")
	if err := os.Mkdir(repository, 0o755); err != nil {
		t.Fatal(err)
	}
	repository = physicalPath(t, repository)
	runGitForTest(t, repository, "init", "-q")
	mustWriteFile(t, filepath.Join(repository, "dirty.txt"), "dirty\n")
	observer := newSystemRepoObserver(SystemDependencies().Files)
	observation, err := observer.Observe(repository)
	if err != nil {
		t.Fatal(err)
	}
	if observation.Locator != repository || observation.GitCommonDir != filepath.Join(repository, ".git") {
		t.Fatalf("observation = %#v", observation)
	}

	subdirectory := filepath.Join(repository, "subdirectory")
	if err := os.Mkdir(subdirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err = observer.Observe(subdirectory)
	assertProjectErrorClass(t, err, ErrorProjectRepoInvalid)

	nonGit := t.TempDir()
	_, err = observer.Observe(nonGit)
	assertProjectErrorClass(t, err, ErrorProjectRepoInvalid)

	bare := filepath.Join(t.TempDir(), "bare.git")
	runGitForTest(t, "", "init", "--bare", "-q", bare)
	_, err = observer.Observe(bare)
	assertProjectErrorClass(t, err, ErrorProjectRepoInvalid)
}

func TestSystemRepoObserverCanonicalizesLinkedWorktreeCommonDirectory(t *testing.T) {
	t.Parallel()
	parent := physicalPath(t, t.TempDir())
	mainRepository := filepath.Join(parent, "main")
	linkedRepository := filepath.Join(parent, "linked")
	if err := os.Mkdir(mainRepository, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitForTest(t, mainRepository, "init", "-q")
	runGitForTest(t, mainRepository, "config", "user.email", "test@example.invalid")
	runGitForTest(t, mainRepository, "config", "user.name", "Test")
	mustWriteFile(t, filepath.Join(mainRepository, "tracked.txt"), "tracked\n")
	runGitForTest(t, mainRepository, "add", "tracked.txt")
	runGitForTest(t, mainRepository, "commit", "-q", "-m", "initial")
	runGitForTest(t, mainRepository, "worktree", "add", "-q", "-b", "linked", linkedRepository)
	runGitForTest(t, mainRepository, "checkout", "-q", "--detach")

	observer := newSystemRepoObserver(SystemDependencies().Files)
	mainObservation, err := observer.Observe(mainRepository)
	if err != nil {
		t.Fatal(err)
	}
	linkedObservation, err := observer.Observe(linkedRepository)
	if err != nil {
		t.Fatal(err)
	}
	if mainObservation.Locator == linkedObservation.Locator || mainObservation.GitCommonDir != linkedObservation.GitCommonDir {
		t.Fatalf("main = %#v, linked = %#v", mainObservation, linkedObservation)
	}
}

func TestSystemRepoObserverIgnoresInheritedGitDirectory(t *testing.T) {
	parent := physicalPath(t, t.TempDir())
	repository, other := filepath.Join(parent, "repository"), filepath.Join(parent, "other")
	for _, directory := range []string{repository, other} {
		if err := os.Mkdir(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitForTest(t, directory, "init", "-q")
	}
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))

	observation, err := newSystemRepoObserver(SystemDependencies().Files).Observe(repository)

	if err != nil || observation != (RepoObservation{Locator: repository, GitCommonDir: filepath.Join(repository, ".git")}) {
		t.Fatalf("observation = %#v, %v", observation, err)
	}
}

type fakeGitResponse struct {
	stdout, stderr string
	exit           int
	err            error
}

type fakeGitRunner struct {
	t         *testing.T
	path      string
	responses map[string]fakeGitResponse
	calls     int
}

func (runner *fakeGitRunner) Run(command process.Command) error {
	runner.t.Helper()
	runner.calls++
	environment := "\n" + strings.Join(command.Env, "\n") + "\n"
	if command.Name != "git" || len(command.Args) < 2 || command.Args[0] != "-C" || command.Args[1] != runner.path ||
		command.Context == nil || !strings.Contains(environment, "\nLC_ALL=C\n") || strings.Contains(environment, "\nGIT_DIR=") {
		runner.t.Fatalf("unexpected Git request %#v", command)
	}
	response, ok := runner.responses[strings.Join(command.Args[2:], " ")]
	if !ok {
		runner.t.Fatalf("unexpected Git arguments %v", command.Args)
	}
	_, _ = io.WriteString(command.Stdout, response.stdout)
	_, _ = io.WriteString(command.Stderr, response.stderr)
	if response.exit != 0 {
		return exec.Command("/bin/sh", "-c", fmt.Sprintf("exit %d", response.exit)).Run()
	}
	return response.err
}

func TestRepoObserverClassifiesIdentifyOutcomes(t *testing.T) {
	t.Setenv("GIT_DIR", "/outside/.git")
	repository := physicalPath(t, t.TempDir())
	common := physicalPath(t, t.TempDir())
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repository, link); err != nil {
		t.Fatal(err)
	}
	const inside, top, commonDir = "rev-parse --is-inside-work-tree", "rev-parse --path-format=absolute --show-toplevel", "rev-parse --path-format=absolute --git-common-dir"
	worktree := fakeGitResponse{stdout: "true\n"}
	exit128 := fakeGitResponse{exit: 128}
	tests := []struct {
		name      string
		responses map[string]fakeGitResponse
		calls     int
		want      ErrorClass
	}{
		{"three local identity commands", map[string]fakeGitResponse{inside: worktree, top: {stdout: repository + "\n"}, commonDir: {stdout: common + "\n"}}, 3, ""},
		{"toplevel canonicalized before comparison", map[string]fakeGitResponse{inside: worktree, top: {stdout: link + "\n"}, commonDir: {stdout: common + "\n"}}, 3, ""},
		{"malformed inside", map[string]fakeGitResponse{inside: {stdout: "true\nextra\n"}}, 1, ErrorProjectRepoObservation},
		{"launch failure", map[string]fakeGitResponse{inside: {err: errors.New("git unavailable")}}, 1, ErrorProjectRepoObservation},
		{"dubious ownership", map[string]fakeGitResponse{inside: {stderr: "fatal: detected dubious ownership in repository\n", exit: 128}}, 1, ErrorProjectRepoInvalid},
		{"not worktree", map[string]fakeGitResponse{inside: {stdout: "false\n"}}, 1, ErrorProjectRepoInvalid},
		{"toplevel exit", map[string]fakeGitResponse{inside: worktree, top: exit128}, 2, ErrorProjectRepoObservation},
		{"other toplevel wins over common-dir failure", map[string]fakeGitResponse{inside: worktree, top: {stdout: common + "\n"}, commonDir: exit128}, 3, ErrorProjectRepoInvalid},
		{"common-dir exit", map[string]fakeGitResponse{inside: worktree, top: {stdout: repository + "\n"}, commonDir: exit128}, 3, ErrorProjectRepoObservation},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &fakeGitRunner{t: t, path: repository, responses: test.responses}

			observation, err := systemRepoObserver{files: SystemDependencies().Files, runner: runner}.Observe(repository)

			if runner.calls != test.calls {
				t.Fatalf("made %d Git calls, want %d", runner.calls, test.calls)
			}
			if test.want != "" {
				assertProjectErrorClass(t, err, test.want)
			} else if err != nil || observation != (RepoObservation{Locator: repository, GitCommonDir: common}) {
				t.Fatalf("observation = %#v, %v", observation, err)
			}
		})
	}
}

func assertProjectErrorClass(t *testing.T, err error, class ErrorClass) {
	t.Helper()
	var typed *ProjectError
	if !errors.As(err, &typed) || typed.Class != class {
		t.Fatalf("error = %v, want class %s", err, class)
	}
}

func TestParseRepoIDUsesTheIdentifierRule(t *testing.T) {
	t.Parallel()
	if id, err := ParseRepoID("ply-code-map"); err != nil || id != RepoID("ply-code-map") {
		t.Fatalf("id %q, error %v", id, err)
	}
	for _, value := range []string{"", "Ply", "1repo", "repo-", "a/b", "repo_one"} {
		if _, err := ParseRepoID(value); err == nil || !strings.HasPrefix(err.Error(), string(ErrorProjectInvalidArguments)+": repository ID") {
			t.Fatalf("invalid ID %q error = %v", value, err)
		}
	}
}

// project add writes the Project to ply-workspace.json with paths relative to
// the workspace and the origin remote. A repeat is no change; a difference is
// a conflict that leaves the file untouched.
func TestAddProjectWritesDefinitions(t *testing.T) {
	t.Parallel()
	d, root := discoverFixture(t)
	discoverRepo(t, filepath.Join(root, "api", "main"), "git@example.invalid:api.git")
	discoverRepo(t, filepath.Join(root, "web"), "")
	if _, err := Init(d); err != nil {
		t.Fatal(err)
	}
	input := ProjectAddInput{ProjectID: "trip", Name: "Trip", Wrapper: ".", Repos: []RepoInput{{RepoID: "web", Path: "web", Category: "ui"}, {RepoID: "api", Path: "api/main", Category: "contract"}}}
	result, err := AddProject(d, input)
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created || result.Project.Wrapper != root || !reflect.DeepEqual(result.Project.RepoIDs, []RepoID{"api", "web"}) || result.Repos[0].Locator != filepath.Join(root, "api", "main") || result.Repos[0].Remote != "git@example.invalid:api.git" || result.Repos[0].Category != "contract" {
		t.Fatalf("result = %#v", result)
	}
	defs, _, err := workspacedef.Read(root)
	if err != nil || defs == nil {
		t.Fatalf("definitions %v %v", defs, err)
	}
	want := []workspacedef.Project{{ID: "trip", Name: "Trip", Wrapper: ".", Repos: []workspacedef.Repo{
		{ID: "api", Path: "api/main", Remote: "git@example.invalid:api.git", Category: "contract"},
		{ID: "web", Path: "web", Category: "ui"},
	}}}
	if !reflect.DeepEqual(defs.Projects, want) {
		t.Fatalf("projects %#v", defs.Projects)
	}
	path := filepath.Join(root, DefinitionsFile)
	retry, err := AddProject(d, input)
	if err != nil || retry.Created {
		t.Fatalf("retry = %#v, %v", retry, err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(filepath.Join(root, "api", "main"), alias); err != nil {
		t.Fatal(err)
	}
	input.Repos[1].Path = alias
	if retry, err := AddProject(d, input); err != nil || retry.Created {
		t.Fatalf("retry through alias = %#v, %v", retry, err)
	}
	// A repository wrapper is metadata, not part of the Project's identity.
	if _, err := UpdateProjectMetadata(d, ProjectMetadataInput{Operation: ProjectRepoWrapperSet, ProjectID: "trip", RepoID: "web", Locator: filepath.Join(root, "web")}); err != nil {
		t.Fatal(err)
	}
	// Neither are the parts registered in a repository since.
	if err := os.Mkdir(filepath.Join(root, "web", "contract"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := SetProjectPart(d, "trip", "web", "contract", categoryOnly("contract")); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if retry, err := AddProject(d, input); err != nil || retry.Created {
		t.Fatalf("retry with a repository wrapper and a part = %#v, %v", retry, err)
	}
	const repoPath = `"path": "api/main"`
	withExtra := strings.Replace(string(before), repoPath, repoPath+`, "extra": {"future":1}`, 1)
	if withExtra == string(before) {
		t.Fatal("repository missing from test fixture")
	}
	mustWriteFile(t, path, withExtra)
	before = []byte(withExtra)
	if retry, err := AddProject(d, input); err != nil || retry.Created {
		t.Fatalf("retry with an unknown repository field = %#v, %v", retry, err)
	}
	input.Name = "Other"
	_, err = AddProject(d, input)
	assertProjectErrorClass(t, err, ErrorProjectConflict)
	input.Name, input.Repos[0].Category = "Trip", "docs"
	_, err = AddProject(d, input)
	assertProjectErrorClass(t, err, ErrorProjectConflict)
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("retry or conflict rewrote the definitions")
	}
	input.ProjectID, input.Repos[0].Category = "other", "analysis"
	_, err = AddProject(d, input)
	assertProjectErrorClass(t, err, ErrorProjectInvalidArguments)
	if err == nil || !strings.Contains(err.Error(), `category "analysis" must be one of ui, service,`) {
		t.Fatalf("unknown category: %v", err)
	}
}

// A new Project may have no repositories; the first one is added afterwards.
func TestAddProjectWithoutRepositoriesThenAddsTheFirstMember(t *testing.T) {
	t.Parallel()
	d, root := discoverFixture(t)
	discoverRepo(t, filepath.Join(root, "api", "main"), "")
	if _, err := Init(d); err != nil {
		t.Fatal(err)
	}
	input := ProjectAddInput{ProjectID: "trip", Name: "Trip", Wrapper: "."}
	result, err := AddProject(d, input)
	if err != nil || !result.Created || result.Project.Wrapper != root || len(result.Project.RepoIDs) != 0 || len(result.Repos) != 0 {
		t.Fatalf("result = %#v, %v", result, err)
	}
	raw, err := os.ReadFile(filepath.Join(root, DefinitionsFile))
	if err != nil || !strings.Contains(string(raw), `"repos": []`) {
		t.Fatalf("definitions %s, %v", raw, err)
	}
	if retry, err := AddProject(d, input); err != nil || retry.Created {
		t.Fatalf("retry = %#v, %v", retry, err)
	}
	if err := CheckDefinitions(d, root); err != nil {
		t.Fatalf("definitions with an empty Project: %v", err)
	}
	shown, err := ShowProject(d, "trip")
	if err != nil || shown.Project.ID != "trip" || len(shown.Repos) != 0 {
		t.Fatalf("show = %#v, %v", shown, err)
	}
	added, err := AddProjectMember(d, "trip", RepoInput{RepoID: "api", Path: "api/main"})
	if err != nil || !reflect.DeepEqual(added.Project.RepoIDs, []RepoID{"api"}) {
		t.Fatalf("first member = %#v, %v", added, err)
	}
}

// project add-member appends to the defined Project in ply-workspace.json.
func TestAddProjectMemberWritesDefinitions(t *testing.T) {
	t.Parallel()
	d, root := discoverFixture(t)
	discoverRepo(t, filepath.Join(root, "api"), "")
	discoverRepo(t, filepath.Join(root, "web"), "git@example.invalid:web.git")
	if _, err := Init(d); err != nil {
		t.Fatal(err)
	}
	if _, err := AddProject(d, ProjectAddInput{ProjectID: "trip", Name: "Trip", Wrapper: ".", Repos: []RepoInput{{RepoID: "api", Path: "api"}}}); err != nil {
		t.Fatal(err)
	}
	result, err := AddProjectMember(d, "trip", RepoInput{RepoID: "web", Path: "web", Category: "ui"})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Created || !reflect.DeepEqual(result.Project.RepoIDs, []RepoID{"api", "web"}) {
		t.Fatalf("result = %#v", result)
	}
	defs, _, err := workspacedef.Read(root)
	if err != nil || defs == nil || !reflect.DeepEqual(defs.Projects[0].Repos, []workspacedef.Repo{{ID: "api", Path: "api"}, {ID: "web", Path: "web", Remote: "git@example.invalid:web.git", Category: "ui"}}) {
		t.Fatalf("definitions %#v %v", defs, err)
	}
	path := filepath.Join(root, DefinitionsFile)
	before, _ := os.ReadFile(path)
	if retry, err := AddProjectMember(d, "trip", RepoInput{RepoID: "web", Path: "web", Category: "ui"}); err != nil || retry.Created {
		t.Fatalf("retry = %#v, %v", retry, err)
	}
	if _, err := AddProjectMember(d, "trip", RepoInput{RepoID: "web", Path: "api", Category: "ui"}); err == nil {
		t.Fatal("other path for a defined member was accepted")
	}
	if _, err := AddProjectMember(d, "trip", RepoInput{RepoID: "web", Path: "web", Category: "docs"}); err == nil || !strings.Contains(err.Error(), "already defined with category ui") {
		t.Fatalf("other category for a defined member: %v", err)
	}
	if _, err := AddProjectMember(d, "trip", RepoInput{RepoID: "cli", Path: "web", Category: "analysis"}); err == nil || !strings.Contains(err.Error(), `category "analysis" must be one of ui, service,`) {
		t.Fatalf("unknown category: %v", err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("retry or conflict rewrote the definitions")
	}
}

// A workspace without ply-workspace.json has no Projects to read.
func TestProjectsWithoutDefinitionsFail(t *testing.T) {
	t.Parallel()
	root := createProjectWorkspace(t)
	if err := os.Remove(filepath.Join(root, DefinitionsFile)); err != nil {
		t.Fatal(err)
	}
	d := SystemDependencies()
	d.Files = projectCwdFileSystem{FileSystem: d.Files, cwd: root}
	_, err := ListProjects(d)
	if err == nil || !strings.Contains(err.Error(), DefinitionsFile) || !strings.Contains(err.Error(), "ply workspace init") {
		t.Fatalf("list without definitions: %v", err)
	}
}

// ply-workspace.json holds only workspace structure: an Epic is adopted
// without any definition of it, and the definitions stay unchanged.
func TestLocateContainingWorkspaceStaysInsideTheCeiling(t *testing.T) {
	outer := createProjectWorkspace(t)
	ceiling := filepath.Join(outer, "ceiling")
	leaf := filepath.Join(ceiling, "leaf")
	if err := os.MkdirAll(leaf, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Parallel()
	deps := SystemDependencies()
	deps.Ceiling = func() string { return ceiling }
	notFound := func(cwd string) {
		t.Helper()
		var project *ProjectError
		if _, err := deps.LocateContainingWorkspace(cwd); !errors.As(err, &project) || project.Class != ErrorWorkspaceNotFound {
			t.Fatalf("from %s: error %v, want %s", cwd, err, ErrorWorkspaceNotFound)
		}
	}
	notFound(leaf)
	notFound(outer)

	inner := filepath.Join(ceiling, "inner")
	if err := os.MkdirAll(filepath.Join(inner, MarkerDirectory), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(inner, MarkerDirectory, MarkerFile), fmt.Sprintf("format_version: 1\nroot: %s\n", inner))
	mustWriteFile(t, filepath.Join(inner, DefinitionsFile), "{\"format_version\": 1, \"projects\": []}\n")
	if got, err := deps.LocateContainingWorkspace(inner); err != nil || got != inner {
		t.Fatalf("root = %q, error = %v", got, err)
	}

	deps.Ceiling = func() string { return "relative" }
	var project *ProjectError
	if _, err := deps.LocateContainingWorkspace(leaf); !errors.As(err, &project) || project.Class != ErrorProjectPath {
		t.Fatalf("relative ceiling: error %v", err)
	}
}
