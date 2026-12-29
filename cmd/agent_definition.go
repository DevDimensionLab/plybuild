package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

// levelList names the levels as "light, standard or expert".
func levelList() string {
	return strings.Join(quota.Levels[:len(quota.Levels)-1], ", ") + " or " + quota.Levels[len(quota.Levels)-1]
}

// Agent values are checked here, not while reading unrelated workspace data.
func validateAgentDefinition(a workspacedef.Agent, p workspacedef.Project) error {
	if !agentregister.NamePattern.MatchString(a.Name) {
		return fmt.Errorf("agent name must match %s", agentregister.NamePattern)
	}
	if a.Space != "" && !agentstart.ValidLabel(a.Space) {
		return fmt.Errorf("space must be a valid Herdr label")
	}
	if strings.TrimSpace(a.Role) == "" || strings.ContainsFunc(a.Role, unicode.IsControl) {
		return fmt.Errorf("agent role must be one nonempty line")
	}
	found := false
	for _, r := range p.Repos {
		found = found || r.ID == a.Repo
	}
	if !found {
		return fmt.Errorf("agent repo %q is not in Project %s", a.Repo, p.ID)
	}
	if !slices.Contains(quota.Levels, a.Work) {
		return fmt.Errorf("agent work %q must be %s", a.Work, levelList())
	}
	if a.Provider != "" && a.Provider != "claude" && a.Provider != "codex" {
		return fmt.Errorf("agent provider must be claude or codex")
	}
	if a.Model != "" && (a.Provider == "" || strings.ContainsFunc(a.Model, unicode.IsControl)) {
		return fmt.Errorf("agent model requires a provider and must be one line")
	}
	if a.Handoff != nil && (a.Handoff.File == "" || (a.Handoff.Form != "status_line" && a.Handoff.Form != "mission")) {
		return fmt.Errorf("handoff requires file and form status_line or mission")
	}
	return nil
}

func agentDefinitions(d workspace.Dependencies) (string, *workspacedef.Definitions, error) {
	observed, err := workspace.ObserveContaining(d)
	if err != nil {
		return "", nil, err
	}
	defs, err := readAgentDefinitions(observed.Root)
	return observed.Root, defs, err
}

func readAgentDefinitions(root string) (*workspacedef.Definitions, error) {
	defs, _, err := workspacedef.Read(root)
	if err == nil && defs == nil {
		err = fmt.Errorf("workspace definitions not found")
	}
	return defs, err
}

// selectAgentProject permits omission only when the workspace has one Project.
func selectAgentProject(defs *workspacedef.Definitions, project string) (*workspacedef.Project, error) {
	if project == "" && len(defs.Projects) == 1 {
		return &defs.Projects[0], nil
	}
	for i := range defs.Projects {
		if defs.Projects[i].ID == project {
			return &defs.Projects[i], nil
		}
	}
	return nil, fmt.Errorf("select a registered Project with --project")
}

func findAgentDefinition(p *workspacedef.Project, name string) (workspacedef.Agent, error) {
	var found *workspacedef.Agent
	for i := range p.Agents {
		if p.Agents[i].Name == name {
			if found != nil {
				return workspacedef.Agent{}, fmt.Errorf("duplicate agent definition %s", name)
			}
			found = &p.Agents[i]
		}
	}
	if found == nil {
		return workspacedef.Agent{}, fmt.Errorf("agent %s not found in Project %s", name, p.ID)
	}
	return *found, nil
}

func newAgentDefinitionCommands(d workspace.Dependencies) []*cobra.Command {
	var project, file string
	define := &cobra.Command{Use: "define --file <definition.json>", Short: "Save an agent definition in the workspace", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		raw, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if _, err = canonicaljson.DecodeStrict(raw); err != nil {
			return err
		}
		var a workspacedef.Agent
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&a); err != nil {
			return err
		}
		root, _, err := agentDefinitions(d)
		if err != nil {
			return err
		}
		result, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
			if project == "" {
				for _, p := range defs.Projects {
					for _, r := range p.Repos {
						if r.ID == a.Repo {
							if project != "" {
								return false, fmt.Errorf("repo is ambiguous; select --project")
							}
							project = p.ID
						}
					}
				}
			}
			p, err := selectAgentProject(defs, project)
			if err != nil {
				return false, err
			}
			if err = validateAgentDefinition(a, *p); err != nil {
				return false, err
			}
			// Names identify receipts and tabs on this machine, across Projects.
			for _, other := range defs.Projects {
				for _, existing := range other.Agents {
					if existing.Name == a.Name && other.ID != p.ID {
						return false, fmt.Errorf("agent name %s is already defined in Project %s", a.Name, other.ID)
					}
				}
			}
			for i, old := range p.Agents {
				if old.Name == a.Name {
					if old.Equal(a) {
						return false, nil
					}
					p.Agents[i].ReplaceDefinition(a)
					return true, nil
				}
			}
			p.Agents = append(p.Agents, a)
			return true, nil
		}, func(workspacedef.Definitions) error { return nil })
		if err != nil {
			return err
		}
		fmt.Fprintf(c.OutOrStdout(), "Agent definition saved (changed: %t). Update Ply on all machines before pushing the workspace file.\n", result.Changed)
		return nil
	}}
	define.Flags().StringVar(&file, "file", "", "agent definition JSON file")
	define.Flags().StringVar(&project, "project", "", "Project ID")
	definition := &cobra.Command{Use: "definition", Short: "Read or remove agent definitions"}
	definition.PersistentFlags().StringVar(&project, "project", "", "Project ID")
	definition.AddCommand(newAgentDefinitionListCommand(d))
	for _, operation := range []string{"show", "remove"} {
		op := operation
		format := "json"
		command := &cobra.Command{Use: op + " <name>", Short: strings.ToUpper(op[:1]) + op[1:] + " agent definitions", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
			if format != "json" {
				return fmt.Errorf("--format %s is not supported; agent definitions have only json", format)
			}
			root, defs, err := agentDefinitions(d)
			if err != nil {
				return err
			}
			p, err := selectNamedAgentProject(defs, project, args[0])
			if err != nil {
				return err
			}
			a, err := findAgentDefinition(p, args[0])
			if err != nil {
				return err
			}
			if op == "show" {
				return writeAssignmentJSON(c.OutOrStdout(), a)
			}
			_, err = workspacedef.Apply(root, func(fresh *workspacedef.Definitions) (bool, error) {
				p, err := selectNamedAgentProject(fresh, project, args[0])
				if err != nil {
					return false, err
				}
				for i, a := range p.Agents {
					if a.Name == args[0] {
						if a.Role == agenttab.RolePlanner {
							store, err := openPlannerStore(root, *p)
							if err != nil {
								return false, err
							}
							if err := store.RemovePlanner(a.Name); err != nil {
								return false, err
							}
						}
						p.Agents = slices.Delete(p.Agents, i, i+1)
						fresh.RemoveProfileMember(a.Name)
						return true, nil
					}
				}
				return false, nil
			}, func(workspacedef.Definitions) error { return nil })
			return err
		}}
		if op != "remove" {
			command.Flags().StringVar(&format, "format", "json", "output format (only json)")
		}
		definition.AddCommand(command)
	}
	return []*cobra.Command{define, definition}
}

func newAgentDefinitionListCommand(d workspace.Dependencies) *cobra.Command {
	var projects []string
	var format string
	command := &cobra.Command{
		Use: "list", Short: "List agent definitions", Args: cobra.NoArgs,
		Long: "Repeat --project to list several Projects in the given order. JSON then has projects, project_outcomes and items, with project_id on each item.",
		RunE: func(c *cobra.Command, _ []string) error {
			if format != "json" {
				return fmt.Errorf("--format %s is not supported; agent definitions have only json", format)
			}
			if problem := repeatedFlagProblem("project", projects); problem != "" {
				return errors.New(problem)
			}
			_, defs, err := agentDefinitions(d)
			if err != nil {
				return err
			}
			if len(projects) == 0 {
				agents := []workspacedef.Agent{}
				for _, p := range defs.Projects {
					agents = append(agents, p.Agents...)
				}
				return writeAssignmentJSON(c.OutOrStdout(), agents)
			}
			type item struct {
				ProjectID string `json:"project_id"`
				workspacedef.Agent
			}
			selected := make([]*workspacedef.Project, 0, len(projects))
			for _, id := range projects {
				p, err := selectAgentProject(defs, id)
				if err != nil {
					return fmt.Errorf("project %s is not registered", id)
				}
				selected = append(selected, p)
			}
			if len(selected) == 1 {
				return writeAssignmentJSON(c.OutOrStdout(), append([]workspacedef.Agent{}, selected[0].Agents...))
			}
			items := []item{}
			outcomes := make([]workspace.ProjectOutcome, 0, len(selected))
			for _, p := range selected {
				err := validateProjectAgentDefinitions(p)
				outcomes = append(outcomes, workspace.NewProjectOutcome(workspace.ProjectID(p.ID), "agent_definition_invalid", err))
				if err != nil {
					continue
				}
				for _, agent := range p.Agents {
					items = append(items, item{p.ID, agent})
				}
			}
			return writeAssignmentJSON(c.OutOrStdout(), struct {
				Projects        []string                   `json:"projects"`
				ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes"`
				Items           []item                     `json:"items"`
			}{projects, outcomes, items})
		},
	}
	command.Flags().StringArrayVar(&projects, "project", nil, "Project ID (repeatable)")
	command.Flags().StringVar(&format, "format", "json", "output format (only json)")
	return command
}

func validateProjectAgentDefinitions(p *workspacedef.Project) error {
	names := map[string]bool{}
	for _, agent := range p.Agents {
		if names[agent.Name] {
			return fmt.Errorf("duplicate agent definition %s", agent.Name)
		}
		if err := validateAgentDefinition(agent, *p); err != nil {
			return fmt.Errorf("agent %s: %w", agent.Name, err)
		}
		names[agent.Name] = true
	}
	return nil
}

func selectNamedAgentProject(defs *workspacedef.Definitions, project, name string) (*workspacedef.Project, error) {
	if project != "" {
		return selectAgentProject(defs, project)
	}
	var found *workspacedef.Project
	for i := range defs.Projects {
		for _, a := range defs.Projects[i].Agents {
			if a.Name == name {
				if found != nil {
					return nil, fmt.Errorf("agent name %s is ambiguous; select --project", name)
				}
				found = &defs.Projects[i]
			}
		}
	}
	if found == nil {
		return nil, fmt.Errorf("agent %s not found", name)
	}
	return found, nil
}

// selectFolderAgent finds the definition whose repo directory is cwd or most
// deeply contains it. Directories are compared by physical identity, so a
// symlink or another spelling of the same directory still matches. cwd is
// physical; a definition whose repo or directory cannot be resolved does not
// stop the lookup.
func selectFolderAgent(root string, defs *workspacedef.Definitions, project, cwd string) (*workspacedef.Project, string, error) {
	projects := defs.Projects
	if project != "" {
		p, err := selectAgentProject(defs, project)
		if err != nil {
			return nil, "", err
		}
		projects = []workspacedef.Project{*p}
	}
	type folderAgent struct {
		project *workspacedef.Project
		name    string
		dir     os.FileInfo
	}
	var agents []folderAgent
	for i := range projects {
		for _, a := range projects[i].Agents {
			for _, r := range projects[i].Repos {
				if r.ID != a.Repo {
					continue
				}
				dir := r.Path
				if !filepath.IsAbs(dir) {
					dir = filepath.Join(root, dir)
				}
				// os.Stat follows symlinks.
				if info, err := os.Stat(dir); err == nil {
					agents = append(agents, folderAgent{&projects[i], a.Name, info})
				}
				break
			}
		}
	}
	var found *workspacedef.Project
	var name, deepest string
	var candidates []string
	for level := cwd; len(candidates) == 0; level = filepath.Dir(level) {
		if info, err := os.Stat(level); err == nil {
			for _, a := range agents {
				if os.SameFile(info, a.dir) {
					found, name, deepest = a.project, a.name, level
					candidates = append(candidates, fmt.Sprintf("%s (Project %s)", a.name, a.project.ID))
				}
			}
		}
		if filepath.Dir(level) == level {
			break
		}
	}
	if len(candidates) == 0 {
		return nil, "", fmt.Errorf("agent_not_found_for_folder: %s", cwd)
	}
	if len(candidates) > 1 {
		return nil, "", fmt.Errorf("agent_ambiguous_for_folder: %s is the repo of %s; start with the name, and --project when needed", deepest, strings.Join(candidates, ", "))
	}
	return found, name, nil
}
