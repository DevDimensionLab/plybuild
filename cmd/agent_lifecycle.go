package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentretire"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

type agentLifecycleHerdr interface {
	Get(agentwork.Identity) (agentwork.Observation, error)
	CloseTab(tab string) error
	Wait(context.Context, agentwork.Identity, []string, *uint64) (agentwork.Observation, error)
}

// agentCloseWait is how long close --when-idle waits for Herdr to show the
// agent idle or done before it gives up.
const agentCloseWait = 30 * time.Minute

// Codes of an agent_close entry in the agent choice log: the tab was closed,
// the agent is no longer one to close (see closeWhenIdle), or a check or the
// wait stopped the close.
const (
	agentCloseClosed   = "closed"
	agentCloseDeclined = "declined"
	agentCloseStopped  = "stopped"

	agentCloseRoleNotClosable    = "role_not_closable"
	agentCloseMessageNotTaken    = "message_not_taken"
	agentCloseIdentityChanged    = "identity_changed"
	agentCloseOtherSession       = "other_session"
	agentCloseStopRequestMissing = "stop_request_missing"
	agentCloseWaitFailed         = "wait_failed"
	agentCloseNoStatus           = "no_status"
	agentCloseStatusNotReady     = "status_not_ready"
	agentCloseStatusExpired      = "status_expired"
	agentCloseDeliveryUnreadable = "delivery_unreadable"
	agentCloseStopBlocked        = "stop_blocked"
)

// agentObservationError marks a failed read that can be retried before an effect.
type agentObservationError struct{ error }

func (e agentObservationError) Unwrap() error { return e.error }
func isAgentObservationError(err error) bool {
	var observation agentObservationError
	return errors.As(err, &observation)
}

// errNoLiveAgent says that Herdr shows no agent of a registered name.
var errNoLiveAgent = errors.New("no live registered agent")

var errAgentIdentityChanged = errors.New("the agent's Herdr identity changed")

func newAgentCloseCommand(d agentRegisterDependencies) *cobra.Command {
	var project, actor, stop string
	var force, whenIdle bool
	c := &cobra.Command{
		Use:   "close <name>",
		Short: "Close a registered agent or retire its absent post",
		Long: "Close the Herdr tab of the named agent in the selected Project (by default the Project of the current directory).\n" +
			"A live agent must identify one Herdr pane. A manual close can also retire a single registered post with that name when Herdr confirms its absence.\n" +
			"By default, the agent must be idle or done and the tab must contain only its pane. If the registered start directory is inside an active Epic or Task worktree, that worktree must be clean; a worktree that is gone holds no work and does not stop the close.\n" +
			"--force overrides the state, worktree and other-pane checks. Ply confirms that the tab is gone before reporting success.\n" +
			"--when-idle is the close of an agent that has reported done, or of a planner that has prepared a stop: ply agent-status set --state done starts it, as a process of its own, for an agent with role delegate or reviewer, as does ply assignment done of an Assignment that started such an agent, and ply agent-status set --state restart_ready for an agent with role planner with a stop request of ply agent stop it can use (see below), given as --stop-message, with --actor as the session that reported the state. A planner without --stop-message, and another role with it, is left at once. It waits until Herdr shows the agent idle or done, for at most 30 minutes, then takes the lock a message delivery to the agent holds and reads the register, the agent's status post and the messages to it again. The tab is left when the agent is no longer registered with the role it had when the close started, when the name is registered by another session than --actor, when the post does not say done (restart_ready for a planner) or has expired (a message was delivered, or the agent works again), unless every Assignment that started the delegate or reviewer is done, and when a message delivered to the agent is not yet taken (for a planner, one delivered since the stop request was made; an older one waits in Ply for the next start). For a planner it is also left unless the stop request was made for its session (the request carries the ref agent-stop-session:<actor>), is done by that session, is not answered with ply agent message reply (the agent says the stop is blocked) and has no logged close (a stop request is used once), and unless its input field is empty, so text the owner typed is not lost. Otherwise the tab is closed with the checks above. It cannot be combined with --force. A delegate or reviewer closed this way leaves the Herdr workspace of the tab on the agent's post, which ply agent list does not show: a new message to the agent starts its session again in a new tab there (see ply agent message send). When its starting Assignment is done and no open message to its name remains, Ply retires the post. Its conversation keeps its metadata. A close without --when-idle and the close of a planner retire the absent session after preserving its conversation metadata. Open messages of a retired non-planner are archived when they belong to that session. Open messages from a ply loop job to a closed planner are archived, except a request to prepare for compaction; the job sends a new one to its next session.\n" +
			"A close with --when-idle is logged in the agent choice log (ply agent choose log --name <name>) as event agent_close with code closed, declined (the agent is left for one of the reasons above) or stopped (a check or the wait stopped it) and the reason, and with --stop-message that request as its message. When the agent is already gone, nothing is logged.\n" +
			"A stopped close is also sent, with the delivery rules of ply agent message send, as a message from the agent to the agent that started it (started_by_agent in ply agent list), titled Ply lukket ikke <name>, with the reason and what the starter can do: fix the reason, or close the agent with ply agent close <name>. A declined close, and the close of an agent that no agent started, send nothing. The message does not change the outcome of the close; when it cannot be sent, ply agent close warns on stderr.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if actor != "" && !whenIdle {
				return agentRegisterInvalidArguments("--actor is only for --when-idle")
			}
			if stop != "" && !whenIdle {
				return agentRegisterInvalidArguments("--stop-message is only for --when-idle")
			}
			if whenIdle {
				if force {
					return agentRegisterInvalidArguments("--when-idle cannot be combined with --force")
				}
				_, err := d.closeWhenIdleAndLog(cmd, project, name, actor, stop)
				if err != nil {
					return fmt.Errorf("close %s: %w", name, err)
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s closed\n", name)
				return err
			}
			if err := d.closeByHand(cmd.Context(), cmd.ErrOrStderr(), project, name, force); err != nil {
				return err
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s closed\n", name)
			return err
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project of the registered agent")
	c.Flags().BoolVar(&force, "force", false, "close despite the agent's state, uncommitted changes or other panes in the tab")
	c.Flags().BoolVar(&whenIdle, "when-idle", false, "wait until Herdr shows the agent idle or done, then close it if its status post still says done (restart_ready for a planner) or every Assignment that started it is done")
	c.Flags().StringVar(&actor, "actor", "", "with --when-idle: the session that reported done, <provider>:<id>; an agent of another session is left")
	c.Flags().StringVar(&stop, "stop-message", "", "with --when-idle: the stop request of ply agent stop the close of a planner is for, ASSIGNMENT-<n>")
	return c
}

func (d agentRegisterDependencies) closeWhenIdleAndLog(cmd *cobra.Command, project, name, actor, stop string) (string, error) {
	code, reasonCode, closing, err := d.closeWhenIdle(cmd.Context(), cmd.ErrOrStderr(), project, name, actor, stop)
	if code != "" {
		entry := agentchoice.Entry{
			Event: agentchoice.EventAgentClose, By: agentChoiceBy(""), Target: name,
			Code: code, ReasonCode: cmp.Or(reasonCode, code), Message: stop,
		}
		if err != nil {
			entry.Reason = err.Error()
		}
		logAgentChoice(d.workspace, project, d.now(), cmd.ErrOrStderr(), entry)
	}
	if code == agentCloseStopped {
		d.tellStarter(cmd.ErrOrStderr(), closing, err)
	}
	return code, err
}

func (d agentRegisterDependencies) closeWhenIdle(ctx context.Context, stderr io.Writer, project, name, actor, stop string) (string, string, agentregister.Record, error) {
	var closing agentregister.Record
	role := ""
	resolve := func() (agentregister.Record, agentwork.Observation, string, string, error) {
		record, agent, err := d.registeredHerdrAgent(project, name, false)
		switch {
		case errors.Is(err, errNoLiveAgent):
			return record, agent, "", "", err
		case err != nil:
			return record, agent, agentCloseStopped, "", err
		case role == "" && !slices.Contains(agentCloseWhenDoneRoles, record.Role) && record.Role != agenttab.RolePlanner:
			return record, agent, agentCloseDeclined, agentCloseRoleNotClosable, fmt.Errorf("the agent's role is %s, not %s or %s", record.Role, strings.Join(agentCloseWhenDoneRoles, ", "), agenttab.RolePlanner)
		case role != "" && record.Role != role:
			return record, agent, agentCloseDeclined, agentCloseRoleNotClosable, fmt.Errorf("the agent's role is %s, not %s", record.Role, role)
		case actor != "" && record.Actor != actor:
			return record, agent, agentCloseDeclined, agentCloseOtherSession, fmt.Errorf("the agent is registered by another session than %s, which reported done", actor)
		}
		closing, role = record, record.Role
		return record, agent, "", "", nil
	}
	_, agent, code, reasonCode, err := resolve()
	switch {
	case err != nil:
		return code, reasonCode, closing, err
	case role == agenttab.RolePlanner && stop == "":
		return agentCloseDeclined, agentCloseStopRequestMissing, closing, fmt.Errorf("a planner is closed only for its stop request, given with --stop-message; see ply agent stop")
	case role != agenttab.RolePlanner && stop != "":
		return agentCloseDeclined, agentCloseRoleNotClosable, closing, fmt.Errorf("--stop-message is only for a planner; the agent's role is %s", role)
	}
	limit := uint64(agentCloseWait / time.Millisecond)
	matched, err := d.lifecycle.Wait(ctx, agent.Identity, []string{"idle", "done"}, &limit)
	if err != nil {
		if _, _, code, reasonCode, gone := resolve(); gone != nil {
			return code, reasonCode, closing, gone
		}
		return agentCloseStopped, agentCloseWaitFailed, closing, fmt.Errorf("wait for idle or done: %w", err)
	}
	found, err := resolveAssignmentProject(d.workspace, project)
	if err != nil {
		return agentCloseStopped, "", closing, err
	}
	directory, err := found.Data().Assignments()
	if err != nil {
		return agentCloseStopped, "", closing, err
	}
	lock, err := agentmessage.LockRecipient(directory, name)
	if err != nil {
		return agentCloseStopped, "", closing, err
	}
	defer func() { _ = lock.Release() }()
	record, current, code, reasonCode, err := resolve()
	if err != nil {
		return code, reasonCode, closing, err
	}
	if matched.Identity != agent.Identity || current.Identity != agent.Identity {
		return agentCloseStopped, agentCloseIdentityChanged, closing, errAgentIdentityChanged
	}
	status, err := openAgentStatus(found)
	if err != nil {
		return agentCloseStopped, "", closing, err
	}
	posts, err := status.List()
	if err != nil {
		return agentCloseStopped, "", closing, err
	}
	var post *agentstatus.Item
	for _, item := range posts.Items {
		if item.Actor == record.Actor {
			post = &item
		}
	}
	ready := agentstatus.StateDone
	startDone := false
	if role == agenttab.RolePlanner {
		ready = agentStatusRestartReady
	} else if startDone, err = agentretire.StartingAssignmentDone(found, record); err != nil {
		return agentCloseStopped, "", closing, err
	}
	switch {
	case startDone:
	case post == nil:
		return agentCloseDeclined, agentCloseNoStatus, closing, fmt.Errorf("the agent has no status post")
	case post.State != ready:
		return agentCloseDeclined, agentCloseStatusNotReady, closing, fmt.Errorf("the agent's status is %s, not %s", post.State, ready)
	case post.Expired:
		return agentCloseDeclined, agentCloseStatusExpired, closing, fmt.Errorf("the agent's %s post has expired", ready)
	}
	since, err := stopRequestedAt(directory, stop)
	if err != nil {
		return agentCloseStopped, "", closing, err
	}
	messages, err := assignment.Open(directory).ListOpen(assignment.Filter{View: assignment.ViewAvailable, To: name})
	if err != nil {
		return agentCloseStopped, "", closing, err
	}
	for _, message := range messages.Items {
		delivery, err := agentmessage.StatusOf(directory, message)
		if err != nil {
			return agentCloseStopped, "", closing, err
		}
		if delivery.Outcome != agentmessage.OutcomeDelivered {
			continue
		}
		// Every delivered message holds a delegate or reviewer, whatever
		// time its log holds.
		if since.IsZero() {
			return agentCloseDeclined, agentCloseMessageNotTaken, closing, fmt.Errorf("%s is delivered to the agent and not yet taken", message.ID)
		}
		at, err := time.Parse(time.RFC3339, delivery.At)
		if err != nil {
			return agentCloseStopped, agentCloseDeliveryUnreadable, closing, fmt.Errorf("read delivery time of %s: %w", message.ID, err)
		}
		if !at.Before(since) {
			return agentCloseDeclined, agentCloseMessageNotTaken, closing, fmt.Errorf("%s is delivered to the agent and not yet taken", message.ID)
		}
	}
	if role == agenttab.RolePlanner {
		reason, err := checkStop(found, stop, name, record.Actor, true)
		switch {
		case err != nil:
			return agentCloseStopped, "", closing, err
		case reason != "":
			return agentCloseDeclined, agentCloseStopBlocked, closing, errors.New(reason)
		}
	}
	if err := d.closeAgentTab(ctx, stderr, record, current, false, role == agenttab.RolePlanner); err != nil {
		if errors.Is(err, errAgentIdentityChanged) {
			return agentCloseStopped, agentCloseIdentityChanged, closing, err
		}
		return agentCloseStopped, "", closing, err
	}
	if role == agenttab.RolePlanner || current.Workspace == "" {
		return agentCloseClosed, "", closing, d.retireClosedAgent(stderr, record.Actor)
	}
	store, err := d.store()
	if err == nil {
		record, err = store.SetResume(record.Actor, current.Workspace)
	}
	if err != nil {
		return agentCloseClosed, "", closing, fmt.Errorf("the tab is closed, but a new message will not start the session again: %w", err)
	}

	w, err := d.readWorkspace()
	if err == nil {
		match := func(r agentregister.Record) bool { return r.Actor == record.Actor }
		err = d.retireAgentPosts(w.projects, record.Actor, agentregister.RetirementRule{Match: match}, match, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "warning: the tab is closed, but the agent post could not be retired: %v\n", err)
		}
		err = d.preserveConversation(w.projects, record.Actor)
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: the tab is closed, but its conversation metadata could not be saved: %v\n", err)
	}
	return agentCloseClosed, "", closing, nil
}

// stopRequestedAt is when the stop request stop in the assignments directory
// was made: only a message delivered since then holds the close of a planner,
// as it may be lost when the tab closes; an older one waits in Ply for the
// next start. Without stop (the close of a delegate or reviewer), or when it
// is not found (checkStop declines it), every delivered message holds the
// close.
func stopRequestedAt(directory, stop string) (time.Time, error) {
	if stop == "" {
		return time.Time{}, nil
	}
	request, err := assignment.Open(directory).Read(stop)
	var readErr *assignment.Error
	switch {
	case errors.As(err, &readErr) && (readErr.Class == assignment.ClassNotFound || readErr.Class == assignment.ClassInvalidArguments):
		return time.Time{}, nil
	case err != nil:
		return time.Time{}, err
	}
	at, err := time.Parse(time.RFC3339, request.CreatedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("read creation time of %s: %w", stop, err)
	}
	return at, nil
}

// tellStarter sends why a check stopped the close of closing, the
// registration the close is of, as a message from its name to the agent that
// started it (its started_by_agent). A close of no registration, or of one no
// agent started, tells nobody. A failure is a warning; the close is stopped
// all the same.
func (d agentRegisterDependencies) tellStarter(stderr io.Writer, closing agentregister.Record, reason error) {
	if d.messages == nil || closing.StartedByAgent == nil {
		return
	}
	name := closing.Name
	messages := d.messages()
	records, err := messages.records()
	if err == nil {
		text := fmt.Sprintf("Ply lukket ikke %s etter done: %v.\nRett årsaken, eller lukk med ply agent close %s --project %s.", name, reason, name, closing.Project)
		_, err = messages.sendMessage(stderr, records, *closing.StartedByAgent, name, "Ply lukket ikke "+name, strings.NewReader(text), nil, nil, nil)
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: the stopped close of %s was not told to its starter: %v\n", name, err)
	}
}

// closeByHand closes the tab of the named agent and removes the mark an
// earlier close of Ply left on its post (see closeWhenIdle): the agent is
// gone, and no message starts its session. The close holds the lock a
// delivery to the agent takes, so no delivery sends into the closing tab or
// starts the session while the mark is still there.
func (d agentRegisterDependencies) closeByHand(ctx context.Context, stderr io.Writer, project, name string, force bool) error {
	found, err := resolveAssignmentProject(d.workspace, project)
	if err != nil {
		return err
	}
	directory, err := found.Data().Assignments()
	if err != nil {
		return err
	}
	lock, err := agentmessage.LockRecipient(directory, name)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Release() }()
	record, agent, err := d.registeredHerdrAgent(project, name, false)
	if errors.Is(err, errNoLiveAgent) && record.Actor != "" {
		return d.retireAbsentAgent(stderr, record)
	}
	if err != nil {
		return err
	}
	if err := d.closeAgentTab(ctx, stderr, record, agent, force, false); err != nil {
		return fmt.Errorf("close %s: %w", name, err)
	}
	return d.retireClosedAgent(stderr, record.Actor)
}

func (d agentRegisterDependencies) retireAbsentAgent(stderr io.Writer, record agentregister.Record) error {
	w, err := d.readWorkspace()
	if err != nil {
		return err
	}
	store, err := d.store()
	if err != nil {
		return err
	}
	match := func(r agentregister.Record) bool {
		return r.Actor == record.Actor && r.Project == record.Project && r.Name == record.Name
	}
	rule := agentregister.RetirementRule{Match: match, Ended: func(r agentregister.Record) bool { return match(r) && r.LoopRunID == "" }}
	removed, _, err := agentretire.Posts(store, func() agentregister.Herdr { return d.readHerdr().register() }, w.projects, rule, nil, record.Actor, true, stderr)
	if err == nil && len(removed) == 0 {
		return fmt.Errorf("could not confirm that the registered post for %s can be retired", record.Name)
	}
	return err
}

func (d agentRegisterDependencies) retireClosedAgent(stderr io.Writer, actor string) error {
	store, err := d.store()
	if err == nil {
		err = store.ClearResume(actor)
	}
	if err != nil {
		return fmt.Errorf("the tab is closed, but the agent post could not be retired: %w", err)
	}
	w, err := d.readWorkspace()
	if err == nil {
		ended := func(r agentregister.Record) bool { return r.Actor == actor }
		err = d.retireAgentPosts(w.projects, actor, agentregister.RetirementRule{Match: ended, Ended: ended}, nil, stderr)
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: the tab is closed, but the agent post could not be retired: %v\n", err)
	}
	return nil
}

// closeAgentTab closes the tab of agent after the checks of ply agent close;
// with field the agent's input field must also be empty.
func (d agentRegisterDependencies) closeAgentTab(ctx context.Context, stderr io.Writer, record agentregister.Record, agent agentwork.Observation, force, field bool) error {
	if agent.Tab == "" {
		return fmt.Errorf("Herdr did not report the agent's tab")
	}
	if !force {
		if err := d.checkAgentWorktree(ctx, record); err != nil {
			return err
		}
		if err := d.checkOtherPanes(agent.Identity); err != nil {
			return err
		}
	}
	tabs, err := d.herdr.Tabs()
	if err != nil {
		return fmt.Errorf("could not read Herdr tabs: %w", err)
	}
	isTarget := func(tab agentwork.Tab) bool { return tab.ID == agent.Tab }
	if !slices.ContainsFunc(tabs, isTarget) {
		return fmt.Errorf("the agent's tab is no longer present")
	}
	current, err := d.lifecycle.Get(agent.Identity)
	if err != nil {
		return fmt.Errorf("could not check the agent before closing its tab: %w", err)
	}
	if current.Identity != agent.Identity {
		return errAgentIdentityChanged
	}
	if !force && current.Status != "idle" && current.Status != "done" {
		return fmt.Errorf("agent state is %q; wait for idle or done, or use --force", current.Status)
	}
	if field {
		switch agentmessage.FieldReason(d.herdr, agent.Identity) {
		case "":
		case agentmessage.ReasonInputHasText:
			return fmt.Errorf("the agent's input field has text, which a close would lose")
		default:
			return fmt.Errorf("the agent's input field could not be read, so text in it could be lost")
		}
	}
	if err := d.lifecycle.CloseTab(agent.Tab); err != nil {
		return fmt.Errorf("could not confirm the close; check ply agent list: %w", err)
	}
	tabs, err = d.herdr.Tabs()
	if err != nil {
		return fmt.Errorf("could not verify the tab closed; check ply agent list: %w", err)
	}
	if slices.ContainsFunc(tabs, isTarget) {
		return fmt.Errorf("the agent's tab is still present after close")
	}
	d.removeClosedAgentTemp(stderr, current.Terminal)
	return nil
}

func (d agentRegisterDependencies) checkOtherPanes(target agentwork.Identity) error {
	panes, err := d.herdr.Panes()
	if err != nil {
		return fmt.Errorf("could not check the panes in the agent's tab: %w", err)
	}
	for _, pane := range panes {
		if pane.Tab == target.Tab && pane.ID != target.Pane {
			return fmt.Errorf("the agent's tab has other panes; use --force to close the whole tab")
		}
	}
	return nil
}

func (d agentRegisterDependencies) workspaceRoot() (string, error) {
	observed, err := workspace.ObserveContaining(d.workspace)
	if err != nil {
		return "", fmt.Errorf("could not find the workspace root: %w", err)
	}
	physical, err := filepath.EvalSymlinks(observed.Root)
	if err != nil {
		return "", fmt.Errorf("could not resolve the workspace root: %w", err)
	}
	return physical, nil
}

func (d agentRegisterDependencies) checkAgentWorktree(ctx context.Context, agent agentregister.Record) error {
	unknown := fmt.Errorf("could not check the agent's Git worktree; check it or use --force")
	project, root, err := workspace.ResolveDefinedProjectWithRoot(d.workspace, workspace.ProjectID(agent.Project))
	if err != nil {
		return unknown
	}
	work, err := project.Work(root)
	if err != nil {
		return unknown
	}
	_, folders, err := taskwork.EpicBacklogWork(work)
	if err != nil {
		return unknown
	}
	working, found := folders.WorkingCopy(agent.Cwd)
	if !found {
		return nil
	}
	physical, err := filepath.EvalSymlinks(working)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return unknown
	}
	runner := process.SystemRunner().Runner
	id, err := gitrepo.Identify(ctx, runner, physical)
	if err != nil || !id.Worktree || id.Toplevel != physical {
		return unknown
	}
	status, _, code, err := gitrepo.Read(ctx, runner, physical, "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil || code != 0 {
		return unknown
	}
	if len(status) != 0 {
		return fmt.Errorf("the agent's worktree has uncommitted changes; commit them or use --force")
	}
	return nil
}

func newAgentWaitCommand(d agentRegisterDependencies) *cobra.Command {
	var project string
	var until []string
	var timeout uint64
	c := &cobra.Command{
		Use:   "wait <name>",
		Short: "Wait for a registered agent to reach a Herdr state",
		Long: "Wait for the named agent in the selected Project (by default the Project of the current directory).\n" +
			"Ply follows the bound Herdr pane, including when Herdr still reports an older session for that pane.\n" +
			"With no --until, Herdr matches idle, done or blocked. Give one state per --until and repeat the flag to match any of several states.\n" +
			"--timeout is in milliseconds. The wait has no time limit by default.\n" +
			"Herdr can match a state already present, including done from a previous turn. For a newly submitted prompt,\n" +
			"first confirm that Herdr sees the new turn working, for example with --until working.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, state := range until {
				switch state {
				case "idle", agentstatus.StateWorking, "blocked", "done", "unknown":
				default:
					return agentRegisterInvalidArguments("use one --until per state (idle, working, blocked, done or unknown)")
				}
			}
			var limit *uint64
			if cmd.Flags().Changed("timeout") {
				limit = &timeout
			}
			name := args[0]
			_, agent, err := d.registeredHerdrAgent(project, name, true)
			if err != nil {
				return err
			}
			matched, err := d.lifecycle.Wait(cmd.Context(), agent.Identity, until, limit)
			if err != nil {
				return fmt.Errorf("wait for %s: %w", name, err)
			}
			if matched.Identity != agent.Identity {
				return fmt.Errorf("wait for %s: the agent's Herdr identity changed", name)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", name, matched.Status)
			return err
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project of the registered agent")
	c.Flags().StringArrayVar(&until, "until", nil, "Herdr state to match (repeatable)")
	c.Flags().Uint64Var(&timeout, "timeout", 0, "fail after this many milliseconds")
	return c
}

// registeredHerdrAgent binds across the whole register before selecting a
// Project and name. Only the read-only wait accepts a stale session binding.
func (d agentRegisterDependencies) registeredHerdrAgent(project, name string, allowStale bool) (agentregister.Record, agentwork.Observation, error) {
	found, err := resolveAssignmentProject(d.workspace, project)
	if err != nil {
		return agentregister.Record{}, agentwork.Observation{}, err
	}
	view, err := d.readCompleteRegister()
	if err != nil {
		return agentregister.Record{}, agentwork.Observation{}, agentObservationError{err}
	}
	agents, err := d.herdr.List()
	if err != nil {
		return agentregister.Record{}, agentwork.Observation{}, agentObservationError{fmt.Errorf("could not read Herdr agents: %w", err)}
	}
	bound := agentregister.Bind(view.records, herdrLiveAgents(agents))
	var record, absent agentregister.Record
	absentCount := 0
	var observation agentwork.Observation
	for _, r := range view.records {
		if r.Project != string(found.ID) || r.Name != name {
			continue
		}
		binding, live := bound[r.Actor]
		if !live {
			absent = r
			absentCount++
			continue
		}
		if record.Actor != "" || len(binding.Indexes) != 1 {
			return agentregister.Record{}, agentwork.Observation{}, fmt.Errorf("%s identifies more than one Herdr agent in Project %s", name, found.ID)
		}
		if (!allowStale && binding.Stale) || agents[binding.Indexes[0]].Pane == "" {
			return agentregister.Record{}, agentwork.Observation{}, agentObservationError{fmt.Errorf("Herdr has not confirmed the current session of %s", name)}
		}
		record, observation = r, agents[binding.Indexes[0]]
	}
	if record.Actor == "" {
		if absentCount != 1 {
			absent = agentregister.Record{}
		}
		return absent, agentwork.Observation{}, fmt.Errorf("%w %q in Project %s; check ply agent list", errNoLiveAgent, name, found.ID)
	}
	return record, observation, nil
}
