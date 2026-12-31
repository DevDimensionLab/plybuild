package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	eveningSender = "loop:compact-evening"
	eveningRef    = agentmessage.CompactionPreparationRef
	eveningTitle  = "Forbered komprimering: skriv det du har lært"
	eveningText   = "Skriv det du har lært etter skillen ply-agent-self-learning, og si fra at du er klar for " +
		"komprimering ved å markere denne meldingen done (ply assignment done). Ply komprimerer deg " +
		"etterpå når du er ledig.\n"
	// Leave up to ten minutes for a compaction in the fourteen-minute job.
	eveningStartWindow   = 4 * time.Minute
	eveningPoll          = 5 * time.Second
	eveningThreshold     = 40
	eveningLow           = 20
	eveningIdleFor       = 30 * time.Minute
	compactionInProgress = "compaction_in_progress"
	alreadyCompacted     = "already_compacted"
	workInProgress       = "work_in_progress"
)

type eveningAgentResult struct {
	Name               string `json:"name"`
	Project            string `json:"project,omitempty"`
	Outcome            string `json:"outcome"`
	Reason             string `json:"reason,omitempty"`
	Message            string `json:"message,omitempty"`
	ContextUsedPercent *int   `json:"context_used_percent,omitempty"`
	StillMinutes       *int   `json:"still_minutes,omitempty"`
	pane, actor        string
	preparation        *loop.Delivery
}

type eveningReport struct {
	Agents []eveningAgentResult `json:"agents"`
	Counts map[string]int       `json:"counts"`
}

func (report eveningReport) write(out io.Writer, format string) error {
	if format == "json" {
		return writeAssignmentJSON(out, report)
	}
	var text strings.Builder
	for _, row := range report.Agents {
		fmt.Fprintf(&text, "%s: %s", row.Name, row.Outcome)
		for _, detail := range []string{row.Reason, row.Message} {
			if detail != "" {
				fmt.Fprintf(&text, " %s", detail)
			}
		}
		if row.ContextUsedPercent != nil {
			fmt.Fprintf(&text, " context %d%%", *row.ContextUsedPercent)
		}
		if row.StillMinutes != nil {
			fmt.Fprintf(&text, " still %d min", *row.StillMinutes)
		}
		fmt.Fprintln(&text)
	}
	fmt.Fprintf(&text, "sent %d, stored %d, compacted %d, skipped %d, would_send %d, would_compact %d, errors %d\n",
		report.Counts["sent"], report.Counts["stored"], report.Counts["compacted"], report.Counts["skipped"],
		report.Counts["would_send"], report.Counts["would_compact"], report.Counts["error"])
	_, err := io.WriteString(out, text.String())
	return err
}

// eveningRule says which idle or done agents get the preparation message:
// context use at least threshold, or at least low after a Ply status post
// unchanged for idleFor (owner 2026-12-19, ASSIGNMENT-3586).
type eveningRule struct {
	threshold, low int
	idleFor        time.Duration
}

func newAgentCompactEveningCommand(d agentMessageDependencies) *cobra.Command {
	var dryRun bool
	var rule eveningRule
	var format string
	command := &cobra.Command{
		Use:   "evening",
		Short: "Ask idle agents to prepare, then compact agents whose preparation is done",
		Long: "Send a preparation message to each uniquely named live agent that is idle or done and has used at least --threshold percent of its context,\n" +
			"or at least --low-threshold percent when it has been still for --idle-for: its Ply status (status.reported_at in ply agent list) was last\n" +
			"set at least --idle-for ago. Ply sets it when the agent reports and when a message is delivered. An agent without a status gets only --threshold.\n" +
			"Count the latest compaction preparation sent today (Europe/Oslo), including preparations sent by wake jobs. A stored message counts even if delivery did not succeed.\n" +
			"When that message is done, try to compact the agent within the first four minutes of this command. An earlier attempt since the message allows a retry only if it logged not_compacted.\n" +
			"Requires a running Ply loop job through PLY_LOOP_RUN_ID. --dry-run can also run outside a loop, using loop:compact-evening for history and making no changes.\n" +
			"Context is read as in ply agent list.\n" +
			"An agent with a completed preparation and known context below 20 percent is skipped as already_compacted.\n" +
			"Agents without one registered repo are skipped as no_repo. Text prints one outcome per agent and totals. JSON contains agents and counts. A skipped agent or a stored message awaiting delivery does not fail the run.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return assignmentInvalidArguments("expected no positional arguments")
			}
			if rule.threshold < 0 || rule.threshold > 100 {
				return assignmentInvalidArguments("--threshold must be between 0 and 100")
			}
			if rule.low < 0 || rule.low > 100 {
				return assignmentInvalidArguments("--low-threshold must be between 0 and 100")
			}
			if rule.low > rule.threshold {
				return assignmentInvalidArguments("--low-threshold must not be above --threshold")
			}
			if rule.idleFor <= 0 {
				return assignmentInvalidArguments("--idle-for must be above zero")
			}
			if format != "text" && format != "json" {
				return assignmentInvalidArguments("--format must be text or json")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return d.compactEvening(cmd.OutOrStdout(), cmd.ErrOrStderr(), rule, dryRun, format)
		},
	}
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return assignmentInvalidArguments(flagErrorDetail(err)) })
	command.Flags().IntVar(&rule.threshold, "threshold", eveningThreshold, "minimum context use in percent for sending a preparation message")
	command.Flags().IntVar(&rule.low, "low-threshold", eveningLow, "minimum context use in percent for sending a preparation message to a still agent")
	command.Flags().DurationVar(&rule.idleFor, "idle-for", eveningIdleFor, "how long the agent's Ply status must be unchanged for --low-threshold")
	command.Flags().BoolVar(&dryRun, "dry-run", false, "report what would happen without storing messages or compacting")
	command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return command
}

func (d agentMessageDependencies) compactEvening(stdout, stderr io.Writer, rule eveningRule, dryRun bool, format string) error {
	started := d.now()
	by := agentRequester{name: eveningSender}
	if os.Getenv(loop.RunIDEnv) != "" {
		var err error
		by, err = d.requester(nil)
		if err != nil {
			return err
		}
	} else if !dryRun {
		return assignmentInvalidArguments(loop.RunIDEnv + " is required outside --dry-run")
	}
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		return err
	}
	store, err := d.register.store()
	if err != nil {
		return err
	}
	records, invalid, err := store.List()
	if err != nil {
		return err
	}
	if len(invalid) > 0 {
		return fmt.Errorf("read agent register: %s: %s", invalid[0].File, invalid[0].Error)
	}

	statuses, err := d.register.readEveningStatuses(records)
	if err != nil {
		return err
	}

	reading := d.register.readHerdr()
	if !reading.listed {
		return fmt.Errorf("list Herdr agents: %s", reading.err)
	}
	reading.readContexts(d.register.herdr)
	herdr := reading.registerWithClaudeContext(store, records, started)
	bindings := agentregister.Bind(records, herdr.Agents)
	report := eveningReport{Agents: []eveningAgentResult{}, Counts: map[string]int{
		"sent": 0, "stored": 0, "compacted": 0, "skipped": 0, "would_send": 0, "would_compact": 0, "error": 0,
	}}
	choices, err := readPlannerChoices(d.register.workspace)
	if err != nil {
		return err
	}
	history := make(map[string]eveningHistory)
	seen := make(map[string]bool)
	var failures []error
	for _, agent := range agentregister.Merge(records, herdr, statuses, nil) {
		if agent.Name == "" || agent.Observed.Pane == "" || seen[agent.Name] {
			continue
		}
		seen[agent.Name] = true
		row := eveningAgentResult{Name: agent.Name, Project: agent.Project, ContextUsedPercent: agent.Observed.ContextUsedPercent}
		if slices.Contains(agent.Deviations, agentregister.DeviationDuplicateName) || len(bindings[agent.Actor].Indexes) > 1 {
			row.Outcome, row.Reason = "skipped", "several_live_sessions"
			row.Project, row.ContextUsedPercent = "", nil
		} else {
			planner, err := choices.planner(agent.Project, agent.Name)
			switch reason := planner.CompactionSkip(); {
			case err != nil:
			case reason != "":
				row.Outcome, row.Reason = "skipped", reason
			default:
				project, found := history[agent.Project]
				if !found {
					project = d.readEveningHistory(agent.Project, by.name, started.In(oslo))
					history[agent.Project] = project
				}
				err = project.err
				if err == nil {
					err = d.processEveningAgent(stderr, records, by, started, rule, dryRun, project, agent, &row)
				}
			}
			if err != nil {
				row.Outcome, row.Reason = "error", err.Error()
				failures = append(failures, fmt.Errorf("%s: %w", agent.Name, err))
			}
		}
		report.Agents = append(report.Agents, row)
	}
	if !dryRun {
		failures = append(failures, d.waitEveningPreparations(store, records, by, started, history, reading, report.Agents)...)
	}
	for _, row := range report.Agents {
		report.Counts[row.Outcome]++
	}
	return errors.Join(report.write(stdout, format), errors.Join(failures...))
}

func (d agentMessageDependencies) waitEveningPreparations(store agentregister.Store, records []agentregister.Record, by agentRequester, started time.Time, history map[string]eveningHistory, reading *agentHerdrReading, rows []eveningAgentResult) []error {
	deadline := started.Add(eveningStartWindow)
	var failures []error
	for {
		pending := false
		var choices plannerChoices
		for i := range rows {
			row := &rows[i]
			if row.Outcome != "sent" && row.Outcome != "stored" {
				continue
			}
			if choices.projects == nil {
				var err error
				choices, err = readPlannerChoices(d.register.workspace)
				if err != nil {
					return append(failures, err)
				}
			}
			planner, err := choices.planner(row.Project, row.Name)
			if err != nil {
				row.Outcome, row.Reason = "error", err.Error()
				failures = append(failures, fmt.Errorf("%s: %w", row.Name, err))
				continue
			}
			if reason := planner.CompactionSkip(); reason != "" {
				row.Outcome, row.Reason = "skipped", reason
				continue
			}
			project := history[row.Project]
			state, err := project.store.Lifecycle(row.Message)
			switch {
			case err == nil && state.State == assignment.StateDone:
				row.Outcome, row.Reason = "skipped", ""
				var message assignment.Assignment
				message, err = project.store.Read(row.Message)
				if err == nil {
					row.ContextUsedPercent = reading.readPaneContext(d.register.herdr, store, d.now(), row.actor, row.pane)
					err = d.compactPreparedEveningAgent(project, records, by, started, false, message.CreatedAt, row)
				}
			case err == nil && d.now().Before(deadline):
				pending = true
			case err == nil:
				row.Outcome, row.Reason = "skipped", "preparation_pending"
			}
			if err != nil {
				row.Outcome, row.Reason = "error", err.Error()
				failures = append(failures, fmt.Errorf("%s: %w", row.Name, err))
			}
		}
		if !pending {
			return failures
		}
		if remaining := deadline.Sub(d.now()); remaining > 0 {
			d.sleep(min(eveningPoll, remaining))
		}
	}
}

// readEveningStatuses reads the status posts as ply agent list does.
func (d agentRegisterDependencies) readEveningStatuses(records []agentregister.Record) (map[string]agentregister.Status, error) {
	found, err := d.readWorkspace()
	if err != nil {
		return nil, err
	}
	var posts []agentregister.Status
	for _, project := range found.projects {
		read, unreadable, err := agentStatusPosts(project)
		if err != nil {
			return nil, err
		}
		if len(unreadable) > 0 {
			return nil, fmt.Errorf("read agent status in %s: %s: %s", project.ID, unreadable[0].File, unreadable[0].Error)
		}
		posts = append(posts, read...)
	}
	return agentStatuses(records, posts), nil
}

// stillFor is how long the agent's status post has been unchanged at now, or
// nil without a post.
func stillFor(agent agentregister.Agent, now time.Time) (*time.Duration, error) {
	if agent.Status == nil {
		return nil, nil
	}
	reported, err := time.Parse(time.RFC3339, agent.Status.ReportedAt)
	if err != nil {
		return nil, fmt.Errorf("invalid status timestamp: %w", err)
	}
	still := now.Sub(reported)
	return &still, nil
}

type eveningHistory struct {
	project                 workspace.ProjectRecord
	store                   assignment.Store
	day                     time.Time
	messages                map[string]assignment.ViewItem
	err                     error
	allCompactionRequesters bool
	deliveredAt             time.Time
}

func (h eveningHistory) preparation(name string) (assignment.ViewItem, bool) {
	message, found := h.messages[name]
	if !found {
		return message, false
	}
	at, _ := time.Parse(time.RFC3339, message.CreatedAt) // Canonical UTC timestamp validated by the store.
	return message, !at.Before(h.deliveredAt)
}

func (d agentMessageDependencies) readEveningHistory(projectID, sender string, today time.Time) eveningHistory {
	project, err := resolveAssignmentProject(d.register.workspace, projectID)
	if err != nil {
		return eveningHistory{err: err}
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		return eveningHistory{err: err}
	}
	store := assignment.Open(dir)
	list, err := store.ListAll(assignment.Filter{Refs: []string{eveningRef}})
	if err != nil {
		return eveningHistory{err: err}
	}
	if len(list.Invalid) > 0 {
		item := list.Invalid[0]
		return eveningHistory{err: fmt.Errorf("read assignments in %s: %s: %s", projectID, item.File, item.Error)}
	}
	year, month, day := today.Date()
	messages := make(map[string]assignment.ViewItem)
	for _, item := range list.Items {
		if item.From != sender && item.From != eveningSender && !(item.Title == eveningTitle && strings.HasPrefix(item.From, "loop:")) {
			continue
		}
		at, _ := time.Parse(time.RFC3339, item.CreatedAt) // Canonical UTC timestamp validated by the store.
		y, m, d := at.In(today.Location()).Date()
		if y == year && m == month && d == day && item.CreatedAt >= messages[item.To].CreatedAt {
			messages[item.To] = item // For identical timestamps, the list orders by Assignment number.
		}
	}
	return eveningHistory{project: project, store: store, day: today, messages: messages}
}

func (d agentMessageDependencies) processEveningAgent(stderr io.Writer, records []agentregister.Record, by agentRequester, started time.Time, rule eveningRule, dryRun bool, history eveningHistory, agent agentregister.Agent, row *eveningAgentResult, refs ...string) error {
	row.Outcome = "skipped"
	observed := agent.Observed
	row.pane, row.actor = observed.Pane, agent.Actor
	message, found := history.preparation(row.Name)
	if !found {
		still, err := stillFor(agent, started)
		if err != nil {
			return err
		}
		lowAndStill := observed.ContextUsedPercent != nil && *observed.ContextUsedPercent >= rule.low && still != nil && *still >= rule.idleFor
		switch {
		case observed.State != "idle" && observed.State != "done":
			row.Reason = "agent_not_idle"
		case !history.deliveredAt.IsZero():
		case observed.ContextUsedPercent == nil:
			row.Reason = "context_unknown"
		case *observed.ContextUsedPercent < rule.threshold && !lowAndStill:
			row.Reason = "below_threshold"
		}
		if row.Reason != "" {
			return nil
		}
		if index := agentRecordIndex(records, agent.Actor); index >= 0 && records[index].Repo == "" {
			row.Reason = "no_repo"
			return nil
		}
		if busy, err := d.hasWorkInProgress(row.Name, row.actor); err != nil || busy {
			if busy {
				row.Reason = workInProgress
			}
			return err
		}
		if history.deliveredAt.IsZero() && *observed.ContextUsedPercent < rule.threshold {
			minutes := int(still.Minutes())
			row.StillMinutes = &minutes
		}
		if dryRun {
			row.Outcome = "would_send"
			return nil
		}
		message, err = d.sendEveningPreparation(stderr, records, by, history, row, refs)
		if err != nil || message.ID == "" {
			return err
		}
	}
	row.Message = message.ID
	if message.State != assignment.StateDone {
		row.Reason = "preparation_pending"
		return nil
	}
	return d.compactPreparedEveningAgent(history, records, by, started, dryRun, message.CreatedAt, row)
}

// A wake job and the evening job can process the same agent in separate runs.
// Hold this lock across each history check and its effect. The delivery lock
// inside sendMessage and compact still protects the actual terminal input.
func lockEveningAgent(dir, name string) (*filelock.Lock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return filelock.Acquire(filepath.Join(dir, name+".lock"), filelock.Options{Nonblocking: true})
}

func releaseEveningAgent(lock *filelock.Lock, err *error) {
	if failure := lock.Release(); failure != nil {
		*err = errors.Join(*err, failure)
	}
}

func (d agentMessageDependencies) sendEveningPreparation(stderr io.Writer, records []agentregister.Record, by agentRequester, history eveningHistory, row *eveningAgentResult, refs []string) (message assignment.ViewItem, err error) {
	logs, err := history.project.Data().AgentCompact()
	if err != nil {
		return message, err
	}
	lock, err := lockEveningAgent(logs, row.Name)
	if errors.Is(err, filelock.ErrBusy) {
		row.Reason = compactionInProgress
		return message, nil
	}
	if err != nil {
		return message, err
	}
	defer releaseEveningAgent(lock, &err)
	fresh := d.readEveningHistory(row.Project, by.name, history.day)
	if fresh.err != nil {
		return message, fresh.err
	}
	fresh.deliveredAt = history.deliveredAt
	if message, found := fresh.preparation(row.Name); found {
		return message, nil
	}
	sent, err := d.sendMessage(stderr, records, row.Name, by.name, eveningTitle,
		strings.NewReader(eveningText), nil, append([]string{eveningRef}, refs...), nil)
	row.Message = sent.Assignment.ID
	if row.Message == "" {
		return message, err
	}
	row.preparation = loopMessageDelivery(sent)
	row.Outcome = "stored"
	switch {
	case err != nil:
		row.Reason = err.Error()
	case sent.Delivery.Outcome == agentmessage.OutcomeDelivered:
		row.Outcome = "sent"
	default:
		row.Reason = deliveryText(sent.Delivery.Attempt)
	}
	return message, nil
}

func (d agentMessageDependencies) compactPreparedEveningAgent(history eveningHistory, records []agentregister.Record, by agentRequester, started time.Time, dryRun bool, preparedAt string, row *eveningAgentResult) (err error) {
	logs, err := history.project.Data().AgentCompact()
	if err != nil {
		return err
	}
	if !dryRun {
		lock, lockErr := lockEveningAgent(logs, row.Name)
		if errors.Is(lockErr, filelock.ErrBusy) {
			row.Reason = compactionInProgress
			return nil
		}
		if lockErr != nil {
			return lockErr
		}
		defer releaseEveningAgent(lock, &err)
	}
	attempts, invalid, err := agentmessage.CompactLog(logs, row.Name)
	if err != nil {
		return err
	}
	if len(invalid) > 0 {
		return fmt.Errorf("read compaction log %s: %s", invalid[0].File, invalid[0].Error)
	}
	if history.deliveredAt.IsZero() && row.ContextUsedPercent != nil && *row.ContextUsedPercent < eveningLow {
		row.Reason = alreadyCompacted
		return nil
	}
	since, _ := time.Parse(time.RFC3339, preparedAt)
	for _, attempt := range attempts {
		if attempt.Outcome == agentmessage.OutcomeNotCompacted {
			continue
		}
		if !history.allCompactionRequesters && attempt.RequestedBy != by.name && attempt.RequestedBy != eveningSender && attempt.LoopRunID == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, attempt.At)
		if err != nil {
			return fmt.Errorf("invalid compaction timestamp: %w", err)
		}
		if !at.Before(since) {
			row.Reason = "already_attempted"
			return nil
		}
	}
	if d.now().Sub(started) > eveningStartWindow {
		row.Reason = "start_deadline_passed"
		return nil
	}
	if busy, err := d.hasWorkInProgress(row.Name, row.actor); err != nil || busy {
		if busy {
			row.Reason = workInProgress
		}
		return err
	}
	if dryRun {
		row.Outcome = "would_compact"
		return nil
	}
	attempt, err := d.compact(history.project, records, by, row.Name)
	if err != nil {
		return err
	}
	if attempt.Outcome == agentmessage.OutcomeCompacted {
		row.Outcome = "compacted"
	} else {
		row.Reason = attempt.Outcome + " " + attempt.Reason
	}
	return nil
}

func (d agentMessageDependencies) hasWorkInProgress(name, actor string) (bool, error) {
	store, err := d.register.store()
	if err != nil {
		return false, err
	}
	records, invalid, err := store.List()
	if err != nil {
		return false, err
	}
	if len(invalid) > 0 {
		return false, fmt.Errorf("read agent register: %s: %s", invalid[0].File, invalid[0].Error)
	}
	statuses, err := d.register.readEveningStatuses(records)
	if err != nil {
		return false, err
	}
	if agentHasWorkInProgress(name, statuses[actor], nil, nil) {
		return true, nil
	}
	observed, err := d.register.herdr.List()
	if err != nil {
		return false, err
	}
	return agentHasWorkInProgress(name, statuses[actor], records, observed), nil
}

func agentRecordIndex(records []agentregister.Record, actor string) int {
	for i := range records {
		if records[i].Actor == actor {
			return i
		}
	}
	return -1
}
