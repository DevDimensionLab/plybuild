package cmd

import (
	"fmt"
	"path/filepath"
	"slices"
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
			"The current directory must be the wrapper of exactly one repository in ply-workspace.json, not counting a\n" +
			"repository registered as planning companion of its Project; its ID names the planning repository.\n" +
			"The planning repository is made from the template ~/.agents/ply/templates/plan-repo ({{repo}},\n" +
			"{{project}} and {{date}} filled in, {{project}} with the ID of the repository's Project), committed once on main\n" +
			"and has no remote. An existing planning repository is left unchanged; a conflict is never overwritten.\n" +
			"The planning repository is registered as planning companion of the Project for the repository (ply workspace\n" +
			"project companion add <project> --role planning --path <dir> --repo <repo-id>). A planning companion of the\n" +
			"Project already registered for the repository, or for the whole Project, is the planning repository, whatever\n" +
			"its name and wherever it lies, and is left unchanged when it is the root of a Git work tree; otherwise the\n" +
			"command fails without a change. Several of them is an error. <repo-id>-plan in the current directory is only\n" +
			"the name and place of a new one. If that directory is registered for parts of this repository, the command\n" +
			"reports those targets. If it is registered only for other repositories, the command fails and names the\n" +
			"command that makes it plan for this repository too.",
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
			repo, project, registered, planning, err := repoAtWrapper(observed.Root, cwd)
			if err != nil {
				return err
			}
			switch len(registered) {
			case 0:
				// A companion registered for other repositories is not this
				// repository's planning repository because of where it lies.
				target := wrapperplan.Dir(cwd, repo)
				if existing, found := planning[target]; found {
					if parts := existing.PartTargets(repo); len(parts) > 0 {
						return fmt.Errorf("%w: %s is registered as planning companion of Project %s for %s", repoestablish.ErrInvalid, target, project, strings.Join(parts, ", "))
					}
					return fmt.Errorf("%w: %s is registered as planning companion of Project %s for other repositories, not for %s; to make it plan for %s too, run: %s --repo %s",
						repoestablish.ErrInvalid, target, project, repo, repo, workspace.PlanningCompanionFix(workspace.ProjectID(project), target), repo)
				}
			case 1:
				if err := system.VerifyPlanRoot(cmd.Context(), runner, registered[0]); err != nil {
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Planning repository %s: unchanged\n", registered[0])
				return err
			default:
				return fmt.Errorf("%w: %d planning repositories (%s) are registered for repository %s", repoestablish.ErrInvalid, len(registered), strings.Join(registered, ", "), repo)
			}
			home, err := homeDir()
			if err != nil {
				return fmt.Errorf("%w: home directory for the planning template: %v", repoestablish.ErrInvalid, err)
			}
			changed, err := system.EnsurePlan(cmd.Context(), runner, filepath.Join(home, system.PlanTemplate), cwd, repo, project)
			if err != nil {
				return err
			}
			if _, err := workspace.AddPlanningCompanionAt(deps, observed.Root, project, wrapperplan.Dir(cwd, repo), repo); err != nil {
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
// the physical directory cwd, the ID of its Project, the sorted planning
// companions of that Project that plan for the repository, wherever they lie,
// and every planning companion of the Project.
func repoAtWrapper(root, cwd string) (string, string, []string, map[string]workspacedef.Companion, error) {
	defs, _, err := workspacedef.Read(root)
	if err != nil {
		return "", "", nil, nil, err
	}
	if defs == nil {
		return "", "", nil, nil, fmt.Errorf("%w: %s is missing in %s", repoestablish.ErrInvalid, workspacedef.File, root)
	}
	// A repository registered as planning companion of its Project, as ply
	// repo create registers the planning repository in the repository's
	// wrapper, is not a second repository of the wrapper.
	projects := map[string]string{}
	for _, p := range defs.Projects {
		planning := map[string]bool{}
		for _, c := range p.Companions {
			if c.Role == string(workspace.CompanionPlanning) {
				planning[workspace.ResolveDefinitionPath(root, c.Path)] = true
			}
		}
		for _, r := range p.Repos {
			if r.Wrapper != "" && workspace.ResolveDefinitionPath(root, r.Wrapper) == cwd && !planning[workspace.ResolveDefinitionPath(root, r.Path)] {
				projects[r.ID] = p.ID
			}
		}
	}
	var ids []string
	for id := range projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(ids) != 1 {
		return "", "", nil, nil, fmt.Errorf("%w: %d repositories (%s) have wrapper %s; run from the wrapper of exactly one repository",
			repoestablish.ErrInvalid, len(ids), strings.Join(ids, ", "), cwd)
	}
	// The planning repository is known from the repositories it is registered
	// to plan for, never from where it lies.
	var registered []string
	planning := make(map[string]workspacedef.Companion)
	for _, p := range defs.Projects {
		for _, c := range p.Companions {
			if p.ID != projects[ids[0]] || c.Role != string(workspace.CompanionPlanning) {
				continue
			}
			path := workspace.ResolveDefinitionPath(root, c.Path)
			planning[path] = c
			if c.Covers(ids[0]) {
				registered = append(registered, path)
			}
		}
	}
	sort.Strings(registered)
	return ids[0], projects[ids[0]], slices.Compact(registered), planning, nil
}
