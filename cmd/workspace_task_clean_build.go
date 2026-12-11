package cmd

import (
	"fmt"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// newWorkspaceTaskCleanBuildCommand empties .build/ in a Task's registered
// worktree, so an agent cleans up its temporary files with a Ply command.
func newWorkspaceTaskCleanBuildCommand(d taskwork.Dependencies) *cobra.Command {
	return &cobra.Command{
		Use:     "clean-build <task-id>",
		Short:   "Empty .build/ in the Task's worktree",
		Long:    "Remove everything inside .build/ of the Task's registered worktree and keep the directory. Every operation goes through the opened .build/ directory, so nothing outside it is touched, and symbolic links are removed, not followed. Read-only directories, such as those Go leaves in a module cache, are made writable for their owner and removed; a file that still cannot be removed stops the command with its path. A worktree without .build/ is left as it is.",
		Example: "  ply workspace task clean-build code-map-card-name",
		Args:    cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			id, err := taskwork.ParseTaskID(args[0])
			if err != nil {
				return err
			}
			task, err := taskwork.ShowTask(d, id)
			if err != nil {
				return err
			}
			if task.Task.Worktree == nil || task.Task.WorktreeState != taskwork.WorkItemReady {
				return workspace.WorkInvalidArguments(fmt.Sprintf("Task %s has no worktree", id))
			}
			n, err := taskwork.CleanBuild(task.Task.Worktree.Locator)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(c.OutOrStdout(), "Removed %d entries from %s\n", n, filepath.Join(task.Task.Worktree.Locator, ".build"))
			return err
		},
	}
}
