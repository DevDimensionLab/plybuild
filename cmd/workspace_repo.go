package cmd

import (
	"errors"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
	"github.com/spf13/cobra"
)

func newWorkspaceRepoCommand(d taskwork.Dependencies) *cobra.Command {
	parent := &cobra.Command{Use: "repo", Short: "Check the repositories of a Project"}
	check := &cobra.Command{Use: "check", Short: "Report repositories where Git does not ignore .build/", Long: "Check the work tree of every registered repository of the Project and of every planning companion that is no registered repository. A repository has status ok when git check-ignore ignores .build/ there (.gitignore files, info/exclude and core.excludesFile), build_not_ignored when it does not, missing when its directory does not exist, unreadable when it cannot be resolved, and git_failed when Git fails. A registered repository that an agent definition with role planner works in, and that is no planning companion, also has the deviation planning_companion_missing, and fixes holds the command that corrects it: ply workspace project companion add <project> --role planning --path <absolute path>. A registered repository without category has the deviation category_missing, unless it is a planning companion, and one with a category outside the fixed list has category_unknown; fixes holds ply workspace project repo-category set <project> --repo <repo-id> --category <category>. A repository with a part whose category is outside the list has part_category_unknown, with one ply workspace project part set command for each such part, and a relation with a type outside the fixed list gives the Project the deviation relation_type_unknown, in deviations and fixes beside repos, with one ply workspace project relation remove command for each such relation. The Project also has relation_node_missing when a relation references a missing repository or part in its starting or target Project, including a missing target Project (relation remove), relation_strength_unknown for a stored strength outside strong and loose (relation add with --strength), group_member_missing for a group member that is no node of it, group_member_duplicated for a node in more than one group (group set without it for each later group), and group_area_unknown or group_kind_unknown for a group with an area or kind outside its list (group set); a group that would be left without members gets group remove. A Project whose owner names no agent defined in it has project_owner_unknown, with ply workspace project owner set <project> --agent <name>. Several commands are joined by a semicolon. A finding does not stop the others, and nothing is changed. The command exits 1, with the full result on stdout, when the status is findings. Without --project the single Project whose wrapper contains the current directory is used.", Example: "  ply workspace repo check --project ply --format json", Args: viewNoArgs}
	check.RunE = func(c *cobra.Command, args []string) error {
		project := viewString(c, "project")
		if project == "" {
			resolved, err := workspace.ResolveDefinedProject(d.Dependencies, "")
			if err != nil {
				return err
			}
			project = string(resolved.ID)
		}
		r, err := workspaceview.CheckRepos(d, project)
		if err != nil {
			return err
		}
		if err := writeView(c, r, "Repositories in Project "+r.Project+", .build/ ignored by Git:", repoCheckRows(r)); err != nil {
			return err
		}
		if r.Failed() {
			return errors.New("repo check of Project " + r.Project + ": " + r.Status)
		}
		return nil
	}
	addViewFormat(check)
	check.Flags().String("project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	parent.AddCommand(check)
	return parent
}

func repoCheckRows(r workspaceview.RepoCheckResult) []string {
	rows := []string{}
	for _, repo := range r.Repos {
		name := repo.Locator
		if repo.Repo != nil {
			name = *repo.Repo
		}
		row := name + ": " + repo.Status
		for _, deviation := range repo.Deviations {
			row += "; " + deviation + ": " + repo.Fixes[deviation]
		}
		rows = append(rows, row)
	}
	for _, deviation := range r.Deviations {
		subject := "relations"
		switch {
		case slices.Contains(workspaceview.GroupDeviations, deviation):
			subject = "groups"
		case deviation == workspaceview.ProjectOwnerUnknown:
			subject = "owner"
		}
		rows = append(rows, subject+": "+deviation+": "+r.Fixes[deviation])
	}
	return rows
}
