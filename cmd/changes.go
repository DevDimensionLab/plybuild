package cmd

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/storechange"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	changesKind          = "PlyChanges@1"
	changesSchemaVersion = 1
)

type changedProject struct {
	ProjectID   workspace.ProjectID `json:"project_id"`
	Assignment  string              `json:"assignment"`
	Publication string              `json:"publication"`
	HumanInput  string              `json:"human_input"`
}

type changesResult struct {
	Kind            string                     `json:"kind"`
	SchemaVersion   int                        `json:"schema_version"`
	Projects        []workspace.ProjectID      `json:"projects"`
	Changes         []changedProject           `json:"changes"`
	ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes"`
}

func newChangesCommand(d workspace.Dependencies) *cobra.Command {
	var projects []string
	var format string
	command := &cobra.Command{
		Use:   "changes --format json [--project <id>]...",
		Short: "Read the change markers for Project stores",
		Long: "Read the assignment, publication and human input change markers. Compare markers for equality within the same Project and store. " +
			"A Project or store without a marker needs a full read. Only a periodic full read detects changes if a marker file is deleted or restored and its marker repeats a previously seen value. " +
			"Without --project, use the Project containing the current directory.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "json" {
				return fmt.Errorf("changes_invalid_arguments: --format must be json")
			}
			if problem := repeatedFlagProblem("project", projects); problem != "" {
				return workspace.ProjectInvalidArguments(problem)
			}
			selected, root, err := workspace.ResolveDefinedProjectsWithRoot(d, projects)
			if err != nil {
				return err
			}
			result := changesResult{
				Kind:            changesKind,
				SchemaVersion:   changesSchemaVersion,
				Projects:        make([]workspace.ProjectID, 0, len(selected)),
				Changes:         make([]changedProject, 0, len(selected)),
				ProjectOutcomes: make([]workspace.ProjectOutcome, 0, len(selected)),
			}
			for _, project := range selected {
				markers, err := readProjectChanges(project, root)
				result.Projects = append(result.Projects, project.ID)
				result.ProjectOutcomes = append(result.ProjectOutcomes, workspace.NewProjectOutcome(project.ID, "", err))
				if err == nil {
					result.Changes = append(result.Changes, markers)
				}
			}
			return writeAssignmentJSON(cmd.OutOrStdout(), result)
		},
	}
	command.Flags().StringArrayVar(&projects, "project", nil, "Project ID (repeatable)")
	command.Flags().StringVar(&format, "format", "", "output format (json)")
	return command
}

func readProjectChanges(project workspace.ProjectRecord, root string) (changedProject, error) {
	data := project.Data()
	work, err := project.Work(root)
	if err != nil {
		return changedProject{}, err
	}
	out := changedProject{ProjectID: project.ID}
	humanInput := func() (string, error) { return work.HumanInput(), nil }
	for _, store := range []struct {
		name string
		dir  func() (string, error)
		mark *string
	}{
		{"assignment", data.Assignments, &out.Assignment},
		{"publication", data.Publications, &out.Publication},
		{"human_input", humanInput, &out.HumanInput},
	} {
		dir, err := store.dir()
		if err != nil {
			return changedProject{}, err
		}
		*store.mark, err = storechange.Read(dir)
		if err != nil {
			return changedProject{}, fmt.Errorf("changes_io_error: cannot read %s marker for project %s: %w", store.name, project.ID, err)
		}
	}
	return out, nil
}

func init() {
	RootCmd.AddCommand(newChangesCommand(workspace.SystemDependencies()))
}
