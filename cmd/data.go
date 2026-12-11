package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/datausage"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// dataUsageItem is the size of one category of one Project; Project is nil
// for this machine's own state and the agent temp dirs of the workspace. Only
// the item of an agent temp dir has AgentState, and Agent when its marker
// names one.
type dataUsageItem struct {
	Project    *string `json:"project"`
	Category   string  `json:"category"`
	Bytes      int64   `json:"bytes"`
	Files      int     `json:"files"`
	Agent      string  `json:"agent,omitempty"`
	AgentState string  `json:"agent_state,omitempty"`
}

// The agent_state of an agent temp dir: whether Herdr on the socket of its
// marker lists the terminal, as when the dirs of done agents are removed.
const (
	agentTempPresent = "present"
	agentTempGone    = "gone"
	agentTempUnknown = "unknown"
)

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

// agentTempHerdrBudget bounds all Herdr reads of one run together, the wait
// for their output after a read is ended (agentTempHerdrCleanup) included;
// plyapp-server gives the whole command 10 s.
var agentTempHerdrBudget = 3 * time.Second

const agentTempHerdrCleanup = 250 * time.Millisecond

// agentTempCategory names a file below <workspace root>/.build/tmp: the temp
// dir of an agent by its id, anything else agent-tmp/other.
func agentTempCategory(segments []string) string {
	if len(segments) > 1 && agentTempIDPattern.MatchString(segments[0]) {
		return "agent-tmp/" + segments[0]
	}
	return "agent-tmp/other"
}

// agentTempUsage is one item for each agent temp dir below <workspace
// root>/.build/tmp, also an empty one, and agent-tmp/other for the rest.
func agentTempUsage(ctx context.Context, workspaceRoot string) ([]dataUsageItem, error) {
	tmp := filepath.Join(workspaceRoot, ".build", "tmp")
	entries, err := os.ReadDir(tmp)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, datausage.ErrUnreadable
	}
	counts := map[string]*datausage.Count{}
	for _, entry := range entries {
		if entry.IsDir() && agentTempIDPattern.MatchString(entry.Name()) {
			counts["agent-tmp/"+entry.Name()] = &datausage.Count{}
		}
	}
	if err = datausage.Walk(tmp, agentTempCategory, counts); err != nil {
		return nil, err
	}
	markers := map[string]agentTempMarker{}
	sockets := map[string]bool{}
	for category := range counts {
		if id := strings.TrimPrefix(category, "agent-tmp/"); agentTempIDPattern.MatchString(id) {
			if marker, err := readAgentTempMarker(filepath.Join(tmp, id+".json")); err == nil {
				markers[category] = marker
				sockets[marker.HerdrSocket] = true
			}
		}
	}
	live := herdrTerminals(ctx, sockets)
	items := make([]dataUsageItem, 0, len(counts))
	for category, count := range counts {
		item := dataUsageItem{Category: category, Bytes: count.Bytes, Files: count.Files}
		if id := strings.TrimPrefix(category, "agent-tmp/"); agentTempIDPattern.MatchString(id) {
			item.AgentState = agentTempUnknown
			if marker, ok := markers[category]; ok {
				item.Agent = marker.Agent
				if terminals := live[marker.HerdrSocket]; terminals != nil {
					item.AgentState = agentTempGone
					if terminals[marker.Terminal] {
						item.AgentState = agentTempPresent
					}
				}
			}
		}
		items = append(items, item)
	}
	return items, nil
}

// herdrTerminals asks Herdr on each socket at once, within one budget, for
// the terminals it lists. A socket that is empty or has not answered within
// the budget has none.
func herdrTerminals(ctx context.Context, sockets map[string]bool) map[string]map[string]bool {
	ctx, cancel := context.WithTimeout(ctx, agentTempHerdrBudget-agentTempHerdrCleanup)
	defer cancel()
	live := map[string]map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for socket := range sockets {
		if socket == "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			panes, err := agentwork.HerdrRuntime{Executable: "herdr", Socket: socket}.PanesContext(ctx, agentTempHerdrCleanup)
			if err != nil {
				return
			}
			terminals := map[string]bool{}
			for _, pane := range panes {
				terminals[pane.Terminal] = true
			}
			mu.Lock()
			live[socket] = terminals
			mu.Unlock()
		}()
	}
	wg.Wait()
	return live
}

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

func dataUsage(ctx context.Context, d workspace.Dependencies, only string) (dataUsageReport, error) {
	report := dataUsageReport{Kind: "PlyDataUsage@1", SchemaVersion: 1, Items: []dataUsageItem{}}
	listed, err := dataUsageWorkspace(d, only)
	if err != nil {
		return report, err
	}
	projects := listed.Projects
	addItem := func(item dataUsageItem) {
		report.Items = append(report.Items, item)
		report.Total.Bytes += item.Bytes
		report.Total.Files += item.Files
	}
	add := func(project *string, counts map[string]*datausage.Count) {
		for category, count := range counts {
			addItem(dataUsageItem{Project: project, Category: category, Bytes: count.Bytes, Files: count.Files})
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
		items, err := agentTempUsage(ctx, listed.Workspace)
		if err != nil {
			return report, fmt.Errorf("agent temp dirs: %w", err)
		}
		for _, item := range items {
			addItem(item)
		}
	}
	sort.Slice(report.Items, func(i, j int) bool { return dataUsageBefore(report.Items[i], report.Items[j]) })
	return report, nil
}

// dataUsageProjects is the Project named by only, or every Project of the workspace.
func dataUsageProjects(d workspace.Dependencies, only string) ([]workspace.ProjectRecord, error) {
	listed, err := dataUsageWorkspace(d, only)
	return listed.Projects, err
}

// dataUsageWorkspace is the Project named by only, without the workspace
// root, or every Project of the workspace and its root.
func dataUsageWorkspace(d workspace.Dependencies, only string) (workspace.ProjectListResult, error) {
	if only != "" {
		project, err := resolveAssignmentProject(d, only)
		return workspace.ProjectListResult{Projects: []workspace.ProjectRecord{project}}, err
	}
	return workspace.ListProjects(d)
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
		Short: "Read how much data Ply and its agents have stored",
		Args:  cobra.NoArgs,
		RunE:  func(c *cobra.Command, args []string) error { return c.Help() },
	}
	var project, format string
	usage := &cobra.Command{
		Use:   "usage",
		Short: "Show the bytes and files Ply and its agents have stored, by Project and category",
		Long: "Count every file below the data directory of each Project of the workspace, by category: the data categories Ply owns,\n" +
			"publications by their category (publications/<category>) and other for anything else. Without --project the state of this\n" +
			"machine ($XDG_STATE_HOME/ply) follows with project null, by its first-level name, and so does each agent temp dir in\n" +
			"<workspace root>/.build/tmp as agent-tmp/<id>, also an empty one, with the agent its marker <id>.json names and\n" +
			"agent_state: present or gone when Herdr on the marker's socket lists the agent's terminal or not, unknown without an answer\n" +
			"or a readable marker. Everything else there is agent-tmp/other. Files are measured without following symlinks; total is\n" +
			"the sum of the items. Items name no paths, nothing is removed, and neither Git nor the network is read.",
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
			report, err := dataUsage(cmd.Context(), d, project)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), report)
			}
			return writeDataUsageText(cmd.OutOrStdout(), report)
		},
	}
	usage.Flags().StringVar(&project, "project", "", "only this Project, without the machine state and agent temp dirs")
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
		fmt.Fprintf(&out, "%-12s %-32s %12d bytes %7d files", project, item.Category, item.Bytes, item.Files)
		if item.AgentState != "" {
			agent := item.Agent
			if agent == "" {
				agent = "-"
			}
			fmt.Fprintf(&out, " %-24s %s", agent, item.AgentState)
		}
		out.WriteString("\n")
	}
	fmt.Fprintf(&out, "%-12s %-32s %12d bytes %7d files\n", "total", "", report.Total.Bytes, report.Total.Files)
	_, err := io.WriteString(w, out.String())
	return err
}

func init() {
	RootCmd.AddCommand(newDataCommand(workspace.SystemDependencies()))
}
