package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// Fixed JSON contract names of the agent-status readbacks.
const (
	agentStatusReadbackKind  = "PlyAgentStatusReadback@1"
	agentStatusListKind      = "PlyAgentStatusList@1"
	agentStatusClearKind     = "PlyAgentStatusClear@1"
	agentStatusSchemaVersion = 1
	agentStatusRestartReady  = "restart_ready"
)

func newAgentStatusCommand(d agentRegisterDependencies) *cobra.Command {
	command := &cobra.Command{
		Use:   "agent-status",
		Short: "Set, clear and list the status agents report about themselves in a Project",
		Long: "An agent reports what a terminal cannot show: that it works, waits for its own background job, delegate or plan (waiting_background), waits for a human (needs_answer), is done, is ready for a restart (restart_ready, role planner only: set refuses it for an agent registered with another role), or has stopped on an error it cannot resolve itself (failed). Ply stores one post per actor and never contacts the agent.\n" +
			"Every post expires: --for is required, at most 4h, or 24h for needs_answer, restart_ready and failed. list shows expired posts with expired: true; set removes other actors' posts expired for over 24 hours.\n" +
			"ply agent message send and deliver replace the recipient's post with working for 4h after a message is delivered, unless the recipient wrote its own post while the delivery ran; that post stays. A waiting ply workflow input question gives its session the needs_answer emoji while leaving the stored post as it is.\n" +
			"set and clear show the status emoji and the agent's name as Herdr's display agent of its pane (pane metadata of source ply, only while an agent of its provider is in the pane), when the agent is registered with ply agent hello from a directory in this workspace. The pane is the one ply agent list binds the agent to (where Herdr shows its session, or the pane a newer post took over); a post bound to no pane, such as one another session took over, is not reported. forget clears that pane only when the register still binds the forgotten session to it; otherwise Herdr's time limit and the next Ply event end the display. Herdr ends the display when the post expires; a waiting question and no post have no time limit. Ply reports only on its own events: set, clear, hello, forget, a delivered message, and a question that starts or stops waiting (asked, answered or withdrawn; a repeated ask or withdraw that changes nothing writes nothing). The emoji by " + agenttab.Legend() + ". Other states clear Ply's display. The answer carries display (pane, text, cleared, ttl_ms, error); a Herdr error never stops the command.\n" +
			"Posts are files in <project wrapper>/data/agent-status/.\n" +
			"Without --project the single Project whose wrapper contains the current directory is used.",
		Example: "  ply agent-status set --project ply --actor claude:<session-id> --pane w7:pT --state waiting_background --ref PLAN-40 --for 30m\n" +
			"  ply agent-status list --project ply --format json\n" +
			"  ply agent-status clear --project ply --actor claude:<session-id>",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return agentStatusInvalidArguments("unknown agent-status command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	// Flag errors from pflag repeat the raw input, so the detail names only the flag.
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return agentStatusInvalidArguments(flagErrorDetail(err))
	})

	var project, format, actor, pane, state, ref, duration, provider string
	addFlags := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		command.AddCommand(c)
		return c
	}
	validate := func(required ...string) cobra.PositionalArgs {
		return func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return agentStatusInvalidArguments(fmt.Sprintf("expected no positional arguments, got %d", len(args)))
			}
			if format != "text" && format != "json" {
				return agentStatusInvalidArguments("--format must be text or json")
			}
			for _, name := range required {
				if !cmd.Flags().Changed(name) {
					return agentStatusInvalidArguments("--" + name + " is required")
				}
			}
			return nil
		}
	}
	var resolved workspace.ProjectRecord
	open := func() (agentstatus.Store, error) {
		var err error
		if resolved, err = resolveAgentStatusProject(d.workspace, project); err != nil {
			return agentstatus.Store{}, err
		}
		return openAgentStatus(resolved)
	}

	setCommand := addFlags(&cobra.Command{
		Use:   "set [--actor <provider:id>] [--pane <wX:pY>] --state <state> [--ref <id>] --for <duration>",
		Short: "Replace your own post and print it",
		Long: "States: " + strings.Join(agentstatus.States, ", ") + ". --ref is an ID such as ASSIGNMENT-61, PLAN-36/arch or a backlog ID, never free text. --for is a Go duration such as 30m or 2h.\n" +
			"Ply sets reported_at and expires_at. Set again to renew; clear when you continue, finish or restart.\n" +
			"For needs_answer, set warns on stderr if no question waits for the actor in the Project or if questions could not be checked.\n" +
			"done from an agent registered in the Project with role delegate or reviewer also starts ply agent close <name> --when-idle --actor <actor> as a process of its own, which closes the agent's tab when its turn has ended, unless a message delivered to it is not yet taken (see ply agent close). restart_ready from an agent with role planner starts the same close, with --stop-message, only when the last request of ply agent stop made for its session is taken or done by it, not answered and without a logged close; an ordinary restart_ready closes nothing. Other roles and states are never closed by a post.\n" +
			"After writing done for an actor registered in the Project with an agent name, Ply requests that agent’s wake job in this Project when one exists. A request failure prints a warning on stderr and leaves the post written.",
		Args: validate("state", "for"),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := sessionFlag(cmd, "actor", &actor, agentStatusInvalidArguments); err != nil {
				return err
			}
			if !cmd.Flags().Changed("pane") {
				store, err := d.store()
				if err != nil {
					return fmt.Errorf("resolve --pane: %w", err)
				}
				post, err := agentPost(store, actor)
				if err != nil {
					return fmt.Errorf("supply --pane or register the actor: %w", err)
				}
				pane = post.RegisteredPane
				if pane == "" {
					return agentStatusInvalidArguments("--pane is required when the actor has no registered pane")
				}
			}
			parsed, err := time.ParseDuration(duration)
			if err != nil {
				return agentStatusInvalidArguments("--for must be a duration such as 30m or 2h")
			}
			if err := d.checkPlannerState(actor, state); err != nil {
				return err
			}
			s, err := open()
			if err != nil {
				return err
			}
			item, err := s.Set(actor, pane, state, ref, parsed)
			if err != nil {
				return err
			}
			if activeNeedsAnswer(item) {
				waiting, err := d.waitingQuestionActors(resolved)
				switch {
				case err != nil:
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not check for a waiting question for %s in Project %s: %v\n", item.Actor, resolved.ID, err)
				case !waiting[item.Actor]:
					fmt.Fprintf(cmd.ErrOrStderr(), "warning: needs_answer, but no question in ply workflow input waits for %s in Project %s. Ask with the ply-human-input skill so a card waits for the owner; if a card is not possible, say why in your chat. ply agent list shows %s until a question waits.\n", item.Actor, resolved.ID, agentregister.DeviationNeedsAnswerWithoutQuestion)
				}
			}
			display := d.syncAgentDisplay(actor, cmd.ErrOrStderr())
			if item.State == agentstatus.StateDone {
				d.requestWakeWhenDone(cmd.ErrOrStderr(), resolved, actor)
			}
			if item.State == agentstatus.StateDone || item.State == agentStatusRestartReady {
				d.closeWhenDone(cmd.ErrOrStderr(), resolved, actor, item.State)
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string              `json:"kind"`
					SchemaVersion int                 `json:"schema_version"`
					Project       workspace.ProjectID `json:"project"`
					Item          agentstatus.Item    `json:"item"`
					Display       *agentDisplay       `json:"display,omitempty"`
				}{agentStatusReadbackKind, agentStatusSchemaVersion, resolved.ID, item, display})
			}
			var out strings.Builder
			out.WriteString(agentStatusLine(item))
			writeAgentDisplayFailure(&out, display)
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	})
	setCommand.Flags().StringVar(&actor, "actor", "", "your agent label, <provider>:<id> (default: this session)")
	setCommand.Flags().StringVar(&pane, "pane", "", "your Herdr pane, such as w7:pT (default: the actor's registered pane)")
	setCommand.Flags().StringVar(&state, "state", "", "one of "+strings.Join(agentstatus.States, ", ")+" (required)")
	setCommand.Flags().StringVar(&ref, "ref", "", "optional ID of what you wait for or work on")
	setCommand.Flags().StringVar(&duration, "for", "", "how long the post holds, at most 4h or 24h for needs_answer, restart_ready and failed (required)")

	clearCommand := addFlags(&cobra.Command{
		Use:   "clear [--actor <provider:id>]",
		Short: "Remove your own post",
		Long:  "Clearing a missing post is not an error; removed says whether a post was removed.",
		Args:  validate(),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := sessionFlag(cmd, "actor", &actor, agentStatusInvalidArguments); err != nil {
				return err
			}
			s, err := open()
			if err != nil {
				return err
			}
			removed, err := s.Clear(actor)
			if err != nil {
				return err
			}
			display := d.syncAgentDisplay(actor, cmd.ErrOrStderr())
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string              `json:"kind"`
					SchemaVersion int                 `json:"schema_version"`
					Project       workspace.ProjectID `json:"project"`
					Actor         string              `json:"actor"`
					Removed       bool                `json:"removed"`
					Display       *agentDisplay       `json:"display,omitempty"`
				}{agentStatusClearKind, agentStatusSchemaVersion, resolved.ID, actor, removed, display})
			}
			var out strings.Builder
			fmt.Fprintf(&out, "%s removed: %t\n", actor, removed)
			writeAgentDisplayFailure(&out, display)
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	})
	clearCommand.Flags().StringVar(&actor, "actor", "", "your agent label, <provider>:<id> (default: this session)")

	turnEndCommand := addFlags(&cobra.Command{
		Use:   "turn-end [--provider claude]",
		Short: "Ask an agent to report its state when its turn ends while its post says working",
		Long:  "The Stop hook ply agent start gives Claude runs this when a turn ends. It reads the hook input on stdin (session_id, stop_hook_active) and finds the post of <provider>:<session_id> in the Project. While that post is a valid working post, it prints a Stop hook answer that blocks the end of the turn once and names the ply agent-status set command for waiting_background, needs_answer or done. The second stop of the same turn (stop_hook_active), no post, another state, no Project or input it cannot read print nothing, so the turn ends.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate()(cmd, args); err != nil {
				return err
			}
			if err := sessionFlag(cmd, "provider", &provider, agentStatusInvalidArguments); err != nil {
				return err
			}
			if provider != "claude" {
				return agentStatusInvalidArguments("--provider must be claude")
			}
			return nil
		},
		// A hook writes nothing: the root initializer may install profiles.
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE: func(cmd *cobra.Command, args []string) error {
			var input struct {
				SessionID      string `json:"session_id"`
				StopHookActive bool   `json:"stop_hook_active"`
			}
			if err := json.NewDecoder(cmd.InOrStdin()).Decode(&input); err != nil || input.SessionID == "" || input.StopHookActive {
				return nil
			}
			s, err := open()
			if err != nil {
				return nil
			}
			result, err := s.List()
			if err != nil {
				return nil
			}
			actor := provider + ":" + input.SessionID
			for _, item := range result.Items {
				if item.Actor == actor && item.State == agentstatus.StateWorking && !item.Expired {
					return writeAssignmentJSON(cmd.OutOrStdout(), struct {
						Decision string `json:"decision"`
						Reason   string `json:"reason"`
					}{"block", turnEndReason(resolved.ID, item)})
				}
			}
			return nil
		},
	})
	turnEndCommand.Flags().StringVar(&provider, "provider", "", "the provider of the session; only claude has the hook (default: this session's provider)")

	var projects []string
	listCommand := &cobra.Command{
		Use:   "list",
		Short: "List every post of the Project by actor, with expiry computed now",
		Long: "Files that cannot be read are listed under invalid. Text lines are <actor> <state> <pane> [<ref>] until <expires_at>, with (expired) when it has passed.\n" +
			"With --project repeated, the posts of every Project are listed in the order given, with one observed_at: JSON has projects instead of project, project_outcomes lists each Project result, and every item and invalid entry has project_id. A Project whose posts cannot be read has one invalid entry with an empty file. Text lines start with the Project ID.",
		Args: validate(),
		RunE: func(cmd *cobra.Command, args []string) error {
			if problem := repeatedFlagProblem("project", projects); problem != "" {
				return agentStatusInvalidArguments(problem)
			}
			if len(projects) > 1 {
				return listAgentStatusOfProjects(cmd.OutOrStdout(), d, projects, format)
			}
			project = strings.Join(projects, "")
			s, err := open()
			if err != nil {
				return err
			}
			result, err := s.List()
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string              `json:"kind"`
					SchemaVersion int                 `json:"schema_version"`
					Project       workspace.ProjectID `json:"project"`
					agentstatus.ListResult
				}{agentStatusListKind, agentStatusSchemaVersion, resolved.ID, result})
			}
			var out strings.Builder
			writeAgentStatusText(&out, "", result.Items, result.Invalid)
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	}
	listCommand.Flags().StringArrayVar(&projects, "project", nil, "Project ID, repeatable (default: the Project whose wrapper contains the current directory)")
	listCommand.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	command.AddCommand(listCommand)
	return command
}

// projectStatusItem and projectStatusInvalid are the rows of a list of
// several Projects.
type projectStatusItem struct {
	ProjectID workspace.ProjectID `json:"project_id"`
	agentstatus.Item
}

type projectStatusInvalid struct {
	ProjectID workspace.ProjectID `json:"project_id"`
	agentstatus.InvalidFile
}

func listAgentStatusOfProjects(stdout io.Writer, d agentRegisterDependencies, projects []string, format string) error {
	records, _, err := workspace.ResolveDefinedProjectsWithRoot(d.workspace, projects)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Second)
	ids := []workspace.ProjectID{}
	items := []projectStatusItem{}
	invalid := []projectStatusInvalid{}
	var out strings.Builder
	outcomes := make([]workspace.ProjectOutcome, 0, len(records))
	for _, record := range records {
		ids = append(ids, record.ID)
		result, err := listAgentStatusAt(record, now)
		var code string
		if typed, ok := errors.AsType[*agentstatus.Error](err); ok {
			code = typed.Class
		}
		outcomes = append(outcomes, workspace.NewProjectOutcome(record.ID, code, err))
		if err != nil {
			result = agentstatus.ListResult{Invalid: []agentstatus.InvalidFile{{Error: err.Error()}}}
		}
		for _, item := range result.Items {
			items = append(items, projectStatusItem{record.ID, item})
		}
		for _, file := range result.Invalid {
			invalid = append(invalid, projectStatusInvalid{record.ID, file})
		}
		writeAgentStatusText(&out, string(record.ID)+" ", result.Items, result.Invalid)
	}
	if format == "json" {
		return writeAssignmentJSON(stdout, struct {
			Kind            string                     `json:"kind"`
			SchemaVersion   int                        `json:"schema_version"`
			Projects        []workspace.ProjectID      `json:"projects"`
			ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes"`
			ObservedAt      string                     `json:"observed_at"`
			Items           []projectStatusItem        `json:"items"`
			Invalid         []projectStatusInvalid     `json:"invalid"`
		}{agentStatusListKind, agentStatusSchemaVersion, ids, outcomes, now.Format(time.RFC3339), items, invalid})
	}
	_, err = io.WriteString(stdout, out.String())
	return err
}

func listAgentStatusAt(project workspace.ProjectRecord, now time.Time) (agentstatus.ListResult, error) {
	s, err := openAgentStatus(project)
	if err != nil {
		return agentstatus.ListResult{}, err
	}
	return s.ListAt(now)
}

func writeAgentStatusText(out *strings.Builder, prefix string, items []agentstatus.Item, invalid []agentstatus.InvalidFile) {
	for _, item := range items {
		out.WriteString(prefix + agentStatusLine(item))
	}
	for _, file := range invalid {
		fmt.Fprintf(out, "%sinvalid %s: %s\n", prefix, file.File, file.Error)
	}
}

// turnEndReason asks the agent of item to report its state before its turn
// ends and names the command.
func turnEndReason(project workspace.ProjectID, item agentstatus.Item) string {
	ref := ""
	if item.Ref != "" {
		ref = " (ref " + item.Ref + ")"
	}
	return fmt.Sprintf("Your Ply status is still working%s. Before your turn ends, report where you stand: waiting_background while your own background job, delegate or plan runs, needs_answer when you wait for the human, done when nothing is left. Run: ply agent-status set --project %s --actor %s --pane %s --state <state> --for <duration> --ref <id> (skill ply-agent-status).", ref, project, item.Actor, item.Pane)
}

func openAgentStatus(project workspace.ProjectRecord) (agentstatus.Store, error) {
	directory, err := project.Data().AgentStatus()
	if err != nil {
		return agentstatus.Store{}, err
	}
	return agentstatus.Open(directory), nil
}

func activeNeedsAnswer(item agentstatus.Item) bool {
	return item.State == agentstatus.StateNeedsAnswer && !item.Expired
}

func (d agentRegisterDependencies) waitingQuestionActors(project workspace.ProjectRecord) (map[string]bool, error) {
	ws, err := workspace.ObserveContaining(d.workspace)
	if err != nil {
		return nil, fmt.Errorf("workspace: %s", agentWorkspaceError(err))
	}
	dir, err := project.Data().Work()
	if err != nil {
		return nil, err
	}
	return humaninput.WaitingQuestionActors(workspace.ProjectWork{Workspace: ws.Root, Project: project.ID, Dir: dir})
}

func agentStatusLine(item agentstatus.Item) string {
	fields := []string{item.Actor, item.State, item.Pane}
	if item.Ref != "" {
		fields = append(fields, item.Ref)
	}
	line := strings.Join(fields, " ") + " until " + item.ExpiresAt
	if item.Expired {
		line += " (expired)"
	}
	return line + "\n"
}

// resolveAgentStatusProject maps Project lookup failures to fixed details
// without paths, as resolvePlanProject does.
func resolveAgentStatusProject(d workspace.Dependencies, value string) (workspace.ProjectRecord, error) {
	project, err := resolveAssignmentProject(d, value)
	var projectError *workspace.ProjectError
	if err != nil && !errors.As(err, &projectError) {
		return workspace.ProjectRecord{}, &agentstatus.Error{Class: agentstatus.ClassIOError, Detail: "could not resolve the project"}
	}
	return project, err
}

// agentCloseWhenDoneRoles are the roles whose done post closes the agent's
// tab. A planner is closed only after a stop request (see closeWhenDone);
// every other role is never closed by Ply itself.
var agentCloseWhenDoneRoles = []string{"delegate", "reviewer"}

func (d agentRegisterDependencies) requestWakeWhenDone(stderr io.Writer, project workspace.ProjectRecord, actor string) {
	store, err := d.store()
	var post agentregister.Record
	if err == nil {
		post, _, err = store.Find(actor)
	}
	if err == nil && post.Name != "" && post.Project == string(project.ID) {
		var jobs loop.Store
		if jobs, err = loop.Open(string(project.ID), project.Data()); err == nil {
			err = jobs.RequestWake(post.Name)
		}
	}
	warnWakeRequest(stderr, string(project.ID), err)
}

// closeWhenDone starts ply agent close --when-idle, detached and from the
// workspace root, for an actor registered in project with one of
// agentCloseWhenDoneRoles whose state is done, or with role planner whose
// state is restart_ready while a stop request of ply agent stop can start
// its close (readyStop), which the close gets. The agent runs set inside its turn, so
// the close itself must wait for the turn to end and cannot run here; it gets
// the actor and reads the role again when it closes. An actor without a
// register post starts nothing; a start that fails is a warning.
func (d agentRegisterDependencies) closeWhenDone(stderr io.Writer, project workspace.ProjectRecord, actor, state string) {
	if d.detach == nil {
		return
	}
	store, err := d.store()
	if err != nil {
		return
	}
	post, err := agentPost(store, actor)
	if err != nil || post.Project != string(project.ID) {
		return
	}
	args := []string{"agent", "close", post.Name, "--when-idle", "--project", post.Project, "--actor", actor}
	switch {
	case state == agentstatus.StateDone && slices.Contains(agentCloseWhenDoneRoles, post.Role):
	case state == agentStatusRestartReady && post.Role == agenttab.RolePlanner:
		stop := readyStop(project, post.Name, actor)
		if stop == "" {
			return
		}
		args = append(args, "--stop-message", stop)
	default:
		return
	}
	root, err := d.workspaceRoot()
	if err == nil {
		err = d.detach(root, args...)
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: could not start the close of %s: %v\n", post.Name, err)
	}
}

// readyStop is the last stop request to name in project made for actor, when
// checkStop finds that it can start a close of actor, or "". A request that
// cannot be read is none.
func readyStop(project workspace.ProjectRecord, name, actor string) string {
	dir, err := project.Data().Assignments()
	if err != nil {
		return ""
	}
	list, err := assignment.Open(dir).ListAll(assignment.Filter{Refs: []string{agentStopRef(name), agentStopSessionRef(actor)}})
	if err != nil || len(list.Items) == 0 {
		return ""
	}
	id := list.Items[len(list.Items)-1].ID
	if reason, err := checkStop(project, id, name, actor, false); err != nil || reason != "" {
		return ""
	}
	return id
}

// checkPlannerState refuses restart_ready for an actor registered with
// another role than planner. An actor without a register post is not refused,
// since its role is unknown.
func (d agentRegisterDependencies) checkPlannerState(actor, state string) error {
	if state != agentStatusRestartReady {
		return nil
	}
	store, err := d.store()
	if err != nil {
		return nil
	}
	records, _, err := store.List()
	if err != nil {
		return nil
	}
	for _, r := range records {
		if r.Actor == actor && r.Role != agenttab.RolePlanner {
			return agentStatusInvalidArguments("restart_ready is only for role planner; this agent is registered as " + r.Role)
		}
	}
	return nil
}

func agentStatusInvalidArguments(detail string) error {
	return &agentstatus.Error{Class: agentstatus.ClassInvalidArguments, Detail: detail}
}

func init() {
	RootCmd.AddCommand(newAgentStatusCommand(systemAgentRegisterDependencies()))
}
