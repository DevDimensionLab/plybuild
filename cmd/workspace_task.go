package cmd

import (
	"fmt"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

type workspaceTaskServices struct {
	create         func(taskwork.TaskCreateInput) (taskwork.TaskMutationResult, error)
	show           func(taskwork.TaskID) (taskwork.TaskReadbackResult, error)
	list           func(taskwork.TaskListFilters) (taskwork.TaskListResult, error)
	createWorktree func(taskwork.TaskWorktreeCreateInput) (taskwork.TaskWorktreeMutationResult, error)
	integrate      func(taskwork.TaskIntegrationInput) (taskwork.TaskIntegrationResult, error)
	retireWorktree func(taskwork.TaskWorktreeRetireInput) (taskwork.TaskWorktreeRetireResult, error)
	// discardWorktree gets the named actor, or "" when nobody named one.
	discardWorktree func(taskwork.TaskWorktreeDiscardInput) (taskwork.TaskWorktreeDiscardResult, error)
	// recordedDiscard is the commit of the latest worktree_discard in the
	// journal of task, or "" without one; absent in fakes.
	recordedDiscard func(task string) (string, error)
	// planLink and record are absent in fakes; then nothing is linked or recorded.
	planLink func(project workspace.ProjectID, plan, step, title string) (*taskjournal.PlyAction, error)
	record   func(task, actor, done string, records ...taskjournal.PlyAction) error
}

func newWorkspaceTaskCommand(dependencies taskwork.Dependencies) *cobra.Command {
	workspaceRoot := ""
	command := newWorkspaceTaskCommandWithServices(workspaceTaskServices{create: func(input taskwork.TaskCreateInput) (taskwork.TaskMutationResult, error) {
		return taskwork.CreateTask(dependencies, input)
	}, show: func(id taskwork.TaskID) (taskwork.TaskReadbackResult, error) {
		return taskwork.ShowTask(dependencies, id)
	}, list: func(filters taskwork.TaskListFilters) (taskwork.TaskListResult, error) {
		return taskwork.ListTasksWithFilters(dependencies, filters)
	}, createWorktree: func(input taskwork.TaskWorktreeCreateInput) (taskwork.TaskWorktreeMutationResult, error) {
		return taskwork.CreateTaskWorktree(dependencies, input)
	}, integrate: func(input taskwork.TaskIntegrationInput) (taskwork.TaskIntegrationResult, error) {
		if input.Apply {
			return taskwork.ApplyTaskIntegration(dependencies, input)
		}
		return taskwork.CheckTaskIntegration(dependencies, input)
	}, retireWorktree: func(input taskwork.TaskWorktreeRetireInput) (taskwork.TaskWorktreeRetireResult, error) {
		return taskwork.RetireTaskWorktree(dependencies, input)
	}, discardWorktree: func(input taskwork.TaskWorktreeDiscardInput) (taskwork.TaskWorktreeDiscardResult, error) {
		if input.Actor == "" {
			input.Actor = taskPlyActor(dependencies, string(input.TaskID), nil)
		}
		return taskwork.DiscardTaskWorktree(dependencies, input)
	}, recordedDiscard: func(task string) (string, error) {
		return recordedDiscardOID(dependencies, task)
	}, planLink: func(project workspace.ProjectID, plan, step, title string) (*taskjournal.PlyAction, error) {
		return taskPlanLink(dependencies, project, plan, step, title)
	}, record: func(task, actor, done string, records ...taskjournal.PlyAction) error {
		if workspaceRoot == "" {
			if observed, err := workspace.ObserveContaining(dependencies.Dependencies); err == nil {
				workspaceRoot = observed.Root
			}
		}
		return recordPlyAtWorkspace(dependencies, workspaceRoot, task, actor, done, records...)
	}})
	addWorkspaceTaskContentCommands(command, dependencies)
	command.AddCommand(newWorkspaceTaskGoalCommand(dependencies))
	addWorkspaceTaskQueueCommands(command, dependencies)
	addWorkspaceTaskJournalCommands(command, dependencies)
	addWorkspaceTaskProgressCommands(command, dependencies)
	command.AddCommand(newWorkspaceLifecycleCommand(dependencies, "task"))
	command.AddCommand(newWorkspaceTaskCleanBuildCommand(dependencies))
	return command
}

func newWorkspaceTaskCommandWithServices(services workspaceTaskServices) *cobra.Command {
	command := &cobra.Command{Use: "task", Short: "Manage Tasks in a Ply workspace", Long: "Create, inspect, and advance repository-bound Tasks owned by workspace Epics.", Example: "  ply workspace task create workspace-work-item-bootstrap --title \"Workspace-owned Epic, Task, and worktree support\" --description \"Add explicit workspace work items and prepare a Task worktree from the Epic base.\" --epic ply-agentic-workflow-support --project ply --repo ply\n  ply workspace task integrate workspace-work-item-bootstrap --expected-result-oid a55b192334cafcd8527895372205205fa43f3cc5 --expected-parent-oid 54f3631cbea789f25a4134945c7ca16d343139df --check"}
	var title, description, epicID, projectID, repoID, createFormat, planID, planStep, actor string
	create := &cobra.Command{Use: "create <task-id>", Short: "Register a repository-bound Task", Long: "Register one Task under an existing Epic with the supplied title and description.", Example: "  ply workspace task create workspace-work-item-bootstrap --title \"Workspace-owned Epic, Task, and worktree support\" --description \"Add explicit workspace work items and prepare a Task worktree from the Epic base.\" --epic ply-agentic-workflow-support --project ply --repo ply", Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.WorkInvalidArguments(fmt.Sprintf("expected exactly one Task ID, got %d arguments", len(args)))
		}
		_, err := taskwork.ParseTaskCreateInput(args[0], title, description, epicID, projectID, repoID)
		return err
	}, RunE: func(cmd *cobra.Command, args []string) error {
		input, err := taskwork.ParseTaskCreateInput(args[0], title, description, epicID, projectID, repoID)
		if err != nil {
			return err
		}
		if err := validateWorkFormat(createFormat); err != nil {
			return err
		}
		var link *taskjournal.PlyAction
		if services.planLink != nil {
			if link, err = services.planLink(input.ProjectID, planID, planStep, input.Title); err != nil {
				return err
			}
		}
		result, err := services.create(input)
		if err == nil && result.Created && services.record != nil {
			records := []taskjournal.PlyAction{{Operation: "task_create"}}
			if link != nil {
				records = append(records, *link)
			}
			err = services.record(string(input.TaskID), namedActor(actor), "the Task is created", records...)
		}
		if createFormat == "json" && result.Content != nil {
			b, marshalErr := taskwork.MarshalTaskContentMutation(*result.Content)
			if marshalErr != nil {
				return marshalErr
			}
			if _, writeErr := cmd.OutOrStdout().Write(append(b, '\n')); writeErr != nil {
				return fmt.Errorf("%w; inspect with ply workspace task publication show %s --key %s", writeErr, input.TaskID, result.Content.PublicationKey)
			}
			return err
		}
		if err != nil {
			return err
		}
		if createFormat == "json" {
			readback, readErr := services.show(input.TaskID)
			if readErr != nil {
				return readErr
			}
			b, marshalErr := taskwork.MarshalTaskReadback(readback)
			if marshalErr != nil {
				return marshalErr
			}
			_, writeErr := cmd.OutOrStdout().Write(append(b, '\n'))
			return writeErr
		}
		if writeErr := renderTaskMutation(cmd, result); writeErr != nil {
			if result.Content != nil {
				return fmt.Errorf("%w; inspect with ply workspace task publication show %s --key %s", writeErr, input.TaskID, result.Content.PublicationKey)
			}
			return writeErr
		}
		return nil
	}}
	create.Flags().StringVar(&createFormat, "format", "text", "output format (text or json)")
	create.Flags().StringVar(&title, "title", "", "Task display title")
	create.Flags().StringVar(&description, "description", "", "one-line Task description")
	create.Flags().StringVar(&epicID, "epic", "", "parent Epic ID")
	create.Flags().StringVar(&projectID, "project", "", "registered Project ID")
	create.Flags().StringVar(&repoID, "repo", "", "registered repository ID")
	create.Flags().StringVar(&planID, "plan", "", "PLAN-<n> of the Project the Task belongs to, recorded in the Task journal")
	create.Flags().StringVar(&planStep, "plan-step", "", "step ID of --plan the Task carries")
	create.Flags().StringVar(&actor, "actor", "", "who creates, recorded in the Task journal (default: PLY_ACTOR, else the owner of the Task's plan)")
	for _, name := range []string{"title", "description", "epic", "project", "repo"} {
		_ = create.MarkFlagRequired(name)
	}
	setWorkFlagErrors(create)
	var format string
	show := &cobra.Command{Use: "show <task-id>", Short: "Show a registered Task", Long: "Show persisted Task, delivery, QA, and local integration state with a fresh read-only Git observation.", Example: "  ply workspace task show workspace-work-item-bootstrap\n  ply workspace task show workspace-work-item-bootstrap --format json", Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.WorkInvalidArguments(fmt.Sprintf("expected exactly one Task ID, got %d arguments", len(args)))
		}
		if _, err := taskwork.ParseTaskID(args[0]); err != nil {
			return err
		}
		return validateWorkFormat(format)
	}, RunE: func(cmd *cobra.Command, args []string) error {
		id, err := taskwork.ParseTaskID(args[0])
		if err != nil {
			return err
		}
		result, err := services.show(id)
		if err != nil {
			return taskContentCommandError(cmd, format, err)
		}
		if format == "json" {
			bytes, err := taskwork.MarshalTaskReadback(result)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(append(bytes, '\n'))
			return err
		}
		return renderTaskShow(cmd, result)
	}}
	show.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	setWorkFlagErrors(show)
	var filterEpic, filterProject, filterRepo, listFormat string
	var listAll bool
	filters := func(cmd *cobra.Command) taskwork.TaskListFilters {
		f := taskwork.TaskListFilters{All: listAll}
		if cmd.Flags().Changed("project") {
			id := workspace.ProjectID(filterProject)
			f.ProjectID = &id
		}
		if cmd.Flags().Changed("repo") {
			id := workspace.RepoID(filterRepo)
			f.RepoID = &id
		}
		if cmd.Flags().Changed("epic") {
			id := taskwork.EpicID(filterEpic)
			f.EpicID = &id
		}
		return f
	}
	list := &cobra.Command{Use: "list", Short: "List registered Tasks", Long: "List the Tasks registered in the containing Ply workspace; --all also lists the Tasks of archived Epics that ply workspace clean moved to the archive. Project, repository and Epic filters work independently and combine as exact AND filters, without an implicit working-directory selection.", Example: "  ply workspace task list\n  ply workspace task list --project ply --repo ply\n  ply workspace task list --epic ply-agentic-workflow-support --format json", Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 0 {
			return workspace.WorkInvalidArguments(fmt.Sprintf("expected no positional arguments, got %d", len(args)))
		}
		// Ready retains its original argument validation and separate target semantics.
		if ready, _ := cmd.Flags().GetBool("ready"); ready {
			if filterEpic != "" {
				_, err := taskwork.ParseEpicID(filterEpic)
				return err
			}
			return nil
		}
		if err := validateWorkFormat(listFormat); err != nil {
			return err
		}
		return filters(cmd).Validate()
	}, RunE: func(cmd *cobra.Command, args []string) error {
		result, err := services.list(filters(cmd))
		if err != nil {
			return err
		}
		if listFormat == "json" {
			b, err := taskwork.MarshalTaskList(result)
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(append(b, '\n'))
			return err
		}
		return renderTaskList(cmd, result)
	}}
	list.Flags().StringVar(&filterEpic, "epic", "", "filter by parent Epic ID; with --ready, requires --project and --repo")
	list.Flags().StringVar(&filterProject, "project", "", "filter by Project ID; with --ready, requires --repo and --epic")
	list.Flags().StringVar(&filterRepo, "repo", "", "filter by repository ID; with --ready, requires --project and --epic")
	list.Flags().StringVar(&listFormat, "format", "text", "output format (text or json)")
	list.Flags().BoolVar(&listAll, "all", false, "also list the Tasks of archived Epics in the archive")
	setWorkFlagErrors(list)
	worktree := newWorkspaceTaskWorktreeCommand(services)
	command.AddCommand(create, show, list, worktree, newWorkspaceTaskIntegrateCommand(services))
	return command
}

func newWorkspaceTaskIntegrateCommand(services workspaceTaskServices) *cobra.Command {
	var resultOID, parentOID, confirm, retry, format, actor string
	var keepWorktree bool
	var check, apply, refresh bool
	command := &cobra.Command{Use: "integrate <task-id>", Short: "Integrate a Task into its Epic parent", Long: "Check or apply one confirmed local fast-forward from the exact Task commit to its registered Epic parent. The same operation serves every Task, with or without a Goal; the human decides when to run it. After --apply the Task worktree and branch are retired as with worktree retire, unless --keep-worktree is given; uncommitted or untracked files keep them, and stderr then gives the retire command to run later.", Example: "  ply workspace task integrate workspace-work-item-bootstrap --expected-result-oid a55b192334cafcd8527895372205205fa43f3cc5 --expected-parent-oid 54f3631cbea789f25a4134945c7ca16d343139df --check\n  ply workspace task integrate workspace-work-item-bootstrap --expected-result-oid a55b192334cafcd8527895372205205fa43f3cc5 --expected-parent-oid 54f3631cbea789f25a4134945c7ca16d343139df --apply --confirm sha256:<64hex>\n  ply workspace task integrate workspace-work-item-bootstrap --refresh-parent --expected-result-oid a55b192334cafcd8527895372205205fa43f3cc5 --expected-parent-oid 7d1e0c5b9f0a4c2e8b6d3f1a5c7e9b2d4f6a8c0e --check", Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.WorkInvalidArguments(fmt.Sprintf("expected exactly one Task ID, got %d arguments", len(args)))
		}
		if check == apply {
			return workspace.WorkInvalidArguments("exactly one of --check or --apply is required")
		}
		if check && confirm != "" {
			return workspace.WorkInvalidArguments("--confirm is forbidden with --check")
		}
		if apply && confirm == "" {
			return workspace.WorkInvalidArguments("--confirm is required with --apply")
		}
		if err := validateWorkFormat(format); err != nil {
			return err
		}
		_, err := taskwork.ParseTaskIntegrationInput(args[0], resultOID, parentOID, retry, refresh, apply, confirm)
		return err
	}, RunE: func(cmd *cobra.Command, args []string) error {
		input, err := taskwork.ParseTaskIntegrationInput(args[0], resultOID, parentOID, retry, refresh, apply, confirm)
		if err != nil {
			return err
		}
		out, err := services.integrate(input)
		if err == nil && input.Apply && services.record != nil {
			r := out.Readback
			refs := map[string]string{"classification": r.Classification, "recovery": r.RecoveryStatus, "result_oid": r.ResultOID, "epic": string(r.EpicID), "parent_ref": r.ParentRef, "parent_oid": r.ParentOID}
			if r.GitChanged != nil {
				refs["git_changed"] = fmt.Sprint(*r.GitChanged)
			}
			err = services.record(string(input.TaskID), namedActor(actor), "the integration is applied", taskjournal.PlyAction{Operation: "integration", Refs: refs})
		}
		if err == nil && input.Apply && out.Readback.RecoveryStatus == "complete" && !keepWorktree && services.retireWorktree != nil {
			retireTaskAfterIntegration(cmd, services, input.TaskID, namedActor(actor))
		}
		if err != nil && out.Readback.Value == nil {
			return taskContentCommandError(cmd, format, err)
		}
		if format == "json" {
			b, marshalErr := taskwork.MarshalTaskIntegrationReadback(out.Readback)
			if marshalErr != nil {
				return marshalErr
			}
			if _, writeErr := cmd.OutOrStdout().Write(append(b, '\n')); writeErr != nil {
				return fmt.Errorf("%w; inspect with ply workspace task show %s --format json", writeErr, input.TaskID)
			}
			return err
		}
		if _, writeErr := fmt.Fprint(cmd.OutOrStdout(), taskwork.RenderTaskIntegrationText(out.Readback)); writeErr != nil {
			return fmt.Errorf("%w; inspect with ply workspace task show %s --format json", writeErr, input.TaskID)
		}
		return err
	}}
	command.Flags().StringVar(&resultOID, "expected-result-oid", "", "expected exact Task commit object ID")
	command.Flags().StringVar(&parentOID, "expected-parent-oid", "", "expected current Epic parent commit object ID")
	command.Flags().BoolVar(&check, "check", false, "check the exact integration plan without writing state")
	command.Flags().BoolVar(&apply, "apply", false, "apply one confirmed local fast-forward")
	command.Flags().StringVar(&confirm, "confirm", "", "confirmed integration plan SHA-256")
	command.Flags().StringVar(&retry, "retry-after", "", "exact prior no-effect integration result ID")
	command.Flags().BoolVar(&refresh, "refresh-parent", false, "integrer fra Epicens registrerte base oppgitt i --expected-parent-oid i stedet for Taskens opprinnelige basis")
	command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	command.Flags().StringVar(&actor, "actor", "", "who integrates, recorded in the Task journal (default: PLY_ACTOR, else the owner of the Task's plan)")
	command.Flags().BoolVar(&keepWorktree, "keep-worktree", false, "keep the Task worktree and branch after --apply instead of retiring them")
	for _, n := range []string{"expected-result-oid", "expected-parent-oid"} {
		_ = command.MarkFlagRequired(n)
	}
	setWorkFlagErrors(command)
	return command
}

// retireTaskAfterIntegration retires the worktree and branch of an integrated
// Task with the checks of worktree retire. The integration stands either way;
// when cleanup cannot run, stderr says why and how to finish it later.
func retireTaskAfterIntegration(cmd *cobra.Command, services workspaceTaskServices, task taskwork.TaskID, actor string) {
	result, err := services.retireWorktree(taskwork.TaskWorktreeRetireInput{TaskID: task, Apply: true})
	if err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Worktree kept: %v\nRetire it when it is safe: ply workspace task worktree retire %s --apply\n", err, task)
		return
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "Worktree %s, branch %s\n", result.Worktree, result.Branch)
	if services.record != nil {
		refs := map[string]string{"worktree": result.Worktree, "branch": result.Branch, "locator": result.Locator, "ref": result.Ref}
		if err := services.record(string(task), actor, "the worktree is retired", taskjournal.PlyAction{Operation: "worktree_retire", Refs: refs}); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %v\n", err)
		}
	}
}

func newWorkspaceTaskWorktreeCommand(services workspaceTaskServices) *cobra.Command {
	command := &cobra.Command{Use: "worktree", Short: "Manage Task worktrees", Long: "Create, retire or discard the single local worktree binding for a Task.", Example: "  ply workspace task worktree create workspace-work-item-bootstrap --branch ply_workspace_work_item_bootstrap --path /workspace/ply/ply_workspace_work_item_bootstrap --expected-parent-oid 54f3631cbea789f25a4134945c7ca16d343139df"}
	var branch, path, expected, actor string
	create := &cobra.Command{Use: "create <task-id>", Short: "Create and bind a Task worktree", Long: "Persist a Task worktree intent, then add one local branch and worktree from the exact Epic base.", Example: "  ply workspace task worktree create workspace-work-item-bootstrap --branch ply_workspace_work_item_bootstrap --path /workspace/ply/ply_workspace_work_item_bootstrap --expected-parent-oid 54f3631cbea789f25a4134945c7ca16d343139df", Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.WorkInvalidArguments(fmt.Sprintf("expected exactly one Task ID, got %d arguments", len(args)))
		}
		_, err := taskwork.ParseTaskWorktreeCreateInput(args[0], branch, path, expected)
		return err
	}, RunE: func(cmd *cobra.Command, args []string) error {
		input, err := taskwork.ParseTaskWorktreeCreateInput(args[0], branch, path, expected)
		if err != nil {
			return err
		}
		result, err := services.createWorktree(input)
		if err != nil {
			return err
		}
		if writeErr := renderTaskWorktreeMutation(cmd, result); writeErr != nil {
			return writeErr
		}
		if services.record == nil {
			return nil
		}
		refs := map[string]string{"outcome": result.Outcome}
		if wt := result.Task.Worktree; wt != nil {
			refs["ref"], refs["oid"], refs["locator"] = wt.Ref, wt.OID, wt.Locator
		}
		return services.record(args[0], namedActor(actor), "the worktree is created", taskjournal.PlyAction{Operation: "worktree_create", Refs: refs})
	}}
	create.Flags().StringVar(&actor, "actor", "", "who creates, recorded in the Task journal (default: PLY_ACTOR, else the owner of the Task's plan)")
	create.Flags().StringVar(&branch, "branch", "", "new short local branch name")
	create.Flags().StringVar(&path, "path", "", "absolute path for the new worktree (parent directory must exist)")
	create.Flags().StringVar(&expected, "expected-parent-oid", "", "expected current Epic parent commit object ID")
	for _, name := range []string{"branch", "path", "expected-parent-oid"} {
		_ = create.MarkFlagRequired(name)
	}
	setWorkFlagErrors(create)
	var apply bool
	var format string
	retire := &cobra.Command{Use: "retire <task-id>", Short: "Remove a delivered Task worktree and branch", Long: "Check, or with --apply perform, the cleanup of one delivered Task: remove its clean worktree without force, delete its branch while it still points at the observed commit, and set worktree_state retired. The branch commit must be contained in the Epic ref; an abandoned Task that is not integrated is removed with discard instead. Uncommitted or untracked files, a worktree Git has locked, or a branch checked out anywhere but the Task's registered worktree stop the cleanup before anything changes. Git removes the files inside the worktree with it, ignored ones too; Ply first gives read-only directories in its .build/ the owner's write permission and deletes nothing itself. A rerun finishes what an interrupted run left. Close any agent still working in the worktree first.", Example: "  ply workspace task worktree retire workspace-work-item-bootstrap\n  ply workspace task worktree retire workspace-work-item-bootstrap --apply --format json", Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.WorkInvalidArguments(fmt.Sprintf("expected exactly one Task ID, got %d arguments", len(args)))
		}
		if _, err := taskwork.ParseTaskID(args[0]); err != nil {
			return err
		}
		return validateWorkFormat(format)
	}, RunE: func(cmd *cobra.Command, args []string) error {
		result, err := services.retireWorktree(taskwork.TaskWorktreeRetireInput{TaskID: taskwork.TaskID(args[0]), Apply: apply})
		if err != nil {
			return err
		}
		if format == "json" {
			return writeAssignmentJSON(cmd.OutOrStdout(), struct {
				Kind          string `json:"kind"`
				SchemaVersion int    `json:"schema_version"`
				taskwork.TaskWorktreeRetireResult
			}{"WorkspaceTaskWorktreeRetire@1", 1, result})
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Task %s worktree %s: %s\nBranch %s: %s\nEpic %s at %s\nState: %s\n", result.TaskID, result.Locator, result.Worktree, result.Ref, result.Branch, result.EpicRef, result.EpicOID, result.State)
		return err
	}}
	retire.Flags().BoolVar(&apply, "apply", false, "remove the worktree and branch (default: check only)")
	retire.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	setWorkFlagErrors(retire)
	command.AddCommand(create, retire, newWorkspaceTaskWorktreeDiscardCommand(services))
	return command
}

func renderTaskMutation(command *cobra.Command, result taskwork.TaskMutationResult) error {
	if result.Created {
		if _, err := fmt.Fprintf(command.OutOrStdout(), "Created Task %s: %s\n", result.Task.ID, result.Task.Title); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(command.OutOrStdout(), "Task %s already exists: %s\n", result.Task.ID, result.Task.Title); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(command.OutOrStdout(), "Description: %s\nParent Epic: %s (%s)\nProject / repository: %s / %s\nGit common directory: %s\nWorktree: not created\nState: unbound\nAgent started by this command: no\n", result.Task.Description, result.Epic.ID, result.Epic.Title, result.Task.ProjectID, result.Task.RepoID, result.Task.GitCommonDir)
	return err
}
func renderTaskShow(command *cobra.Command, result taskwork.TaskReadbackResult) error {
	if _, err := fmt.Fprintf(command.OutOrStdout(), "Task %s: %s\nDescription: %s\nParent Epic: %s (%s)\nProject / repository: %s / %s\nGit common directory: %s\n", result.Task.ID, result.Task.Title, result.Task.Description, result.Epic.ID, result.Epic.Title, result.Task.ProjectID, result.Task.RepoID, result.Task.GitCommonDir); err != nil {
		return err
	}
	if result.Task.WorktreeState == taskwork.WorkItemUnbound {
		if _, err := fmt.Fprint(command.OutOrStdout(), "Worktree: not created\nState: unbound\nFresh observation: not requested\nReady for handoff: no\nReason: Task worktree has not been created.\nAgent started by this command: no\n"); err != nil {
			return err
		}
	} else if err := renderTaskWorktreeBlock(command, result.Task, result.Operation, result.ReadyForHandoff, result.Reasons, result.Source.Diagnostic); err != nil {
		return err
	}
	if result.Integration != nil {
		_, err := fmt.Fprint(command.OutOrStdout(), taskwork.RenderTaskIntegrationText(*result.Integration))
		return err
	}
	return nil
}

// renderTaskWorktreeBlock writes the Task worktree and its reasons; a failed
// observation of the Task branch is followed by Git's answer when there is one.
func renderTaskWorktreeBlock(command *cobra.Command, task taskwork.TaskRecord, operation *taskwork.WorktreeOperationRecord, ready bool, reasons []string, sourceDiagnostic *string) error {
	locator := ""
	worktreeID := ""
	branch := ""
	parentRef := ""
	parentOID := ""
	parentTree := ""
	operationID := ""
	digest := ""
	if task.Worktree != nil {
		locator = task.Worktree.Locator
		worktreeID = string(task.Worktree.ID)
		branch = task.Worktree.Ref
		parentRef = task.Worktree.ParentRef
		parentOID = task.Worktree.ParentOID
		parentTree = task.Worktree.ParentTree
		operationID = string(task.Worktree.OperationID)
		digest = task.Worktree.IntentDigest
	} else if operation != nil {
		locator = operation.TargetLocator
		worktreeID = string(operation.WorktreeID)
		branch = operation.SourceRef
		parentRef = operation.ParentRef
		parentOID = operation.ParentOID
		parentTree = operation.ParentTree
		operationID = string(operation.ID)
		digest = operation.IntentDigest
	}
	summary := "clean; source and parent match the recorded start base"
	if !ready {
		summary = "stale; one or more current fields differ from the recorded binding"
		for _, reason := range reasons {
			if reason == "parent_observation_unknown" || reason == "source_observation_unknown" || reason == "target_observation_unknown" || reason == "worktree_inventory_unknown" || reason == "project_binding_unknown" {
				summary = "unknown; one or more current fields could not be observed"
				break
			}
		}
	}
	if _, err := fmt.Fprintf(command.OutOrStdout(), "Worktree: %s\nWorktree ID: %s\nBranch: %s\nParent: %s@%s\nStart tree: %s\nOperation: %s (%s)\nState: %s\nFresh observation: %s\nReady for handoff: %s\n", locator, worktreeID, branch, parentRef, parentOID, parentTree, operationID, digest, task.WorktreeState, summary, yesNo(ready)); err != nil {
		return err
	}
	for _, reason := range reasons {
		text := workReasonText(reason)
		if reason == "source_observation_unknown" && sourceDiagnostic != nil {
			text = strings.TrimSuffix(text, ".") + ": " + *sourceDiagnostic
		}
		if _, err := fmt.Fprintf(command.OutOrStdout(), "Reason: %s\n", text); err != nil {
			return err
		}
	}
	_, err := fmt.Fprint(command.OutOrStdout(), "Agent started by this command: no\n")
	return err
}
func renderTaskList(command *cobra.Command, result taskwork.TaskListResult) error {
	if result.Filters.ProjectID != nil || result.Filters.RepoID != nil {
		labels := []string{}
		if result.Filters.ProjectID != nil {
			labels = append(labels, "Project "+string(*result.Filters.ProjectID))
		}
		if result.Filters.RepoID != nil {
			labels = append(labels, "repository "+string(*result.Filters.RepoID))
		}
		if result.Filters.EpicID != nil {
			labels = append(labels, "Epic "+string(*result.Filters.EpicID))
		}
		scope := strings.Join(labels, ", ")
		if len(result.Tasks) == 0 {
			_, err := fmt.Fprintf(command.OutOrStdout(), "No Tasks for %s are registered in Ply workspace %s.\n", scope, result.Workspace)
			return err
		}
		if _, err := fmt.Fprintf(command.OutOrStdout(), "Tasks for %s in Ply workspace %s:\n", scope, result.Workspace); err != nil {
			return err
		}
		for _, task := range result.Tasks {
			if _, err := fmt.Fprintf(command.OutOrStdout(), "  %s: %s (Epic %s; %s / %s; %s)\n", task.ID, currentTaskTitle(result, task), task.ParentEpicID, task.ProjectID, task.RepoID, task.WorktreeState); err != nil {
				return err
			}
		}
		return nil
	}
	if len(result.Tasks) == 0 {
		if result.Epic != nil {
			_, err := fmt.Fprintf(command.OutOrStdout(), "No Tasks for Epic %s are registered in Ply workspace %s.\n", result.Epic.ID, result.Workspace)
			return err
		}
		_, err := fmt.Fprintf(command.OutOrStdout(), "No Tasks are registered in Ply workspace %s.\n", result.Workspace)
		return err
	}
	if result.Epic != nil {
		if _, err := fmt.Fprintf(command.OutOrStdout(), "Tasks for Epic %s in Ply workspace %s:\n", result.Epic.ID, result.Workspace); err != nil {
			return err
		}
		for _, task := range result.Tasks {
			if _, err := fmt.Fprintf(command.OutOrStdout(), "  %s: %s (%s / %s; %s)\n", task.ID, currentTaskTitle(result, task), task.ProjectID, task.RepoID, task.WorktreeState); err != nil {
				return err
			}
		}
		return nil
	}
	if _, err := fmt.Fprintf(command.OutOrStdout(), "Tasks in Ply workspace %s:\n", result.Workspace); err != nil {
		return err
	}
	for _, task := range result.Tasks {
		if _, err := fmt.Fprintf(command.OutOrStdout(), "  %s: %s (Epic %s; %s / %s; %s)\n", task.ID, currentTaskTitle(result, task), task.ParentEpicID, task.ProjectID, task.RepoID, task.WorktreeState); err != nil {
			return err
		}
	}
	return nil
}
func renderTaskWorktreeMutation(command *cobra.Command, result taskwork.TaskWorktreeMutationResult) error {
	line := "Created Task worktree for %s.\n"
	if result.Outcome == "recovered" {
		line = "Recovered Task worktree for %s.\n"
	} else if result.Outcome == "already_ready" {
		line = "Task worktree for %s is already ready.\n"
	}
	if _, err := fmt.Fprintf(command.OutOrStdout(), line, result.Task.ID); err != nil {
		return err
	}
	if result.Outcome == "already_ready" && result.Task.Worktree != nil {
		if _, err := fmt.Fprintf(command.OutOrStdout(), "Historical creation receipt; inspect current Git state with `ply workspace task show %s`.\n", result.Task.ID); err != nil {
			return err
		}
		return renderTaskWorktreeBlock(command, result.Task, nil, false, []string{"target_observation_unknown"}, nil)
	}
	return renderTaskWorktreeBlock(command, result.Task, result.Operation, true, nil, nil)
}

func workReasonText(reason string) string {
	values := map[string]string{"task_worktree_unbound": "Task worktree has not been created.", "task_worktree_creation_in_progress": "Task worktree creation has not reached a verified terminal state.", "task_worktree_reconciliation_required": "Task worktree state requires an explicit reconciliation activity.", "project_binding_stale": "The current Project repository binding differs from the recorded binding.", "project_binding_unknown": "The current Project repository binding could not be observed.", "epic_ref_stale": "The Epic branch no longer matches the recorded commit and tree.", "epic_worktree_stale": "The Epic worktree no longer matches the recorded binding.", "epic_worktree_dirty": "The Epic worktree is not clean.", "epic_observation_unknown": "The current Epic worktree state could not be observed completely.", "parent_ref_stale": "The parent branch no longer matches the recorded start base.", "parent_worktree_stale": "The parent worktree no longer matches the recorded binding.", "parent_worktree_dirty": "The parent worktree is not clean.", "parent_observation_unknown": "The current parent worktree state could not be observed completely.", "source_ref_stale": "The Task branch no longer matches the recorded start base.", "source_observation_unknown": "The current Task branch state could not be observed.", "source_ref_checked_out_elsewhere": "The Task branch is checked out in a different worktree.", "target_worktree_stale": "The Task worktree no longer matches the recorded binding.", "target_worktree_dirty": "The Task worktree is not clean.", "target_observation_unknown": "The current Task worktree state could not be observed completely.", "worktree_inventory_stale": "Git worktree inventory differs from the recorded binding.", "worktree_inventory_unknown": "Git worktree inventory could not be observed completely."}
	if value, ok := values[reason]; ok {
		return value
	}
	return reason
}

func currentTaskTitle(result taskwork.TaskListResult, task taskwork.TaskRecord) string {
	if title, ok := result.CurrentTitles[task.ID]; ok {
		return title
	}
	return task.Title
}
