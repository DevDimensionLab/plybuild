package gitrepo

import (
	"bytes"
	"context"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

type WorkspaceCommit struct {
	Commit *string `json:"commit"`
	Pushed bool    `json:"pushed"`
	Branch string  `json:"branch"`
	// Files is how many files the commit records.
	Files int `json:"-"`
}

// CommitWorkspace preserves unrelated index entries, including when a push
// fails and the next run only needs to push the existing local commit.
func CommitWorkspace(ctx context.Context, runner process.Runner, dir string, push bool) (WorkspaceCommit, error) {
	repo, err := Observe(ctx, runner, dir)
	result := WorkspaceCommit{Branch: repo.Branch}
	if err != nil {
		return result, err
	}
	if repo.State != Root || repo.Branch == "" {
		return result, fail(ErrConflict, "workspace must be a Git repository root on a branch")
	}

	paths, err := stageWorkspaceChanges(ctx, runner, dir)
	if err != nil {
		return result, err
	}
	if len(paths) > 0 {
		_, _, code, err := git(ctx, runner, dir, append([]string{"diff", "--cached", "--quiet", "--"}, paths...)...)
		switch {
		case code == 1 && ctx.Err() == nil:
			names, _, code, err := git(ctx, runner, dir, append([]string{"diff", "--cached", "--name-only", "-z", "--"}, paths...)...)
			if err != nil {
				return result, failed(ctx, "git diff --cached --name-only", code)
			}
			result.Files = strings.Count(strings.Trim(names, "\x00"), "\x00") + 1
			_, _, code, err = git(ctx, runner, dir, append([]string{"commit", "--only", "-m", "Record workspace changes from Ply", "--"}, paths...)...)
			if err != nil {
				return result, failed(ctx, "git commit", code)
			}
			sha, _, code, err := git(ctx, runner, dir, "rev-parse", "--verify", "HEAD")
			if err != nil {
				return result, failed(ctx, "read committed HEAD", code)
			}
			result.Commit = &sha
		case err != nil:
			return result, failed(ctx, "git diff --cached", code)
		}
	}
	if !push {
		return result, nil
	}
	if result.Commit == nil {
		ahead, err := aheadOfOrigin(ctx, runner, dir, repo.Branch)
		if err != nil || !ahead {
			return result, err
		}
	}
	ref := "refs/heads/" + repo.Branch
	out, _, code, err := git(ctx, runner, dir, "push", "--porcelain", "--no-follow-tags", "origin", ref+":"+ref)
	if err != nil {
		if strings.Contains(out, "[rejected] (non-fast-forward)") || strings.Contains(out, "[rejected] (fetch first)") {
			return result, fail(ErrConflict, "git push origin %s rejected: non-fast-forward", repo.Branch)
		}
		return result, failed(ctx, "git push origin "+repo.Branch, code)
	}
	result.Pushed = true
	return result, nil
}

func stageWorkspaceChanges(ctx context.Context, runner process.Runner, dir string) ([]string, error) {
	var paths []string
	for _, path := range []string{workspacedef.File, "agent-data"} {
		status, _, code, err := Read(ctx, runner, dir, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=normal", "--", path)
		if err != nil {
			return nil, failed(ctx, "git status "+path, code)
		}
		if len(status) == 0 {
			continue
		}
		paths = append(paths, path)
		// A staged deletion may no longer match git add. Stage only when
		// the worktree column reports a change, including untracked files.
		for row := range bytes.SplitSeq(status, []byte{0}) {
			if len(row) > 2 && row[1] != ' ' {
				_, _, code, err = git(ctx, runner, dir, "add", "-A", "--", path)
				if err != nil {
					return nil, failed(ctx, "git add "+path, code)
				}
				break
			}
		}
	}
	return paths, nil
}

func aheadOfOrigin(ctx context.Context, runner process.Runner, dir, branch string) (bool, error) {
	ref := "refs/remotes/origin/" + branch
	_, _, code, err := git(ctx, runner, dir, "rev-parse", "--verify", "--quiet", ref)
	if code == 1 && ctx.Err() == nil {
		return false, nil // no local tracking information
	}
	if err != nil {
		return false, failed(ctx, "read "+ref, code)
	}
	out, _, code, err := git(ctx, runner, dir, "rev-list", "-1", ref+"..HEAD")
	if err != nil {
		return false, failed(ctx, "compare HEAD with "+ref, code)
	}
	return out != "", nil
}
