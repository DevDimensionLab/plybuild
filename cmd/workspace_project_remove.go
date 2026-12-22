package cmd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newWorkspaceProjectRemoveCommand(d taskwork.Dependencies) *cobra.Command {
	command := &cobra.Command{
		Use:     "remove <project-id>",
		Short:   "Remove a project registration from the workspace",
		Long:    "Remove a project and its members from the workspace definition. Open backlog items, unfinished plans, active Epics or Tasks, and registered agents block removal. Project directories and data stay on disk.",
		Example: "  ply workspace project remove example",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 {
				return workspace.ProjectInvalidArguments("expected exactly one project ID")
			}
			_, err := workspace.ParseProjectID(args[0])
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id := workspace.ProjectID(args[0])
			root, err := workspace.RemoveProject(d.Dependencies, id, func(project workspace.ProjectRecord, work workspace.ProjectWork) ([]string, error) {
				return projectRemovalBlockers(d, project, work)
			})
			if err != nil {
				return err
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Removed project %s from Ply workspace %s.\n", id, root)
			return err
		},
	}
	setProjectFlagErrors(command)
	return command
}

func projectRemovalBlockers(d taskwork.Dependencies, project workspace.ProjectRecord, work workspace.ProjectWork) ([]string, error) {
	var blockers []string
	add := func(kind string, ids []string) {
		if len(ids) > 0 {
			slices.Sort(ids)
			blockers = append(blockers, kind+": "+strings.Join(ids, ", "))
		}
	}

	backlogDir, err := project.Data().Backlog()
	if err != nil {
		return nil, err
	}
	items, err := backlog.Open(backlogDir).List()
	if err != nil {
		return nil, err
	}
	if len(items.Invalid) > 0 {
		return nil, unreadableProjectRegistration("backlog item", items.Invalid[0].File, items.Invalid[0].Error)
	}
	var open []string
	for _, item := range items.Items {
		if item.Status == backlog.StatusOpen {
			open = append(open, item.ID)
		}
	}
	add("Open backlog", open)

	planDir, err := project.Data().Plans()
	if err != nil {
		return nil, err
	}
	plans, err := plan.Open(planDir).List("", nil)
	if err != nil {
		return nil, err
	}
	if len(plans.Invalid) > 0 {
		return nil, unreadableProjectRegistration("plan", plans.Invalid[0].File, plans.Invalid[0].Error)
	}
	var unfinished []string
	for _, p := range plans.Items {
		if p.Status != plan.StatusDone {
			unfinished = append(unfinished, p.ID)
		}
	}
	add("Unfinished plans", unfinished)

	if d.WorkItems == nil {
		return nil, &workspace.ProjectError{Class: workspace.ErrorProjectIO, Detail: "work-item store dependency is required"}
	}
	workItems, err := d.WorkItems.SnapshotRegistrations(work)
	if err != nil {
		return nil, err
	}
	lifecycle, err := taskwork.ReadProjectLifecycle(work)
	if err != nil {
		return nil, err
	}
	var epics, tasks, creations []string
	for _, epic := range workItems.Epics {
		state := lifecycle.Epic(epic.ID)
		if state != taskwork.LifecycleArchived && state != taskwork.LifecycleCompleted {
			epics = append(epics, string(epic.ID))
		}
	}
	for _, task := range workItems.Tasks {
		state := lifecycle.Task(task.ID)
		if state != taskwork.LifecycleArchived && state != taskwork.LifecycleCompleted {
			tasks = append(tasks, string(task.ID))
		}
	}
	for _, operation := range workItems.EpicCreateOperations {
		if operation.InProgress() {
			creations = append(creations, fmt.Sprintf("%s (%s)", operation.ID, operation.Request.EpicID))
		}
	}
	add("Epics", epics)
	add("Tasks", tasks)
	add("Epic creations", creations)

	registry, err := (agentRegisterDependencies{state: systemAbsoluteStateDirectory}).store()
	if err != nil {
		return nil, err
	}
	agents, invalid, err := registry.List()
	if err != nil {
		return nil, err
	}
	if len(invalid) > 0 {
		return nil, unreadableProjectRegistration("agent registration", invalid[0].File, invalid[0].Error)
	}
	var registered []string
	for _, agent := range agents {
		if agent.Project == string(project.ID) {
			registered = append(registered, agent.Actor)
		}
	}
	add("Registered agents", registered)
	return blockers, nil
}

func unreadableProjectRegistration(kind, file, detail string) error {
	return &workspace.ProjectError{
		Class:  workspace.ErrorProjectIO,
		Detail: fmt.Sprintf("cannot read %s %s: %s", kind, file, detail),
	}
}
