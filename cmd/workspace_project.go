package cmd

import (
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
	"github.com/spf13/cobra"
)

type workspaceProjectServices struct {
	addMember    func(workspace.ProjectID, workspace.RepoInput) (workspace.ProjectResult, error)
	moveMember   func(workspace.ProjectID, workspace.RepoID, workspace.RepoInput) (workspace.ProjectResult, error)
	removeMember func(workspace.ProjectID, workspace.RepoID) (removedMember, error)
	add          func(workspace.ProjectAddInput) (workspace.ProjectResult, error)
	show         func(workspace.ProjectID) (workspace.ProjectResult, error)
	list         func() (workspace.ProjectListResult, error)
}

func newWorkspaceProjectCommand(dependencies taskwork.Dependencies) *cobra.Command {
	command := newWorkspaceProjectCommandWithServices(workspaceProjectServices{
		addMember: func(id workspace.ProjectID, repo workspace.RepoInput) (workspace.ProjectResult, error) {
			return workspace.AddProjectMember(dependencies.Dependencies, id, repo)
		},
		moveMember: func(id workspace.ProjectID, repo workspace.RepoID, to workspace.RepoInput) (workspace.ProjectResult, error) {
			return workspace.MoveProjectMember(dependencies.Dependencies, id, repo, to)
		},
		removeMember: func(id workspace.ProjectID, repo workspace.RepoID) (removedMember, error) {
			removal, err := workspace.RemoveProjectMember(dependencies.Dependencies, id, repo)
			if err != nil {
				return removedMember{}, err
			}
			withdrawals, err := withdrawRepoPublications(dependencies.Dependencies, id, repo)
			if err != nil {
				err = fmt.Errorf("removed %s from project %s; withdrawing its publications failed: %w; list the rest with ply publication list --project %s --repo %s --modules and withdraw each with ply publication withdraw --project %s --repo %s --category <category> [--module <module>] [--agent <agent>]", repo, id, err, id, repo, id, repo)
			}
			return removedMember{removal, withdrawals}, err
		},
		add: func(input workspace.ProjectAddInput) (workspace.ProjectResult, error) {
			return workspace.AddProject(dependencies.Dependencies, input)
		},
		show: func(id workspace.ProjectID) (workspace.ProjectResult, error) {
			return workspace.ShowProject(dependencies.Dependencies, id)
		},
		list: func() (workspace.ProjectListResult, error) {
			return workspaceview.ListProjects(dependencies.Dependencies)
		},
	})
	command.AddCommand(newWorkspaceProjectRemoveCommand(dependencies))
	addWorkspaceProjectMetadataCommands(command, dependencies)
	command.AddCommand(newWorkspaceProjectCategoryCommands(dependencies.Dependencies)...)
	messages := systemAgentMessageDependencies()
	messages.register.workspace = dependencies.Dependencies
	command.AddCommand(newWorkspaceProjectRefreshCommand(messages, func(project string) (workspaceview.RepoCheckResult, error) {
		return workspaceview.CheckRepos(dependencies, project)
	}))
	return command
}

func newWorkspaceProjectCommandWithServices(services workspaceProjectServices) *cobra.Command {
	projectCommand := &cobra.Command{
		Use:     "project",
		Short:   "Manage projects in a Ply workspace",
		Long:    "Register and inspect projects owned by the containing Ply workspace.",
		Example: "  ply workspace project add ply --name Ply --wrapper ../ply --repo ply=../ply/main --category ply=cli\n  ply workspace project list",
	}

	var name string
	var wrapper string
	var repositoryValues, categoryValues []string
	addCommand := &cobra.Command{
		Use:     "add <project-id>",
		Short:   "Register a project and any explicit repository members",
		Long:    "Register one project, its wrapper, and any explicit Git repository members in the containing Ply workspace.\nWithout --repo the project has no repositories. Each repository needs its category as --category <repo-id>=<category>: " + workspace.CategoryList() + ".",
		Example: "  ply workspace project add ply --name Ply --wrapper ../ply --repo ply=../ply/main --category ply=cli",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return workspace.ProjectInvalidArguments(fmt.Sprintf("expected exactly one project ID, got %d arguments", len(args)))
			}
			_, err := workspace.ParseProjectAddInput(args[0], name, wrapper, repositoryValues, categoryValues)
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			input, err := workspace.ParseProjectAddInput(args[0], name, wrapper, repositoryValues, categoryValues)
			if err != nil {
				return err
			}
			result, err := services.add(input)
			if err != nil {
				return err
			}
			return renderProject(cmd, result, true)
		},
	}
	addCommand.Flags().StringVarP(&name, "name", "n", "", "project display name")
	addCommand.Flags().StringVarP(&wrapper, "wrapper", "w", "", "project wrapper directory")
	addCommand.Flags().StringArrayVarP(&repositoryValues, "repo", "r", nil, "repository member as <repo-id>=<path>")
	addCommand.Flags().StringArrayVar(&categoryValues, "category", nil, "category of a repository member as <repo-id>=<category>: "+workspace.CategoryList())
	_ = addCommand.MarkFlagRequired("name")
	_ = addCommand.MarkFlagRequired("wrapper")
	setProjectFlagErrors(addCommand)

	var showFormat string
	showCommand := &cobra.Command{
		Use:     "show <project-id>",
		Short:   "Show a registered project",
		Long:    "Show the stored wrapper and repository members for one project in the containing Ply workspace, each with its category and registered parts, the companions with the repositories a planning companion plans for, and the relations between repositories and parts.",
		Example: "  ply workspace project show ply\n  ply workspace project show --format json -- ply",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return workspace.ProjectInvalidArguments(fmt.Sprintf("expected exactly one project ID, got %d arguments", len(args)))
			}
			if _, err := workspace.ParseProjectID(args[0]); err != nil {
				return err
			}
			return validateProjectFormat(showFormat)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := workspace.ParseProjectID(args[0])
			if err != nil {
				return err
			}
			result, err := services.show(id)
			if err != nil {
				return err
			}
			if showFormat == "json" {
				b, err := workspace.MarshalProject(result)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(append(b, '\n'))
				return err
			}
			return renderProject(cmd, result, false)
		},
	}
	showCommand.Flags().StringVar(&showFormat, "format", "text", "output format (text or json)")
	setProjectFlagErrors(showCommand)

	var listFormat string
	listCommand := &cobra.Command{
		Use:     "list",
		Short:   "List registered projects",
		Long:    "List projects registered in the containing Ply workspace.",
		Example: "  ply workspace project list\n  ply workspace project list --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return workspace.ProjectInvalidArguments(fmt.Sprintf("expected no positional arguments, got %d", len(args)))
			}
			return validateProjectFormat(listFormat)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := services.list()
			if err != nil {
				return err
			}
			if listFormat == "json" {
				b, err := workspace.MarshalProjectList(result)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(append(b, '\n'))
				return err
			}
			if len(result.Projects) == 0 {
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "No projects are registered in Ply workspace %s.\n", result.Workspace)
				return err
			}
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "Projects in Ply workspace %s:\n", result.Workspace); err != nil {
				return err
			}
			projects := append([]workspace.ProjectRecord(nil), result.Projects...)
			sort.Slice(projects, func(i, j int) bool { return projects[i].ID < projects[j].ID })
			for _, project := range projects {
				label := "repositories"
				if len(project.RepoIDs) == 1 {
					label = "repository"
				}
				if _, err = fmt.Fprintf(cmd.OutOrStdout(), "  %s: %s (%d %s) %s\n", project.ID, project.Name, len(project.RepoIDs), label, project.Wrapper); err != nil {
					return err
				}
			}
			return nil
		},
	}
	listCommand.Flags().StringVar(&listFormat, "format", "text", "output format (text or json)")
	setProjectFlagErrors(listCommand)

	var memberValues []string
	var memberCategory string
	parseMember := func(args []string) (workspace.ProjectID, workspace.RepoInput, error) {
		if len(args) != 1 {
			return "", workspace.RepoInput{}, workspace.ProjectInvalidArguments("expected exactly one project ID")
		}
		if len(memberValues) != 1 {
			return "", workspace.RepoInput{}, workspace.ProjectInvalidArguments("expected exactly one --repo")
		}
		id, repo, err := workspace.ParseProjectMemberInput(args[0], memberValues[0])
		if err != nil {
			return "", workspace.RepoInput{}, err
		}
		repo.Category = memberCategory
		if memberCategory == "" {
			return id, repo, nil
		}
		return id, repo, workspace.ValidateCategory(memberCategory)
	}
	memberCommand := &cobra.Command{
		Use:     "add-member <project-id>",
		Short:   "Add one explicit repository member to an existing project",
		Long:    "Add one repository member as metadata, with its category: " + workspace.CategoryList() + ". A planning companion of the project (workspace project companion add --role planning) may be added without --category; any other member needs one. Dirty worktrees and repositories outside the wrapper are accepted. Identical Git identity retries preserve the stored locator. This requires no Epic and changes no Task, Run, history, Git refs or source.",
		Example: "  ply workspace project add-member plyapp --repo plyapp-pwa=../plyapp-pwa/main --category ui",
		Args: func(cmd *cobra.Command, args []string) error {
			_, _, err := parseMember(args)
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id, repo, err := parseMember(args)
			if err != nil {
				return err
			}
			result, err := services.addMember(id, repo)
			if err != nil {
				return err
			}
			action := "Added repository member"
			if !result.Created {
				action = "Already registered repository member"
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s in project %s.\n", action, repo.RepoID, id); err != nil {
				return err
			}
			return renderProject(cmd, result, false)
		},
	}
	memberCommand.Flags().StringArrayVarP(&memberValues, "repo", "r", nil, "repository member as <repo-id>=<path>")
	memberCommand.Flags().StringVar(&memberCategory, "category", "", "category of the repository member: "+workspace.CategoryList()+"; optional for a planning companion")
	_ = memberCommand.MarkFlagRequired("repo")
	setProjectFlagErrors(memberCommand)
	var moveFrom, moveTo string
	parseMove := func(args []string) (workspace.ProjectID, workspace.RepoID, workspace.RepoInput, error) {
		if len(args) != 1 {
			return "", "", workspace.RepoInput{}, workspace.ProjectInvalidArguments("expected exactly one project ID")
		}
		repo, err := workspace.ParseRepoID(moveFrom)
		if err != nil {
			return "", "", workspace.RepoInput{}, err
		}
		id, to, err := workspace.ParseProjectMemberInput(args[0], moveTo)
		return id, repo, to, err
	}
	moveCommand := &cobra.Command{
		Use:     "move-member <project-id>",
		Short:   "Give a repository member a new ID and path",
		Long:    "Give one registered repository member a new ID, path or both after its directory has moved. The origin remote is read again at the new path and the wrapper is kept; it must contain the new path. The member keeps its category and parts, and its relations and planning targets follow the new ID. The move is refused while a Task, Epic or operation with a live worktree or open operation binds the member; finished work keeps its old location as history and stops nothing. This moves no files and changes no Git.",
		Example: "  ply workspace project move-member ply --repo pflyt-cli --to ply-planner=ply_projects/ply/ply-planner",
		Args: func(cmd *cobra.Command, args []string) error {
			_, _, _, err := parseMove(args)
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id, repo, to, err := parseMove(args)
			if err != nil {
				return err
			}
			result, err := services.moveMember(id, repo, to)
			if err != nil {
				return err
			}
			line := fmt.Sprintf("Moved repository member %s to %s in project %s.\n", repo, to.RepoID, id)
			if !result.Created {
				line = fmt.Sprintf("Repository member %s is already at %s in project %s.\n", to.RepoID, to.Path, id)
			}
			if _, err := io.WriteString(cmd.OutOrStdout(), line); err != nil {
				return err
			}
			return renderProject(cmd, result, false)
		},
	}
	moveCommand.Flags().StringVarP(&moveFrom, "repo", "r", "", "repository member ID to move")
	moveCommand.Flags().StringVar(&moveTo, "to", "", "new member as <repo-id>=<path>")
	_ = moveCommand.MarkFlagRequired("repo")
	_ = moveCommand.MarkFlagRequired("to")
	setProjectFlagErrors(moveCommand)
	var removeRepo string
	parseRemove := func(args []string) (workspace.ProjectID, workspace.RepoID, error) {
		if len(args) != 1 {
			return "", "", workspace.ProjectInvalidArguments("expected exactly one project ID")
		}
		id, err := workspace.ParseProjectID(args[0])
		if err != nil {
			return "", "", err
		}
		repo, err := workspace.ParseRepoID(removeRepo)
		return id, repo, err
	}
	removeCommand := &cobra.Command{
		Use:     "remove-member <project-id>",
		Short:   "Remove a repository member from a project",
		Long:    "Remove one registered repository member from the project definition, with its parts, local relations, group memberships and planning targets. A planning companion that loses its last target through removal of a part is unregistered. A companion whose only target was the whole repository then covers the whole project. The output lists the removed relations and group members. Incoming relations from other Projects remain registered. Run ply workspace repo check --project <source-project> to see their missing targets and removal commands. Its directory may have moved or be gone. The removal is refused while a Task, Epic or operation with a live worktree or open operation binds the member; finished work keeps its old location as history and stops nothing. Every publication of the member that list still shows is withdrawn, as ply publication withdraw does, and listed. This deletes no files and changes no Git; other data kept under the repository ID stays.",
		Example: "  ply workspace project remove-member ply --repo ply-observer",
		Args: func(cmd *cobra.Command, args []string) error {
			_, _, err := parseRemove(args)
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			id, repo, err := parseRemove(args)
			if err != nil {
				return err
			}
			result, err := services.removeMember(id, repo)
			if err != nil {
				return err
			}
			if _, err = fmt.Fprintf(cmd.OutOrStdout(), "Removed repository member %s (%s) from project %s in Ply workspace %s.\n", result.RepoID, result.Path, result.ProjectID, result.Workspace); err != nil {
				return err
			}
			if err := writeRemovedRelations(cmd.OutOrStdout(), result.Relations); err != nil {
				return err
			}
			if err := writeRemovedGroupMembers(cmd.OutOrStdout(), result.Members); err != nil {
				return err
			}
			for _, w := range result.Withdrawals {
				if _, err := io.WriteString(cmd.OutOrStdout(), withdrawalText(w)); err != nil {
					return err
				}
			}
			return nil
		},
	}
	removeCommand.Flags().StringVarP(&removeRepo, "repo", "r", "", "repository member ID to remove")
	_ = removeCommand.MarkFlagRequired("repo")
	setProjectFlagErrors(removeCommand)
	projectCommand.AddCommand(addCommand, memberCommand, moveCommand, removeCommand, showCommand, listCommand)
	return projectCommand
}

func setProjectFlagErrors(command *cobra.Command) {
	command.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return workspace.ProjectInvalidArguments(err.Error())
	})
}

func renderProject(command *cobra.Command, result workspace.ProjectResult, add bool) error {
	firstLine := "Project %s (%s) in Ply workspace %s.\n"
	if add && result.Created {
		firstLine = "Added project %s (%s) to Ply workspace %s.\n"
	} else if add {
		firstLine = "Project %s (%s) is already registered in Ply workspace %s.\n"
	}
	if _, err := fmt.Fprintf(command.OutOrStdout(), firstLine, result.Project.ID, result.Project.Name, result.Workspace); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(command.OutOrStdout(), "Wrapper: %s\nRepositories:\n", result.Project.Wrapper); err != nil {
		return err
	}
	repositories := append([]workspace.RepoRecord(nil), result.Repos...)
	sort.Slice(repositories, func(i, j int) bool { return repositories[i].ID < repositories[j].ID })
	for _, repository := range repositories {
		state := fmt.Sprintf("git common directory: %s", repository.GitCommonDir)
		if repository.Unavailable != "" {
			state = fmt.Sprintf("%s: %s", repository.Unavailable, repository.Diagnostic)
		}
		category := repository.Category
		if category == "" {
			category = "not set"
		}
		if _, err := fmt.Fprintf(command.OutOrStdout(), "  %s:\n    locator: %s\n    %s\n    category: %s\n", repository.ID, repository.Locator, state, category); err != nil {
			return err
		}
		if len(repository.Parts) > 0 {
			if _, err := io.WriteString(command.OutOrStdout(), "    parts:\n"); err != nil {
				return err
			}
		}
		for _, part := range repository.Parts {
			if _, err := fmt.Fprintf(command.OutOrStdout(), "      %s: %s\n", part.Path, part.Category); err != nil {
				return err
			}
		}
	}
	companions := append([]workspace.ProjectCompanion(nil), result.Project.Companions...)
	sort.Slice(companions, func(i, j int) bool {
		if companions[i].Role != companions[j].Role {
			return companions[i].Role < companions[j].Role
		}
		return companions[i].Locator < companions[j].Locator
	})
	if len(companions) > 0 {
		if _, err := io.WriteString(command.OutOrStdout(), "Companions:\n"); err != nil {
			return err
		}
	}
	for _, companion := range companions {
		repos := ""
		if len(companion.Targets) > 0 {
			ids := make([]string, len(companion.Targets))
			for i, target := range companion.Targets {
				ids[i] = target.String()
			}
			repos = " (repos: " + strings.Join(ids, ", ") + ")"
		}
		if _, err := fmt.Fprintf(command.OutOrStdout(), "  %s: %s%s\n", companion.Role, companion.Locator, repos); err != nil {
			return err
		}
	}
	if len(result.Project.Relations) > 0 {
		if _, err := io.WriteString(command.OutOrStdout(), "Relations:\n"); err != nil {
			return err
		}
	}
	for _, relation := range result.Project.Relations {
		var properties []string
		if relation.Strength != "" {
			properties = append(properties, "strength "+relation.Strength)
		}
		if relation.Label != "" {
			properties = append(properties, "label "+strconv.Quote(relation.Label))
		}
		suffix := ""
		if len(properties) > 0 {
			suffix = " (" + strings.Join(properties, ", ") + ")"
		}
		if _, err := fmt.Fprintf(command.OutOrStdout(), "  %s: %s -> %s%s\n", relation.Type, relation.From, relation.To, suffix); err != nil {
			return err
		}
	}
	if len(result.Project.Groups) > 0 {
		if _, err := io.WriteString(command.OutOrStdout(), "Groups:\n"); err != nil {
			return err
		}
	}
	for _, group := range result.Project.Groups {
		properties := []string{group.Area}
		if group.Kind != "" {
			properties = append(properties, group.Kind)
		}
		if group.Name != "" {
			properties = append(properties, "name "+strconv.Quote(group.Name))
		}
		members := make([]string, len(group.Members))
		for i, n := range group.Members {
			members[i] = n.String()
		}
		if _, err := fmt.Fprintf(command.OutOrStdout(), "  %s (%s): %s\n", group.ID, strings.Join(properties, ", "), strings.Join(members, ", ")); err != nil {
			return err
		}
	}
	return nil
}

func validateProjectFormat(format string) error {
	if format != "text" && format != "json" {
		return workspace.ProjectInvalidArguments("--format must be text or json")
	}
	return nil
}

type removedMember struct {
	workspace.MemberRemoval
	Withdrawals []publication.Withdrawal
}

// withdrawRepoPublications withdraws every path of repo in the publications
// of Project id that still shows a run.
func withdrawRepoPublications(d workspace.Dependencies, id workspace.ProjectID, repo workspace.RepoID) ([]publication.Withdrawal, error) {
	project, _, err := workspace.ResolveDefinedProjectWithRoot(d, id)
	if err != nil {
		return nil, err
	}
	directory, err := project.Data().Publications()
	if err != nil {
		return nil, err
	}
	store := publication.Open(directory)
	shown, err := store.List(publication.Filter{Repo: string(repo), Modules: true})
	if err != nil {
		return nil, err
	}
	var withdrawals []publication.Withdrawal
	for _, v := range shown.Items {
		w, err := store.Withdraw(string(id), v.Repo, v.Publication.Module, v.Category, v.Agent, os.Getenv("PLY_ACTOR"))
		if err != nil {
			return withdrawals, err
		}
		withdrawals = append(withdrawals, w)
	}
	return withdrawals, nil
}
