package cmd

import (
	"errors"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
	"github.com/spf13/cobra"
)

func newWorkspaceRepoCommand(d taskwork.Dependencies) *cobra.Command {
	parent := &cobra.Command{Use: "repo", Short: "Check the repositories of a Project"}
	check := &cobra.Command{Use: "check", Short: "Report repositories where Git does not ignore .build/", Long: "Check the work tree of every registered repository of the Project and of every planning companion that is no registered repository. A repository has status ok when git check-ignore ignores .build/ there (.gitignore files, info/exclude and core.excludesFile), build_not_ignored when it does not, missing when its directory does not exist, unreadable when it cannot be resolved, and git_failed when Git fails. A registered repository that an agent definition with role planner works in, and that is no planning companion, also has the deviation planning_companion_missing, and fixes holds the command that corrects it: ply workspace project companion add <project> --role planning --path <absolute path>. A finding does not stop the others, and nothing is changed. The command exits 1, with the full result on stdout, when the status is findings. Without --project the single Project whose wrapper contains the current directory is used.", Example: "  ply workspace repo check --project ply --format json", Args: viewNoArgs}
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
	return rows
}
