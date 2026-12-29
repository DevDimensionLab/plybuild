package cmd

import (
	"fmt"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const loopPlannerListKind = "PlyLoopPlannerList@1"

func newLoopPlannerCommand(d workspace.Dependencies) *cobra.Command {
	parent := &cobra.Command{Use: "planner", Short: "Manage automatic work for plan agents", Args: cobra.NoArgs}
	var projects []string
	list := &cobra.Command{
		Use: "list", Short: "List plan agents and their choices", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			rows, err := listLoopPlanners(d, projects)
			if err != nil {
				return err
			}
			return writeAssignmentJSON(c.OutOrStdout(), struct {
				Kind          string         `json:"kind"`
				SchemaVersion int            `json:"schema_version"`
				Planners      []loop.Planner `json:"planners"`
			}{loopPlannerListKind, 1, rows})
		},
	}
	list.Flags().StringArrayVar(&projects, "project", nil, "Project ID (repeatable)")
	var project string
	set := &cobra.Command{
		Use: "set NAME wake|backlog|compact on|off", Short: "Set one choice for a plan agent", Args: cobra.ExactArgs(3),
		RunE: func(c *cobra.Command, args []string) error {
			option := loop.PlannerOption(args[1])
			if !option.Valid() || (args[2] != "on" && args[2] != "off") {
				return fmt.Errorf("choose wake, backlog or compact and set it to on or off")
			}
			row, err := setLoopPlanner(d, project, args[0], option, args[2] == "on")
			if err != nil {
				return err
			}
			return writeAssignmentJSON(c.OutOrStdout(), row)
		},
	}
	set.Flags().StringVar(&project, "project", "", "Project ID")
	for _, command := range []*cobra.Command{list, set} {
		format := command.Flags().String("format", "json", "output format (only json)")
		command.PreRunE = func(*cobra.Command, []string) error {
			if *format != "json" {
				return fmt.Errorf("--format %s is not supported; planner choices have only json", *format)
			}
			return nil
		}
	}
	parent.AddCommand(list, set)
	return parent
}

func listLoopPlanners(d workspace.Dependencies, projects []string) ([]loop.Planner, error) {
	root, defs, err := agentDefinitions(d)
	if err != nil {
		return nil, err
	}
	for _, id := range projects {
		if _, err := selectAgentProject(defs, id); err != nil {
			return nil, fmt.Errorf("project %s is not registered", id)
		}
	}
	choices := newPlannerChoices(root, defs)
	rows := []loop.Planner{}
	for _, project := range defs.Projects {
		if len(projects) != 0 && !slices.Contains(projects, project.ID) {
			continue
		}
		for _, agent := range project.Agents {
			if agent.Role != agenttab.RolePlanner {
				continue
			}
			row, err := choices.planner(project.ID, agent.Name)
			if err != nil {
				return nil, err
			}
			rows = append(rows, row)
		}
	}
	return rows, nil
}

func setLoopPlanner(d workspace.Dependencies, project, name string, option loop.PlannerOption, enabled bool) (loop.Planner, error) {
	ws, err := workspace.ObserveContaining(d)
	if err != nil {
		return loop.Planner{}, err
	}
	var row loop.Planner
	err = workspacedef.WithLock(ws.Root, func() error {
		defs, err := readAgentDefinitions(ws.Root)
		if err != nil {
			return err
		}
		p, err := selectNamedAgentProject(defs, project, name)
		if err != nil {
			return err
		}
		agent, err := findAgentDefinition(p, name)
		if err != nil {
			return err
		}
		if agent.Role != agenttab.RolePlanner {
			return fmt.Errorf("planner_not_found: %s in Project %s", name, p.ID)
		}
		store, err := openPlannerStore(ws.Root, *p)
		if err != nil {
			return err
		}
		row, err = store.SetPlanner(name, option, enabled)
		return err
	})
	return row, err
}

func openPlannerStore(root string, p workspacedef.Project) (loop.Store, error) {
	return loop.Open(p.ID, projectdata.For(p.ID, workspace.ResolveDefinitionPath(root, p.Wrapper)))
}

type plannerChoices struct {
	root      string
	projects  map[string]plannerProject
	overrides map[string]plannerProjectOverrides
}

type plannerProject struct {
	definition workspacedef.Project
	names      map[string]bool
}

type plannerProjectOverrides struct {
	off loop.PlannerOverrides
	err error
}

func readPlannerChoices(d workspace.Dependencies) (plannerChoices, error) {
	ws, err := workspace.ObserveContaining(d)
	if err != nil {
		return plannerChoices{}, err
	}
	defs, _, err := workspacedef.Read(ws.Root)
	return newPlannerChoices(ws.Root, defs), err
}

func newPlannerChoices(root string, defs *workspacedef.Definitions) plannerChoices {
	result := plannerChoices{
		root:      root,
		projects:  make(map[string]plannerProject),
		overrides: make(map[string]plannerProjectOverrides),
	}
	if defs != nil {
		for _, project := range defs.Projects {
			names := make(map[string]bool)
			for _, agent := range project.Agents {
				if agent.Role == agenttab.RolePlanner {
					names[agent.Name] = true
				}
			}
			result.projects[project.ID] = plannerProject{definition: project, names: names}
		}
	}
	return result
}

func (choices plannerChoices) planner(project, name string) (loop.Planner, error) {
	p := choices.projects[project]
	if !p.names[name] {
		return loop.PlannerOverrides(nil).Planner(project, name), nil
	}
	read, found := choices.overrides[project]
	if !found {
		store, err := openPlannerStore(choices.root, p.definition)
		read.err = err
		if err == nil {
			read.off, read.err = store.PlannerOverrides()
		}
		choices.overrides[project] = read
	}
	return read.off.Planner(project, name), read.err
}

func (choices plannerChoices) wakeOwnerProject(records []agentregister.Record, name string) string {
	project := ""
	for _, record := range records {
		if record.Name != name || record.Project == "" {
			continue
		}
		if project != "" && project != record.Project {
			return ""
		}
		project = record.Project
	}
	if project == "" {
		for id, p := range choices.projects {
			if p.names[name] {
				if project != "" {
					return ""
				}
				project = id
			}
		}
	}
	return project
}
