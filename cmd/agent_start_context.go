package cmd

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

var rolePlanMarker = regexp.MustCompile(`\bRole plan:[ \t]+(PLAN-[1-9][0-9]*)\b`)

func (p agentStartPlan) ensureWake(d workspace.Dependencies) error {
	if p.definition.Role != agenttab.RolePlanner {
		return nil
	}
	project, err := workspace.ResolveDefinedProject(d, workspace.ProjectID(p.Project))
	if err != nil {
		return err
	}
	jobs, err := loop.Open(p.Project, project.Data())
	if err != nil {
		return err
	}
	return jobs.EnsurePlannerWake(p.Name)
}

func (p agentStartPlan) startupPrompt(needsHello bool) string {
	var prompt strings.Builder
	prompt.WriteString(p.prompt())
	if needsHello {
		prompt.WriteString("\nRun: ply agent hello")
	}
	prompt.WriteString("\nReport working with the ply-agent-status skill.")
	if p.earlierStartUnknown {
		prompt.WriteString("\nAn earlier start may have left a duplicate tab. Check ply agent list, report any duplicate and leave the tabs open.")
	}
	for _, file := range p.definition.Read {
		fmt.Fprintf(&prompt, "\nRead %s", file)
	}
	if h := p.definition.Handoff; h != nil && !slices.Contains(p.definition.Read, h.File) {
		fmt.Fprintf(&prompt, "\nRead %s", h.File)
	}
	if p.definition.Role == agenttab.RolePlanner {
		prompt.WriteString("\nFollow the ply-backlog-review skill at start or with no selected work.")
		if p.directions != "" {
			prompt.WriteString("\nPrioritize by the project's active directions:" + p.directions)
		}
	}
	fmt.Fprintf(&prompt, "\n%s", p.definition.Prompt)
	return prompt.String()
}

func (p agentStartPlan) startRecord() agentregister.Record {
	return agentregister.Record{
		Name: p.Name, Role: p.definition.Role, Project: p.Project, Repo: p.definition.Repo,
		Cwd: p.Cwd, Provider: string(p.Choice.Provider), Model: p.Choice.Model, Effort: p.Choice.Effort,
		Plan: p.rolePlan, QuotaOverride: p.QuotaOverride,
	}
}

func (d agentStartDependencies) registerStarted(record agentregister.Record, receipt agentstart.Receipt, resume bool) error {
	store, err := d.register.store()
	if err != nil {
		return err
	}
	record.StartedByAgent = receipt.StartedByAgent
	return registerAgentStart(store, record, receipt.Session, receipt.Pane, receipt.StartID, resume, receipt.Read)
}

func registerAgentStart(store agentregister.Store, record agentregister.Record, session, pane, startID string, resume, repair bool) error {
	if startID == "" {
		return fmt.Errorf("Ply start has no start ID; use a new start")
	}
	r := record.BindStart(session, pane)
	if repair {
		_, _, err := store.RepairStart(r, startID)
		return err
	}
	_, err := store.RegisterStart(r, resume, startID)
	return err
}
