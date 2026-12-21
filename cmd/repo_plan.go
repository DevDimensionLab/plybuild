package cmd

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/repoestablish"
	"github.com/devdimensionlab/plybuild/internal/repoestablish/system"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/devdimensionlab/plybuild/internal/wrapperplan"
	"github.com/spf13/cobra"
)

func newRepoPlanCommand(runner process.Runner, deps workspace.Dependencies, homeDir func() (string, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "plan",
		Short: "Create the planning repository of the repository whose wrapper is the current directory",
		Long: "Create the local planning repository <repo-id>-plan in the current directory, as the plan step of ply repo create\n" +
			"does, without the GitHub repository, remote and workspace definition that ply repo create gives it.\n" +
			"The current directory must be the wrapper of exactly one repository in ply-workspace.json, not counting its\n" +
			"planning repository; its ID names the planning repository.\n" +
			"The planning repository is made from the template ~/.agents/ply/templates/plan-repo ({{repo}},\n" +
			"{{project}} and {{date}} filled in, {{project}} with the ID of the repository's Project), committed once on main\n" +
			"and has no remote. An existing planning repository is left unchanged; a conflict is never overwritten.",
		Example: "  cd ply_projects/ply_structurizr && ply repo plan",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return fmt.Errorf("%w: JSON output is not supported", repoestablish.ErrInvalid)
			}
			observed, err := workspace.ObserveContaining(deps)
			if err != nil {
				return err
			}
			cwd, err := deps.Files.Getwd()
			if err == nil {
				cwd, err = filepath.EvalSymlinks(cwd)
			}
			if err != nil {
				return fmt.Errorf("%w: working directory: %v", repoestablish.ErrInvalid, err)
			}
			repo, project, err := repoAtWrapper(observed.Root, cwd)
			if err != nil {
				return err
			}
			home, err := homeDir()
			if err != nil {
				return fmt.Errorf("%w: home directory for the planning template: %v", repoestablish.ErrInvalid, err)
			}
			changed, err := system.EnsurePlan(cmd.Context(), runner, filepath.Join(home, system.PlanTemplate), cwd, repo, project)
			if err != nil {
				return err
			}
			outcome := "unchanged"
			if changed {
				outcome = "created"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Planning repository %s: %s\n", wrapperplan.Dir(cwd, repo), outcome)
			return err
		},
	}
}

// repoAtWrapper returns the ID of the one defined repository whose wrapper is
// the physical directory cwd, and the ID of its Project.
func repoAtWrapper(root, cwd string) (string, string, error) {
	defs, _, err := workspacedef.Read(root)
	if err != nil {
		return "", "", err
	}
	if defs == nil {
		return "", "", fmt.Errorf("%w: %s is missing in %s", repoestablish.ErrInvalid, workspacedef.File, root)
	}
	// ply repo create registers the planning repository <id>-plan in the
	// wrapper of repository <id>; it is not a second repository of the wrapper.
	projects := map[string]string{}
	for _, p := range defs.Projects {
		for _, r := range p.Repos {
			if r.Wrapper != "" && workspace.ResolveDefinitionPath(root, r.Wrapper) == cwd {
				projects[r.ID] = p.ID
			}
		}
	}
	var ids []string
	for id := range projects {
		planOfOther := false
		for other := range projects {
			planOfOther = planOfOther || filepath.Base(wrapperplan.Dir(cwd, other)) == id
		}
		if !planOfOther {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) != 1 {
		return "", "", fmt.Errorf("%w: %d repositories (%s) have wrapper %s; run from the wrapper of exactly one repository",
			repoestablish.ErrInvalid, len(ids), strings.Join(ids, ", "), cwd)
	}
	return ids[0], projects[ids[0]], nil
}
