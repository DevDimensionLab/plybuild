package workspaceview

import (
	"cmp"
	"errors"
	"io/fs"
	"path/filepath"
	"slices"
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
	// RelationNodeMissing is the deviation of a Project with a relation that
	// starts or ends in a node that is no repository or registered part of it,
	// and RelationStrengthUnknown of one with a stored strength outside
	// workspacedef.Strengths.
	RelationNodeMissing     = "relation_node_missing"
	RelationStrengthUnknown = "relation_strength_unknown"
	// RelationExternalMissing is the deviation of a Project with a relation
	// that ends in an external it does not define.
	RelationExternalMissing = "relation_external_missing"
	// GroupMemberMissing is the deviation of a Project with a group member
	// that is no node of it, GroupMemberDuplicated of one with a node in more
	// than one group, and GroupAreaUnknown and GroupKindUnknown of one with a
	// group whose area or kind is outside workspacedef.GroupAreas or
	// workspacedef.GroupKinds.
	GroupMemberMissing    = "group_member_missing"
	GroupMemberDuplicated = "group_member_duplicated"
	GroupAreaUnknown      = "group_area_unknown"
	GroupKindUnknown      = "group_kind_unknown"
	// ProjectOwnerUnknown is the deviation of a Project whose owner names no
	// agent defined in it.
	ProjectOwnerUnknown = "project_owner_unknown"
)

// GroupDeviations are the deviations of a Project that concern its groups.
var GroupDeviations = []string{GroupMemberMissing, GroupMemberDuplicated, GroupAreaUnknown, GroupKindUnknown}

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
// list gives the Project RelationTypeUnknown; the relations and groups give it
// the other Relation and Group deviations, and an owner that names no agent
// defined in it ProjectOwnerUnknown. Fixes holds one command for each
// part, relation or group, joined by "; ". It changes nothing.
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
	var agents []string
	if defs != nil {
		for _, p := range defs.Projects {
			for _, a := range p.Agents {
				if p.ID == projectID {
					agents = append(agents, a.Name)
				}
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
	nodesByProject := registeredNodes(defs)
	nodes := nodesByProject[id]
	fixes := map[string][]string{}
	missingEnd := relationEndCheck(id, shown.Project, nodesByProject)
	for _, relation := range shown.Project.Relations {
		if !workspacedef.ValidRelationType(relation.Type) {
			fixes[RelationTypeUnknown] = append(fixes[RelationTypeUnknown], workspace.RemoveRelationFix(id, relation))
		}
		if deviation, fix := missingEnd(relation); deviation != "" {
			fixes[deviation] = append(fixes[deviation], fix)
		}
		if relation.Strength != "" && !workspacedef.ValidStrength(relation.Strength) {
			fixes[RelationStrengthUnknown] = append(fixes[RelationStrengthUnknown], workspace.SetRelationStrengthFix(id, relation))
		}
	}
	// Each group gets one command, without both its missing members and those
	// an earlier group has, so that the fixes do not refuse one another.
	grouped := map[workspace.ProjectNode]bool{}
	for _, group := range shown.Project.Groups {
		missing := slices.ContainsFunc(group.Members, func(n workspace.ProjectNode) bool { return !nodes[n] })
		duplicated := slices.ContainsFunc(group.Members, func(n workspace.ProjectNode) bool { return nodes[n] && grouped[n] })
		fix := workspace.SetGroupFix(id, without(group, func(n workspace.ProjectNode) bool { return !nodes[n] || grouped[n] }))
		for deviation, found := range map[string]bool{
			GroupMemberMissing:    missing,
			GroupMemberDuplicated: duplicated,
			GroupAreaUnknown:      !workspacedef.ValidGroupArea(group.Area),
			GroupKindUnknown:      group.Kind != "" && !workspacedef.ValidGroupKind(group.Kind),
		} {
			if found {
				fixes[deviation] = append(fixes[deviation], fix)
			}
		}
		for _, n := range group.Members {
			grouped[n] = true
		}
	}
	if owner := shown.Project.Owner; owner != "" && !slices.Contains(agents, owner) {
		fixes[ProjectOwnerUnknown] = []string{workspace.SetOwnerFix(id, agents)}
	}
	for _, deviation := range append(append([]string{RelationTypeUnknown, RelationNodeMissing, RelationExternalMissing, RelationStrengthUnknown}, GroupDeviations...), ProjectOwnerUnknown) {
		if len(fixes[deviation]) == 0 {
			continue
		}
		if out.Fixes == nil {
			out.Fixes = map[string]string{}
		}
		out.Status = RepoCheckFindings
		out.Deviations, out.Fixes[deviation] = append(out.Deviations, deviation), strings.Join(fixes[deviation], "; ")
	}
	return out, nil
}

// registeredNodes indexes repository and part registrations without opening their worktrees.
func registeredNodes(defs *workspacedef.Definitions) map[workspace.ProjectID]map[workspace.ProjectNode]bool {
	projects := map[workspace.ProjectID]map[workspace.ProjectNode]bool{}
	if defs == nil {
		return projects
	}
	for _, project := range defs.Projects {
		nodes := map[workspace.ProjectNode]bool{}
		for _, repo := range project.Repos {
			id := workspace.RepoID(repo.ID)
			nodes[workspace.ProjectNode{Repo: id}] = true
			for _, part := range repo.Parts {
				nodes[workspace.ProjectNode{Repo: id, Path: part.Path}] = true
			}
		}
		projects[workspace.ProjectID(project.ID)] = nodes
	}
	return projects
}

// relationEndCheck is the check of the ends of the relations of project, whose
// repositories and parts are nodes: a relation that starts in no node, or ends
// in no node and no external, gives RelationNodeMissing with the command that
// removes it; one that ends in an external project does not define gives
// RelationExternalMissing with the command that registers the external, once
// per external. A relation without such an end gives "".
func relationEndCheck(id workspace.ProjectID, project workspace.ProjectRecord, nodes map[workspace.ProjectID]map[workspace.ProjectNode]bool) func(workspace.ProjectRelation) (string, string) {
	externals, named := map[string]bool{}, map[string]bool{}
	for _, e := range project.Externals {
		externals[e.ID] = true
	}
	return func(relation workspace.ProjectRelation) (string, string) {
		target := relation.To
		targetProject := cmp.Or(target.Project, id)
		target.Project = "" // The outer map already identifies the Project.
		to := target.External
		switch {
		case !nodes[id][relation.From] || to == "" && !nodes[targetProject][target]:
			return RelationNodeMissing, workspace.RemoveRelationFix(id, relation)
		case to == "" || externals[to] || named[to]:
			return "", ""
		}
		named[to] = true
		return RelationExternalMissing, workspace.SetExternalFix(id, to)
	}
}

// without is group without the members drop picks.
func without(group workspace.ProjectGroup, drop func(workspace.ProjectNode) bool) workspace.ProjectGroup {
	group.Members = slices.DeleteFunc(slices.Clone(group.Members), drop)
	return group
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
