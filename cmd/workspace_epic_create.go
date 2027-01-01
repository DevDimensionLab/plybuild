package cmd

import (
	"encoding/json"
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newWorkspaceEpicCreateCommand(d taskwork.Dependencies) *cobra.Command {
	var in taskwork.EpicCreateInput
	var project, repo, format, fromQueue string
	var backlogItems []string
	c := &cobra.Command{Use: "create <epic-id>", Short: "Create one Epic branch and worktree from an explicit ordinary parent", Long: "Create one repo-specific Epic from an explicitly selected ordinary parent: a local branch ref (--parent-ref) that must point at --expected-parent-oid. Ply reads the parent only as ref and commit, not as a checkout: it need not be checked out, and uncommitted files in a checkout of it are neither checked nor carried into the Epic. Persist intent before additive Git effects. Exact retries recover no-effect, branch-only or exact effects; unknown effects require inspection. The Epic is recorded in the workspace work registry once the worktree exists exactly; ply-workspace.json is not changed. Output reports the observed worktree effect (not_attempted, no_effect, partial, completed or unknown). --backlog-item names an item in the Project's backlog that the Epic works on; while the Epic is active the item is in phase in_work. --from-queue <agent> takes the one --backlog-item from the owner's queue as that plan agent: the Epic is created only when the item is startable for the agent in ply backlog queue list at that moment (its first free item, or with one queued item in work any free item, which the agent chooses; with two in work none), and neither an active Epic nor an unfinished Epic creation with a Git effect has it; otherwise the request is refused with workspace_work_backlog_queue_conflict, which says what the next item is, that the agent has two items in work, or which Epic has the item, and nothing is created. An unreadable backlog item file that may hold a queued item of the agent refuses the request with workspace_work_io_error and the file's name. The queue is read under the backlog lock, and the request keeps that lock until the Epic is created or the attempt has failed, so queue edits, other backlog writes and ply backlog queue list wait for it. The check is made when the creation is first requested and again by a retry before any Git effect; a retry after a Git effect resumes, and the identical request after the Epic exists gives already_created. An unfinished creation for the same backlog item and no other, that has made neither a branch nor a worktree, as observed when the request runs, is taken over: it leaves the work registry with its recorded attempts in the same write that stores the new creation, also when it was requested without --from-queue. Every other unfinished creation is kept and holds what it held. Nothing is stored about the intake: the item keeps its place in the queue and is back there when the Epic is discarded. Without --from-queue an Epic may name any backlog item, also one outside the queue or one another Epic names. This creates no Task, commit, agent or product QA. Use adopt for an existing worktree. The parent must be an existing commit; a repository without commits needs a first commit before an Epic can be created or adopted.", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		if e := validateWorkFormat(format); e != nil {
			return e
		}
		id, e := taskwork.ParseEpicID(args[0])
		if e != nil {
			return e
		}
		in.EpicID = id
		in.ProjectID = workspace.ProjectID(project)
		in.RepoID = workspace.RepoID(repo)
		in.BacklogItems = backlogItems
		var result taskwork.EpicCreateResult
		if c.Flags().Changed("from-queue") {
			result, e = taskwork.CreateEpicFromQueue(d, in, taskwork.EpicQueueIntake{Agent: fromQueue, Waiting: humaninput.WaitingBacklogItems})
		} else {
			result, e = taskwork.CreateEpic(d, in)
		}
		if result.Outcome == "" && e != nil {
			result.Outcome = "rejected"
		}
		if format == "json" {
			if write := json.NewEncoder(c.OutOrStdout()).Encode(result); write != nil {
				return write
			}
		} else {
			text := fmt.Sprintf("Epic creation %s: %s\nEffects: worktree %s\n", id, result.Outcome, result.Effects.Worktree)
			if result.Operation.ID != "" {
				text += fmt.Sprintf("Operation: %s\nWorktree: %s\n%s\n", result.Operation.ID, result.Operation.Request.Path, result.NextAction)
			}
			if _, write := fmt.Fprint(c.OutOrStdout(), text); write != nil {
				return write
			}
		}
		return e
	}}
	c.Flags().StringVar(&in.Title, "title", "", "Epic display title")
	c.Flags().StringVar(&project, "project", "", "registered Project ID")
	c.Flags().StringVar(&repo, "repo", "", "registered repository ID")
	c.Flags().StringVar(&in.ParentRef, "parent-ref", "", "explicit full local ordinary parent ref")
	c.Flags().StringVar(&in.ExpectedParentOID, "expected-parent-oid", "", "exact expected parent commit")
	c.Flags().StringVar(&in.Branch, "branch", "", "new short local branch name")
	c.Flags().StringVar(&in.Path, "path", "", "absolute path for the new worktree (parent directory must exist)")
	c.Flags().StringArrayVar(&backlogItems, "backlog-item", nil, "ID of a backlog item in the Project that the Epic works on (repeatable, at most 32)")
	c.Flags().StringVar(&fromQueue, "from-queue", "", "plan agent that takes the one --backlog-item as a startable item in the owner's queue")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	for _, n := range []string{"title", "project", "repo", "parent-ref", "expected-parent-oid", "branch", "path"} {
		_ = c.MarkFlagRequired(n)
	}
	setWorkFlagErrors(c)
	return c
}
