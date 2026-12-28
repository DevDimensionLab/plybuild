package cmd

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func resolvePublicationCommits(ctx context.Context, d workspace.Dependencies, project workspace.ProjectRecord, links []string) ([]publication.Commit, error) {
	var commits []publication.Commit
	targets := make(map[string]publicationCommitTarget)
	for _, link := range links {
		repo, oid, ok := strings.Cut(link, "@")
		oid = strings.ToLower(oid)
		if !ok || repo == "" || len(oid) < 4 || len(oid) > 64 || strings.Trim(oid, "0123456789abcdef") != "" {
			return nil, publicationInvalidArguments("--commit must be <repo>@<oid> with a hexadecimal commit ID")
		}
		target, found := targets[repo]
		if !found {
			var err error
			target, err = resolvePublicationCommitTarget(ctx, d, project, workspace.RepoID(repo))
			if err != nil {
				return nil, err
			}
			targets[repo] = target
		}
		commit, err := target.commit(ctx, repo, oid)
		if err != nil {
			return nil, err
		}
		commits = append(commits, commit)
	}
	return commits, nil
}

type publicationCommitTarget struct {
	dir string
	ref string
	tip string
}

func resolvePublicationCommitTarget(ctx context.Context, d workspace.Dependencies, project workspace.ProjectRecord, id workspace.RepoID) (publicationCommitTarget, error) {
	if !slices.Contains(project.RepoIDs, id) {
		return publicationCommitTarget{}, publicationInvalidArguments(fmt.Sprintf("--commit repo %s is not registered in project %s", id, project.ID))
	}
	member, err := workspace.ShowProjectMember(d, project.ID, id)
	if err != nil {
		return publicationCommitTarget{}, err
	}
	if len(member.Repos) != 1 || member.Repos[0].Unavailable != "" {
		return publicationCommitTarget{}, publicationInvalidArguments(fmt.Sprintf("--commit repo %s is unavailable in project %s", id, project.ID))
	}
	repo := member.Repos[0]
	ref, tip, err := delivery.TargetHead(repo.Locator, repo.Remote)
	if err != nil {
		return publicationCommitTarget{}, fmt.Errorf("--commit repo %s: %w", id, err)
	}
	runner := process.System().Runner
	_, _, code, err := gitrepo.ReadLocal(ctx, runner, repo.Locator, "--no-replace-objects", "rev-parse", "--verify", "--quiet", tip+"^{commit}")
	if code == 1 {
		err = gitrepo.FetchCommit(ctx, runner, repo.Locator, repo.Remote, tip)
	}
	if err != nil {
		return publicationCommitTarget{}, fmt.Errorf("--commit repo %s: cannot read remote target branch %s at %s: %w", id, ref, tip, err)
	}
	return publicationCommitTarget{dir: repo.Locator, ref: ref, tip: tip}, nil
}

func (t publicationCommitTarget) commit(ctx context.Context, repo, oid string) (publication.Commit, error) {
	runner := process.System().Runner
	out, _, code, err := gitrepo.ReadLocal(ctx, runner, t.dir, "--no-replace-objects", "rev-parse", "--verify", "--quiet", "--end-of-options", oid+"^{commit}")
	full := strings.TrimSpace(string(out))
	if code == 1 || (err == nil && !strings.HasPrefix(full, oid)) {
		return publication.Commit{}, publicationInvalidArguments(fmt.Sprintf("--commit %s@%s does not exist as an unambiguous commit ID", repo, oid))
	}
	if err != nil {
		return publication.Commit{}, fmt.Errorf("--commit %s@%s: cannot resolve commit: %w", repo, oid, err)
	}
	_, _, code, err = gitrepo.ReadLocal(ctx, runner, t.dir, "--no-replace-objects", "merge-base", "--is-ancestor", full, t.tip)
	if code == 1 {
		return publication.Commit{}, publicationInvalidArguments(fmt.Sprintf("--commit %s@%s has not been pushed to the remote target branch %s", repo, full, t.ref))
	}
	if err != nil {
		return publication.Commit{}, fmt.Errorf("--commit %s@%s: cannot check reachability from %s: %w", repo, full, t.ref, err)
	}
	out, _, _, err = gitrepo.ReadLocal(ctx, runner, t.dir, "--no-replace-objects", "show", "--no-patch", "--format=%cI", full, "--")
	if err != nil {
		return publication.Commit{}, fmt.Errorf("--commit %s@%s: cannot read commit time: %w", repo, full, err)
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(out)))
	if err != nil {
		return publication.Commit{}, fmt.Errorf("--commit %s@%s: invalid commit time: %w", repo, full, err)
	}
	return publication.Commit{Repo: repo, OID: full, CommittedAt: at}, nil
}
