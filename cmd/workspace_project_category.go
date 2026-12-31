package cmd

import (
	"fmt"
	"io"

	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

// newWorkspaceProjectCategoryCommands are the project commands that say what
// a repository and its parts are and how they relate.
func newWorkspaceProjectCategoryCommands(d workspace.Dependencies) []*cobra.Command {
	mutation := func(out workspace.ProjectMetadataMutation, err error) (workspace.ProjectPartRemoval, error) {
		return workspace.ProjectPartRemoval{ProjectMetadataMutation: out}, err
	}
	repoID := func(repo string) error {
		_, err := workspace.ParseRepoID(repo)
		return err
	}

	category := &cobra.Command{Use: "repo-category", Short: "Register what a repository is", Long: "Manage the category of a repository in ply-workspace.json: " + workspace.CategoryList() + ". A planning repository, one registered as a planning companion of the Project, has none: --category '' removes it, and any other repository needs one. Each has one line on what it is for and whether it is under construction. The category says what the repository is, so that an application can plan how to present the repositories of a Project.", Example: "  ply workspace project repo-category set ply --repo ply --category cli\n  ply workspace project repo-category set ply --repo plyapp-pwa --purpose 'The app on the phone' --under-construction"}
	var repo string
	var repoProperties func() workspacedef.NodeProperties
	set := newProjectChangeCommand("set", "Set the category, purpose or under construction of a repository", " Only the flags given change; give at least one. --category '' removes the category of a planning repository.", "  ply workspace project repo-category set ply --repo ply --category cli --purpose 'The Ply command line'\n  ply workspace project repo-category set ply --repo plyloop --under-construction=false\n  ply workspace project repo-category set ply --repo plyapp-design-plan --category ''", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.SetProjectRepo(d, project, workspace.RepoID(repo), repoProperties()))
		},
		func() error {
			if err := repoID(repo); err != nil {
				return err
			}
			return workspace.ValidateRepoProperties(repoProperties())
		})
	set.Flags().StringVar(&repo, "repo", "", "registered repository ID belonging to the project")
	repoProperties = nodePropertyFlags(set, "repository")
	_ = set.MarkFlagRequired("repo")
	category.AddCommand(set)

	part := &cobra.Command{Use: "part", Short: "Register directories of a repository that have a category of their own", Long: "Manage the parts of a repository in ply-workspace.json. A part is a directory of a registered repository with its own category (" + workspace.CategoryList() + "), such as the API contract inside a service. A part is a node beside the repository: relations can start and end in it, written <repo-id>:<path>.", Example: "  ply workspace project part set trainloop --repo trainloop-core --path openapi --category contract"}
	var partRepo, partPath string
	var partProperties func() workspacedef.NodeProperties
	partSet := newProjectChangeCommand("set", "Register a part of a repository, or change its category, purpose or under construction", " The path is relative to the repository and must be a directory there when the repository is cloned. Only the flags given change; a new part needs --category.", "  ply workspace project part set trainloop --repo trainloop-core --path openapi --category contract --purpose 'The REST API'", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.SetProjectPart(d, project, workspace.RepoID(partRepo), partPath, partProperties()))
		},
		func() error {
			if err := repoID(partRepo); err != nil {
				return err
			}
			if _, err := workspace.ParsePartPath(partPath); err != nil {
				return err
			}
			return workspace.ValidateNodeProperties(partProperties())
		})
	partProperties = nodePropertyFlags(partSet, "part")
	partRemove := newProjectChangeCommand("remove", "Remove a part of a repository and the relations that touch it", " This removes planning targets for the part. A planning companion that loses its last target is unregistered. Its repository and files stay. The output lists the removed relations, in JSON as removed_relations.", "  ply workspace project part remove trainloop --repo trainloop-core --path openapi", true,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return workspace.RemoveProjectPart(d, project, workspace.RepoID(partRepo), partPath)
		},
		func() error {
			if err := repoID(partRepo); err != nil {
				return err
			}
			_, err := workspace.ParsePartPath(partPath)
			return err
		})
	for _, command := range []*cobra.Command{partSet, partRemove} {
		command.Flags().StringVar(&partRepo, "repo", "", "registered repository ID belonging to the project")
		command.Flags().StringVar(&partPath, "path", "", "directory of the part, relative to the repository")
		_ = command.MarkFlagRequired("repo")
		_ = command.MarkFlagRequired("path")
	}
	part.AddCommand(partSet, partRemove)

	relation := &cobra.Command{Use: "relation", Short: "Register how the repositories and parts of a Project relate", Long: "Manage the relations of a Project in ply-workspace.json. A relation joins two nodes with one of the types " + workspace.RelationTypeList() + ", and the type says how --from and --to relate. backend: --to is the backend of --from. contract_for: --from is the contract for --to. client_for: --from is a client for --to. infra_for: --from is infrastructure for --to. copy_of: --from is a copy of --to. runs: --from runs --to. reads: --from reads --to. shows: --from shows --to. tests_with: --from tests with --to. installs: --from installs --to. uses_library: --from uses --to as a library. A node is a repository of the Project, written <repo-id>, or a registered part of one, written <repo-id>:<path>. Use --to-project <id> with --to for a repository or part in another Project. A relation can instead end in an external, a node outside the Project registered with 'ply workspace project external set', given with --to-external <id>. Type, from and to identify a relation; its strength (" + workspace.StrengthList() + ") and label are optional, and project show gives a relation without strength the default of its type: strong for backend, loose for the others.", Example: "  ply workspace project relation add trainloop --type backend --from trainloop-web --to trainloop-core"}
	var relationType, from, strength, label string
	var to, toExternal, toProject givenString
	parsed := func() (workspace.ProjectRelation, error) {
		fromNode, err := workspace.ParseProjectNode(from)
		if err != nil {
			return workspace.ProjectRelation{}, err
		}
		toNode, err := parseRelationEnd(to, toExternal, toProject)
		return workspace.ProjectRelation{Type: relationType, Strength: strength, Label: label, From: fromNode, To: toNode}, err
	}
	relationAdd := newProjectChangeCommand("add", "Add a relation or replace its strength and label", " The relation starts in a repository or registered part of this Project. Give the target with --to, optionally in another Project with --to-project, or use --to-external for a registered external. add gives the whole relation: when the Project has a relation with this type, from and to, its strength and label become those given, and a flag left out means not set.", "  ply workspace project relation add trainloop --type copy_of --from trainloop-web:contract --to trainloop-core:openapi\n  ply workspace project relation add plyapp --type runs --from plyapp-server --to ply --strength strong --label 'ply commands'\n  ply workspace project relation add trip --type reads --from trip-service --to-external maps\n  ply workspace project relation add ply --type installs --from ply-setup --to ply-deps --to-project ply-spin-off", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			r, err := parsed()
			if err != nil {
				return workspace.ProjectPartRemoval{}, err
			}
			return mutation(workspace.AddProjectRelation(d, project, r))
		},
		func() error {
			if _, err := parsed(); err != nil {
				return err
			}
			if err := workspace.ValidateRelationType(relationType); err != nil {
				return err
			}
			return workspace.ValidateRelationProperties(strength, label)
		})
	relationAdd.Flags().StringVar(&strength, "strength", "", "how tightly the relation binds its nodes: "+workspace.StrengthList()+" (default: not set)")
	relationAdd.Flags().StringVar(&label, "label", "", "short text shown with the relation, one line of at most 40 characters (default: not set)")
	relationRemove := newProjectChangeCommand("remove", "Remove a relation by its type, source and target", "", "  ply workspace project relation remove trainloop --type backend --from trainloop-web --to trainloop-core", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			r, err := parsed()
			if err != nil {
				return workspace.ProjectPartRemoval{}, err
			}
			return mutation(workspace.RemoveProjectRelation(d, project, r))
		},
		func() error {
			_, err := parsed()
			return err
		})
	for _, command := range []*cobra.Command{relationAdd, relationRemove} {
		command.Flags().StringVar(&relationType, "type", "", "relation type: "+workspace.RelationTypeList())
		command.Flags().StringVar(&from, "from", "", "node the relation starts in: <repo-id> or <repo-id>:<path>")
		command.Flags().Var(&to, "to", "node the relation ends in: <repo-id> or <repo-id>:<path>")
		command.Flags().Var(&toProject, "to-project", "Project containing the --to repository or part (default: the starting Project)")
		command.Flags().Var(&toExternal, "to-external", "external the relation ends in, in place of --to: <external-id>")
		for _, flag := range []string{"type", "from"} {
			_ = command.MarkFlagRequired(flag)
		}
	}
	relation.AddCommand(relationAdd, relationRemove)

	group := &cobra.Command{Use: "group", Short: "Register groups of the repositories and parts of a Project", Long: "Manage the groups of a Project in ply-workspace.json. A group gathers nodes of the Project under an optional name, in the area " + workspace.GroupAreaList() + ", optionally of the kind " + workspace.GroupKindList() + ". project show gives the groups in the order they were registered, with their members in the order given. A node is a repository of the Project, written <repo-id>, or a registered part of one, written <repo-id>:<path>, and is in at most one group. A group can be under construction.", Example: "  ply workspace project group set plyapp --group plyapp --name plyapp --area system --kind app --member plyapp-pwa --member plyapp-server"}
	var groupID, groupName, groupArea, groupKind string
	var groupMembers []string
	var groupUnderConstruction bool
	parsedGroup := func() (workspace.ProjectGroup, error) {
		g := workspace.ProjectGroup{ID: groupID, Name: groupName, Area: groupArea, Kind: groupKind, UnderConstruction: groupUnderConstruction}
		for _, member := range groupMembers {
			n, err := workspace.ParseProjectNode(member)
			if err != nil {
				return g, err
			}
			g.Members = append(g.Members, n)
		}
		return g, workspace.ValidateGroup(g)
	}
	groupSet := newProjectChangeCommand("set", "Register a group of a Project with its members, or replace it", " set gives the whole group: its members in the order given, and a flag left out means not set. A new group goes last; an existing one keeps its place. Each member must be a repository of the Project or a registered part of one that is in no other group.", "  ply workspace project group set plyapp --group test --name Test --area support --member ply-testkit", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			g, err := parsedGroup()
			if err != nil {
				return workspace.ProjectPartRemoval{}, err
			}
			return mutation(workspace.SetProjectGroup(d, project, g))
		},
		func() error {
			_, err := parsedGroup()
			return err
		})
	groupSet.Flags().StringVar(&groupName, "name", "", "name shown over the group (default: not set, no heading)")
	groupSet.Flags().StringVar(&groupArea, "area", "", "area of the group: "+workspace.GroupAreaList())
	groupSet.Flags().StringVar(&groupKind, "kind", "", "kind of the group: "+workspace.GroupKindList()+" (default: not set)")
	groupSet.Flags().StringArrayVar(&groupMembers, "member", nil, "node of the group, <repo-id> or <repo-id>:<path>; repeat in the order to show")
	groupSet.Flags().BoolVar(&groupUnderConstruction, "under-construction", false, "the group is under construction (default: not)")
	groupRemove := newProjectChangeCommand("remove", "Remove a group of a Project", " Its nodes stay.", "  ply workspace project group remove plyapp --group test", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.RemoveProjectGroup(d, project, groupID))
		},
		func() error {
			return workspace.ValidateIdentifier("group", groupID)
		})
	for _, command := range []*cobra.Command{groupSet, groupRemove} {
		command.Flags().StringVar(&groupID, "group", "", "group ID")
	}
	group.AddCommand(groupSet, groupRemove)

	external := &cobra.Command{Use: "external", Short: "Register nodes outside a Project that its relations end in", Long: "Manage the externals of a Project in ply-workspace.json. An external is a node outside the Project, such as a service of others, with an ID and a name. A relation can end in it, given to 'ply workspace project relation add' as --to-external <id>, but not start in it, and it is in no group. project show gives the externals in the order they were registered.", Example: "  ply workspace project external set trip --external maps --name 'Map service'"}
	var externalID, externalName string
	externalSet := newProjectChangeCommand("set", "Register an external of a Project, or change its name", " A new external goes last; an existing one keeps its place.", "  ply workspace project external set trip --external maps --name 'Map service'", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.SetProjectExternal(d, project, workspace.ProjectExternal{ID: externalID, Name: externalName}))
		},
		func() error {
			return workspace.ValidateExternal(workspace.ProjectExternal{ID: externalID, Name: externalName})
		})
	externalSet.Flags().StringVar(&externalName, "name", "", "name of the external, one line of at most 120 characters")
	externalRemove := newProjectChangeCommand("remove", "Remove an external of a Project", " An external that a relation ends in is refused with the relations; remove them first.", "  ply workspace project external remove trip --external maps", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.RemoveProjectExternal(d, project, externalID))
		},
		func() error {
			return workspace.ValidateIdentifier("external", externalID)
		})
	for _, command := range []*cobra.Command{externalSet, externalRemove} {
		command.Flags().StringVar(&externalID, "external", "", "external ID")
	}
	external.AddCommand(externalSet, externalRemove)

	owner := &cobra.Command{Use: "owner", Short: "Register the agent that keeps the registration of a Project up to date", Long: "Manage the owner of a Project in ply-workspace.json: the name of an agent defined in the Project, which 'ply workspace project refresh --request' asks to bring the registration of the Project up to date. project show gives it as owner of project, null when not set. 'ply agent rename' renames the owner with the agent; when its definition is removed, the owner stays and 'ply workspace repo check' reports project_owner_unknown.", Example: "  ply workspace project owner set ply --agent plybuild-plan"}
	var ownerAgent string
	ownerSet := newProjectChangeCommand("set", "Make an agent defined in a Project its owner", " The agent must have a definition in the Project.", "  ply workspace project owner set ply --agent plybuild-plan", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.SetProjectOwner(d, project, ownerAgent))
		},
		func() error { return nil })
	ownerSet.Flags().StringVar(&ownerAgent, "agent", "", "name of an agent defined in the Project")
	ownerRemove := newProjectChangeCommand("remove", "Remove the owner of a Project", " The agent and its definition stay.", "  ply workspace project owner remove ply", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.RemoveProjectOwner(d, project))
		},
		func() error { return nil })
	owner.AddCommand(ownerSet, ownerRemove)

	knowledge := &cobra.Command{Use: "knowledge", Short: "Register where the curated knowledge of a Project lies", Long: "Manage the knowledge source of a Project in ply-workspace.json: a directory inside one of its repositories, which 'ply intelligence knowledge' searches and gives as source. Only that command checks that the directory exists.", Example: "  ply workspace project knowledge set ply --repo ply-intelligence-plane --path knowledge"}
	var knowledgeRepo, knowledgePath string
	knowledgeSet := newProjectChangeCommand("set", "Point a Project to the directory of its curated knowledge", " The repository must be a member of the Project, and the path relative inside it.", "  ply workspace project knowledge set ply --repo ply-intelligence-plane --path knowledge", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.SetProjectKnowledge(d, project, knowledgeRepo, knowledgePath))
		},
		func() error { return nil })
	knowledgeSet.Flags().StringVar(&knowledgeRepo, "repo", "", "ID of a repository of the Project")
	knowledgeSet.Flags().StringVar(&knowledgePath, "path", "", "directory relative to the repository")
	knowledgeRemove := newProjectChangeCommand("remove", "Remove the knowledge source of a Project", " The directory stays.", "  ply workspace project knowledge remove ply", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.RemoveProjectKnowledge(d, project))
		},
		func() error { return nil })
	knowledge.AddCommand(knowledgeSet, knowledgeRemove)
	return []*cobra.Command{category, part, relation, group, external, owner, knowledge}
}

// nodePropertyFlags adds --category, --purpose and --under-construction to
// command, which sets them on a node of the kind what; the properties it
// returns hold the flags given.
func nodePropertyFlags(command *cobra.Command, what string) func() workspacedef.NodeProperties {
	var category, purpose string
	var underConstruction bool
	flags := command.Flags()
	flags.StringVar(&category, "category", "", "category of the "+what+": "+workspace.CategoryList()+" (default: unchanged)")
	flags.StringVar(&purpose, "purpose", "", "one line on what the "+what+" is for, at most 120 characters; empty removes it (default: unchanged)")
	flags.BoolVar(&underConstruction, "under-construction", false, "the "+what+" is under construction; =false removes it (default: unchanged)")
	return func() workspacedef.NodeProperties {
		var props workspacedef.NodeProperties
		if flags.Changed("category") {
			props.Category = &category
		}
		if flags.Changed("purpose") {
			props.Purpose = &purpose
		}
		if flags.Changed("under-construction") {
			props.UnderConstruction = &underConstruction
		}
		return props
	}
}

// givenString is a string flag that remembers whether it was given, also
// when given empty.
type givenString struct {
	value string
	given bool
}

func (s *givenString) String() string { return s.value }
func (s *givenString) Type() string   { return "string" }
func (s *givenString) Set(value string) error {
	s.value, s.given = value, true
	return nil
}

// parseRelationEnd is the node a relation ends in: the node to, or the
// external toExternal; exactly one of the flags is given, even when empty.
func parseRelationEnd(to, toExternal, toProject givenString) (workspace.ProjectNode, error) {
	switch {
	case toExternal.given && toProject.given:
		return workspace.ProjectNode{}, workspace.ProjectInvalidArguments("--to-project cannot be used with --to-external")
	case to.given && toExternal.given:
		return workspace.ProjectNode{}, workspace.ProjectInvalidArguments("give --to or --to-external, not both")
	case toExternal.given:
		return workspace.ProjectNode{External: toExternal.value}, workspace.ValidateIdentifier("external", toExternal.value)
	case !to.given:
		return workspace.ProjectNode{}, workspace.ProjectInvalidArguments("a relation ends in --to <node> or --to-external <id>")
	}
	node, err := workspace.ParseProjectNode(to.value)
	if err == nil && toProject.given {
		node.Project, err = workspace.ParseProjectID(toProject.value)
	}
	return node, err
}

// newProjectChangeCommand is one change of a Project in ply-workspace.json:
// validate checks the flags before change runs, and the answer is the outcome
// in text or the Project as project show gives it, with changed. The text
// lists the relations the change removed; the JSON has them when
// listsRelations is set. detail, when not empty, starts with a space.
func newProjectChangeCommand(name, short, detail, example string, listsRelations bool, change func(workspace.ProjectID) (workspace.ProjectPartRemoval, error), validate func() error) *cobra.Command {
	var format string
	command := &cobra.Command{Use: name + " <project-id>", Short: short, Long: short + " in ply-workspace.json." + detail + " An unchanged registration writes nothing. JSON output is the Project as 'ply workspace project show' gives it, with changed. No directories or Git state are changed.", Example: example, Args: func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return workspace.ProjectInvalidArguments("expected exactly one Project ID")
		}
		if err := validateProjectFormat(format); err != nil {
			return err
		}
		if _, err := workspace.ParseProjectID(args[0]); err != nil {
			return err
		}
		return validate()
	}, RunE: func(cmd *cobra.Command, args []string) error {
		out, err := change(workspace.ProjectID(args[0]))
		if err != nil {
			return err
		}
		if format == "json" {
			raw, err := workspace.MarshalProjectMetadataMutation(out.ProjectMetadataMutation)
			if listsRelations {
				raw, err = workspace.MarshalProjectPartRemoval(out)
			}
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(append(raw, '\n'))
			return err
		}
		verb := "Updated"
		if !out.Changed {
			verb = "Kept"
		}
		if _, err = fmt.Fprintf(cmd.OutOrStdout(), "%s Project %s metadata in %s.\n", verb, out.Project.ID, workspacedef.File); err != nil {
			return err
		}
		if err := writeRemovedRelations(cmd.OutOrStdout(), out.Relations); err != nil {
			return err
		}
		return writeRemovedGroupMembers(cmd.OutOrStdout(), out.Members)
	}}
	command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	setProjectFlagErrors(command)
	return command
}

// writeRemovedGroupMembers lists the group members a removal took with it.
func writeRemovedGroupMembers(w io.Writer, members []workspace.ProjectGroupMember) error {
	for _, member := range members {
		if _, err := fmt.Fprintf(w, "Removed group member %s: %s\n", member.Group, member.Node); err != nil {
			return err
		}
	}
	return nil
}

// writeRemovedRelations lists the relations a removal took with it.
func writeRemovedRelations(w io.Writer, relations []workspace.ProjectRelation) error {
	for _, relation := range relations {
		if _, err := fmt.Fprintf(w, "Removed relation %s: %s -> %s\n", relation.Type, relation.From, relation.To); err != nil {
			return err
		}
	}
	return nil
}
