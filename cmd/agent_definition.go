package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"unicode"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

// Agent values are checked here, not while reading unrelated workspace data.
func validateAgentDefinition(a workspacedef.Agent, p workspacedef.Project) error {
	if !agentregister.NamePattern.MatchString(a.Name) {
		return fmt.Errorf("agent name must match %s", agentregister.NamePattern)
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
	if a.Work != "develop" && a.Work != "expert" {
		return fmt.Errorf("agent work must be develop or expert")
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
	defs, _, err := workspacedef.Read(observed.Root)
	if err == nil && defs == nil {
		err = fmt.Errorf("workspace definitions not found")
	}
	return observed.Root, defs, err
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
					p.Agents[i] = a
					return !reflect.DeepEqual(old, a), nil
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
	for _, operation := range []string{"show", "list", "remove"} {
		op := operation
		args := cobra.ExactArgs(1)
		use := op + " <name>"
		if op == "list" {
			args = cobra.NoArgs
			use = op
		}
		definition.AddCommand(&cobra.Command{Use: use, Short: strings.ToUpper(op[:1]) + op[1:] + " agent definitions", Args: args, RunE: func(c *cobra.Command, args []string) error {
			root, defs, err := agentDefinitions(d)
			if err != nil {
				return err
			}
			if op == "list" && project == "" {
				agents := []workspacedef.Agent{}
				for _, p := range defs.Projects {
					agents = append(agents, p.Agents...)
				}
				return writeAssignmentJSON(c.OutOrStdout(), agents)
			}
			var p *workspacedef.Project
			if op == "list" {
				p, err = selectAgentProject(defs, project)
			} else {
				p, err = selectNamedAgentProject(defs, project, args[0])
			}
			if err != nil {
				return err
			}
			if op == "list" {
				return writeAssignmentJSON(c.OutOrStdout(), p.Agents)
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
						p.Agents = append(p.Agents[:i], p.Agents[i+1:]...)
						return true, nil
					}
				}
				return false, nil
			}, func(workspacedef.Definitions) error { return nil })
			return err
		}})
	}
	return []*cobra.Command{define, definition}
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
