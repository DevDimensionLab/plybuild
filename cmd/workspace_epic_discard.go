package cmd

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newWorkspaceEpicDiscardCommand(d taskwork.Dependencies) *cobra.Command {
	var repo, expectedOID, actor, format string
	var apply bool
	c := &cobra.Command{
		Use:   "discard <epic-id> --repo <repo-id> --expected-oid <head>",
		Short: "Remove an Epic worktree and branch without integrating it and archive the Epic",
		Long: "Check, or with --apply perform, the discard of one Epic repository binding: remove its clean worktree without force, delete its branch while it points at --expected-oid, and archive the Epic lifecycle.\n" +
			"Commits on the branch are lost: the branch need not be integrated, unlike retire. Uncommitted or untracked files, a worktree Git has locked, a Task of the Epic that still has a worktree, or a branch at another commit stop the discard before anything changes. Git removes the files inside the worktree with it, ignored ones too; Ply first gives read-only directories in its .build/ the owner's write permission and deletes nothing itself. The repository's main worktree is never removed. The registry keeps the binding as history. A rerun finishes what an interrupted run left.",
		Example: "  ply workspace epic discard curate-20261207 --repo ply-intelligence-plane --expected-oid <head>\n  ply workspace epic discard curate-20261207 --repo ply-intelligence-plane --expected-oid <head> --apply",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateWorkFormat(format); err != nil {
				return err
			}
			result, err := taskwork.DiscardEpic(d, taskwork.EpicDiscardInput{EpicID: taskwork.EpicID(args[0]), RepoID: workspace.RepoID(repo), ExpectedOID: expectedOID, Actor: plyActor(actor), Apply: apply})
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string `json:"kind"`
					SchemaVersion int    `json:"schema_version"`
					taskwork.EpicDiscardResult
				}{"WorkspaceEpicDiscard@1", 1, result})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Epic %s worktree %s at %s, branch %s %s\nLifecycle: %s\n", result.EpicID, result.Worktree, result.Locator, result.Ref, result.Branch, result.Lifecycle)
			return err
		},
	}
	c.Flags().StringVar(&repo, "repo", "", "registered repository ID of the Epic binding (required)")
	c.Flags().StringVar(&expectedOID, "expected-oid", "", "commit the Epic branch must point at (required)")
	c.Flags().StringVar(&actor, "actor", "", "who discards, recorded in the Epic lifecycle (default: PLY_ACTOR)")
	c.Flags().BoolVar(&apply, "apply", false, "perform the discard (default: check only)")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	for _, name := range []string{"repo", "expected-oid"} {
		_ = c.MarkFlagRequired(name)
	}
	setWorkFlagErrors(c)
	return c
}
