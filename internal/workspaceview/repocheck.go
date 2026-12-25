package workspaceview

import (
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

const RepoCheckKind = "PlyRepoCheck@1"

// Statuses of a repo check and of one repository in it.
const (
	RepoCheckOK       = "ok"
	RepoCheckFindings = "findings"

	RepoBuildIgnored    = "ok"
	RepoBuildNotIgnored = "build_not_ignored"
	RepoMissing         = "missing"
	RepoUnreadable      = "unreadable"
	RepoGitFailed       = "git_failed"
)

// RepoCheckRepo is one checked work tree. Repo is nil for a planning
// companion that is no registered repository. Deviations are findings
// besides Status, and Fixes holds the command that corrects one, by
// deviation.
type RepoCheckRepo struct {
	Repo       *string           `json:"repo"`
	Locator    string            `json:"locator"`
	Status     string            `json:"status"`
	Deviations []string          `json:"deviations,omitempty"`
	Fixes      map[string]string `json:"fixes,omitempty"`
}

type RepoCheckResult struct {
	Kind          string          `json:"kind"`
	SchemaVersion int             `json:"schema_version"`
	Project       string          `json:"project"`
	Status        string          `json:"status"`
	Repos         []RepoCheckRepo `json:"repos"`
}

// Failed reports whether the check found anything to act on.
func (r RepoCheckResult) Failed() bool {
	return r.Status != RepoCheckOK
}

// CheckRepos checks that Git ignores .build/ in the work tree of each
// registered repository of the Project and each planning companion that is
// no registered repository, in that order. A work tree that is missing,
// cannot be read or where Git fails, is a finding of its own and does not
// stop the others. A registered repository that an agent definition with role
// planner works in, and that is no planning companion, has the deviation
// workspace.PlanningCompanionMissing. It changes nothing.
func CheckRepos(d taskwork.Dependencies, projectID string) (RepoCheckResult, error) {
	out := RepoCheckResult{Kind: RepoCheckKind, SchemaVersion: 1, Project: projectID, Status: RepoCheckOK, Repos: []RepoCheckRepo{}}
	id, err := moduleProject(d, ModuleOptions{ProjectID: projectID})
	if err != nil {
		return out, err
	}
	shown, err := workspace.ShowProjectMember(d.Dependencies, id, "")
	if err != nil {
		return out, err
	}
	defs, _, err := workspacedef.Read(shown.Workspace)
	if err != nil {
		return out, err
	}
	planners := map[string]bool{}
	if defs != nil {
		for _, p := range defs.Projects {
			for _, a := range p.Agents {
				if p.ID == projectID && a.Role == agentregister.RolePlanner {
					planners[a.Repo] = true
				}
			}
		}
	}
	add := func(row RepoCheckRepo) {
		if row.Status != RepoBuildIgnored || len(row.Deviations) > 0 {
			out.Status = RepoCheckFindings
		}
		out.Repos = append(out.Repos, row)
	}
	seen := map[string]bool{}
	for _, repo := range shown.Repos {
		repoID := string(repo.ID)
		seen[filepath.Clean(repo.Locator)] = true
		row := RepoCheckRepo{Repo: &repoID, Locator: repo.Locator}
		switch repo.Unavailable {
		case workspace.RepoMissing:
			row.Status = RepoMissing
		case "":
			row.Status = buildIgnoreStatus(d, repo.Locator)
		default:
			row.Status = RepoUnreadable
		}
		if planners[repoID] && !shown.Project.HasPlanningCompanion(d.Files, repo.Locator) {
			row.Deviations = []string{workspace.PlanningCompanionMissing}
			row.Fixes = map[string]string{workspace.PlanningCompanionMissing: workspace.PlanningCompanionFix(id, repo.Locator)}
		}
		add(row)
	}
	for _, c := range shown.Project.Companions {
		if c.Role != workspace.CompanionPlanning || seen[filepath.Clean(c.Locator)] {
			continue
		}
		seen[filepath.Clean(c.Locator)] = true
		row := RepoCheckRepo{Locator: c.Locator}
		if _, err := d.Files.Stat(c.Locator); errors.Is(err, fs.ErrNotExist) {
			row.Status = RepoMissing
		} else if err != nil {
			row.Status = RepoUnreadable
		} else {
			row.Status = buildIgnoreStatus(d, c.Locator)
		}
		add(row)
	}
	return out, nil
}

func buildIgnoreStatus(d taskwork.Dependencies, locator string) string {
	ignored, err := taskwork.ReadIgnored(d, locator, ".build/")
	switch {
	case err != nil:
		return RepoGitFailed
	case ignored:
		return RepoBuildIgnored
	default:
		return RepoBuildNotIgnored
	}
}
