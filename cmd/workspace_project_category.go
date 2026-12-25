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

	category := &cobra.Command{Use: "repo-category", Short: "Register what a repository is", Long: "Manage the category of a repository in ply-workspace.json: " + workspace.CategoryList() + ". The category says what the repository is, so that an application can plan how to present the repositories of a Project.", Example: "  ply workspace project repo-category set ply --repo ply --category cli"}
	var repo, value string
	set := newProjectChangeCommand("set", "Set the category of a repository", "", "  ply workspace project repo-category set ply --repo ply --category cli", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.SetRepoCategory(d, project, workspace.RepoID(repo), value))
		},
		func() error {
			if err := repoID(repo); err != nil {
				return err
			}
			return workspace.ValidateCategory(value)
		})
	set.Flags().StringVar(&repo, "repo", "", "registered repository ID belonging to the project")
	set.Flags().StringVar(&value, "category", "", "category of the repository: "+workspace.CategoryList())
	_ = set.MarkFlagRequired("repo")
	_ = set.MarkFlagRequired("category")
	category.AddCommand(set)

	part := &cobra.Command{Use: "part", Short: "Register directories of a repository that have a category of their own", Long: "Manage the parts of a repository in ply-workspace.json. A part is a directory of a registered repository with its own category (" + workspace.CategoryList() + "), such as the API contract inside a service. A part is a node beside the repository: relations can start and end in it, written <repo-id>:<path>.", Example: "  ply workspace project part set trainloop --repo trainloop-core --path openapi --category contract"}
	var partRepo, partPath, partCategory string
	partSet := newProjectChangeCommand("set", "Register a part of a repository, or change its category", " The path is relative to the repository and must be a directory there when the repository is cloned.", "  ply workspace project part set trainloop --repo trainloop-core --path openapi --category contract", false,
		func(project workspace.ProjectID) (workspace.ProjectPartRemoval, error) {
			return mutation(workspace.SetProjectPart(d, project, workspace.RepoID(partRepo), partPath, partCategory))
		},
		func() error {
			if err := repoID(partRepo); err != nil {
				return err
			}
			if _, err := workspace.ParsePartPath(partPath); err != nil {
				return err
			}
			return workspace.ValidateCategory(partCategory)
		})
	partSet.Flags().StringVar(&partCategory, "category", "", "category of the part: "+workspace.CategoryList())
	_ = partSet.MarkFlagRequired("category")
	partRemove := newProjectChangeCommand("remove", "Remove a part of a repository and the relations that touch it", " The output lists the removed relations, in JSON as removed_relations.", "  ply workspace project part remove trainloop --repo trainloop-core --path openapi", true,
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

	relation := &cobra.Command{Use: "relation", Short: "Register how the repositories and parts of a Project relate", Long: "Manage the relations of a Project in ply-workspace.json. A relation says that one node is something to another: " + workspace.RelationTypeList() + ". A node is a repository of the Project, written <repo-id>, or a registered part of one, written <repo-id>:<path>.", Example: "  ply workspace project relation add trainloop --type backend --from trainloop-web --to trainloop-core"}
	var relationType, from, to string
	parsed := func() (workspace.ProjectRelation, error) {
		fromNode, err := workspace.ParseProjectNode(from)
		if err != nil {
			return workspace.ProjectRelation{}, err
		}
		toNode, err := workspace.ParseProjectNode(to)
		return workspace.ProjectRelation{Type: relationType, From: fromNode, To: toNode}, err
	}
	relationAdd := newProjectChangeCommand("add", "Add a relation between two nodes of a Project", " Both nodes must be a repository of the Project or a registered part of one.", "  ply workspace project relation add trainloop --type copy_of --from trainloop-web:contract --to trainloop-core:openapi", false,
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
			return workspace.ValidateRelationType(relationType)
		})
	relationRemove := newProjectChangeCommand("remove", "Remove a relation between two nodes of a Project", "", "  ply workspace project relation remove trainloop --type backend --from trainloop-web --to trainloop-core", false,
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
		command.Flags().StringVar(&to, "to", "", "node the relation ends in: <repo-id> or <repo-id>:<path>")
		for _, flag := range []string{"type", "from", "to"} {
			_ = command.MarkFlagRequired(flag)
		}
	}
	relation.AddCommand(relationAdd, relationRemove)
	return []*cobra.Command{category, part, relation}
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
		return writeRemovedRelations(cmd.OutOrStdout(), out.Relations)
	}}
	command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	setProjectFlagErrors(command)
	return command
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
