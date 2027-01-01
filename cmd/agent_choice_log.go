package cmd

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
		q := agentchoice.Quota{Provider: string(p.Source), Selectable: p.Selectable, Code: p.Code, Unknown: p.Unknown, CountedReserve: p.CountedReserve}
		if p.Unknown == "" {
			remaining, capacity := p.RemainingPercent, p.CapacityPerDay
			q.RemainingPercent, q.CapacityPerDay = &remaining, &capacity
		}
		out = append(out, q)
	}
	return out
}

// agentChoiceDir is the agent choice log of project, or of the Project that
// contains the working directory when project is "".
func agentChoiceDir(d workspace.Dependencies, project string) (workspace.ProjectID, string, error) {
	resolved, err := resolveAssignmentProject(d, project)
	if err != nil {
		return "", "", err
	}
	dir, err := resolved.Data().AgentChoice()
	return resolved.ID, dir, err
}

// startChoice is the choice of ply agent choose in the agent choice log of
// project that a start of provider, model and effort names as choice, or no
// entry when choice is "". It refuses the start when the log does not hold
// choice as a choice, or when the choice has another provider, model or
// effort.
func startChoice(d workspace.Dependencies, project, choice, provider, model, effort string) (agentchoice.Entry, error) {
	if choice == "" {
		return agentchoice.Entry{}, nil
	}
	id, dir, err := agentChoiceDir(d, project)
	if err != nil {
		return agentchoice.Entry{}, err
	}
	entry, found, err := agentchoice.Find(dir, choice)
	switch {
	case err != nil:
		return agentchoice.Entry{}, err
	case !found:
		return agentchoice.Entry{}, fmt.Errorf("agent_choice_unknown: --choice %s is not in the agent choice log of Project %s; give the choice_id ply agent choose gave", choice, id)
	case entry.Event != agentchoice.EventChoose:
		return agentchoice.Entry{}, fmt.Errorf("agent_choice_unknown: --choice %s is event %s, not a choice of ply agent choose", choice, entry.Event)
	}
	if chosen, started := [3]string{entry.Provider, entry.Model, entry.Effort}, [3]string{provider, model, effort}; chosen != started {
		return agentchoice.Entry{}, fmt.Errorf("agent_choice_mismatch: --choice %s chose %s, but the start is %s; start with the choice's provider, model and effort or make a new choice", choice, strings.Join(chosen[:], " "), strings.Join(started[:], " "))
	}
	return entry, nil
}

// logAgentChoice appends e, at now and with a new id, to the log of project,
// or of the Project that contains the working directory when project is "",
// and returns the id, or "" when e was not logged. The log never stops a
// choice or a start: a failure is a warning.
func logAgentChoice(d workspace.Dependencies, project string, now time.Time, stderr io.Writer, e agentchoice.Entry) string {
	e.At, e.ID = now.UTC().Format(time.RFC3339), agentchoice.NewID()
	_, dir, err := agentChoiceDir(d, project)
	if err == nil {
		err = agentchoice.Append(dir, e)
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: the agent choice was not logged: %v\n", err)
		return ""
	}
	return e.ID
}

// agentChoiceText is one entry as "<at> <event> <id> <provider> <model>
// <effort>" or "<at> <event> <id> <code>" for a choice without a model, then
// "for <target>", "level <level>", "choice <choice>", "message <message>",
// "by <by>" and ": <reason>" when known, and its outcome on a line of its own.
func agentChoiceText(e agentchoice.Entry) string {
	fields := []string{e.At, e.Event}
	for _, value := range []string{e.ID, e.Provider, e.Model, e.Effort, e.Code} {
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
	if e.Choice != "" {
		fields = append(fields, "choice", e.Choice)
	}
	if e.Message != "" {
		fields = append(fields, "message", e.Message)
	}
	text := strings.Join(append(fields, "by", e.By), " ")
	if e.Reason != "" {
		text += ": " + e.Reason
	}
	if o := e.Outcome; o != nil {
		fields = []string{"\n  outcome"}
		if o.LevelFit != "" {
			fields = append(fields, "level_fit", o.LevelFit)
		}
		if o.ModelFit != "" {
			fields = append(fields, "model_fit", o.ModelFit)
		}
		text += strings.Join(append(fields, "by", o.By), " ") + ": " + o.Reason
		if o.Evidence != "" {
			text += " (evidence " + o.Evidence + ")"
		}
	}
	return text
}

// agentChoiceSummaryText is one line per level and model of s, in order.
func agentChoiceSummaryText(s agentchoice.Summary) string {
	var out strings.Builder
	for _, group := range []struct {
		name   string
		counts map[string]agentchoice.FitCount
	}{{"level", s.Levels}, {"model", s.Models}} {
		for _, key := range slices.Sorted(maps.Keys(group.counts)) {
			c := group.counts[key]
			fmt.Fprintf(&out, "summary %s %s: low %d ok %d high %d\n", group.name, key, c.Low, c.OK, c.High)
		}
	}
	return out.String()
}

func newAgentChooseLogCommand(d workspace.Dependencies) *cobra.Command {
	var project, name, format string
	var summary bool
	c := &cobra.Command{
		Use:   "log [--name <name>] [--summary]",
		Short: "List the logged agent choices and starts of a Project",
		Long: "ply agent choose, ply agent start (also --here and --resume, which makes no new choice), ply workflow goal-start --apply and ply agent assignment log each choice and start in <project wrapper>/data/agent-choice/<UTC day>.jsonl. choose logs in its --project, else the Project that contains the working directory, also a choice that found no model, with its code; a start in the Project of the agent, Task or Assignment. A start is logged when that call started the agent or sent its prompt, also when a later step such as the register write fails; a repeated start of a finished receipt is not. With --here, where the agent replaces Ply, it is logged right before. The log never stops a choice or a start: a failure is a warning.\n" +
			"ply agent close --when-idle, which ply agent-status set --state done starts for a delegate or reviewer, logs how it ended as event agent_close for the agent (target), with code closed, declined (the agent was left: see ply agent close) or stopped (a check or the wait stopped it) and the text in reason.\n" +
			"A message to an agent closed that way starts its session again (see ply agent message send), logged as event agent_resume for the agent (target) with its provider, model and effort and the message that started it (message).\n" +
			"ply agent choose outcome logs an outcome on a choice or start; all outcomes stay and the latest holds.\n" +
			"Without --project the single Project whose wrapper contains the current directory is used. Entries are listed oldest first; --name keeps those asked for by, or starting, that name, and their outcomes.\n" +
			"JSON is kind " + agentchoice.Kind + " with project, entries and invalid (files or lines that cannot be read, with file and error). Each entry has id (none on entries logged before ids), at, event (choose, agent_start, goal_start, assignment_start, agent_close, agent_resume, outcome), by, target, level, reason (the agent's), provider, model, effort, choice_reason (Ply's), review (true on a choose entry made with --author-provider and --author-model), code (no_provider or no_reviewer, without provider and model, for a choice that found no model; closed, declined or stopped for an agent_close), reason_code (the agent_close reason used by ply agent stop, matching " + agentStopReasonPattern + "), quota per provider (remaining_percent, capacity_per_day, selectable, code, unknown, and counted_reserve: the reserve capacity_per_day counted, as in ply agent choose, null when none or logged before it), choice (the id of the choice a start was made from; a start without a level shows the level of that choice), message (agent_resume only: the Assignment ID of the message that started the session again), seconds (ply agent start only: quota, the quota read and choice; prepare, the temp dirs with removal of those of done agents and the build caches; total, from the command's start until it logged the start, which with --here is right before folder trust and the agent, and in a tab after the agent got its prompt) and outcome (the latest outcome on the entry). An outcome entry has id, at, by, ref (the entry it judges), level_fit and model_fit (low, ok or high), reason and evidence. Fields that are not known are left out. Readers must accept events and fields they do not know.\n" +
			"--summary adds summary: levels (per level) and models (per model) count the latest outcomes' level_fit and model_fit as low, ok and high, with unknown for an entry without a level or model.\n" +
			"Text lines are <at> <event> [<id>] [<provider> <model> <effort> | <code>] [for <target>] [level <level>] [choice <choice>] [message <message>] by <by>[: <reason>], each followed by its latest outcome as   outcome [level_fit <fit>] [model_fit <fit>] by <by>: <reason>[ (evidence <evidence>)]; outcome entries have no line of their own. Then invalid <file>: <error>, and with --summary summary level|model <name>: low <n> ok <n> high <n>.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("--format must be text or json")
			}
			id, dir, err := agentChoiceDir(d, project)
			if err != nil {
				return err
			}
			entries, invalid, err := agentchoice.Read(dir, name)
			if err != nil {
				return err
			}
			var counts *agentchoice.Summary
			if summary {
				s := agentchoice.Summarize(entries)
				counts = &s
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string                   `json:"kind"`
					SchemaVersion int                      `json:"schema_version"`
					Project       workspace.ProjectID      `json:"project"`
					Entries       []agentchoice.Entry      `json:"entries"`
					Invalid       []agentchoice.InvalidLog `json:"invalid"`
					Summary       *agentchoice.Summary     `json:"summary,omitempty"`
				}{agentchoice.Kind, 1, id, entries, invalid, counts})
			}
			var out strings.Builder
			for _, e := range entries {
				if e.Event != agentchoice.EventOutcome {
					out.WriteString(agentChoiceText(e) + "\n")
				}
			}
			for _, file := range invalid {
				fmt.Fprintf(&out, "invalid %s: %s\n", file.File, file.Error)
			}
			if counts != nil {
				out.WriteString(agentChoiceSummaryText(*counts))
			}
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	c.Flags().StringVar(&name, "name", "", "only the entries asked for by, or starting, this name, and their outcomes")
	c.Flags().BoolVar(&summary, "summary", false, "add the count of the latest outcomes per level and model")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

func newAgentChooseOutcomeCommand(readers agentQuotaReaders, d workspace.Dependencies) *cobra.Command {
	var levelFit, modelFit, reason, evidence, project string
	c := &cobra.Command{
		Use:   "outcome <id> [--level-fit low|ok|high] [--model-fit low|ok|high] --reason \"<one line>\" [--evidence <ref>]",
		Short: "Log how a logged choice or start turned out",
		Long: "Log an outcome on the choice or start whose id ply agent choose gave as choice_id or ply agent choose log shows: whether its level (--level-fit) and its model (--model-fit) were too low, ok or too high, at least one of them, with a one-line --reason and an optional --evidence reference such as a Task, Assignment or commit. Entries logged before ids have none and get no outcome.\n" +
			"The outcome is an entry of its own (event outcome) in the same log, in --project or else the Project that contains the working directory. A second outcome on the same entry does not replace the first; the latest holds in ply agent choose log and its --summary. An unknown id or a log that cannot be written is an error.\n" +
			"Text output is outcome <outcome id> on <id>.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if levelFit == "" && modelFit == "" {
				return fmt.Errorf("an outcome needs --level-fit, --model-fit or both")
			}
			for flag, fit := range map[string]string{"level-fit": levelFit, "model-fit": modelFit} {
				if fit != "" && !slices.Contains(agentchoice.Fits, fit) {
					return fmt.Errorf("--%s must be %s", flag, strings.Join(agentchoice.Fits, ", "))
				}
			}
			if err := validChoiceReason(reason); err != nil {
				return err
			}
			if evidence != "" && (strings.ContainsFunc(evidence, unicode.IsControl) || utf8.RuneCountInString(evidence) > maxChoiceReason) {
				return fmt.Errorf("--evidence must be one line of at most %d characters", maxChoiceReason)
			}
			id, dir, err := agentChoiceDir(d, project)
			if err != nil {
				return err
			}
			if _, found, err := agentchoice.Find(dir, args[0]); err != nil {
				return err
			} else if !found {
				return fmt.Errorf("%s is not a choice or start in the agent choice log of Project %s", args[0], id)
			}
			e := agentchoice.Entry{ID: agentchoice.NewID(), At: readers.now().UTC().Format(time.RFC3339), Event: agentchoice.EventOutcome, By: agentChoiceBy(""),
				Ref: args[0], LevelFit: levelFit, ModelFit: modelFit, Reason: reason, Evidence: evidence}
			if err := agentchoice.Append(dir, e); err != nil {
				return fmt.Errorf("the outcome was not logged: %w", err)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "outcome %s on %s\n", e.ID, e.Ref)
			return err
		},
	}
	c.Flags().StringVar(&levelFit, "level-fit", "", "how the level fit the work: "+strings.Join(agentchoice.Fits, ", "))
	c.Flags().StringVar(&modelFit, "model-fit", "", "how the model fit the work: "+strings.Join(agentchoice.Fits, ", "))
	c.Flags().StringVar(&reason, "reason", "", "why, one line (required)")
	c.Flags().StringVar(&evidence, "evidence", "", "reference to the evidence, one line")
	c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	return c
}
