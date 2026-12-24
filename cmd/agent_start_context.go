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

// launchedAgent binds launch metadata to the observed session and pane.
func launchedAgent(session, pane string, record agentregister.Record) agentregister.Record {
	record.Actor = record.Provider + ":" + session
	record.RegisteredPane = pane
	record.StartedBy = agentregister.StartedByPly
	return record
}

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
		// Role is free text. Single-quote it when it is not a simple name.
		role := p.definition.Role
		if !agentregister.NamePattern.MatchString(role) {
			role = "'" + strings.ReplaceAll(role, "'", "'\\''") + "'"
		}
		fmt.Fprintf(&prompt, "\nRun: ply agent hello --name %s --role %s --project %s --repo %s", p.Name, role, p.Project, p.definition.Repo)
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
	}
	fmt.Fprintf(&prompt, "\n%s", p.definition.Prompt)
	return prompt.String()
}

// Learning is read afresh for a start or resume, independently of the
// definition and role plan to which the receipt binds.
func (p agentStartPlan) readLearning() (string, error) {
	var prompt strings.Builder
	store, err := openAgentLearning(p.root, p.Project, p.Name, nil)
	if err != nil {
		return "", err
	}
	learning, err := store.List(500)
	if err != nil {
		return "", err
	}
	if len(learning.Items)+len(learning.Invalid) > 0 {
		prompt.WriteString("\nLearning:\n")
		if err := writeAgentLearningList(&prompt, learning); err != nil {
			return "", err
		}
	}
	return prompt.String(), nil
}

func (d agentStartDependencies) registerStarted(p agentStartPlan, receipt agentstart.Receipt, resume bool) error {
	store, err := d.register.store()
	if err != nil {
		return err
	}
	r := launchedAgent(receipt.Session, receipt.Pane, agentregister.Record{
		Name: p.Name, Role: p.definition.Role, Project: p.Project, Repo: p.definition.Repo,
		Cwd: p.Cwd, Provider: string(p.Choice.Provider), Model: p.Choice.Model, Effort: p.Choice.Effort,
		Plan: p.rolePlan, QuotaOverride: p.QuotaOverride, StartedByAgent: receipt.StartedByAgent,
	})
	if receipt.Read {
		_, _, err = store.RepairStart(r)
		return err
	}
	_, err = store.RegisterStart(r, resume)
	return err
}
