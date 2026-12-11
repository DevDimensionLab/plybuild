package cmd

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newWorkspaceTaskWorktreeDiscardCommand(services workspaceTaskServices) *cobra.Command {
	var expectedOID, actor, format string
	var apply bool
	c := &cobra.Command{
		Use:   "discard <task-id> --expected-oid <head>",
		Short: "Remove an abandoned Task worktree and branch without integrating it and archive the Task",
		Long: "Check, or with --apply perform, the discard of one abandoned Task: archive the Task lifecycle, record worktree_discard with --expected-oid in the Task journal, remove its clean worktree without force, delete its branch while it points at --expected-oid, and set worktree_state retired, in that order and under one hold of the Project's work lock.\n" +
			"Commits only on the branch are lost and Ply keeps no backup ref: the branch need not be integrated, unlike retire, and the result names the commit that was deleted. Uncommitted or untracked files, a branch at another commit, a worktree Git has locked, or a branch checked out anywhere but the Task's registered worktree stop the discard before anything changes. Git removes the files inside the worktree with it, ignored ones too; Ply first gives read-only directories in its .build/ the owner's write permission and deletes nothing itself. A rerun finishes what an interrupted run left and adds no second journal record; when the branch is already gone, --expected-oid must be the commit the journal records for the discard; a Task whose worktree is already retired is left as it is. Close any agent still working in the worktree first.",
		Example: "  ply workspace task worktree discard web-dag-figurer --expected-oid <head>\n  ply workspace task worktree discard web-dag-figurer --expected-oid <head> --apply --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return workspace.WorkInvalidArguments(fmt.Sprintf("expected exactly one Task ID, got %d arguments", len(args)))
			}
			if _, err := taskwork.ParseTaskID(args[0]); err != nil {
				return err
			}
			return validateWorkFormat(format)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			input := taskwork.TaskWorktreeDiscardInput{TaskID: taskwork.TaskID(args[0]), ExpectedOID: expectedOID, Actor: namedActor(actor), Apply: apply}
			if services.record != nil {
				// The references are the same on every run, so the journal
				// keeps one record of a discard that is run again.
				input.Record = func(result taskwork.TaskWorktreeDiscardResult) error {
					refs := map[string]string{"expected_oid": result.ExpectedOID, "ref": result.Ref, "locator": result.Locator}
					return services.record(args[0], namedActor(actor), "the Task is archived and nothing is removed yet", taskjournal.PlyAction{Operation: "worktree_discard", Refs: refs})
				}
			}
			if services.recordedDiscard != nil {
				input.Recorded = func() (string, error) { return services.recordedDiscard(args[0]) }
			}
			result, err := services.discardWorktree(input)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string `json:"kind"`
					SchemaVersion int    `json:"schema_version"`
					taskwork.TaskWorktreeDiscardResult
				}{"WorkspaceTaskWorktreeDiscard@1", 1, result})
			}
			branch := result.Ref
			if result.OID != "" {
				branch += " at " + result.OID
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Task %s worktree %s: %s\nBranch %s: %s\nState: %s\nLifecycle: %s\n", result.TaskID, result.Locator, result.Worktree, branch, result.Branch, result.State, result.Lifecycle)
			return err
		},
	}
	c.Flags().StringVar(&expectedOID, "expected-oid", "", "full commit the Task branch must point at (required)")
	c.Flags().StringVar(&actor, "actor", "", "who discards, recorded in the Task lifecycle and journal (default: PLY_ACTOR, else the owner of the Task's plan)")
	c.Flags().BoolVar(&apply, "apply", false, "perform the discard (default: check only)")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	_ = c.MarkFlagRequired("expected-oid")
	setWorkFlagErrors(c)
	return c
}

// recordedDiscardOID is the commit of the latest worktree_discard in the
// journal of task, or "" without one.
func recordedDiscardOID(d taskwork.Dependencies, task string) (string, error) {
	basis, err := taskwork.ReadTaskJournalBasis(d, taskwork.TaskID(task))
	if err != nil {
		return "", err
	}
	records, err := taskjournal.ReadContributions(basis.Workspace, basis.Work, task)
	if err != nil {
		return "", err
	}
	oid := ""
	for _, record := range records {
		if record.Event != nil && record.Event.Ply != nil && record.Event.Ply.Operation == "worktree_discard" {
			oid = record.Event.Ply.Refs["expected_oid"]
		}
	}
	return oid, nil
}
