package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentinput"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/detached"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// Fixed JSON contract names of the agent register readbacks.
const (
	agentRegisterReadbackKind  = "PlyAgentRegisterReadback@1"
	agentRegisterListKind      = "PlyAgentList@1"
	agentRegisterForgetKind    = "PlyAgentForget@1"
	agentRegisterSchemaVersion = 1
)

const (
	agentModelEnv         = "PLY_AGENT_MODEL"
	agentRoleEnv          = "PLY_AGENT_ROLE"
	agentEffortEnv        = "PLY_AGENT_EFFORT"
	agentQuotaOverrideEnv = "PLY_AGENT_QUOTA_OVERRIDE"
	agentProjectEnv       = "PLY_AGENT_PROJECT"
	agentRepoEnv          = "PLY_AGENT_REPO"
	agentTaskEnv          = "PLY_AGENT_TASK"
	// agentCwdEnv is the directory Ply started a delegate or reviewer in.
	agentCwdEnv = "PLY_AGENT_CWD"
)

// agentListRows includes the workspace of each agent's observed Herdr pane
// and its label in labels.
func agentListRows(agents []agentregister.Agent, observations []agentwork.Observation, labels map[string]string) []agentregister.Agent {
	byPane := make(map[string][]int, len(observations))
	for i, observation := range observations {
		if observation.Pane != "" {
			byPane[observation.Pane] = append(byPane[observation.Pane], i)
		}
	}
	rows := make([]agentregister.Agent, 0, len(agents))
	for _, row := range agents {
		stale := slices.Contains(row.Deviations, agentregister.DeviationHerdrSessionStale)
		for _, i := range byPane[row.Observed.Pane] {
			observation := observations[i]
			if observation.Provider != row.Provider || observation.Tab != row.Observed.TabID {
				continue
			}
			if !stale && observationActor(observation) != row.Actor {
				continue
			}
			row.Observed.Workspace = observation.Workspace
			row.Observed.WorkspaceLabel = labels[observation.Workspace]
			break
		}
		rows = append(rows, row)
	}
	return rows
}

func observationActor(observation agentwork.Observation) string {
	if observation.Session == "" {
		return ""
	}
	return observation.Provider + ":" + observation.Session
}

// agentListSource is one source ply agent list read, and why it gave nothing
// when it is unavailable.
type agentListSource struct {
	Source string `json:"source"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// agentHerdr is what the agent register reads from Herdr.
type agentHerdr interface {
	List() ([]agentwork.Observation, error)
	Tabs() ([]agentwork.Tab, error)
	Workspaces() ([]agentwork.Workspace, error)
	PaneText(pane string, lines int, ansi bool) (string, error)
	ReportDisplayAgent(pane, provider, text string, ttl time.Duration) error
	ClearDisplayAgent(pane, provider string) error
	Panes() ([]agentwork.Pane, error)
}

type agentRegisterDependencies struct {
	state     stateDirectory
	quota     *agentQuotaReaders
	workspace workspace.Dependencies
	herdr     agentHerdr
	lifecycle agentLifecycleHerdr
	now       func() time.Time
	// syncHerdr is Herdr for the display sync, with a short time limit; nil
	// means herdr.
	syncHerdr          agentHerdr
	displayLockOptions filelock.Options
	// detach starts ply with args from dir as a process that outlives this
	// one; nil starts nothing.
	detach func(dir string, args ...string) error
	// messages sends a message as ply agent message send does; a close that
	// a check stops tells the agent that started the delegate with it. nil
	// sends nothing.
	messages func() agentMessageDependencies
}

func systemAgentRegisterDependencies() agentRegisterDependencies {
	readers := systemAgentQuotaReaders()
	herdr := agentwork.HerdrRuntime{Executable: "herdr"}
	return agentRegisterDependencies{state: systemAbsoluteStateDirectory, quota: &readers, workspace: workspace.SystemDependencies(), herdr: herdr, lifecycle: herdr, now: time.Now,
		syncHerdr: agentwork.HerdrRuntime{Executable: "herdr", Timeout: agentDisplayHerdrTimeout}, detach: startDetachedPly,
		messages: systemAgentMessageDependencies}
}

// startDetachedPly starts this Ply with args from dir as a process of its own
// session, without input or output.
func startDetachedPly(dir string, args ...string) error {
	_, err := startDetachedPlyPID(dir, args...)
	return err
}

func startDetachedPlyPID(dir string, args ...string) (int, error) {
	executable, err := os.Executable()
	if err != nil {
		return 0, err
	}
	return detached.StartPID(dir, executable, args...)
}

// agentDeviationText says what each deviation means in the text of hello.
var agentDeviationText = map[string]string{
	agentregister.DeviationCwdOutsideRepo:    "the working directory is outside every path of the workspace registry",
	agentregister.DeviationGone:              "Herdr does not know this session",
	agentregister.DeviationDuplicateName:     "another live session is registered with this name",
	agentregister.DeviationDuplicatePlanner:  "another live session is registered as planner of this project and repo",
	agentregister.DeviationHerdrSessionStale: "Herdr shows an older session in this pane; this session has taken the pane",
	agentregister.DeviationRoleKept:          "Ply started the post as reviewer, so it keeps that role",
}

// newAgentRegisterCommands are the commands that operate on registered agents.
func newAgentRegisterCommands(d agentRegisterDependencies) []*cobra.Command {
	var format, name, role, project, repo, actor, model, effort string
	var advice bool
	flagError := func(_ *cobra.Command, err error) error { return agentRegisterInvalidArguments(flagErrorDetail(err)) }
	validate := func(required ...string) cobra.PositionalArgs {
		return func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return agentRegisterInvalidArguments(fmt.Sprintf("expected no positional arguments, got %d", len(args)))
			}
			if format != "text" && format != "json" {
				return agentRegisterInvalidArguments("--format must be text or json")
			}
			for _, flag := range required {
				if !cmd.Flags().Changed(flag) {
					return agentRegisterInvalidArguments("--" + flag + " is required")
				}
			}
			return nil
		}
	}
	prepare := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		// Flag errors from pflag repeat the raw input, so the detail names only the flag.
		c.SetFlagErrorFunc(flagError)
		return c
	}

	hello := prepare(&cobra.Command{
		Use:   "hello --name <name> --role <role> [--project <project-id>] [--repo <repo-id>]",
		Short: "Register this agent session on this machine",
		Long: "The agent tells who it is. The session comes from CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID (exactly one must be set) and the\n" +
			"working directory from where the command runs; a delegate or reviewer Ply started (ply agent assignment, or a message that starts a closed session again) registers the directory Ply started it in, given as PLY_AGENT_CWD. The post is one file per session in $XDG_STATE_HOME/ply/agents (by default below\n" +
			"~/.local/state); hello again from the same session replaces it. The name matches " + agentregister.NamePattern.String() + "; owner is reserved.\n" +
			"Ply shows the status emoji of the agent's role and its name as Herdr's display agent of its pane (see ply agent-status).\n" +
			"In a workspace --project and --repo must be registered there; outside one any valid ID is accepted.\n" +
			"Hello reads launch metadata when PLY_AGENT_STARTED_BY=ply and PLY_ACTOR is the name or <provider>:<name>. PLY_AGENT_PROJECT and\n" +
			"PLY_AGENT_REPO are checked like --project and --repo. PLY_AGENT_MODEL and PLY_AGENT_EFFORT supply the model and effort. Explicit flags\n" +
			"take precedence. A new post takes its Task from PLY_AGENT_TASK and its plan from PLY_AGENT_PLAN (<project>:PLAN-<n>); an invalid\n" +
			"plan gives a warning. A hello that replaces a post keeps its Task and plan. Use ply agent plan to change its plan.\n" +
			"A post Ply started with role reviewer, or a start with PLY_AGENT_ROLE=reviewer, keeps role reviewer when hello says --role delegate,\n" +
			"and hello answers with the deviation role_kept.\n" +
			"The answer is the post, what Herdr shows and the deviations of this agent (see ply agent list), without its status post.\n" +
			"With role planner and a Project, hello also gives planning_companion_missing when the working directory is in a registered\n" +
			"repository of the Project that is no planning companion; fixes holds the command that corrects it,\n" +
			"ply workspace project companion add <project> --role planning --path <absolute path>.\n" +
			"A deviation is a warning, never a refusal.",
		Example: "  ply agent hello --name ply-planner --role planner --project ply --repo ply-planner",
		Args:    validate("name", "role"),
		RunE: func(cmd *cobra.Command, args []string) error {
			supplied := map[string]bool{}
			for _, field := range []string{"project", "repo", "model", "effort"} {
				supplied[field] = cmd.Flags().Changed(field)
			}
			agent, err := d.hello(agentregister.Record{Name: name, Role: role, Project: project, Repo: repo, Model: model, Effort: effort, StartedBy: agentregister.StartedByAgent}, supplied, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			if agent.warning != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", agent.warning)
			}
			if format == "json" {
				writeAgentDisplayFailure(cmd.ErrOrStderr(), agent.display)
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string     `json:"kind"`
					SchemaVersion int        `json:"schema_version"`
					Agent         agentHello `json:"agent"`
				}{agentRegisterReadbackKind, agentRegisterSchemaVersion, agent})
			}
			writeAgentDisplayFailure(cmd.ErrOrStderr(), agent.display)
			var out strings.Builder
			fmt.Fprintf(&out, "%s %s registered\n", agent.Name, agent.Actor)
			for _, deviation := range agent.Deviations {
				text := agentDeviationText[deviation]
				if deviation == workspace.PlanningCompanionMissing {
					text = "the repository of the working directory is not a planning companion of project " + agent.Project + "; fix: " + agent.Fixes[deviation]
				}
				fmt.Fprintf(&out, "deviation %s: %s\n", deviation, text)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	})
	hello.Flags().StringVar(&name, "name", "", "the agent's name, as its plan owner and PLY_ACTOR use it (required)")
	hello.Flags().StringVar(&role, "role", "", "the agent's role, such as planner or developer (required)")
	hello.Flags().StringVar(&project, "project", "", "Project ID the agent works in")
	hello.Flags().StringVar(&model, "model", "", "current native model")
	hello.Flags().StringVar(&effort, "effort", "", "current reasoning effort")
	hello.Flags().StringVar(&repo, "repo", "", "repository ID the agent works in")

	list := prepare(&cobra.Command{
		Use:   "list [--project <project-id>]",
		Short: "List the agents on this machine: the register, what Herdr shows, their status posts and deviations",
		Long: "Each agent has its post (actor, name, role, project, repo, task, plan, cwd, provider, model, registered_at, started_by, and\n" +
			"registered_pane, the Herdr pane it registered from, left out outside Herdr), conversation_id.\n" +
			"started_by_agent is the registered name of the agent that started it through Ply, or null.\n" +
			"plan is the plan the agent works on now, {\"project\": \"<project-id>\", \"id\": \"PLAN-<n>\"} as ply agent plan set it or Ply gave it\n" +
			"at start, or null, also for an agent without a post. It is not checked when listed: a plan that is done or removed stays until\n" +
			"the agent changes it.\n" +
			"observed (workspace, workspace_label, pane, tab_id, tab_label, foreground_cwd and state from Herdr, left\n" +
			"out when unknown; error when a Herdr read failed;\n" +
			"context_used_percent, read from the Claude relay's session observation (at most one hour old) or the Codex pane\n" +
			"(«Context <n>% left», read within half a second), left out when unknown), status\n" +
			"(its own ply agent-status post, or null) and deviations. An unknown state\n" +
			"is not a deviation, and readers must accept\n" +
			"deviations they do not know:\n" +
			"  cwd_outside_repo    the directory is under no path the workspace registry resolves (Herdr's foreground_cwd, else the post's cwd)\n" +
			"  unregistered        Herdr answered and has a Claude or Codex agent without a post\n" +
			"  gone                Herdr answered and does not know the registered session\n" +
			"  duplicate_name      two live sessions are registered with the same name\n" +
			"  duplicate_planner   two live sessions are registered with role planner in the same project and repo\n" +
			"  herdr_session_stale Herdr shows an older session in the pane this post registered from; this post, the newest from that\n" +
			"                      pane, has taken the pane and the older one is gone\n" +
			"  needs_answer_without_question  an active needs_answer post has no waiting question from its actor in the Project\n" +
			"conversation_id (conv_ and 32 hex) is derived from the agent register and Herdr. The single live post with role\n" +
			"planner and both project and repo set has the conversation of (project, repo, planner), so it keeps it across a restart with\n" +
			"a new session; every other agent with a session has the conversation of its actor. It is left out for an agent without a\n" +
			"session, and for a planner post while Herdr is unavailable, since liveness is then unknown. A publication can store the\n" +
			"publisher's conversation at publish time.\n" +
			"With --advice an agent also gets model_not_advised when its provider is at the quota floor or its model is reported used up, and\n" +
			"provider_not_advised when its provider is quota_skewed (not for role reviewer) or the owner prefers another one.\n" +
			"With --project only agents registered in that Project are listed; unregistered agents are listed only without it.\n" +
			"sources names what was read, each ok or unavailable with an error: herdr, workspace and agent-status:<project> for every\n" +
			"Project, plus workflow-input:<project> for every Project. Outside a workspace the register and\n" +
			"Herdr are still listed; no directory is then judged and no status post is read.\n" +
			"Files that cannot be read are listed under invalid, as register/<file> or agent-status/<project>/<file>.\n" +
			"Nothing is written.\n" +
			"Delivered messages set the recipient's status post to working for 4h. A waiting ply workflow input question gives its session the\n" +
			"needs_answer emoji in Herdr while leaving the stored post as it is (see ply agent-status).\n" +
			"Text lines are <name> <actor> <role> <project> <state> <pane> <context> <started_by_agent> [<deviations>], with - for what is not known, then\n" +
			"invalid <file>: <error> and unavailable <source>: <error>.",
		Example: "  ply agent list --format json\n  ply agent list --project ply",
		Args:    validate(),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := d.store()
			if err != nil {
				return err
			}
			records, unreadable, err := store.List()
			if err != nil {
				return err
			}
			invalid := []agentregister.InvalidFile{}
			for _, file := range unreadable {
				invalid = append(invalid, agentregister.InvalidFile{File: "register/" + file.File, Error: file.Error})
			}
			herdr := d.readHerdr()
			herdr.readContexts(d.herdr)
			sources := []agentListSource{agentSource("herdr", herdr.err)}
			var inRepo func(string) bool
			var posts []agentregister.Status
			var questionSources []agentListSource
			waitingByProject := make(map[string]map[string]bool)
			waiting := make(map[string]bool)
			found, err := d.readWorkspace()
			sources = append(sources, agentSource("workspace", agentWorkspaceError(err)))
			if err == nil {
				inRepo = found.inRepo
				for _, project := range found.projects {
					read, unreadable, err := agentStatusPosts(project)
					source := agentSource("agent-status:"+string(project.ID), "")
					if err != nil {
						source = agentSource(source.Source, err.Error())
					}
					sources = append(sources, source)
					posts = append(posts, read...)
					for _, file := range unreadable {
						invalid = append(invalid, agentregister.InvalidFile{File: "agent-status/" + string(project.ID) + "/" + file.File, Error: file.Error})
					}
					projectID := string(project.ID)
					actors, err := d.waitingQuestionActors(project)
					failure := ""
					if err != nil {
						failure = err.Error()
					} else {
						waitingByProject[projectID] = actors
						maps.Copy(waiting, actors)
					}
					questionSources = append(questionSources, agentSource("workflow-input:"+projectID, failure))
				}
			}
			statuses := agentStatuses(records, posts)
			sources = append(sources, questionSources...)
			agents := []agentregister.Agent{}
			for _, agent := range agentregister.Merge(records, herdr.registerWithClaudeContext(store, records, d.now()), statuses, inRepo) {
				if !cmd.Flags().Changed("project") || (agent.Name != "" && agent.Project == project) {
					if status := agent.Status; status != nil && activeNeedsAnswer(status.Item) {
						if waiting, ok := waitingByProject[status.Project]; ok && !waiting[status.Actor] {
							agent.Deviations = append(agent.Deviations, agentregister.DeviationNeedsAnswerWithoutQuestion)
						}
					}
					agents = append(agents, agent)
				}
			}
			if advice && d.quota != nil && agentsNeedAdvice(agents) {
				policy := readAgentPolicyOrDefault(d.quota.policy(), cmd.ErrOrStderr())
				// Without refresh the read is not interrupted and gives no error.
				assessment, _ := readAgentAssessment(cmd.Context(), cmd.ErrOrStderr(), *d.quota, policy, false)
				addAgentAdvice(agents, assessment)
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string                      `json:"kind"`
					SchemaVersion int                         `json:"schema_version"`
					ObservedAt    string                      `json:"observed_at"`
					Sources       []agentListSource           `json:"sources"`
					Agents        []agentregister.Agent       `json:"agents"`
					Invalid       []agentregister.InvalidFile `json:"invalid"`
				}{agentRegisterListKind, agentRegisterSchemaVersion, agentTime(d.now()), sources, agentListRows(agents, herdr.agents, herdr.workspaceLabels(d.herdr)), invalid})
			}
			var out strings.Builder
			for _, agent := range agents {
				fields := []string{agent.Name, agent.Actor, agent.Role, agent.Project, agent.Observed.State, agent.Observed.Pane, "", ""}
				if used := agent.Observed.ContextUsedPercent; used != nil {
					fields[6] = strconv.Itoa(*used) + "%"
				}
				if agent.StartedByAgent != nil {
					fields[7] = *agent.StartedByAgent
				}
				for i, field := range fields {
					if field == "" {
						fields[i] = "-"
					}
				}
				if len(agent.Deviations) > 0 {
					fields = append(fields, strings.Join(agent.Deviations, ","))
				}
				out.WriteString(strings.Join(fields, " ") + "\n")
				for _, deviation := range agent.Deviations {
					if reason := agent.Advice[deviation]; reason != "" {
						fmt.Fprintf(&out, "  %s: %s\n", deviation, reason)
					}
				}
			}
			for _, file := range invalid {
				fmt.Fprintf(&out, "invalid %s: %s\n", file.File, file.Error)
			}
			for _, source := range sources {
				if source.Error != "" {
					fmt.Fprintf(&out, "unavailable %s: %s\n", source.Source, source.Error)
				}
			}
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	})
	list.Flags().BoolVar(&advice, "advice", false, "read quota and advise on running agents")
	list.Flags().StringVar(&project, "project", "", "only agents registered in this Project")

	forget := prepare(&cobra.Command{
		Use:   "forget --actor <provider:session>",
		Short: "Remove the post of a session from the register",
		Long:  "Ply never removes a post itself; a post of a session that is gone stays until it is forgotten. Forgetting a missing post is not an error; removed says whether a post was removed.",
		Args:  validate("actor"),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, err := d.store()
			if err != nil {
				return err
			}
			removed, display, err := d.forget(store, actor, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			writeAgentDisplayFailure(cmd.ErrOrStderr(), display)
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string `json:"kind"`
					SchemaVersion int    `json:"schema_version"`
					Actor         string `json:"actor"`
					Removed       bool   `json:"removed"`
				}{agentRegisterForgetKind, agentRegisterSchemaVersion, actor, removed})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s removed: %t\n", actor, removed)
			return err
		},
	})
	forget.Flags().StringVar(&actor, "actor", "", "the session to forget, <provider>:<session> as ply agent list shows it (required)")

	return []*cobra.Command{hello, list, forget, newAgentPlanCommand(d), newAgentCloseCommand(d), newAgentWaitCommand(d)}
}

// store is the register of this machine, $XDG_STATE_HOME/ply/agents.
func (d agentRegisterDependencies) store() (agentregister.Store, error) {
	state, err := d.state()
	if err != nil {
		return agentregister.Store{}, &agentregister.Error{Class: agentregister.ClassIOError, Detail: "could not resolve the state directory"}
	}
	return agentregister.OpenState(state, d.now), nil
}

// agentHello is the answer of hello: the post, what Herdr shows and the
// deviations of the agent. hello reads no status posts.
type agentHello struct {
	agentregister.Record
	Observed   agentregister.Observed `json:"observed"`
	Deviations []string               `json:"deviations"`
	// Fixes holds the command that corrects a deviation, by deviation.
	Fixes map[string]string `json:"fixes,omitempty"`
	// display is what the sync reported as the agent's display, reported on
	// stderr.
	display *agentDisplay
	// warning is reported on stderr, never as a refusal.
	warning string
}

// hello writes the post of this session and returns the agent as list shows it.
func (d agentRegisterDependencies) hello(r agentregister.Record, supplied map[string]bool, stderr io.Writer) (agentHello, error) {
	provider, session, err := agentSession()
	if err != nil {
		return agentHello{}, err
	}
	r.Provider, r.Actor = provider, provider+":"+session
	// Always set, so hello outside Herdr clears a pane stored earlier.
	r.RegisteredPane = os.Getenv("HERDR_PANE_ID")
	if r.Cwd, err = workspace.ProjectPhysicalWorkingDirectory(d.workspace.Files); err != nil {
		return agentHello{}, err
	}
	actor := os.Getenv("PLY_ACTOR")
	startedByPly := os.Getenv("PLY_AGENT_STARTED_BY") == agentregister.StartedByPly &&
		(actor == r.Name || actor == taskactor.Agent(provider, r.Name))
	if startedByPly {
		if project := os.Getenv(agentProjectEnv); !supplied["project"] && project != "" {
			r.Project, supplied["project"] = project, true
		}
		if repo := os.Getenv(agentRepoEnv); !supplied["repo"] && repo != "" {
			r.Repo, supplied["repo"] = repo, true
		}
		r.Task = os.Getenv(agentTaskEnv)
	}
	requested := r.Role
	// A start from a review choice keeps the reviewer role against the
	// skill's hello as delegate, also when hello creates the post.
	if startedByPly && os.Getenv(agentRoleEnv) == taskactor.RoleReviewer && r.Role == "delegate" {
		r.Role = taskactor.RoleReviewer
	}
	// A delegate or reviewer is resumed in the directory Ply started it in,
	// wherever its own hello runs.
	if start := os.Getenv(agentCwdEnv); startedByPly && slices.Contains(agentCloseWhenDoneRoles, r.Role) && filepath.IsAbs(start) {
		r.Cwd = start
	}
	// A working directory in no workspace is outside every registered path.
	inRepo := func(string) bool { return false }
	found, err := d.readWorkspace()
	switch {
	case err == nil:
		if err = agentCheckRegistered(found.projects, r.Project, r.Repo); err != nil {
			return agentHello{}, err
		}
		inRepo = found.inRepo
	case agentWorkspaceError(err) != string(workspace.ErrorWorkspaceNotFound):
		return agentHello{}, err
	}
	store, err := d.store()
	if err != nil {
		return agentHello{}, err
	}
	invalidPlan := false
	if startedByPly {
		r.StartedBy = agentregister.StartedByPly
		if starter := os.Getenv(agentstart.StartedByAgentEnv); starter != "" {
			r.StartedByAgent = &starter
		}
		if model := os.Getenv(agentModelEnv); !supplied["model"] && model != "" {
			r.Model, supplied["model"] = model, true
		}
		if effort := os.Getenv(agentEffortEnv); !supplied["effort"] && effort != "" {
			r.Effort, supplied["effort"] = effort, true
		}
		// Only a hello that creates the post takes the plan (Store.Hello).
		if raw := os.Getenv(agentPlanEnv); raw != "" {
			if p, ok := agentregister.ParsePlan(raw, ""); ok {
				r.Plan = &p
			} else {
				invalidPlan = true
			}
		}
		if raw := os.Getenv(agentQuotaOverrideEnv); raw != "" {
			if err := json.Unmarshal([]byte(raw), &r.QuotaOverride); err != nil {
				return agentHello{}, fmt.Errorf("invalid launch quota override: %w", err)
			}
		}
	}
	herdr := d.readHerdr().register()
	if r.RegisteredPane != "" && herdr.Error == "" {
		for _, a := range herdr.Agents {
			if a.Pane == r.RegisteredPane && a.Provider != "" && a.Session != "" {
				if shownAs := a.Provider + ":" + a.Session; shownAs != r.Actor {
					r.HerdrSessionAtRegister = shownAs
				}
				break
			}
		}
	}
	stored, created, err := store.Hello(r, supplied)
	if err != nil {
		return agentHello{}, err
	}
	roleKept := stored.Role != requested
	warning := ""
	if created && invalidPlan {
		warning = agentPlanEnv + " is not <project>:PLAN-<n>; the post gets no plan from it"
	}
	display := d.syncAgentDisplay(r.Actor, stderr)
	records, _, err := store.List()
	if err != nil {
		return agentHello{}, err
	}
	var fixes map[string]string
	if r.Role == agentregister.RolePlanner && r.Project != "" {
		if fix := found.planningCompanionFix(workspace.ProjectID(r.Project), r.Cwd); fix != "" {
			fixes = map[string]string{workspace.PlanningCompanionMissing: fix}
		}
	}
	for _, agent := range agentregister.Merge(records, herdr, nil, inRepo) {
		if agent.Actor == r.Actor {
			for deviation := range fixes {
				agent.Deviations = append(agent.Deviations, deviation)
			}
			if roleKept {
				agent.Deviations = append(agent.Deviations, agentregister.DeviationRoleKept)
			}
			return agentHello{agent.Record, agent.Observed, agent.Deviations, fixes, display, warning}, nil
		}
	}
	return agentHello{}, &agentregister.Error{Class: agentregister.ClassIOError, Detail: "the post was written but could not be read back"}
}

// planningCompanionFix is the command that makes the registered repository of
// project that holds cwd a planning companion, or "" when it is one, no
// repository of project holds cwd or no workspace was read. It uses the same
// metadata as the registration and reads nothing more.
func (w agentWorkspace) planningCompanionFix(project workspace.ProjectID, cwd string) string {
	if w.physical == nil {
		return ""
	}
	i := slices.IndexFunc(w.projects, func(p workspace.ProjectRecord) bool { return p.ID == project })
	if i < 0 {
		return ""
	}
	cwd = w.physical(cwd)
	holder := ""
	for _, repo := range w.repos {
		if slices.Contains(w.projects[i].RepoIDs, repo.ID) && workspace.PathWithin(w.physical(repo.Locator), cwd) && len(repo.Locator) > len(holder) {
			holder = repo.Locator
		}
	}
	if holder == "" || w.projects[i].HasPlanningCompanion(w.files, holder) {
		return ""
	}
	return workspace.PlanningCompanionFix(project, holder)
}

// agentCheckRegistered refuses a Project or repository the workspace does not
// have. The IDs are checked for form first, so the detail repeats only an ID.
func agentCheckRegistered(projects []workspace.ProjectRecord, project, repo string) error {
	if project != "" && workspace.ValidateIdentifier("project", project) != nil {
		return agentRegisterInvalidArguments("project must be a Project ID")
	}
	if repo != "" && workspace.ValidateIdentifier("repository", repo) != nil {
		return agentRegisterInvalidArguments("repo must be a repository ID")
	}
	inProject, anywhere, known := false, false, project == ""
	for _, candidate := range projects {
		has := slices.Contains(candidate.RepoIDs, workspace.RepoID(repo))
		anywhere = anywhere || has
		if string(candidate.ID) == project {
			known, inProject = true, has
		}
	}
	switch {
	case !known:
		return agentRegisterInvalidArguments("project " + project + " is not registered in the workspace")
	case repo != "" && project != "" && !inProject:
		return agentRegisterInvalidArguments("repo " + repo + " is not a repository of project " + project)
	case repo != "" && !anywhere:
		return agentRegisterInvalidArguments("repo " + repo + " is not registered in the workspace")
	}
	return nil
}

// sessionFlag supplies a command's provider or provider:session default.
// Explicit flags also work outside a session and in an ambiguous environment.
func sessionFlag(cmd *cobra.Command, name string, value *string, invalid func(string) error) error {
	if cmd.Flags().Changed(name) {
		return nil
	}
	provider, session, err := optionalAgentSession()
	if err != nil {
		return invalid("both CLAUDE_CODE_SESSION_ID and CODEX_THREAD_ID are set; pass --" + name)
	}
	if session == "" {
		return invalid("--" + name + " is required")
	}
	if name == "provider" {
		*value = provider
	} else {
		*value = provider + ":" + session
	}
	return nil
}

// agentSession reads the provider and its session ID from the environment.
func agentSession() (provider, session string, err error) {
	provider, session, err = optionalAgentSession()
	if err != nil {
		return "", "", err
	}
	if session == "" {
		return "", "", agentRegisterInvalidArguments("no session in the environment: CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID must be set")
	}
	return provider, session, nil
}

func optionalAgentSession() (provider, session string, err error) {
	for _, candidate := range agentregister.Providers {
		if value := os.Getenv(intelligenceSessionVariables[candidate]); value != "" {
			if session != "" {
				return "", "", agentRegisterInvalidArguments("both CLAUDE_CODE_SESSION_ID and CODEX_THREAD_ID are set; exactly one must name this session")
			}
			provider, session = candidate, value
		}
	}
	return provider, session, nil
}

// agentWorkspace is what the workspace that contains the working directory
// says: its Projects, and whether a directory lies under a registered path.
type agentWorkspace struct {
	projects []workspace.ProjectRecord
	repos    []workspace.RepoRecord
	inRepo   func(cwd string) bool
	files    workspace.FileSystem
	physical func(string) string
}

func (d agentRegisterDependencies) readWorkspace() (agentWorkspace, error) {
	physical := agentPhysicalPath(d.workspace.Files)
	projects, repos, paths, err := workspace.DefinedProjectPaths(d.workspace)
	if err != nil {
		return agentWorkspace{}, err
	}
	for i := range paths {
		paths[i] = physical(paths[i])
	}
	return agentWorkspace{projects: projects, repos: repos, files: d.workspace.Files, physical: physical, inRepo: func(cwd string) bool {
		cwd = physical(cwd)
		for _, path := range paths {
			if workspace.PathWithin(path, cwd) {
				return true
			}
		}
		return false
	}}, nil
}

// agentPhysicalPath resolves the symbolic links of a path, or cleans a path
// that cannot be resolved.
func agentPhysicalPath(files workspace.FileSystem) func(string) string {
	return func(path string) string {
		if resolved, err := files.EvalSymlinks(path); err == nil {
			return resolved
		}
		return filepath.Clean(path)
	}
}

// agentWorkspaceError names why the workspace could not be read by its fixed
// class, never by a detail with paths; "" when err is nil.
func agentWorkspaceError(err error) string {
	var projectError *workspace.ProjectError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &projectError):
		return string(projectError.Class)
	}
	return "workspace_unreadable"
}

// agentSource is a source that is ok, or unavailable when failure says why.
func agentSource(name, failure string) agentListSource {
	if failure != "" {
		return agentListSource{Source: name, Status: "unavailable", Error: failure}
	}
	return agentListSource{Source: name, Status: "ok"}
}

// agentStatusPosts reads the status posts of one Project and its files that
// cannot be read.
func agentStatusPosts(project workspace.ProjectRecord) ([]agentregister.Status, []agentstatus.InvalidFile, error) {
	store, err := openAgentStatus(project)
	if err != nil {
		return nil, nil, err
	}
	result, err := store.List()
	if err != nil {
		return nil, nil, err
	}
	var posts []agentregister.Status
	for _, item := range result.Items {
		posts = append(posts, agentregister.Status{Project: string(project.ID), Item: item})
	}
	return posts, result.Invalid, nil
}

func agentHasWorkInProgress(name string, status agentregister.Status, records []agentregister.Record, observed []agentwork.Observation) bool {
	return status.State == agentstatus.StateWaitingBackground && !status.Expired ||
		len(liveDelegatesOf(name, records, observed)) > 0
}

// agentStatuses picks the status post of each actor: the one in the Project
// the actor is registered in, else the one reported last.
func agentStatuses(records []agentregister.Record, posts []agentregister.Status) map[string]agentregister.Status {
	registered := map[string]string{}
	for _, r := range records {
		registered[r.Actor] = r.Project
	}
	statuses := map[string]agentregister.Status{}
	for _, post := range posts {
		current, found := statuses[post.Actor]
		project := registered[post.Actor]
		if !found || post.Project == project || (current.Project != project && post.ReportedAt > current.ReportedAt) {
			statuses[post.Actor] = post
		}
	}
	return statuses
}

// agentHerdrReading is one reading of Herdr's agents and tabs, and the
// context use read from their panes by pane.
type agentHerdrReading struct {
	agents  []agentwork.Observation
	listed  bool
	tabs    []agentwork.Tab
	err     string
	context map[string]int
}

const (
	// agentContextLines is how much of a pane the status line is read from.
	agentContextLines = 30
	// agentContextWait bounds each pane read, agentContextReaders how many
	// are waited for at once, so a pane that hangs never holds up the list.
	agentContextWait    = 500 * time.Millisecond
	agentContextReaders = 8
)

func (r *agentHerdrReading) readPaneContext(herdr agentHerdr, store agentregister.Store, now time.Time, actor, pane string) *int {
	if provider, session, _ := strings.Cut(actor, ":"); provider == agentregister.Providers[0] {
		used, _ := store.ClaudeContext(session, now)
		return used
	}
	for i, agent := range r.agents {
		if agent.Pane == pane {
			single := agentHerdrReading{agents: r.agents[i : i+1]}
			single.readContexts(herdr)
			if used, known := single.context[pane]; known {
				return &used
			}
			return nil
		}
	}
	return nil
}

// readContexts reads the context use of each Codex pane. A pane
// that cannot be read within agentContextWait, or shows none, is left out.
func (r *agentHerdrReading) readContexts(herdr agentHerdr) {
	r.context = map[string]int{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, agentContextReaders)
	for _, agent := range r.agents {
		if agent.Provider != agentregister.Providers[1] {
			continue
		}
		wg.Add(1)
		go func(pane string) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			read := make(chan string, 1)
			go func() {
				if screen, err := herdr.PaneText(pane, agentContextLines, false); err == nil {
					read <- screen
				}
				close(read)
			}()
			timer := time.NewTimer(agentContextWait)
			defer timer.Stop()
			select {
			case screen, ok := <-read:
				if used, known := agentinput.CodexContext(screen); ok && known {
					mu.Lock()
					r.context[pane] = used
					mu.Unlock()
				}
			case <-timer.C:
			}
		}(agent.Pane)
	}
	wg.Wait()
}

func (d agentRegisterDependencies) readHerdr() *agentHerdrReading {
	reading := &agentHerdrReading{}
	agents, err := d.herdr.List()
	if err != nil {
		reading.err = err.Error()
		return reading
	}
	reading.agents, reading.listed = agents, true
	reading.readTabs(d.herdr)
	return reading
}

// workspaceLabels are Herdr's workspace labels by workspace ID, read once;
// none when Herdr did not list the agents or does not answer.
func (r *agentHerdrReading) workspaceLabels(herdr agentHerdr) map[string]string {
	labels := map[string]string{}
	if !r.listed {
		return labels
	}
	workspaces, err := herdr.Workspaces()
	if err != nil {
		return labels
	}
	for _, workspace := range workspaces {
		labels[workspace.ID] = workspace.Label
	}
	return labels
}

func (r *agentHerdrReading) readTabs(herdr agentHerdr) {
	tabs, err := herdr.Tabs()
	r.tabs, r.err = tabs, ""
	if err != nil {
		r.tabs, r.err = nil, err.Error()
	}
}

func (r *agentHerdrReading) registerWithClaudeContext(store agentregister.Store, records []agentregister.Record, now time.Time) agentregister.Herdr {
	herdr := r.register()
	sessions := make(map[int]string)
	for actor, binding := range agentregister.Bind(records, herdr.Agents) {
		if binding.Stale {
			_, session, _ := strings.Cut(actor, ":")
			sessions[binding.Indexes[0]] = session
		}
	}
	for i := range herdr.Agents {
		agent := &herdr.Agents[i]
		if agent.Provider == agentregister.Providers[0] {
			session := agent.Session
			if bound, ok := sessions[i]; ok {
				session = bound
			}
			agent.ContextUsedPercent, _ = store.ClaudeContext(session, now)
		}
	}
	return herdr
}

func (r *agentHerdrReading) register() agentregister.Herdr {
	herdr := agentregister.Herdr{Tabs: map[string]string{}, Error: r.err}
	if r.listed {
		herdr.Agents = []agentregister.LiveAgent{}
	}
	for _, agent := range r.agents {
		live := agentregister.LiveAgent{Name: agent.Name, Provider: agent.Provider, Session: agent.Session, State: agent.Status,
			Pane: agent.Pane, Tab: agent.Tab, ForegroundCwd: agent.ForegroundCwd}
		if used, found := r.context[agent.Pane]; found {
			live.ContextUsedPercent = &used
		}
		herdr.Agents = append(herdr.Agents, live)
	}
	for _, tab := range r.tabs {
		herdr.Tabs[tab.ID] = tab.Label
	}
	return herdr
}

func agentRegisterInvalidArguments(detail string) error {
	return &agentregister.Error{Class: agentregister.ClassInvalidArguments, Detail: detail}
}

func agentsNeedAdvice(agents []agentregister.Agent) bool {
	for _, a := range agents {
		if a.Model != "" && a.Observed.Pane != "" && a.Provider != "" {
			return true
		}
	}
	return false
}

func addAgentAdvice(agents []agentregister.Agent, assessment quota.Assessment) {
	for i := range agents {
		a := &agents[i]
		if a.Model == "" || a.Observed.Pane == "" {
			continue
		}
		source := quota.Source(a.Provider)
		known := false
		for _, p := range assessment.Providers {
			if p.Source == source {
				known = p.Unknown == ""
			}
		}
		if !known {
			continue
		}
		guard := quota.CheckStart(assessment, source, a.Model, a.Role == taskactor.RoleReviewer)
		deviation, reason := "", ""
		switch guard.Code {
		case quota.CodeFloor:
			deviation, reason = agentregister.DeviationModelNotAdvised, "provider is at or below the quota floor"
		case quota.CodeModelExhausted:
			deviation, reason = agentregister.DeviationModelNotAdvised, "model is reported exhausted"
		case quota.CodeSkewed:
			deviation, reason = agentregister.DeviationProviderNotAdvised, "provider has under a third of the other provider's quota capacity"
		}
		if deviation == "" && assessment.Preference != nil && assessment.Preference.Provider != source {
			deviation, reason = agentregister.DeviationProviderNotAdvised, "owner preference for "+string(assessment.Preference.Provider)
		}
		if deviation != "" {
			a.Deviations = append(a.Deviations, deviation)
			a.Advice = map[string]string{deviation: reason}
		}
	}
}
