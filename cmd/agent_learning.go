package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentlearning"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

func newAgentLearningCommand(d workspace.Dependencies, now func() time.Time, lockOptions filelock.Options) *cobra.Command {
	var project, format, what, evidence, next string
	var limit int
	command := &cobra.Command{Use: "learning", Short: "Record, read, and remove an agent's learning",
		Long: "Record, read, and remove an agent's learning in <workspace>/agent-data/<project>/<name>/learning/<id>.json. add stores who recorded it as recorded_by, in the form of created_by on a backlog item (see ply backlog --help). add and remove record the learning as material on the ply loop run they belong to (see ply loop runs --help)."}
	command.PersistentFlags().StringVar(&project, "project", "", "Project ID (default: the named agent's Project)")
	command.PersistentFlags().StringVar(&format, "format", "text", "output format (text or json)")
	validate := func(c *cobra.Command, args []string) error {
		if err := cobra.ExactArgs(1)(c, args); err != nil {
			return err
		}
		if !agentregister.NamePattern.MatchString(args[0]) {
			return fmt.Errorf("agent name must match %s", agentregister.NamePattern)
		}
		if format != "text" && format != "json" {
			return fmt.Errorf("--format must be text or json")
		}
		return nil
	}
	var learningProject string
	store := func(name string, writing bool) (agentlearning.Store, error) {
		root, defs, err := agentDefinitions(d)
		if err != nil {
			return agentlearning.Store{}, err
		}
		p, err := selectAgentLearningProject(root, defs, project, name, writing)
		if err != nil {
			return agentlearning.Store{}, err
		}
		if writing {
			if _, err := findAgentDefinition(p, name); err != nil {
				return agentlearning.Store{}, err
			}
		}
		learningProject = p.ID
		s, err := openAgentLearning(root, p.ID, name, now)
		return s.WithLockOptions(lockOptions), err
	}
	add := &cobra.Command{Use: "add <name>", Short: "Record learning for a defined agent", Args: validate, RunE: func(c *cobra.Command, args []string) error {
		s, err := store(args[0], true)
		if err != nil {
			return err
		}
		record, err := s.WithRecorder(writeOrigin(d, systemAbsoluteStateDirectory)).Add(c.ErrOrStderr(), what, evidence, next)
		if err != nil {
			return err
		}
		recordLoopMaterial(d, c.ErrOrStderr(), loop.Material{Effect: loop.Created, Kind: loop.LearningMaterial, Project: learningProject, Agent: args[0], ID: record.ID})
		if format == "json" {
			return writeAssignmentJSON(c.OutOrStdout(), record)
		}
		return writeAgentLearningText(c.OutOrStdout(), record)
	}}
	add.Flags().StringVar(&what, "what", "", "what happened")
	add.Flags().StringVar(&evidence, "evidence", "", "evidence for the observation")
	add.Flags().StringVar(&next, "next", "", "what to do now")
	remove := &cobra.Command{
		Use:   "remove <name> <id>...",
		Short: "Remove learning records for a defined agent",
		Long:  "Remove one or more learning records for a defined agent. If any ID is unknown, no records are removed.",
		Args: func(c *cobra.Command, args []string) error {
			if err := cobra.MinimumNArgs(2)(c, args); err != nil {
				return err
			}
			return validate(c, args[:1])
		},
		RunE: func(c *cobra.Command, args []string) error {
			s, err := store(args[0], true)
			if err != nil {
				return err
			}
			if err := s.Remove(c.ErrOrStderr(), args[1:]); err != nil {
				return err
			}
			var removed []loop.Material
			for _, id := range args[1:] {
				removed = append(removed, loop.Material{Effect: loop.Removed, Kind: loop.LearningMaterial, Project: learningProject, Agent: args[0], ID: id})
			}
			recordLoopMaterial(d, c.ErrOrStderr(), removed...)
			return nil
		},
	}
	list := &cobra.Command{Use: "list <name>", Short: "Read learning, including after the definition is removed", Args: validate, RunE: func(c *cobra.Command, args []string) error {
		s, err := store(args[0], false)
		if err != nil {
			return err
		}
		result, err := s.List(limit)
		if err != nil {
			return err
		}
		if format == "json" {
			return writeAssignmentJSON(c.OutOrStdout(), result)
		}
		return writeAgentLearningList(c.OutOrStdout(), result)
	}}
	list.Flags().IntVar(&limit, "limit", 20, "maximum number of records, newest first")
	show := &cobra.Command{
		Use:   "show <name> <id>",
		Short: "Read one learning record by its ID, including after the definition is removed",
		Args: func(c *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(2)(c, args); err != nil {
				return err
			}
			return validate(c, args[:1])
		},
		RunE: func(c *cobra.Command, args []string) error {
			s, err := store(args[0], false)
			if err != nil {
				return err
			}
			record, err := s.Show(args[1])
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(c.OutOrStdout(), record)
			}
			return writeAgentLearningText(c.OutOrStdout(), record)
		},
	}
	command.AddCommand(add, list, remove, show)
	return command
}

func selectAgentLearningProject(root string, defs *workspacedef.Definitions, project, name string, writing bool) (*workspacedef.Project, error) {
	if writing || project != "" {
		return selectNamedAgentProject(defs, project, name)
	}
	// Definitions retain precedence, including their existing ambiguity error.
	for _, p := range defs.Projects {
		for _, a := range p.Agents {
			if a.Name == name {
				return selectNamedAgentProject(defs, project, name)
			}
		}
	}
	var found *workspacedef.Project
	for i := range defs.Projects {
		p := &defs.Projects[i]
		if err := validateAgentLearningProjectID(p.ID); err != nil {
			return nil, err
		}
		info, err := os.Stat(agentDataDir(root, p.ID, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			if found != nil {
				return nil, fmt.Errorf("agent name %s is ambiguous; select --project", name)
			}
			found = p
		}
	}
	if found == nil {
		return nil, fmt.Errorf("agent %s not found", name)
	}
	return found, nil
}

func validateAgentLearningProjectID(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("project ID must be a single path segment: %q", id)
	}
	return nil
}

func openAgentLearning(root, project, name string, now func() time.Time) (agentlearning.Store, error) {
	if err := validateAgentLearningProjectID(project); err != nil {
		return agentlearning.Store{}, err
	}
	return agentlearning.Open(filepath.Join(agentDataDir(root, project, name), "learning"), now), nil
}

// agentDataDir is the directory of what Ply keeps for one agent of a Project;
// its learning is the only content.
func agentDataDir(root, project, name string) string {
	return filepath.Join(root, "agent-data", project, name)
}

// renameAgentLearning moves the directory of the agent name of project, with
// its learning, to newName and reports whether it moved; without one there is
// nothing to move. Learning under both names is refused with both paths:
// nothing is merged. Without move it only checks.
func renameAgentLearning(root, project, name, newName string, move bool) (bool, error) {
	if err := validateAgentLearningProjectID(project); err != nil {
		return false, err
	}
	from, to := agentDataDir(root, project, name), agentDataDir(root, project, newName)
	if _, err := os.Lstat(from); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if _, err := os.Lstat(to); err == nil {
		return false, fmt.Errorf("agent learning exists under both names, %s and %s; nothing is merged: move or remove one of them", from, to)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if !move {
		return false, nil
	}
	return true, os.Rename(from, to)
}

func writeAgentLearningList(w io.Writer, result agentlearning.ListResult) error {
	for _, record := range result.Items {
		if err := writeAgentLearningText(w, record); err != nil {
			return err
		}
	}
	for _, invalid := range result.Invalid {
		if _, err := fmt.Fprintf(w, "Invalid %s: %s\n", invalid.File, invalid.Error); err != nil {
			return err
		}
	}
	return nil
}

func writeAgentLearningText(w io.Writer, record agentlearning.Record) error {
	_, err := fmt.Fprintf(w, "%s %s\nWhat: %s\nEvidence: %s\nNext: %s\n", record.ID, record.RecordedAt, record.What, record.Evidence, record.Next)
	return err
}
