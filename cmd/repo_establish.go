package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/repoestablish"
	"github.com/devdimensionlab/plybuild/internal/repoestablish/system"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// repoCreateEnv is the caller context of ply repo create: working directory
// and the operation.
type repoCreateEnv struct {
	workspace workspace.Dependencies
	run       func(context.Context, repoestablish.Request) (repoestablish.Result, error)
}

func systemRepoCreateEnv(runner process.Runner, deps workspace.Dependencies, homeDir func() (string, error)) repoCreateEnv {
	return repoCreateEnv{workspace: deps,
		run: func(ctx context.Context, req repoestablish.Request) (repoestablish.Result, error) {
			home, err := homeDir()
			if err != nil {
				return repoestablish.Result{}, fmt.Errorf("%w: home directory for the planning template: %v", repoestablish.ErrInvalid, err)
			}
			return repoestablish.Run(ctx, req, system.New(runner, filepath.Join(home, system.PlanTemplate)))
		}}
}

func newRepoCreateCommand(env repoCreateEnv) *cobra.Command {
	var req repoestablish.Request
	command := &cobra.Command{
		Use:   "create <repo-name>",
		Short: "Create a Project repository with its wrapper, Git, GitHub, definition, metadata and planning repository",
		Long: "Establish the repository <repo-name> of a Project in fixed order: wrapper directory <Project root>/<repo-name>,\n" +
			"local Git repository, a first commit with README.md and .gitignore when the branch has none, private GitHub repository, remote,\n" +
			"workspace definition, wrapper metadata and the planning repository <repo-name>-plan in the wrapper, which gets\n" +
			"its own private GitHub repository, remote, workspace definition and wrapper metadata, and is registered as\n" +
			"planning companion of the Project for the repository. The new .gitignore contains .build/. An existing\n" +
			".gitignore is preserved.\n" +
			"A repository that a planning companion of the Project already plans for, by naming it or by planning for the\n" +
			"whole Project, gets no planning repository: the planning steps are left out and the output names the companion.\n" +
			"--planned-by <repo-id> assigns the repository to an existing planning companion registered as a member of\n" +
			"the Project and skips the planning repository steps.\n" +
			"--category says what the repository is (" + workspace.CategoryList() + ") and is stored in the workspace\n" +
			"definition; the planning repository gets none.\n" +
			"The planning repository is made from the template ~/.agents/ply/templates/plan-repo ({{repo}}, {{project}} and\n" +
			"{{date}} filled in, {{project}} with the Project ID, gitignore named .gitignore, the template's README.md\n" +
			"left out) and committed once on main.\n" +
			"The command creates the private GitHub repository through gh when it is not visible, and does the same\n" +
			"for the planning repository when the planning steps run.\n" +
			"The repository name is the repository ID, the wrapper name and the GitHub name. The Project is the one whose\n" +
			"root is the current directory unless --project is given; github_owner, leaf, branch and remote come from\n" +
			"ply-repo-defaults.json in the Project root unless overridden, else main, main and origin.\n" +
			"Completed steps are left unchanged on a rerun; a conflict is never overwritten.",
		Example: "  ply repo create ply-code-map --category cli",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return fmt.Errorf("%w: JSON output is not supported", repoestablish.ErrInvalid)
			}
			if cmd.Flags().Changed("planned-by") && req.PlannedByRepo == "" {
				return fmt.Errorf("%w: --planned-by requires a planning companion repository ID", repoestablish.ErrInvalid)
			}
			if req.Workspace == "" {
				observed, err := workspace.ObserveContaining(env.workspace)
				if err != nil {
					return err
				}
				req.Workspace = observed.Root
			} else if !filepath.IsAbs(req.Workspace) {
				return fmt.Errorf("%w: --workspace must be an absolute path", repoestablish.ErrInvalid)
			}
			if req.Project == "" {
				cwd, err := env.workspace.Files.Getwd()
				if err == nil {
					cwd, err = env.workspace.Files.EvalSymlinks(cwd)
				}
				if err != nil {
					return fmt.Errorf("%w: working directory: %v", repoestablish.ErrInvalid, err)
				}
				if req.Project, err = system.ProjectAtRoot(req.Workspace, cwd); err != nil {
					return err
				}
			}
			req.RepoName = args[0]
			result, err := env.run(cmd.Context(), req)
			var writeErr error
			report := func(format string, args ...interface{}) {
				if writeErr == nil {
					_, writeErr = fmt.Fprintf(cmd.OutOrStdout(), format, args...)
				}
			}
			if r := result.Resolved; r.Wrapper != "" {
				report("Resolved Project %s: root %s, wrapper %s, repository %s, owner %s, branch %s, remote %s\n",
					r.Project, r.ProjectRoot, r.Wrapper, r.RepoDir, r.GitHubOwner, r.Branch, r.Remote)
			}
			for _, step := range result.Steps {
				outcome := "unchanged"
				if step.Changed {
					outcome = "created"
				}
				report("%s: %s\n", step.Step, outcome)
			}
			if r := result.Resolved; err == nil && r.PlannedBy != "" {
				report("Planning repository %s already plans for %s; none is created\n", r.PlannedBy, r.RepoName)
			}
			if writeErr != nil {
				return errors.Join(err, writeErr)
			}
			return err
		},
	}
	command.Flags().StringVar(&req.Project, "project", "", "Project ID (default: the Project whose root is the current directory)")
	command.Flags().StringVar(&req.Workspace, "workspace", "", "absolute workspace root (default: the workspace containing the current directory)")
	command.Flags().StringVar(&req.Category, "category", "", "what the repository is (required): "+workspace.CategoryList())
	command.Flags().StringVar(&req.PlannedByRepo, "planned-by", "", "repository ID of an existing planning companion of the Project")
	command.Flags().StringVar(&req.Overrides.GitHubOwner, "github-owner", "", "GitHub owner (default: github_owner in the Project defaults)")
	command.Flags().StringVar(&req.Overrides.Leaf, "leaf", "", "repository directory inside the wrapper (default: Project defaults, else main)")
	command.Flags().StringVar(&req.Overrides.Branch, "branch", "", "initial branch (default: Project defaults, else main)")
	command.Flags().StringVar(&req.Overrides.Remote, "remote", "", "remote name (default: Project defaults, else origin)")
	return command
}
