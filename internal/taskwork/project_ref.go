package taskwork

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// ObserveProjectRef reads a full local branch ref in a registered repository
// of a Project, without reading any checkout of it.
func ObserveProjectRef(d Dependencies, projectID workspace.ProjectID, repoID workspace.RepoID, ref string) (GitRefObservation, error) {
	repo, err := registeredRepo(d, projectID, repoID)
	if err != nil {
		return GitRefObservation{}, err
	}
	return d.WorkGit.ObserveRef(repo, ref)
}

// WorktreeHead is the branch and commit checked out in a worktree, whether
// that commit is a base commit or a descendant of it, and whether the
// worktree has no changed or untracked files.
type WorktreeHead struct {
	Ref, OID      string
	OnBase, Clean bool
}

// ObserveWorktreeHead reads the head of a worktree of a registered repository
// and compares it with base.
func ObserveWorktreeHead(d Dependencies, projectID workspace.ProjectID, repoID workspace.RepoID, path, base string) (WorktreeHead, error) {
	repo, err := registeredRepo(d, projectID, repoID)
	if err != nil {
		return WorktreeHead{}, err
	}
	observed, err := d.WorkGit.ObserveWorktree(path)
	if err != nil {
		return WorktreeHead{}, err
	}
	if observed.GitCommonDir != repo.GitCommonDir {
		return WorktreeHead{}, workspace.WorkError(workspace.ErrorWorkProjectConflict, fmt.Sprintf("%s is not a worktree of repository %s", path, repoID), nil)
	}
	onBase, err := d.WorkGit.IsAncestor(repo, base, observed.OID)
	if err != nil {
		return WorktreeHead{}, err
	}
	return WorktreeHead{Ref: observed.Ref, OID: observed.OID, OnBase: onBase, Clean: observed.Clean}, nil
}

func registeredRepo(d Dependencies, projectID workspace.ProjectID, repoID workspace.RepoID) (workspace.RepoRecord, error) {
	root, err := containingRegistrationWorkspace(d)
	if err != nil {
		return workspace.RepoRecord{}, err
	}
	if d.Projects == nil {
		return workspace.RepoRecord{}, workspace.WorkError(workspace.ErrorWorkIO, "project store dependency is required", nil)
	}
	projects, repos, err := d.Projects.Snapshot(root)
	if err != nil {
		return workspace.RepoRecord{}, err
	}
	_, repo, err := projectAndRepo(workspace.ProjectSnapshot{Projects: projects, Repos: repos}, projectID, repoID)
	return repo, err
}
