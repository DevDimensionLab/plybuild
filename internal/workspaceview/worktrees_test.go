package workspaceview

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type worktreeInventoryReader struct {
	taskwork.TaskIntegrationGit
	read func(workspace.RepoRecord, bool) (taskwork.InventoryRepositoryFacts, error)
}

func (r worktreeInventoryReader) ReadWorktreeInventory(repo workspace.RepoRecord, _ map[string]string, inspect bool) (taskwork.InventoryRepositoryFacts, error) {
	return r.read(repo, inspect)
}

func TestWorktreeInventoryBoundsConcurrentRepoReads(t *testing.T) {
	d, root := changesFixture(t)
	ids := []workspace.RepoID{"a", "b", "c", "d", "e", "f"}
	repos := make([]workspace.RepoInput, 0, len(ids))
	for _, id := range ids {
		path := filepath.Join(root, string(id))
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		inventoryGit(t, path, "init", "-b", "main")
		repos = append(repos, workspace.RepoInput{RepoID: id, Path: path})
	}
	if _, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "project", Name: "Inventory", Wrapper: root, Repos: repos}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		inspect bool
		want    int
	}{
		{name: "default", want: 4},
		{name: "inspect", inspect: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := LoadSnapshot(d)
			if err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				started := make(chan bool, len(ids))
				release := make(chan struct{})
				finished := make(chan struct{})
				deps := d
				deps.IntegrationGit = worktreeInventoryReader{TaskIntegrationGit: d.IntegrationGit, read: func(repo workspace.RepoRecord, inspect bool) (taskwork.InventoryRepositoryFacts, error) {
					started <- inspect
					<-release
					entry := taskwork.GitWorktreeInventoryEntry{Locator: repo.Locator}
					return taskwork.InventoryRepositoryFacts{
						Freshness: "fresh", Worktrees: []taskwork.InventoryWorktreeFacts{{Entry: entry}},
					}, nil
				}}
				var result WorktreeListResult
				var readErr error
				go func() {
					defer close(finished)
					result, readErr = ListWorktrees(deps, s, WorktreeOptions{ProjectID: "project", Inspect: tc.inspect})
				}()
				synctest.Wait()
				active := len(started)
				close(release)
				<-finished
				if active != tc.want {
					t.Errorf("started %d concurrent reads, want %d", active, tc.want)
				}
				if readErr != nil || len(result.Repositories) != len(ids) || len(result.Worktrees) != len(ids) {
					t.Fatalf("inventory: repositories=%d worktrees=%d error=%v", len(result.Repositories), len(result.Worktrees), readErr)
				}
				if len(started) != len(ids) {
					t.Fatalf("got %d read calls, want %d", len(started), len(ids))
				}
				for i, id := range ids {
					if inspect := <-started; inspect != tc.inspect {
						t.Errorf("Git inspect = %v, want %v", inspect, tc.inspect)
					}
					if result.Repositories[i].RepoID != string(id) || result.Worktrees[i].RepoID != string(id) {
						t.Errorf("result row %d is out of order: want repo %s", i, id)
					}
				}
			})
		})
	}
}

func inventoryGit(t *testing.T, path string, args ...string) string {
	t.Helper()
	prefix := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-c", "commit.gpgSign=false", "-c", "user.name=Inventory fixture", "-c", "user.email=inventory@example.invalid", "-C", path}
	b, err := exec.Command("git", append(prefix, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("fixture Git: %v: %s", err, b)
	}
	return strings.TrimSpace(string(b))
}
func inventoryFingerprint(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(p string, i os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		if i.Mode().IsRegular() {
			b, e := os.ReadFile(p)
			if e != nil {
				return e
			}
			out[p] = fmt.Sprintf("%x:%d:%d", sha256.Sum256(b), i.Mode(), i.ModTime().UnixNano())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
func TestWorktreeInventoryKeepsOwnersUnknownsAndNoGitWrites(t *testing.T) {
	d, root := changesFixture(t)
	main := filepath.Join(root, "main")
	if err := os.Mkdir(main, 0700); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, main, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(main, "README"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, main, "add", "README")
	inventoryGit(t, main, "commit", "-m", "base")
	oid := inventoryGit(t, main, "rev-parse", "HEAD")
	epic := filepath.Join(root, "epic")
	inventoryGit(t, main, "worktree", "add", "-b", "epic", epic)
	if _, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "project", Name: "Inventory", Wrapper: root, Repos: []workspace.RepoInput{{RepoID: "repo", Path: main}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.AdoptEpic(d, taskwork.EpicAdoptInput{EpicID: "epic", Title: "Epic", ProjectID: "project", RepoID: "repo", Worktree: epic, Ref: "refs/heads/epic", ExpectedOID: oid}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.CreateTask(d, taskwork.TaskCreateInput{TaskID: "task", Title: "Task", Description: "Fixture", ParentEpicID: "epic", ProjectID: "project", RepoID: "repo"}); err != nil {
		t.Fatal(err)
	}
	task := filepath.Join(root, "task")
	if _, err := taskwork.CreateTaskWorktree(d, taskwork.TaskWorktreeCreateInput{TaskID: "task", Branch: "task", Path: task, ExpectedParentOID: oid}); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "outside Ply")
	inventoryGit(t, main, "worktree", "add", "-b", "outside", other)
	detached := filepath.Join(root, "detached")
	inventoryGit(t, main, "worktree", "add", "--detach", detached)
	missing := filepath.Join(root, "missing")
	inventoryGit(t, main, "worktree", "add", "-b", "missing", missing)
	if err := os.RemoveAll(missing); err != nil {
		t.Fatal(err)
	} // owned disposable fixture
	if err := os.WriteFile(filepath.Join(task, "README"), []byte("feature\n"), 0600); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, task, "add", "README")
	inventoryGit(t, task, "commit", "-m", "feature")
	if err := os.WriteFile(filepath.Join(task, "untracked"), []byte("dirty\n"), 0600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "fsmonitor-ran")
	script := filepath.Join(root, "fsmonitor.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, main, "config", "core.fsmonitor", script)
	s, err := LoadSnapshot(d)
	if err != nil {
		t.Fatal(err)
	}
	before := inventoryFingerprint(t, root)
	out, err := ListWorktrees(d, s, WorktreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, inventoryFingerprint(t, root)) {
		t.Fatal("inventory changed workspace or Git bytes/metadata")
	}
	if _, err := os.Lstat(marker); !os.IsNotExist(err) {
		t.Fatal("read executed fsmonitor")
	}
	if len(out.Worktrees) != 6 {
		t.Fatalf("lost inventory rows: %+v", out)
	}
	byPath := map[string]WorktreeItem{}
	for _, w := range out.Worktrees {
		byPath[w.Locator] = w
	}
	if byPath[main].Owner != "project_main" || byPath[epic].Owner != "epic" || byPath[task].Owner != "task" || byPath[other].Owner != "none" {
		t.Fatalf("ownership: %+v", byPath)
	}
	if w := byPath[task]; w.Clean != nil || w.Ahead != nil || w.OwnerFreshness != "fresh" || w.LastCommitUTC == nil {
		t.Fatalf("default read inspected the work tree: %+v", w)
	}
	title := "Task"
	wantTask := &WorktreeOwnerTask{TaskID: "task", ProjectID: "project", RepoID: "repo", ParentEpicID: "epic", Lifecycle: "active", Title: &title}
	if got := byPath[task].OwnerTask; !reflect.DeepEqual(got, wantTask) {
		t.Fatalf("owner Task = %+v, want %+v", got, wantTask)
	}
	for _, path := range []string{main, epic, other, detached, missing} {
		row, err := json.Marshal(byPath[path])
		if err != nil {
			t.Fatal(err)
		}
		if byPath[path].OwnerTask != nil || !strings.Contains(string(row), `"owner_task":null`) {
			t.Fatalf("row without owner Task: %s", row)
		}
	}
	inspected, err := ListWorktrees(d, s, WorktreeOptions{Inspect: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range inspected.Worktrees {
		byPath[w.Locator] = w
	}
	w := byPath[task]
	if w.Ahead == nil || *w.Ahead != 1 || w.Behind == nil || *w.Behind != 0 || w.Clean == nil || *w.Clean || w.MergedIntoBase == nil || *w.MergedIntoBase {
		t.Fatalf("task facts: %+v", w)
	}
	if !byPath[detached].Detached || byPath[detached].Ref != nil {
		t.Fatalf("detached: %+v", byPath[detached])
	}
	if byPath[missing].Clean != nil || byPath[missing].Freshness.Identity != "unknown" {
		t.Fatalf("missing: %+v", byPath[missing])
	}
	if byPath[other].Ahead != nil || byPath[other].MergedIntoBase != nil {
		t.Fatalf("invented unmanaged base: %+v", byPath[other])
	}
}

// A repository without any Epic or Task has no recorded Git identity; its
// inventory is still read from the checkout the definition names.
func TestWorktreeInventoryReadsRepositoryWithoutWorkHistory(t *testing.T) {
	d, root := changesFixture(t)
	main := filepath.Join(root, "main")
	if err := os.Mkdir(main, 0700); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, main, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(main, "README"), []byte("base\n"), 0600); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, main, "add", "README")
	inventoryGit(t, main, "commit", "-m", "base")
	if _, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "project", Name: "Inventory", Wrapper: root, Repos: []workspace.RepoInput{{RepoID: "repo", Path: main}}}); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSnapshot(d)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ListWorktrees(d, s, WorktreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Repositories) != 1 || out.Repositories[0].Freshness != "fresh" || len(out.Worktrees) != 1 {
		t.Fatalf("repository without work history: %+v worktrees=%d", out.Repositories, len(out.Worktrees))
	}
}

// A member whose directory is not a Git worktree root has no Git identity in
// project show. Git would find the wrapper's repository above it; the
// inventory must not lend that repository's worktrees to the member.
func TestWorktreeInventoryGivesMemberWithoutGitIdentityNoForeignWorktrees(t *testing.T) {
	d, root := changesFixture(t)
	wrapper := filepath.Join(root, "w")
	if err := os.MkdirAll(filepath.Join(wrapper, "gamma"), 0700); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, wrapper, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(wrapper, "README"), []byte("wrapper\n"), 0600); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, wrapper, "add", "README")
	inventoryGit(t, wrapper, "commit", "-m", "wrapper")
	definitions := `{"format_version": 1, "projects": [{"id": "project", "name": "Project", "wrapper": "w", "repos": [{"id": "gamma", "path": "w/gamma"}]}]}`
	if err := os.WriteFile(filepath.Join(root, workspace.DefinitionsFile), []byte(definitions), 0o644); err != nil {
		t.Fatal(err)
	}
	shown, err := workspace.ShowProject(d.Dependencies, "project")
	if err != nil {
		t.Fatal(err)
	}
	if len(shown.Repos) != 1 || shown.Repos[0].Unavailable != workspace.RepoUnreadable {
		t.Fatalf("project show must read gamma as unreadable: %+v", shown.Repos)
	}
	s, err := LoadSnapshot(d)
	if err != nil {
		t.Fatal(err)
	}
	out, err := ListWorktrees(d, s, WorktreeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Worktrees) != 0 {
		t.Fatalf("member without Git identity got foreign worktrees: %+v", out.Worktrees)
	}
	if len(out.Repositories) != 1 || out.Repositories[0].RepoID != "gamma" || out.Repositories[0].Freshness == "fresh" || out.Freshness == "fresh" {
		t.Fatalf("inventory for member without Git identity must not be fresh: %+v freshness=%s", out.Repositories, out.Freshness)
	}
}
