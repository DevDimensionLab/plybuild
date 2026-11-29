package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/datausage"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// dataUsageItem is the size of one category of one Project; Project is nil
// for this machine's own state.
type dataUsageItem struct {
	Project  *string `json:"project"`
	Category string  `json:"category"`
	Bytes    int64   `json:"bytes"`
	Files    int     `json:"files"`
}

type dataUsageTotal struct {
	Bytes int64 `json:"bytes"`
	Files int   `json:"files"`
}

type dataUsageReport struct {
	Kind          string          `json:"kind"`
	SchemaVersion int             `json:"schema_version"`
	Total         dataUsageTotal  `json:"total"`
	Items         []dataUsageItem `json:"items"`
}

// projectDataCategory names a file below a Project's data directory.
func projectDataCategory(segments []string) string {
	switch {
	case len(segments) < 2 || !slices.Contains(projectdata.Categories, segments[0]):
		return "other"
	case segments[0] != "publications":
		return segments[0]
	}
	if category := publication.CategoryOf(segments[1:]); category != "" {
		return "publications/" + category
	}
	return "publications"
}

// stateDataCategory names a file below $XDG_STATE_HOME/ply by its first segment.
func stateDataCategory(segments []string) string { return strings.TrimSuffix(segments[0], ".lock") }

// plyStateDir is $XDG_STATE_HOME/ply, by default ~/.local/state/ply.
func plyStateDir() (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "ply"), nil
}

func dataUsage(d workspace.Dependencies, only string) (dataUsageReport, error) {
	report := dataUsageReport{Kind: "PlyDataUsage@1", SchemaVersion: 1, Items: []dataUsageItem{}}
	projects, err := dataUsageProjects(d, only)
	if err != nil {
		return report, err
	}
	add := func(project *string, counts map[string]*datausage.Count) {
		for category, count := range counts {
			report.Items = append(report.Items, dataUsageItem{Project: project, Category: category, Bytes: count.Bytes, Files: count.Files})
			report.Total.Bytes += count.Bytes
			report.Total.Files += count.Files
		}
	}
	for _, project := range projects {
		root, err := project.Data().Root()
		if err != nil {
			return report, err
		}
		counts := map[string]*datausage.Count{}
		if err := datausage.Walk(root, projectDataCategory, counts); err != nil {
			return report, fmt.Errorf("project %s: %w", project.ID, err)
		}
		id := string(project.ID)
		add(&id, counts)
	}
	if only == "" {
		state, err := plyStateDir()
		if err != nil {
			return report, err
		}
		counts := map[string]*datausage.Count{}
		if err := datausage.Walk(state, stateDataCategory, counts); err != nil {
			return report, fmt.Errorf("machine state: %w", err)
		}
		add(nil, counts)
	}
	sort.Slice(report.Items, func(i, j int) bool { return dataUsageBefore(report.Items[i], report.Items[j]) })
	return report, nil
}

// dataUsageProjects is the Project named by only, or every Project of the workspace.
func dataUsageProjects(d workspace.Dependencies, only string) ([]workspace.ProjectRecord, error) {
	if only != "" {
		project, err := resolveAssignmentProject(d, only)
		return []workspace.ProjectRecord{project}, err
	}
	listed, err := workspace.ListProjects(d)
	return listed.Projects, err
}

// dataUsageBefore orders items by Project, the machine state last, then category.
func dataUsageBefore(a, b dataUsageItem) bool {
	if (a.Project == nil) != (b.Project == nil) {
		return b.Project == nil
	}
	if a.Project != nil && *a.Project != *b.Project {
		return *a.Project < *b.Project
	}
	return a.Category < b.Category
}

func newDataCommand(d workspace.Dependencies) *cobra.Command {
	command := &cobra.Command{
		Use:   "data",
		Short: "Read how much data Ply has stored",
		Args:  cobra.NoArgs,
		RunE:  func(c *cobra.Command, args []string) error { return c.Help() },
	}
	var project, format string
	usage := &cobra.Command{
		Use:   "usage",
		Short: "Show the bytes and files Ply has stored, by Project and category",
		Long: "Count every file below the data directory of each Project of the workspace, by category: the data categories Ply owns,\n" +
			"publications by their category (publications/<category>) and other for anything else. Without --project the state of this\n" +
			"machine ($XDG_STATE_HOME/ply) follows with project null, by its first-level name. Files are measured without following\n" +
			"symlinks; total is the sum of the items. No paths are shown, and neither Git nor the network is read.",
		Example: "  ply data usage --format json\n  ply data usage --project ply",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return errors.New("expected no positional arguments")
			}
			if format != "text" && format != "json" {
				return errors.New("--format must be text or json")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			report, err := dataUsage(d, project)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), report)
			}
			return writeDataUsageText(cmd.OutOrStdout(), report)
		},
	}
	usage.Flags().StringVar(&project, "project", "", "only this Project, without the machine state")
	usage.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	command.AddCommand(usage)
	return command
}

func writeDataUsageText(w io.Writer, report dataUsageReport) error {
	var out strings.Builder
	for _, item := range report.Items {
		project := "(machine)"
		if item.Project != nil {
			project = *item.Project
		}
		fmt.Fprintf(&out, "%-12s %-32s %12d bytes %7d files\n", project, item.Category, item.Bytes, item.Files)
	}
	fmt.Fprintf(&out, "%-12s %-32s %12d bytes %7d files\n", "total", "", report.Total.Bytes, report.Total.Files)
	_, err := io.WriteString(w, out.String())
	return err
}

func init() {
	RootCmd.AddCommand(newDataCommand(workspace.SystemDependencies()))
}
