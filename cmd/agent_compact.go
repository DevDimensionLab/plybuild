package cmd

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	// classNotCompacted is the failure of run when the attempt did not end
	// as compacted.
	classNotCompacted     = "agent_not_compacted"
	agentCompactLogKind   = "PlyAgentCompactLog@1"
	agentCompactLogSchema = 1
)

// compactText is one attempt as "<name> <outcome> [<reason>]", followed by
// "context <before> -> <after>" when either is known.
func compactText(a agentmessage.CompactAttempt) string {
	text := a.Name + " " + a.Outcome
	if a.Reason != "" {
		text += " " + a.Reason
	}
	if a.ContextBefore == nil && a.ContextAfter == nil {
		return text
	}
	percent := func(p *int) string {
		if p == nil {
			return "-"
		}
		return strconv.Itoa(*p) + "%"
	}
	return text + " context " + percent(a.ContextBefore) + " -> " + percent(a.ContextAfter)
}

// newAgentCompactCommand is ply agent compact: run, log and evening.
func newAgentCompactCommand(d agentMessageDependencies) *cobra.Command {
	command := &cobra.Command{
		Use:   "compact",
		Short: "Compact an agent's context by its name, and read the log",
		Long: "Ply types /compact into the agent's terminal through Herdr, under the rules of ply agent message send, and only when the agent is idle or done and its input field is empty.\n" +
			"Every attempt is logged in <project wrapper>/data/agent-compact/<name>.json of the agent's Project, with who asked for it, the context use before and after and the outcome. Ply never tries again by itself.",
		Example: "  ply agent compact run plybuild-plan\n" +
			"  ply agent compact log --project ply --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return assignmentInvalidArguments("unknown compact command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	var format, project, name string
	add := func(c *cobra.Command, positional int) *cobra.Command {
		c.Args = func(cmd *cobra.Command, args []string) error {
			if len(args) != positional {
				return assignmentInvalidArguments(fmt.Sprintf("expected %d positional arguments, got %d", positional, len(args)))
			}
			if format != "text" && format != "json" {
				return assignmentInvalidArguments("--format must be text or json")
			}
			return nil
		}
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		// Flag errors from pflag repeat the raw input, so the detail names only the flag.
		c.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return assignmentInvalidArguments(flagErrorDetail(err)) })
		command.AddCommand(c)
		return c
	}

	add(&cobra.Command{
		Use:   "run <name>",
		Short: "Type /compact once into the terminal of the agent with that name",
		Long: "<name> is the name the agent is registered with (ply agent list); its posts must share one Project of this workspace, which holds the log.\n" +
			"requested_by is owner when no agent session is present, the name this session is registered with (ply agent hello) inside an agent session, or loop:<job> in a run of a ply loop job, with loop_run_id: Ply finds the job from PLY_LOOP_RUN_ID in its run records and refuses an ID that is not a running run whose job holds its run lock.\n" +
			"Ply sends /compact when exactly one live session has the name, Herdr shows it idle or done and its input field is empty or holds only a suggestion, and reads the pane once more right before typing. It reads the context use before (from the relay observation for Claude or the pane for Codex), waits up to 10 minutes, every 2 seconds, until Herdr no longer shows the agent working, and reads it again. A Claude reading after /compact must come from a new relay observation. The after reading counts only when Herdr shows the same session and terminal idle or done right before and after it.\n" +
			"Output is <name> <outcome> [<reason>], followed by context <before> -> <after> when either is known (- for unknown). Outcomes:\n" +
			"  compacted       Herdr saw the agent working on /compact and the context after is lower than before\n" +
			"  not_compacted   nothing was typed: recipient_working (also a working Claude), input_has_text, input_unreadable, recipient_blocked,\n" +
			"                  recipient_state_unknown, recipient_not_running, session_not_bound, recipient_ambiguous, recipient_project_changed,\n" +
			"                  herdr_unavailable, recipient_changed (the pane got another session or terminal before typing), or delivery_in_progress\n" +
			"                  (a delivery or compaction to the name is running; this attempt is not logged)\n" +
			"  unknown         /compact may have been typed: working_not_observed, input_still_has_message, input_unreadable, recipient_blocked,\n" +
			"                  recipient_working, recipient_changed, recipient_state_unknown, herdr_unavailable, timeout, context_not_reduced\n" +
			"                  or context_unreadable\n" +
			"Claude shows ctx 0% right after /compact until its next request. Readers must accept outcomes and reasons they do not know.\n" +
			"run exits with " + classNotCompacted + " when the outcome is not compacted.",
		RunE: func(cmd *cobra.Command, args []string) error {
			records, err := d.records()
			if err != nil {
				return err
			}
			agentProject, _, err := agentmessage.Recipient(records, args[0])
			if err != nil {
				return err
			}
			resolved, err := resolveAssignmentProject(d.register.workspace, agentProject)
			if err != nil {
				return err
			}
			by, err := d.messageSender(records)
			if err != nil {
				return err
			}
			attempt, err := d.compact(resolved, records, by, args[0])
			if err != nil {
				return err
			}
			if format == "json" {
				err = writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Project    workspace.ProjectID         `json:"project"`
					Compaction agentmessage.CompactAttempt `json:"compaction"`
				}{resolved.ID, attempt})
			} else {
				_, err = fmt.Fprintln(cmd.OutOrStdout(), compactText(attempt))
			}
			if err != nil {
				return err
			}
			if attempt.Outcome != agentmessage.OutcomeCompacted {
				return &assignment.Error{Class: classNotCompacted, Detail: compactText(attempt)}
			}
			return nil
		},
	}, 1)

	log := add(&cobra.Command{
		Use:   "log [--name <name>]",
		Short: "List the logged compactions of a Project",
		Long: "Without --project the single Project whose wrapper contains the current directory is used. The attempts of every agent, or of --name, are listed oldest first.\n" +
			"--name must be an agent name as ply agent hello accepts it. Only regular files are read; a link or other entry named <x>.json is listed as invalid.\n" +
			"JSON is kind " + agentCompactLogKind + " with project, attempts and invalid (log files that cannot be read, with file and error). Each attempt has at, finished_at,\n" +
			"requested_by, loop_run_id, name, provider, session, pane, state, context_before, context_after (percent), outcome and reason; fields that are not known are left out.\n" +
			"Text lines are <at> <name> <outcome> [<reason>] [context <before> -> <after>] by <requested_by>, then invalid <file>: <error>.",
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveAssignmentProject(d.register.workspace, project)
			if err != nil {
				return err
			}
			logs, err := resolved.Data().AgentCompact()
			if err != nil {
				return err
			}
			attempts, invalid, err := agentmessage.CompactLog(logs, name)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string                        `json:"kind"`
					SchemaVersion int                           `json:"schema_version"`
					Project       workspace.ProjectID           `json:"project"`
					Attempts      []agentmessage.CompactAttempt `json:"attempts"`
					Invalid       []agentmessage.InvalidLog     `json:"invalid"`
				}{agentCompactLogKind, agentCompactLogSchema, resolved.ID, attempts, invalid})
			}
			var out strings.Builder
			for _, a := range attempts {
				fmt.Fprintf(&out, "%s %s by %s\n", a.At, compactText(a), a.RequestedBy)
			}
			for _, file := range invalid {
				fmt.Fprintf(&out, "invalid %s: %s\n", file.File, file.Error)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	}, 0)
	log.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	log.Flags().StringVar(&name, "name", "", "only the attempts of the agent with this name")
	command.AddCommand(newAgentCompactEveningCommand(d))
	return command
}

func (d agentMessageDependencies) compact(project workspace.ProjectRecord, records []agentregister.Record, by agentRequester, name string) (agentmessage.CompactAttempt, error) {
	assignments, err := project.Data().Assignments()
	if err != nil {
		return agentmessage.CompactAttempt{}, err
	}
	logs, err := project.Data().AgentCompact()
	if err != nil {
		return agentmessage.CompactAttempt{}, err
	}
	store, err := d.register.store()
	if err != nil {
		return agentmessage.CompactAttempt{}, err
	}
	return (agentmessage.Compaction{Dir: logs, Register: store, RequestedBy: by.name, LoopRunID: by.loopRunID, Delivery: agentmessage.Delivery{
		Dir: assignments, Project: string(project.ID), Records: records, Herdr: d.herdr, Now: d.now, Sleep: d.sleep,
	}}).Compact(name)
}
