package taskwork

import (
	"slices"
	"testing"
)

func TestEpicFoldersFindTheActiveEpicAndWorkingCopyAFolderBelongsTo(t *testing.T) {
	registry := WorkItemRegistry{
		Epics: []EpicRecord{
			{ID: "epic-a", ProjectID: "ply", BacklogItems: []string{"20261226-aaaaaaaa"}, RepoBindings: []EpicRepoBinding{
				{RepoID: "ply", Worktree: EpicWorktreeBinding{Locator: "/w/ply/epic-a"}},
				{RepoID: "plan", Worktree: EpicWorktreeBinding{Locator: "/w/plan/epic-a/"}},
			}},
			{ID: "epic-done", ProjectID: "ply", BacklogItems: []string{"20261226-dddddddd"}, RepoBindings: []EpicRepoBinding{
				{RepoID: "ply", Worktree: EpicWorktreeBinding{Locator: "/w/ply/epic-done"}},
			}},
			{ID: "epic-b", ProjectID: "ply", BacklogItems: []string{"20261226-bbbbbbbb"}, RepoBindings: []EpicRepoBinding{
				{RepoID: "ply", Worktree: EpicWorktreeBinding{Locator: "/w/ply/epic-b"}},
			}},
			{ID: "epic-other", ProjectID: "other", BacklogItems: []string{"20261226-eeeeeeee"}, RepoBindings: []EpicRepoBinding{
				{RepoID: "x", Worktree: EpicWorktreeBinding{Locator: "/w/other/epic"}},
			}},
		},
		Tasks: []TaskRecord{
			{ID: "task-a", ProjectID: "ply", ParentEpicID: "epic-a", WorktreeState: WorkItemReady,
				Worktree: &TaskWorktreeBinding{Locator: "/w/ply/task-a", ParentEpicID: "epic-a"}},
			{ID: "task-nested", ProjectID: "ply", ParentEpicID: "epic-a", WorktreeState: WorkItemReady,
				Worktree: &TaskWorktreeBinding{Locator: "/w/ply/epic-done/task", ParentEpicID: "epic-a"}},
			{ID: "task-in-b", ProjectID: "ply", ParentEpicID: "epic-a", WorktreeState: WorkItemReady,
				Worktree: &TaskWorktreeBinding{Locator: "/w/ply/epic-b/task", ParentEpicID: "epic-a"}},
			{ID: "task-done", ProjectID: "ply", ParentEpicID: "epic-done", WorktreeState: WorkItemReady,
				Worktree: &TaskWorktreeBinding{Locator: "/w/ply/task-done", ParentEpicID: "epic-done"}},
			{ID: "task-retired", ProjectID: "ply", ParentEpicID: "epic-a", WorktreeState: WorkItemRetired,
				Worktree: &TaskWorktreeBinding{Locator: "/w/ply/task-retired", ParentEpicID: "epic-a"}},
			{ID: "task-unbound", ProjectID: "ply", ParentEpicID: "epic-a", WorktreeState: WorkItemUnbound},
		},
	}
	active := func(id EpicID) bool { return id != "epic-done" }
	folders := newEpicFolders(registry, "ply", active)
	for _, c := range []struct {
		name, dir string
		epic      EpicID
		items     []string
		copy      string
	}{
		{"the Epic's working copy", "/w/ply/epic-a", "epic-a", []string{"20261226-aaaaaaaa"}, "/w/ply/epic-a"},
		{"the Epic's working copy in another repository", "/w/plan/epic-a", "epic-a", []string{"20261226-aaaaaaaa"}, "/w/plan/epic-a"},
		{"a subfolder of the Epic's working copy", "/w/ply/epic-a/internal/backlog", "epic-a", []string{"20261226-aaaaaaaa"}, "/w/ply/epic-a"},
		{"a Task's working copy", "/w/ply/task-a/", "epic-a", []string{"20261226-aaaaaaaa"}, "/w/ply/task-a"},
		{"a subfolder of a Task's working copy", "/w/ply/task-a/cmd", "epic-a", []string{"20261226-aaaaaaaa"}, "/w/ply/task-a"},
		{"a Task's working copy inside an Epic that is not active", "/w/ply/epic-done/task/cmd", "epic-a", []string{"20261226-aaaaaaaa"}, "/w/ply/epic-done/task"},
		{"the deepest of two active working copies decides", "/w/ply/epic-b/task/cmd", "epic-a", []string{"20261226-aaaaaaaa"}, "/w/ply/epic-b/task"},
		{"the outer active working copy beside the deeper one", "/w/ply/epic-b/cmd", "epic-b", []string{"20261226-bbbbbbbb"}, "/w/ply/epic-b"},
		{"an Epic that is not active", "/w/ply/epic-done", "", nil, ""},
		{"a Task under an Epic that is not active", "/w/ply/task-done", "", nil, ""},
		{"a retired Task's working copy", "/w/ply/task-retired", "", nil, ""},
		{"another Project's Epic", "/w/other/epic", "", nil, ""},
		{"a folder outside every working copy", "/w/ply/main", "", nil, ""},
		{"a folder whose name only begins like a working copy", "/w/ply/epic-a-copy", "", nil, ""},
		{"a parent of a working copy", "/w/ply", "", nil, ""},
		{"a relative folder", "w/ply/epic-a", "", nil, ""},
		{"no folder", "", "", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			epic, found := folders.Epic(c.dir)
			if found != (c.epic != "") || epic.ID != c.epic || !slices.Equal(epic.BacklogItems, c.items) {
				t.Fatalf("Epic(%q) = %+v, %v; want %q with %v", c.dir, epic, found, c.epic, c.items)
			}
			if working, found := folders.WorkingCopy(c.dir); found != (c.copy != "") || working != c.copy {
				t.Fatalf("WorkingCopy(%q) = %q, %v; want %q", c.dir, working, found, c.copy)
			}
		})
	}
}
