package taskwork

import (
	"encoding/json"
	"errors"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRegisteredTaskListTitleFactsAndReadOnlyDependencies(t *testing.T) {
	t.Parallel()
	f := newWorkItemJourneyFixture(t)
	root := filepath.Dir(f.wrapper)
	revised, err := RecordTaskProblem(f.dependencies, contentFixtureProblem(t, f, "fixture/read-title"))
	if err != nil {
		t.Fatal(err)
	}
	literal, err := ParseTaskCreateInput("literal", "Problem content unavailable", "Legitimate title", "epic", "ply", "ply")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = CreateTask(f.dependencies, literal); err != nil {
		t.Fatal(err)
	}
	// Seed a validated legacy registration without a problem head alongside modern Tasks.
	err = f.dependencies.WorkItems.WithLock(testWork(t, root), func(s WorkItemStoreSession) error {
		r, e := s.Snapshot()
		if e != nil {
			return e
		}
		task := r.Tasks[0]
		task.ID = "legacy"
		task.Title = "Legacy: æøå (registered)"
		r.Tasks = append(r.Tasks, task)
		sortWorkRegistry(&r)
		return s.Publish(r)
	})
	if err != nil {
		t.Fatal(err)
	}
	// Nil effect/observation dependencies fail immediately if reads begin to use them.
	f.dependencies.Repos = nil
	f.dependencies.WorkGit = nil
	f.dependencies.IntegrationGit = nil
	f.dependencies.ProjectLocks = nil
	for _, fault := range []bool{false, true} {
		if fault {
			f.dependencies.TaskContent = &TaskContentStorage{fault: func(point string) error {
				if point == "managed-read" {
					return errors.New("read denied")
				}
				return nil
			}}
		}
		result, err := ListTasksWithFilters(f.dependencies, TaskListFilters{})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Tasks) != 3 {
			t.Fatalf("lost registration: %+v", result)
		}
		legacy := result.Titles["legacy"]
		if legacy.Title == nil || *legacy.Title != "Legacy: æøå (registered)" || legacy.Source != "registration" || legacy.Status != "available" {
			t.Fatalf("legacy=%+v", legacy)
		}
		current := result.Titles["task"]
		sentinel := result.Titles["literal"]
		if !fault {
			if current.Title == nil || *current.Title != "Revised fixture problem" || current.Source != "problem_revision" || current.Status != "available" {
				t.Fatalf("current=%+v", current)
			}
			if sentinel.Title == nil || *sentinel.Title != "Problem content unavailable" || sentinel.Status != "available" {
				t.Fatalf("literal=%+v", sentinel)
			}
		} else {
			for _, title := range []TaskListTitle{current} {
				if title.Title != nil || title.Source != "problem_revision" || title.Status != "unavailable" {
					t.Fatalf("unavailable=%+v", title)
				}
			}
			if result.CurrentTitles["task"] != "Problem content unavailable" {
				t.Fatal("legacy presentation changed")
			}
		}
		b, err := MarshalTaskList(result)
		if err != nil {
			t.Fatal(err)
		}
		var value map[string]any
		if err = json.Unmarshal(b, &value); err != nil {
			t.Fatal(err)
		}
		rows := value["tasks"].([]any)
		if rows[0].(map[string]any)["task_id"] != "legacy" || rows[1].(map[string]any)["task_id"] != "literal" || rows[2].(map[string]any)["task_id"] != "task" {
			t.Fatalf("sort=%s", b)
		}
	}
	if revised.OutcomeRef == nil {
		t.Fatal("fixture did not revise current problem")
	}
}

func TestTaskTitlesOfArchivedWorkComeFromRegistrationWithoutContent(t *testing.T) {
	t.Parallel()
	for _, subject := range []string{"task", "epic"} {
		t.Run(subject, func(t *testing.T) {
			t.Parallel()
			f := newWorkItemJourneyFixture(t)
			f.dependencies.WorkClock = fixedWorkClock{value: time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)}
			if _, err := RecordTaskProblem(f.dependencies, contentFixtureProblem(t, f, "fixture/archived-title")); err != nil {
				t.Fatal(err)
			}
			if _, err := SetWorkItemLifecycle(f.dependencies, WorkItemLifecycleInput{SubjectKind: subject, SubjectID: subject, State: LifecycleArchived, ActorClaim: "fixture owner"}); err != nil {
				t.Fatal(err)
			}
			f.dependencies.TaskContent = &TaskContentStorage{fault: func(point string) error {
				if point == "managed-read" {
					return errors.New("archived content was read")
				}
				return nil
			}}
			list, err := ListTasksWithFilters(f.dependencies, TaskListFilters{})
			if err != nil {
				t.Fatal(err)
			}
			basis, err := ReadViewBasis(f.dependencies)
			if err != nil {
				t.Fatal(err)
			}
			for name, title := range map[string]TaskListTitle{"list": list.Titles["task"], "view": basis.Titles["task"]} {
				if title.Title == nil || *title.Title != "Task" || title.Source != "registration" || title.Status != "available" {
					t.Fatalf("%s title of archived Task: %+v", name, title)
				}
			}
			if _, current := list.CurrentTitles["task"]; current {
				t.Fatal("archived Task got a current problem title")
			}
		})
	}
}

func TestRegisteredTaskListChecksAllFiltersBeforeIntersection(t *testing.T) {
	t.Parallel()
	f := newWorkItemJourneyFixture(t)
	root := filepath.Dir(f.wrapper)
	otherRepo := filepath.Join(root, "other ø", "main")
	if err := os.MkdirAll(otherRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runLocalGit(t, otherRepo, "init", "-q")
	defineTestProject(t, root, workspace.ProjectRecord{ID: "other", Name: "Other", Wrapper: filepath.Dir(otherRepo)}, []workspace.RepoRecord{{ID: "elsewhere", Locator: otherRepo}})
	p, other, r, elsewhere, e := workspace.ProjectID("ply"), workspace.ProjectID("other"), workspace.RepoID("ply"), workspace.RepoID("elsewhere"), EpicID("epic")
	f.dependencies.Repos = nil
	f.dependencies.WorkGit = nil
	f.dependencies.ProjectLocks = nil
	for _, tc := range []struct {
		f     TaskListFilters
		count int
	}{{TaskListFilters{}, 1}, {TaskListFilters{ProjectID: &p}, 1}, {TaskListFilters{RepoID: &r}, 1}, {TaskListFilters{EpicID: &e}, 1}, {TaskListFilters{ProjectID: &other, RepoID: &r}, 0}, {TaskListFilters{ProjectID: &p, RepoID: &elsewhere, EpicID: &e}, 0}} {
		result, err := ListTasksWithFilters(f.dependencies, tc.f)
		if err != nil || len(result.Tasks) != tc.count {
			t.Fatalf("filters=%+v result=%+v err=%v", tc.f, result, err)
		}
	}
	missingP, missingR, missingE := workspace.ProjectID("unknown"), workspace.RepoID("unknown"), EpicID("unknown")
	for _, filter := range []TaskListFilters{{ProjectID: &missingP}, {RepoID: &missingR}, {EpicID: &missingE}, {ProjectID: &other, RepoID: &r, EpicID: &missingE}, {ProjectID: &p, RepoID: &missingR, EpicID: &e}} {
		if _, err := ListTasksWithFilters(f.dependencies, filter); !hasWorkErrorClass(err, workspace.ErrorWorkNotFound) {
			t.Fatalf("filters=%+v err=%v", filter, err)
		}
	}
	// Invalid IDs must fail even when no filesystem or registry dependencies exist.
	emptyP, badR, emptyE := workspace.ProjectID(""), workspace.RepoID("BAD"), EpicID("")
	for _, filter := range []TaskListFilters{{ProjectID: &emptyP}, {RepoID: &badR}, {EpicID: &emptyE}} {
		if _, err := ListTasksWithFilters(Dependencies{}, filter); !hasWorkErrorClass(err, workspace.ErrorWorkInvalidArguments) {
			t.Fatalf("filter=%+v err=%v", filter, err)
		}
	}
}

func TestCoreReadSerializersPreserveStoredPathsSortAndEmptyArrays(t *testing.T) {
	t.Parallel()
	projects := []workspace.ProjectRecord{{ID: "z", Name: "Z: æ (two)", Wrapper: "/abs/missing wrapper", RepoIDs: []workspace.RepoID{"b", "a"}}, {ID: "a", Name: "A", Wrapper: "/abs/a", RepoIDs: []workspace.RepoID{}}}
	original := append([]workspace.ProjectRecord(nil), projects...)
	b, err := workspace.MarshalProjectList(workspace.ProjectListResult{Workspace: "/root", Projects: projects})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(projects, original) {
		t.Fatal("serializer reordered input")
	}
	var value map[string]any
	if err = json.Unmarshal(b, &value); err != nil {
		t.Fatal(err)
	}
	rows := value["projects"].([]any)
	if rows[0].(map[string]any)["project_id"] != "a" || rows[1].(map[string]any)["repo_count"] != float64(2) {
		t.Fatalf("projects=%s", b)
	}
	b, err = workspace.MarshalProject(workspace.ProjectResult{Workspace: "/root", Project: projects[0], Repos: []workspace.RepoRecord{{ID: "b", Locator: "/missing B", GitCommonDir: "/B.git"}, {ID: "a", Locator: "/missing A", GitCommonDir: "/A.git"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &value); err != nil {
		t.Fatal(err)
	}
	repoRows := value["repositories"].([]any)
	firstRepo := repoRows[0].(map[string]any)
	if firstRepo["repo_id"] != "a" || firstRepo["locator"] != "/missing A" || firstRepo["git_common_dir"] != "/A.git" || firstRepo["wrapper"] != nil || firstRepo["remote"] != nil {
		t.Fatalf("repos=%s", b)
	}
	if _, present := firstRepo["remote"]; !present {
		t.Fatalf("remote field missing: %s", b)
	}
	for _, tc := range []struct {
		marshal func() ([]byte, error)
		key     string
	}{
		{func() ([]byte, error) { return workspace.MarshalProjectList(workspace.ProjectListResult{}) }, "projects"},
		{func() ([]byte, error) { return workspace.MarshalProject(workspace.ProjectResult{}) }, "repositories"},
		{func() ([]byte, error) { return MarshalTaskList(TaskListResult{}) }, "tasks"},
	} {
		b, err := tc.marshal()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), `"`+tc.key+`":[]`) {
			t.Fatalf("empty=%s", b)
		}
	}

}

func TestCoreReadsDoNotHideCorruptRegistries(t *testing.T) {
	t.Parallel()
	root := createProjectWorkspace(t)
	d := SystemDependencies()
	d.Files = projectCwdFileSystem{FileSystem: d.Files, cwd: root}
	// One Project; listing reads its registry without observing Git.
	if err := os.Mkdir(filepath.Join(root, "project"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(root, workspace.DefinitionsFile), `{"format_version": 1, "projects": [{"id": "project", "name": "Project", "wrapper": "project", "repos": [{"id": "repo", "path": "project/repo"}]}]}`)
	writeWorkItems(t, root, "not: [valid yaml")
	if _, err := ListTasks(d, nil); err == nil {
		t.Fatal("corrupt work registry hidden")
	}
}

func TestRegisteredV4TaskListKeepsUnavailableTitleWhileReadyRemainsStrict(t *testing.T) {
	t.Parallel()
	f := newWorkItemJourneyFixture(t)
	queueSetFixture(t, f, "list-v4", []TaskGoalQueueEntry{})
	root := filepath.Dir(f.wrapper)
	r, err := f.dependencies.WorkItems.Snapshot(testWork(t, root))
	if err != nil {
		t.Fatal(err)
	}
	head := taskContentState(r, "task").ProblemHead
	// Corrupt the immutable manifest after constructing a fully valid v4 registry.
	path := taskContentPath(testWork(t, root), "manifests", head.ManifestSHA256)
	if err = os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("corrupt content"), 0400); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(testWork(t, root).Registry())
	if err != nil {
		t.Fatal(err)
	}
	list, err := ListTasksWithFilters(f.dependencies, TaskListFilters{})
	if err != nil || len(list.Tasks) != 1 || list.Titles["task"].Title != nil || list.Titles["task"].Status != "unavailable" {
		t.Fatalf("list=%+v err=%v", list, err)
	}
	if _, err = f.dependencies.WorkItems.Snapshot(testWork(t, root)); err != nil {
		t.Fatalf("registry read required optional document content: %v", err)
	}
	if _, err = ListTaskQueue(f.dependencies, queueTargetFixture(), true); err == nil {
		t.Fatal("ready swallowed content corruption")
	}
	shown, err := ShowTask(f.dependencies, "task")
	if err != nil || shown.Content == nil || contentFields(contentFields(shown.Content)["problem"])["integrity"] == "valid" {
		t.Fatalf("Task show must preserve unavailable document facts: %v", err)
	}
	after, err := os.ReadFile(testWork(t, root).Registry())
	if err != nil || string(before) != string(after) {
		t.Fatal("read changed registry")
	}
	if err = os.WriteFile(testWork(t, root).Registry(), []byte("format_version: 4\ntasks: [broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = ListTasksWithFilters(f.dependencies, TaskListFilters{}); err == nil {
		t.Fatal("registered list ignored corrupt registry")
	}
}

func TestRegisteredListRejectsUnverifiableProblemPublication(t *testing.T) {
	t.Parallel()
	for _, v4 := range []bool{false, true} {
		f := newWorkItemJourneyFixture(t)
		if v4 {
			queueSetFixture(t, f, "binding-test", []TaskGoalQueueEntry{})
		}
		root := filepath.Dir(f.wrapper)
		r, err := f.dependencies.WorkItems.Snapshot(testWork(t, root))
		if err != nil {
			t.Fatal(err)
		}
		head := taskContentState(r, "task").ProblemHead
		changedKey := "fixture/changed-registration-key"
		for i := range r.TaskContentPublications {
			if r.TaskContentPublications[i].OutcomeRef.ManifestSHA256 == head.ManifestSHA256 {
				r.TaskContentPublications[i].PublicationKey = changedKey
			}
		}
		sortWorkRegistry(&r)
		data := storedRegistryBytes(t, root, r)
		if err = os.WriteFile(testWork(t, root).Registry(), data, 0600); err != nil {
			t.Fatal(err)
		}
		result, err := ListTasksWithFilters(f.dependencies, TaskListFilters{})
		if err != nil {
			t.Fatal(err)
		}
		title := result.Titles["task"]
		if title.Title != nil || title.Status != "unavailable" || title.Source != "problem_revision" {
			t.Fatalf("v4=%v unverifiable title exposed as available: %+v", v4, title)
		}
	}
}

func TestProjectReadbackGivesGitHubURLPerRepository(t *testing.T) {
	t.Parallel()
	b, err := workspace.MarshalProject(workspace.ProjectResult{Workspace: "/root", Project: workspace.ProjectRecord{ID: "p"}, Repos: []workspace.RepoRecord{
		{ID: "a", Remote: "git@github.com:Org/svc.git"},
		{ID: "b", Remote: "https://gitlab.com/Org/svc.git"},
		{ID: "c"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var value struct {
		Repositories []map[string]any `json:"repositories"`
	}
	if err := json.Unmarshal(b, &value); err != nil {
		t.Fatal(err)
	}
	want := []any{"https://github.com/Org/svc", nil, nil}
	if len(value.Repositories) != len(want) {
		t.Fatalf("repositories: %s", b)
	}
	for i, repo := range value.Repositories {
		if url, present := repo["github_url"]; !present || url != want[i] {
			t.Fatalf("repository %v github_url: %s", repo["repo_id"], b)
		}
	}
}
