package cmd

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/plannerusage"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const agentUsageLong = "Read the tokens and the context use of every plan agent of every Project registered in the containing Ply workspace, for the last 14 dates in Europe/Oslo up to observed_at, in one JSON document (kind PlyPlannerUsage@1). The command reads only Ply's own data: the agent definitions, the log of agent starts and the measurements that ply backlog pipeline record keeps in <project wrapper>/data/planner-usage, and the context changes claude-statusline-relay keeps in $XDG_STATE_HOME/ply/planner-context (default ~/.local/state), one file per date for the 14 dates. It opens no provider file. Measurements exist only on the machine that recorded them.\n" +
	"project_outcomes has one entry for each registered Project, also one without plan agents: outcome ok or error, and measured_since, the time of the Project's first measurement, null when it has none. A Project with outcome error keeps its plan agents, without measurements, and the other Projects are read as usual.\n" +
	"agents has every defined agent with role planner, identified by project and name, with its repo and the 14 dates as days. Each day has date, coverage, usage, inferred_usage and context. usage and inferred_usage have one row for each provider and model that used tokens that date, ordered by provider and model: new_tokens, cache_read_tokens and total_tokens. For claude new_tokens is input, cache writes and output, for codex input that was not read from cache, and output; cache_read_tokens is what was read from cache. A number the provider's file does not give is null, never 0, and model is null when the file names none. Ply gives no sums.\n" +
	"usage counts only sessions with a documented planner role: a session the recording saw in the agent register with role planner under a name defined as planner in the same Project. Helpers that claude ran inside such a session count on their own model; for codex the session's own total is kept, with no separate helper measurement. Sessions Ply started for an Assignment are counted nowhere. inferred_usage counts sessions whose tie to the plan agent is assumed: Ply started the session before a logged start of that plan agent, the session's file begins within two minutes after that start, with the provider and the model the start logged, and no other logged start, in any Project, is that close to the session's start. An assumed tie is withdrawn when such a start comes to light later. A session is in one of the two, never both, and each message counts once. Inferred tokens are measured, but may belong to another agent.\n" +
	"context lists, oldest first and up to observed_at, the context use of the plan agent's own sessions that date, those usage counts, in percent as ply agent list shows it: at and context_used_percent each time a session's status line showed a new percentage, and the first percentage it showed each date. Only Claude shows it, through claude-statusline-relay, on the machine where the session ran; codex sessions have none. An empty list is no reading, not 0.\n" +
	"coverage tells what usage says about the date. known: every session of the plan agent that the measurement can know of is read for the whole date, so an empty usage is a measured zero. That takes all of this: the Project's measurement began before the date; a recording ran after the date ended; the log of agent starts of the 14 dates can be read; each start of the plan agent logged in the 14 dates, after the measurement began and before the date ended, has a session in usage whose file begins within two minutes after it, with the provider and the model the start logged, or is followed by a later start that has one and was logged before the date began; and each session in usage that began before the date ended was read after it ended, with its file as it then was. The current date has not ended, so it is never known. partial: usage has tokens and known does not hold, so more may be missing. none: usage is empty and known does not hold; that is unknown, not zero, also when inferred_usage has tokens. A session whose file names no model yet, or whose start logged none, is tied to no start. A start without a session in usage keeps this effect after it leaves the 14 dates, until a later start has one. A session file that cannot be read keeps its latest reading. The tokens read from a file that is gone afterwards stay counted, and the dates between its latest reading and the recording that found it gone are not known. A message that stands in several files of a session counts once, also after one of them is gone, and a file that begins with the messages of a gone file takes its place, so a moved or renamed file is not counted twice.\n" +
	"The recording reads a session's file again when it has changed, at most every five minutes, and keeps the whole reading, so a message is never counted twice. The dates are those of the messages in Europe/Oslo. Tokens the provider reports only as a total for the whole session, without a date, are not counted, so the claude numbers are a lower bound. For codex a counter without its cache part leaves new_tokens and cache_read_tokens null for the tokens up to the next counter that has it; the split resumes from there. A planner session that was neither started with ply agent start nor seen in the register by a recording is not known."

func definedPlanners(project workspacedef.Project) []plannerusage.Agent {
	planners := []plannerusage.Agent{}
	for _, agent := range project.Agents {
		if agent.Role == agentregister.RolePlanner {
			planners = append(planners, plannerusage.Agent{Name: agent.Name, Repo: agent.Repo})
		}
	}
	return planners
}

type loggedStarts struct {
	entries    []agentchoice.Entry
	brokenFrom *time.Time
}

func readLoggedStarts(dir string, from time.Time) loggedStarts {
	entries, invalid, err := agentchoice.ReadFrom(dir, from)
	if err != nil {
		return loggedStarts{brokenFrom: &time.Time{}}
	}
	var logged loggedStarts
	broken := func(at time.Time) {
		if logged.brokenFrom == nil || at.Before(*logged.brokenFrom) {
			logged.brokenFrom = &at
		}
	}
	for _, file := range invalid {
		day, _ := agentchoice.Day(file.File)
		broken(day)
	}
	for _, entry := range entries {
		switch entry.Event {
		case agentchoice.EventAgentStart, agentchoice.EventAssignmentStart, agentchoice.EventGoalStart:
			if _, err := time.Parse(time.RFC3339, entry.At); err != nil {
				broken(time.Time{})
				continue
			}
			logged.entries = append(logged.entries, entry)
		}
	}
	return logged
}

func (l loggedStarts) starts(planners []plannerusage.Agent) []plannerusage.Start {
	starts := make([]plannerusage.Start, 0, len(l.entries))
	for _, entry := range l.entries {
		at, _ := time.Parse(time.RFC3339, entry.At)
		start := plannerusage.Start{Provider: entry.Provider, Model: entry.Model, At: at}
		if entry.Event == agentchoice.EventAgentStart && slices.ContainsFunc(planners, func(agent plannerusage.Agent) bool { return agent.Name == entry.Target }) {
			start.Name = entry.Target
		}
		starts = append(starts, start)
	}
	return starts
}

type plannerUsageRound struct {
	sessions workmeasure.Sessions
	projects []workspacedef.Project
	show     func(workspace.ProjectID) (workspace.ProjectResult, error)
	zone     *time.Location
	zoneErr  error
	shown    map[string]workspace.ProjectResult
	logged   map[string]loggedSince
}

type loggedSince struct {
	from   time.Time
	starts loggedStarts
}

func newPlannerUsageRound(sessions workmeasure.Sessions, projects []workspacedef.Project, show func(workspace.ProjectID) (workspace.ProjectResult, error)) *plannerUsageRound {
	round := &plannerUsageRound{sessions: sessions, projects: projects, show: show, shown: map[string]workspace.ProjectResult{}, logged: map[string]loggedSince{}}
	round.zone, round.zoneErr = time.LoadLocation(plannerusage.TimeZone)
	return round
}

func (r *plannerUsageRound) project(id string) (workspace.ProjectResult, error) {
	if result, found := r.shown[id]; found {
		return result, nil
	}
	result, err := r.show(workspace.ProjectID(id))
	if err == nil {
		r.shown[id] = result
	}
	return result, err
}

func (r *plannerUsageRound) starts(id string, from time.Time) (loggedStarts, error) {
	if logged, found := r.logged[id]; found && !logged.from.After(from) {
		return logged.starts, nil
	}
	result, err := r.project(id)
	if err != nil {
		return loggedStarts{}, err
	}
	dir, err := result.Project.Data().AgentChoice()
	if err != nil {
		return loggedStarts{}, err
	}
	r.logged[id] = loggedSince{from: from, starts: readLoggedStarts(dir, from)}
	return r.logged[id].starts, nil
}

func (r *plannerUsageRound) record(project workspacedef.Project, at time.Time) error {
	planners := definedPlanners(project)
	if len(planners) == 0 {
		return nil
	}
	if r.zoneErr != nil {
		return r.zoneErr
	}
	result, err := r.project(project.ID)
	if err != nil {
		return err
	}
	dir, err := result.Project.Data().PlannerUsage()
	if err != nil {
		return err
	}
	if _, err := result.Project.Data().AgentChoice(); err != nil {
		return err
	}
	bindings := startBindings{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now}.store}
	register, err := bindings.register()
	if err != nil {
		return err
	}
	posts, _, err := register.List()
	if err != nil {
		return err
	}
	round := plannerusage.Round{At: at, Zone: r.zone, Sessions: r.sessions, Bound: bindings}
	for _, planner := range planners {
		round.Names = append(round.Names, planner.Name)
	}
	for _, post := range posts {
		round.Registered = append(round.Registered, post.Actor)
		if post.Project == project.ID && post.Role == agentregister.RolePlanner && slices.Contains(round.Names, post.Name) {
			round.Planners = append(round.Planners, plannerusage.Post{Actor: post.Actor, Name: post.Name})
		}
	}
	round.Logged = func(from time.Time) ([]plannerusage.Start, *time.Time) {
		own, err := r.starts(project.ID, from)
		if err != nil {
			return nil, &time.Time{}
		}
		starts := own.starts(planners)
		for _, other := range r.projects {
			if other.ID == project.ID {
				continue
			}
			if logged, err := r.starts(other.ID, from); err == nil {
				starts = append(starts, logged.starts(nil)...)
			}
		}
		slices.SortStableFunc(starts, func(a, b plannerusage.Start) int { return a.At.Compare(b.At) })
		return starts, own.brokenFrom
	}
	return plannerusage.Open(dir).Record(round)
}

func plannerUsageFailure(err error) string {
	var project *workspace.ProjectError
	var data *projectdata.Error
	switch {
	case errors.As(err, &project):
		return string(project.Class)
	case errors.As(err, &data):
		return data.Class
	}
	return "the Project could not be read"
}

func newAgentUsageCommand(d workspace.Dependencies, now func() time.Time) *cobra.Command {
	var format string
	command := &cobra.Command{
		Use:     "usage",
		Short:   "Read the tokens and context of every plan agent per date",
		Long:    agentUsageLong,
		Example: "  ply agent usage --format json",
		Args:    cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if format != "json" {
				return fmt.Errorf("--format %s is not supported; agent usage has only json", format)
			}
			zone, err := time.LoadLocation(plannerusage.TimeZone)
			if err != nil {
				return err
			}
			observed, err := workspace.ObserveContaining(d)
			if err != nil {
				return err
			}
			defs, err := recordingDefinitions(observed.Root)
			if err != nil {
				return err
			}
			at := now()
			projects := make([]plannerusage.Project, 0, len(defs.Projects))
			for _, defined := range defs.Projects {
				project := plannerusage.Project{ID: defined.ID, Agents: definedPlanners(defined)}
				result, err := workspace.ShowProject(d, workspace.ProjectID(defined.ID))
				var usage, choices string
				if err == nil {
					usage, err = result.Project.Data().PlannerUsage()
				}
				if err == nil {
					choices, err = result.Project.Data().AgentChoice()
				}
				if err != nil {
					project.Err = plannerUsageFailure(err)
					projects = append(projects, project)
					continue
				}
				if project.Measured, err = plannerusage.Open(usage).Read(); err != nil {
					project.Err = err.Error()
				}
				logged := readLoggedStarts(choices, project.Measured.StartsFrom(at, zone))
				project.Starts, project.LogBrokenFrom = logged.starts(project.Agents), logged.brokenFrom
				projects = append(projects, project)
			}
			state, err := systemAbsoluteStateDirectory()
			if err != nil {
				return err
			}
			context, err := plannerusage.OpenContextHistory(state).Read(plannerusage.FirstDate(at, zone))
			if err != nil {
				return err
			}
			return writeAssignmentJSON(c.OutOrStdout(), plannerusage.NewReport(at, zone, projects, context))
		},
	}
	command.Flags().StringVar(&format, "format", "json", "output format (only json)")
	command.AddCommand(newAgentUsageCallsCommand(d, now))
	return command
}
