package cmd

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// agentChoiceBy is who asked for a choice or start: the named actor, else
// PLY_ACTOR, else this agent session, else unknown.
func agentChoiceBy(actor string) string {
	if by := namedActor(actor); by != "" {
		return by
	}
	if provider, session, err := agentSession(); err == nil {
		return provider + ":" + session
	}
	return taskactor.Unknown
}

// agentChoiceQuota is each assessed provider as the log keeps it.
func agentChoiceQuota(a quota.Assessment) []agentchoice.Quota {
	var out []agentchoice.Quota
	for _, p := range a.Providers {
		q := agentchoice.Quota{Provider: string(p.Source), Selectable: p.Selectable, Code: p.Code, Unknown: p.Unknown}
		if p.Unknown == "" {
			remaining, capacity := p.RemainingPercent, p.CapacityPerDay
			q.RemainingPercent, q.CapacityPerDay = &remaining, &capacity
		}
		out = append(out, q)
	}
	return out
}

// logAgentChoice appends e, at now, to the log of project, or of the Project
// that contains the working directory when project is "". The log never
// stops a choice or a start: a failure is a warning.
func logAgentChoice(d workspace.Dependencies, project string, now time.Time, stderr io.Writer, e agentchoice.Entry) {
	e.At = now.UTC().Format(time.RFC3339)
	err := func() error {
		resolved, err := resolveAssignmentProject(d, project)
		if err != nil {
			return err
		}
		dir, err := resolved.Data().AgentChoice()
		if err != nil {
			return err
		}
		return agentchoice.Append(dir, e)
	}()
	if err != nil {
		fmt.Fprintf(stderr, "warning: the agent choice was not logged: %v\n", err)
	}
}

// agentChoiceText is one entry as "<at> <event> <provider> <model> <effort>"
// or "<at> <event> <code>" for a choice without a model,
// then "for <target>", "level <level>", "by <by>" and ": <reason>" when known.
func agentChoiceText(e agentchoice.Entry) string {
	fields := []string{e.At, e.Event}
	for _, value := range []string{e.Provider, e.Model, e.Effort, e.Code} {
		if value != "" {
			fields = append(fields, value)
		}
	}
	if e.Target != "" {
		fields = append(fields, "for", e.Target)
	}
	if e.Level != "" {
		fields = append(fields, "level", e.Level)
	}
	text := strings.Join(append(fields, "by", e.By), " ")
	if e.Reason != "" {
		text += ": " + e.Reason
	}
	return text
}

func newAgentChooseLogCommand(d workspace.Dependencies) *cobra.Command {
	var project, name, format string
	c := &cobra.Command{
		Use:   "log [--name <name>]",
		Short: "List the logged agent choices and starts of a Project",
		Long: "ply agent choose, ply agent start (also --here and --resume, which makes no new choice), ply workflow goal-start --apply and ply agent assignment log each choice and start in <project wrapper>/data/agent-choice/<UTC day>.jsonl. choose logs in its --project, else the Project that contains the working directory, also a choice that found no model, with its code; a start in the Project of the agent, Task or Assignment. A start is logged when that call started the agent or sent its prompt, also when a later step such as the register write fails; a repeated start of a finished receipt is not. With --here, where the agent replaces Ply, it is logged right before. The log never stops a choice or a start: a failure is a warning.\n" +
			"Without --project the single Project whose wrapper contains the current directory is used. Entries are listed oldest first; --name keeps those asked for by, or starting, that name.\n" +
			"JSON is kind " + agentchoice.Kind + " with project, entries and invalid (files or lines that cannot be read, with file and error). Each entry has at, event (choose, agent_start, goal_start, assignment_start), by, target, level, reason (the agent's), provider, model, effort, choice_reason (Ply's), code (no_provider or no_reviewer, without provider and model, for a choice that found no model) and quota per provider (remaining_percent, capacity_per_day, selectable, code, unknown); fields that are not known are left out. Readers must accept events and fields they do not know.\n" +
			"Text lines are <at> <event> [<provider> <model> <effort> | <code>] [for <target>] [level <level>] by <by>[: <reason>], then invalid <file>: <error>.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("--format must be text or json")
			}
			resolved, err := resolveAssignmentProject(d, project)
			if err != nil {
				return err
			}
			dir, err := resolved.Data().AgentChoice()
			if err != nil {
				return err
			}
			entries, invalid, err := agentchoice.Read(dir, name)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string                   `json:"kind"`
					SchemaVersion int                      `json:"schema_version"`
					Project       workspace.ProjectID      `json:"project"`
					Entries       []agentchoice.Entry      `json:"entries"`
					Invalid       []agentchoice.InvalidLog `json:"invalid"`
				}{agentchoice.Kind, 1, resolved.ID, entries, invalid})
			}
			var out strings.Builder
			for _, e := range entries {
				out.WriteString(agentChoiceText(e) + "\n")
			}
			for _, file := range invalid {
				fmt.Fprintf(&out, "invalid %s: %s\n", file.File, file.Error)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	c.Flags().StringVar(&name, "name", "", "only the entries asked for by, or starting, this name")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}
