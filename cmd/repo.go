package cmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const repoInitTimeout = 30 * time.Second

func newRepoCommand(runner process.Runner, deps workspace.Dependencies, homeDir func() (string, error)) *cobra.Command {
	repoCommand := &cobra.Command{
		Use:   "repo",
		Short: "Manage local Git repositories",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			return nil
		},
	}
	var branch string
	initCommand := &cobra.Command{
		Use:     "init <dir> --branch <name>",
		Short:   "Initialize an empty or missing directory as a Git repository",
		Long:    "Initialize an empty or missing directory as a Git repository on the given branch.\nAn existing repository on the same branch is left unchanged; anything else is a conflict.",
		Example: "  ply repo init ./service --branch main",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return fmt.Errorf("%w: JSON output is not supported", gitrepo.ErrInvalid)
			}
			dir, err := filesystem.Abs(deps.Files.Getwd, args[0])
			if err != nil {
				return fmt.Errorf("%w: %v", gitrepo.ErrInvalid, err)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), repoInitTimeout)
			defer cancel()
			repo, changed, err := gitrepo.EnsureInit(ctx, runner, dir, branch)
			if err != nil {
				return err
			}
			format := "Git repository already initialized at %s on branch %s.\n"
			if changed {
				format = "Initialized Git repository at %s on branch %s.\n"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), format, repo.Toplevel, repo.Branch)
			return err
		},
	}
	initCommand.Flags().StringVar(&branch, "branch", "", "branch name for the repository (required)")
	_ = initCommand.MarkFlagRequired("branch")
	repoCommand.AddCommand(initCommand)
	remoteCommand := &cobra.Command{Use: "remote", Short: "Manage local Git remotes"}
	remoteCommand.AddCommand(&cobra.Command{
		Use:     "set <dir> <name> <url>",
		Short:   "Add a local Git remote, or verify that it is already set",
		Long:    "Add the named remote with the URL to the Git repository rooted at dir.\nA remote with exactly that local URL is left unchanged; anything else is a conflict and is never overwritten.",
		Example: "  ply repo remote set ./service origin git@github.com:org/service.git",
		Args:    cobra.ExactArgs(3),
		RunE: func(cmd *cobra.Command, args []string) error {
			if jsonOutput, _ := cmd.Flags().GetBool("json"); jsonOutput {
				return fmt.Errorf("%w: JSON output is not supported", gitrepo.ErrInvalid)
			}
			dir, err := filesystem.Abs(deps.Files.Getwd, args[0])
			if err != nil {
				return fmt.Errorf("%w: %v", gitrepo.ErrInvalid, err)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), repoInitTimeout)
			defer cancel()
			changed, err := gitrepo.EnsureRemote(ctx, runner, dir, args[1], args[2])
			if err != nil {
				return err
			}
			format := "Git remote %s already set in %s.\n"
			if changed {
				format = "Added Git remote %s to %s.\n"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), format, args[1], dir)
			return err
		},
	})
	repoCommand.AddCommand(remoteCommand)
	repoCommand.AddCommand(newRepoCreateCommand(systemRepoCreateEnv(runner, deps, homeDir)))
	repoCommand.AddCommand(newRepoRemoveCommand(systemRepoRemoveEnv(runner, deps)))
	repoCommand.AddCommand(newRepoCloneCommand(runner, deps))
	repoCommand.AddCommand(newRepoPlanCommand(runner, deps, homeDir))
	return repoCommand
}

func init() {
	RootCmd.AddCommand(newRepoCommand(process.SystemRunner().Runner, workspace.SystemDependencies(), os.UserHomeDir))
}
