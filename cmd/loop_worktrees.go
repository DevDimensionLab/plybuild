package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// loopWorktrees gives the jobs of one Project their Epics through taskwork.
type loopWorktrees struct {
	d       taskwork.Dependencies
	project workspace.ProjectID
}

// checkJob refuses a job whose repo is not registered in the Project or whose
// base_ref does not exist in it.
func (w loopWorktrees) checkJob(job loop.Job) error {
	if job.Repo == "" || job.BaseRef == "" {
		return nil
	}
	base, err := taskwork.ObserveProjectRef(w.d, w.project, workspace.RepoID(job.Repo), job.BaseRef)
	if err != nil {
		return loop.InvalidJob(fmt.Sprintf("repo must be registered in the project and base_ref a local branch: %v", err))
	}
	if !base.Exists {
		return loop.InvalidJob(fmt.Sprintf("base_ref %s does not exist in %s", job.BaseRef, job.Repo))
	}
	return nil
}

// Pending is true for a registered Epic that is not archived, or that is
// archived while its branch or worktree remains: discard and retire archive
// the Epic before their Git effect, so a failed one leaves it there.
func (w loopWorktrees) Pending(epic string) (bool, error) {
	lifecycle, err := taskwork.ShowWorkItemLifecycle(w.d, "epic", epic)
	var work *workspace.WorkItemError
	if errors.As(err, &work) && work.Class == workspace.ErrorWorkNotFound {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if lifecycle.Lifecycle != taskwork.LifecycleArchived {
		return true, nil
	}
	shown, err := taskwork.ShowEpic(w.d, taskwork.EpicID(epic))
	if err != nil {
		return false, err
	}
	for _, binding := range shown.Epic.RepoBindings {
		ref, err := taskwork.ObserveProjectRef(w.d, shown.Epic.ProjectID, binding.RepoID, binding.Worktree.Ref)
		if err != nil || ref.Exists {
			return ref.Exists, err
		}
		if _, err := w.d.Files.Lstat(binding.Worktree.Locator); !errors.Is(err, fs.ErrNotExist) {
			return err == nil, err
		}
	}
	return false, nil
}

func (w loopWorktrees) Create(r loop.WorktreeRequest) (loop.RunWorktree, error) {
	created := loop.RunWorktree{Repo: r.Repo, BaseRef: r.BaseRef}
	repo := workspace.RepoID(r.Repo)
	base, err := taskwork.ObserveProjectRef(w.d, w.project, repo, r.BaseRef)
	if err != nil {
		return created, err
	}
	if !base.Exists {
		return created, fmt.Errorf("base_ref %s does not exist in %s", r.BaseRef, r.Repo)
	}
	created.BaseOID = base.OID
	id, err := w.freeEpicID(repo, r.Prefix, r.Parent)
	if err != nil {
		return created, err
	}
	created.Epic, created.Branch, created.Path = id, id, filepath.Join(r.Parent, id)
	result, err := taskwork.CreateEpic(w.d, taskwork.EpicCreateInput{
		EpicID: taskwork.EpicID(id), Title: r.Title, ProjectID: w.project, RepoID: repo,
		ParentRef: r.BaseRef, ExpectedParentOID: base.OID, Branch: id, Path: created.Path,
	})
	if err != nil {
		return created, err
	}
	created.Path = result.Epic.RepoBindings[0].Worktree.Locator
	head := base.OID
	created.HeadOID = &head
	return created, nil
}

// freeEpicID is prefix, or prefix-2, -3 and so on: the first ID that is not
// registered as an Epic or Epic create in the workspace, in any state, that
// no delivery names, and whose branch and path do not exist.
func (w loopWorktrees) freeEpicID(repo workspace.RepoID, prefix, parent string) (string, error) {
	registered, err := taskwork.ListEpics(w.d)
	if err != nil {
		return "", err
	}
	projects, err := workspace.DefinedProjects(w.d.Dependencies, registered.Workspace)
	if err != nil {
		return "", err
	}
	taken := map[taskwork.EpicID]bool{}
	for _, epic := range registered.Epics {
		taken[epic.ID] = true
	}
	for _, op := range registered.Creations {
		taken[op.Request.EpicID] = true
	}
	for n := 1; ; n++ {
		id := prefix
		if n > 1 {
			id = fmt.Sprintf("%s-%d", prefix, n)
		}
		if taken[taskwork.EpicID(id)] {
			continue
		}
		delivered, err := taskwork.EpicIDDelivered(projects.Projects, taskwork.EpicID(id))
		if err != nil {
			return "", err
		}
		if delivered {
			continue
		}
		branch, err := taskwork.ObserveProjectRef(w.d, w.project, repo, "refs/heads/"+id)
		if err != nil {
			return "", err
		}
		if branch.Exists {
			continue
		}
		if _, err := w.d.Files.Lstat(filepath.Join(parent, id)); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return "", err
			}
			continue
		}
		return id, nil
	}
}

func (w loopWorktrees) Inspect(run loop.RunWorktree) (loop.Inspection, error) {
	base, err := taskwork.ObserveProjectRef(w.d, w.project, workspace.RepoID(run.Repo), run.BaseRef)
	if err != nil {
		return loop.Inspection{}, err
	}
	head, err := taskwork.ObserveWorktreeHead(w.d, w.project, workspace.RepoID(run.Repo), run.Path, run.BaseOID)
	if err != nil {
		return loop.Inspection{}, err
	}
	// A worktree switched to another branch is not on the Epic's base.
	onBase := head.OnBase && head.Ref == "refs/heads/"+run.Branch
	return loop.Inspection{BaseOID: base.OID, HeadOID: head.OID, OnBase: onBase, Clean: head.Clean}, nil
}

func (w loopWorktrees) Discard(run loop.RunWorktree, actor string) error {
	_, err := taskwork.DiscardEpic(w.d, taskwork.EpicDiscardInput{EpicID: taskwork.EpicID(run.Epic), RepoID: workspace.RepoID(run.Repo), ExpectedOID: *run.HeadOID, Actor: actor, Apply: true})
	return err
}
