package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newWorkspaceCommand(dependencies taskwork.Dependencies) *cobra.Command {
	workspaceCommand := &cobra.Command{
		Use:     "workspace",
		Short:   "Manage Ply workspaces",
		Long:    "Manage explicit local Ply workspaces.",
		Example: "  ply workspace init\n  ply workspace project list\n  ply workspace epic list\n  ply workspace task list",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			return nil
		},
	}
	var discover bool
	var project string
	initCommand := &cobra.Command{
		Use:     "init",
		Short:   "Initialize a Ply workspace in the current directory",
		Long:    "Initialize a Ply workspace in the current directory by creating .ply/workspace.yaml and, when missing, ply-workspace.json without Projects.\nThe current directory does not need to be a Git repository.\nWith --discover it also defines one Project in ply-workspace.json (wrapper .) whose repositories are the Git worktree roots in <name> or <name>/main, with the URL of origin as remote. The repositories get no category; the output holds the command that sets it for each repository without one.",
		Example: "  ply workspace init\n  ply workspace init --discover",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return workspace.InvalidArguments(fmt.Sprintf("expected no positional arguments, got %d", len(args)))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if project != "" && !discover {
				return workspace.InvalidArguments("--project requires --discover")
			}
			if discover {
				return runInitDiscover(cmd, dependencies, project)
			}
			result, err := workspace.Init(dependencies.Dependencies)
			if err != nil {
				return err
			}
			if result.Created {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Initialized Ply workspace at %s.\n", result.Root)
			} else {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Ply workspace already initialized at %s.\n", result.Root)
			}
			return err
		},
	}
	initCommand.Flags().BoolVar(&discover, "discover", false, "also define one Project in ply-workspace.json with the Git repositories in <name> or <name>/main")
	initCommand.Flags().StringVar(&project, "project", "", "Project ID for --discover (default the directory name)")
	initCommand.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return workspace.InvalidArguments(err.Error())
	})
	workspaceCommand.AddCommand(initCommand, newWorkspaceCommitCommand(dependencies.Dependencies), newWorkspaceGitCommand(dependencies.Dependencies), newWorkspaceProjectCommand(dependencies), newWorkspaceEpicCommand(dependencies), newWorkspaceTaskCommand(dependencies))
	workspaceCommand.AddCommand(newWorkspaceStatusCommand(dependencies), newWorkspaceAttentionCommand(dependencies), newWorkspaceActivityCommand(dependencies), newWorkspaceWorktreesCommand(dependencies), newWorkspaceModulesCommand(dependencies))
	workspaceCommand.AddCommand(newWorkspaceOverviewCommand(dependencies), newWorkspaceDefinitionCommand(dependencies.Dependencies), newWorkspaceGoCommand(dependencies), newWorkspaceRepoCommand(dependencies))
	workspaceCommand.AddCommand(newWorkspaceCleanCommand(dependencies, systemWorkspaceCleanEnv()))
	return workspaceCommand
}

func newWorkspaceCommitCommand(d workspace.Dependencies) *cobra.Command {
	var push bool
	c := &cobra.Command{
		Use: "commit", Short: "Commit changes to ply-workspace.json and agent-data in the workspace repository",
		Args: viewNoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cwd, err := workspace.ProjectPhysicalWorkingDirectory(d.Files)
			if err != nil {
				return err
			}
			root, err := d.LocateContainingWorkspace(cwd)
			if err != nil {
				return err
			}
			result, err := gitrepo.CommitWorkspace(c.Context(), process.SystemRunner().Runner, root, push)
			var writeErr error
			if viewFormat(c) == "json" {
				writeErr = json.NewEncoder(c.OutOrStdout()).Encode(result)
			} else {
				sha := "null"
				if result.Commit != nil {
					sha = *result.Commit
				}
				_, writeErr = fmt.Fprintf(c.OutOrStdout(), "branch %s, commit %s, pushed %t\n", result.Branch, sha, result.Pushed)
			}
			if err != nil || writeErr != nil {
				return errors.Join(err, writeErr)
			}
			return writeLoopReceipt(loop.Count{Label: "Filer sjekket inn", Value: result.Files, Effect: loop.Created})
		},
	}
	addViewFormat(c)
	c.Flags().BoolVar(&push, "push", false, "push the current branch to origin after a commit or when ahead")
	return c
}

// workspaceGitOutput is the JSON of ply workspace git.
type workspaceGitOutput struct {
	Kind          string  `json:"kind"`
	SchemaVersion int     `json:"schema_version"`
	Root          string  `json:"root"`
	Name          string  `json:"name"`
	OriginURL     *string `json:"origin_url"`
	Branch        *string `json:"branch"`
	Changes       int     `json:"changes"`
	Ahead         *int    `json:"ahead"`
	Behind        *int    `json:"behind"`
	LastCommitAt  *string `json:"last_commit_at"`
	ReadAt        string  `json:"read_at"`
}

func newWorkspaceGitCommand(d workspace.Dependencies) *cobra.Command {
	c := &cobra.Command{
		Use: "git", Short: "Show the Git state of the workspace repository",
		Long: "Show the Git state of the workspace repository, the repository ply-workspace.json is in, which ply workspace commit commits to.\n" +
			"The command only reads: it fetches nothing, uses no network and takes no optional Git locks, so Git's index is not refreshed. In a partial clone that lacks objects git status needs, it fails instead of fetching them.\n" +
			"JSON (kind PlyWorkspaceGit@1, schema_version 1): root, name (the repository name of origin, otherwise the directory name), origin_url (null without origin), branch (null on a detached HEAD), " +
			"changes (the changed, new and deleted files Git tracks or does not ignore, one line each of git status --porcelain --untracked-files=all, so each file in a new directory counts), ahead and behind (commits against the upstream as the last fetch knows it, null without an upstream), " +
			"last_commit_at (committer time of HEAD in RFC 3339, null without a commit) and read_at (RFC 3339).\n" +
			"Text: one line, <name> <branch>: <changes> changes, <ahead> ahead, <behind> behind, last commit <time>.",
		Args: viewNoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cwd, err := workspace.ProjectPhysicalWorkingDirectory(d.Files)
			if err != nil {
				return err
			}
			root, err := d.FindContainingWorkspace(cwd)
			if err != nil {
				return err
			}
			state, err := gitrepo.ReadWorkspace(c.Context(), process.SystemRunner().Runner, root)
			if err != nil {
				return err
			}
			out := workspaceGitOutput{Kind: "PlyWorkspaceGit@1", SchemaVersion: 1, Root: root, Name: state.Name, OriginURL: state.OriginURL,
				Branch: state.Branch, Changes: state.Changes, Ahead: state.Ahead, Behind: state.Behind, ReadAt: time.Now().UTC().Format(time.RFC3339)}
			if state.LastCommitAt != nil {
				at := state.LastCommitAt.Format(time.RFC3339)
				out.LastCommitAt = &at
			}
			if viewFormat(c) == "json" {
				return json.NewEncoder(c.OutOrStdout()).Encode(out)
			}
			branch, upstream, last := "detached", "no upstream", "none"
			if out.Branch != nil {
				branch = *out.Branch
			}
			if out.Ahead != nil {
				upstream = fmt.Sprintf("%d ahead, %d behind", *out.Ahead, *out.Behind)
			}
			if out.LastCommitAt != nil {
				last = *out.LastCommitAt
			}
			_, err = fmt.Fprintf(c.OutOrStdout(), "%s %s: %d changes, %s, last commit %s\n", out.Name, branch, out.Changes, upstream, last)
			return err
		},
	}
	addViewFormat(c)
	return c
}

func runInitDiscover(cmd *cobra.Command, dependencies taskwork.Dependencies, project string) error {
	result, err := workspace.InitDiscover(dependencies.Dependencies, project)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	state := "already defined"
	if result.Changed {
		state = "defined"
	}
	fmt.Fprintf(out, "Ply workspace %s: Project %s %s in ply-workspace.json with %d repositories.\n", result.Root, result.ProjectID, state, len(result.Repos))
	for _, repo := range result.Repos {
		remote := repo.Remote
		if remote == "" {
			remote = "no origin"
		}
		fmt.Fprintf(out, "  %s  %s  %s\n", repo.ID, repo.Path, remote)
	}
	for _, omission := range result.Omissions {
		fmt.Fprintf(out, "  left out %s: %s\n", omission.Path, omission.Reason)
	}
	for _, repo := range result.Uncategorized {
		fmt.Fprintf(out, "  no category: %s\n", workspace.SetRepoCategoryFix(result.ProjectID, repo))
	}
	return nil
}

func init() {
	dependencies := taskwork.SystemDependencies()
	RootCmd.AddCommand(newWorkspaceCommand(dependencies))
}
