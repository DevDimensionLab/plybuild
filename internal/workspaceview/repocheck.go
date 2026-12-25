package workspaceview

import (
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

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

	// Deviations of a registered repository: it has no category, or one
	// outside workspacedef.Categories.
	RepoCategoryMissing = "category_missing"
	RepoCategoryUnknown = "category_unknown"
	// RepoPartCategoryUnknown is the deviation of a registered repository
	// with a part whose category is outside workspacedef.Categories.
	RepoPartCategoryUnknown = "part_category_unknown"
	// RelationTypeUnknown is the deviation of a Project with a relation whose
	// type is outside workspacedef.RelationTypes.
	RelationTypeUnknown = "relation_type_unknown"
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

// RepoCheckResult is the check of one Project. Deviations are the findings
// of the Project itself, beside those of its repositories, and Fixes holds
// what corrects one, by deviation.
type RepoCheckResult struct {
	Kind          string            `json:"kind"`
	SchemaVersion int               `json:"schema_version"`
	Project       string            `json:"project"`
	Status        string            `json:"status"`
	Repos         []RepoCheckRepo   `json:"repos"`
	Deviations    []string          `json:"deviations,omitempty"`
	Fixes         map[string]string `json:"fixes,omitempty"`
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
// workspace.PlanningCompanionMissing. A registered repository without category
// has RepoCategoryMissing, unless it is a planning companion, one with a
// category outside the fixed list has RepoCategoryUnknown, and one with such a
// part has RepoPartCategoryUnknown. A relation with a type outside the fixed
// list gives the Project RelationTypeUnknown. Fixes holds one command for each
// part or relation, joined by "; ". It changes nothing.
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
		planning := shown.Project.HasPlanningCompanion(d.Files, repo.Locator)
		deviate := func(deviation, fix string) {
			if row.Fixes == nil {
				row.Fixes = map[string]string{}
			}
			row.Deviations, row.Fixes[deviation] = append(row.Deviations, deviation), fix
		}
		if planners[repoID] && !planning {
			deviate(workspace.PlanningCompanionMissing, workspace.PlanningCompanionFix(id, repo.Locator))
		}
		switch {
		case repo.Category == "" && !planning:
			deviate(RepoCategoryMissing, workspace.SetRepoCategoryFix(id, repo.ID))
		case repo.Category != "" && !workspacedef.ValidCategory(repo.Category):
			deviate(RepoCategoryUnknown, workspace.SetRepoCategoryFix(id, repo.ID))
		}
		var parts []string
		for _, part := range repo.Parts {
			if !workspacedef.ValidCategory(part.Category) {
				parts = append(parts, workspace.SetPartCategoryFix(id, repo.ID, part.Path))
			}
		}
		if len(parts) > 0 {
			deviate(RepoPartCategoryUnknown, strings.Join(parts, "; "))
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
	var relations []string
	for _, relation := range shown.Project.Relations {
		if !workspacedef.ValidRelationType(relation.Type) {
			relations = append(relations, workspace.RemoveRelationFix(id, relation))
		}
	}
	if len(relations) > 0 {
		out.Status = RepoCheckFindings
		out.Deviations, out.Fixes = []string{RelationTypeUnknown}, map[string]string{RelationTypeUnknown: strings.Join(relations, "; ")}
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
