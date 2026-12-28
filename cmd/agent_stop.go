package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	agentStopKind = "PlyAgentStop@1"
	// agentStopSender is who a stop request is from: Ply itself, whoever
	// runs the command.
	agentStopSender = "ply:agent-stop"
	agentStopTitle  = "Forbered stopp: lagre og meld klar"
	agentStopText   = "Ply ber deg forberede stopp. Følg delen «Stop requested by Ply» i skillen agent-restart: lagre det som skal lagres, sett status restart_ready og marker denne meldingen done. Ply lukker fanen når du er ledig."
	// agentStopCloseMargin is how long after the longest wait of a close
	// a read still waits for its log entry.
	agentStopCloseMargin = 5 * time.Minute
	// agentStopNotObserved is the reason of a close that was not logged in
	// time.
	agentStopNotObserved = "close_not_observed"
	// agentStopAnswered is the reason of a request the agent answered: the
	// stop is blocked, and the agent stays.
	agentStopAnswered      = "answered"
	agentStopReasonPattern = "^[a-z][a-z0-9_]{0,39}$"
)

var agentStopReasonCode = regexp.MustCompile(agentStopReasonPattern)

// agentStopRef marks the stop requests to name among the messages.
func agentStopRef(name string) string { return "agent-stop:" + name }

// agentStopSessionRef marks a stop request as made for the session actor,
// the one that ran under the name when it was made.
func agentStopSessionRef(actor string) string { return agentStopSessionPrefix + actor }

func agentSessionChanged(name string) error { return fmt.Errorf("running session of %s changed", name) }

const agentStopSessionPrefix = "agent-stop-session:"

type agentStopClose struct {
	Outcome string  `json:"outcome"`
	Reason  string  `json:"reason"`
	Detail  *string `json:"detail"`
	At      string  `json:"at"`
}

type agentStopResult struct {
	requestForSession bool                   // last request is for the observed running session
	Kind              string                 `json:"kind"`
	SchemaVersion     int                    `json:"schema_version"`
	Name              string                 `json:"name"`
	Project           workspace.ProjectID    `json:"project"`
	Running           bool                   `json:"running"`
	Request           *projectRefreshRequest `json:"request"`
	Close             *agentStopClose        `json:"close"`
}

// newAgentStopCommand reads, and with --request asks for, the stop of a
// defined agent: a message asks it to prepare, and its restart_ready closes
// it (see closeWhenDone and closeWhenIdle).
func newAgentStopCommand(d agentMessageDependencies) *cobra.Command {
	var project, format string
	var request bool
	command := &cobra.Command{
		Use:   "stop <name>",
		Short: "Ask an agent defined in a Project to prepare a stop, and read how the stop went",
		Long: "Show whether the named agent runs, the last request to it to prepare a stop, and how Ply's close of it ended. The agent must be defined in the selected Project (by default the one Project that defines the name).\n" +
			"With --request, when the agent runs and no request to its running session is open, Ply stores one message to it, from " + agentStopSender + " with the refs agent-stop:<name> and agent-stop-session:<actor> of that session and the title «" + agentStopTitle + "», naming the section «Stop requested by Ply» of the skill agent-restart, and delivers it once as ply agent message send does. Looking for an open request and storing a new one hold the assignments lock together, so overlapping calls store one message. A request is open until its message is done. When the agent does not run, nothing is sent and running is false. The command answers once the first delivery is tried and starts no agent or job.\n" +
			"The agent prepares, reports restart_ready with ply agent-status set and marks the message done. restart_ready from the planner session the request was made for, when that session has taken or done it, starts the close (see ply agent close --when-idle): the tab is closed when the agent is idle and its input field is empty, and the agent is gone, as after ply agent close. Another session with the name that takes the request is not closed. A request the agent answers with ply agent message reply (the stop is blocked) closes nothing, and a request is used once: after its close is logged, a later restart_ready closes nothing. A close never uses --force.\n" +
			"close is read from the agent choice log entry agent_close with the request as its message: outcome closed or not_closed, reason from reason_code, and detail with the logged text (null when there is no text). A close with a warning has outcome closed and the warning in detail. Without a logged close, a request the agent answered with ply agent message reply (the stop is blocked) is not_closed with reason " + agentStopAnswered + " and at the time of the answer. When the request is done, not answered, the agent runs, no close is logged and 35 minutes have passed since done_at, close is not_closed with reason " + agentStopNotObserved + " and at the time that passed; this is read, not stored. An agent that no longer runs without a logged close or an answer has close null, as after a close by hand.\n" +
			"close.reason is a code matching " + agentStopReasonPattern + ". Readers must accept codes they do not know. A logged close without a valid reason_code is an error.\n" +
			"request has the fields of ply workspace project refresh. state, delivery.outcome and delivery.reason are those of the message; readers accept values they do not know.",
		Example: "  ply agent stop plybuild-plan --project ply --format json\n  ply agent stop plybuild-plan --project ply --request --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return agentRegisterInvalidArguments(fmt.Sprintf("expected 1 positional argument, got %d", len(args)))
			}
			if format != "text" && format != "json" {
				return agentRegisterInvalidArguments("--format must be text or json")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := d.stopAgent(cmd, project, args[0], request)
			if err != nil {
				return err
			}
			if format == "json" {
				raw, err := json.Marshal(result)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(append(raw, '\n'))
				return err
			}
			return writeAgentStop(cmd, result)
		},
	}
	command.Flags().StringVar(&project, "project", "", "Project the agent is defined in")
	command.Flags().BoolVar(&request, "request", false, "ask the agent to prepare a stop, unless a request is open or it does not run")
	command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return agentRegisterInvalidArguments(flagErrorDetail(err)) })
	return command
}

func (d agentMessageDependencies) stopAgent(cmd *cobra.Command, project, name string, request bool) (agentStopResult, error) {
	return d.stopAgentFor(cmd, project, name, request, "")
}

func (d agentMessageDependencies) stopAgentFor(cmd *cobra.Command, project, name string, request bool, actor string) (agentStopResult, error) {
	out := agentStopResult{Kind: agentStopKind, SchemaVersion: 1, Name: name}
	_, defs, err := agentDefinitions(d.register.workspace)
	if err != nil {
		return out, err
	}
	p, err := selectNamedAgentProject(defs, project, name)
	if err != nil {
		return out, err
	}
	defined, err := findAgentDefinition(p, name)
	if err != nil {
		return out, err
	}
	found, err := resolveAssignmentProject(d.register.workspace, p.ID)
	if err != nil {
		return out, err
	}
	out.Project = found.ID
	session, _, err := d.register.registeredHerdrAgent(string(found.ID), name, true)
	switch {
	case errors.Is(err, errNoLiveAgent):
	case err != nil:
		return out, err
	default:
		if actor != "" && session.Actor != actor {
			return out, agentSessionChanged(name)
		}
		out.Running = true
	}
	dir, err := found.Data().Assignments()
	if err != nil {
		return out, err
	}
	store := assignment.Open(dir)
	created := false
	if request && out.Running {
		var added assignment.Assignment
		added, created, err = store.AddMessageUnlessOpen(agentStopTitle, agentStopText, []string{defined.Repo}, name, agentStopSender, agentStopRef(name), agentStopSessionRef(session.Actor))
		if err != nil {
			return out, err
		}
		if created {
			if _, err := d.deliverStoredMessage(cmd.ErrOrStderr(), found, added); err != nil {
				return out, err
			}
		}
	}
	last, err := lastAgentStop(store, name, "")
	if err != nil {
		return out, agentObservationError{err}
	}
	if last == nil {
		return out, nil
	}
	if out.Request, err = refreshRequest(dir, *last); err != nil {
		return out, agentObservationError{err}
	}
	out.requestForSession = out.Running && slices.Contains(last.Refs, agentStopSessionRef(session.Actor))
	out.Request.Created = created
	out.Close, err = d.stopClose(found, name, *last, out.Running)
	return out, err
}

// stopClose is how the close after the stop request last ended: the last
// agent_close logged with its ID, or, without one, not observed once the
// close would have ended.
func (d agentMessageDependencies) stopClose(project workspace.ProjectRecord, name string, last assignment.ViewItem, running bool) (*agentStopClose, error) {
	dir, err := project.Data().AgentChoice()
	if err != nil {
		return nil, agentObservationError{err}
	}
	entries, _, err := agentchoice.Read(dir, name)
	if err != nil {
		return nil, agentObservationError{err}
	}
	var logged *agentchoice.Entry
	for i := range entries {
		if entries[i].Event == agentchoice.EventAgentClose && entries[i].Target == name && entries[i].Message == last.ID {
			logged = &entries[i]
		}
	}
	if logged != nil {
		if !agentStopReasonCode.MatchString(logged.ReasonCode) {
			return nil, fmt.Errorf("logged close of %s for %s has no valid reason_code", name, last.ID)
		}
		outcome := "not_closed"
		if logged.Code == agentCloseClosed {
			outcome = agentCloseClosed
		}
		return &agentStopClose{Outcome: outcome, Reason: logged.ReasonCode, Detail: optionalString(logged.Reason), At: logged.At}, nil
	}
	answer, err := stopAnswer(project, last.ID)
	if err != nil {
		return nil, agentObservationError{err}
	}
	if answer != nil {
		return &agentStopClose{Outcome: "not_closed", Reason: agentStopAnswered, At: answer.CreatedAt}, nil
	}
	if last.State != assignment.StateDone || !running {
		return nil, nil
	}
	done, err := time.Parse(time.RFC3339, last.DoneAt)
	if err != nil {
		return nil, agentObservationError{fmt.Errorf("read done time of %s: %w", last.ID, err)}
	}
	deadline := done.Add(agentCloseWait + agentStopCloseMargin)
	if !d.now().After(deadline) {
		return nil, nil
	}
	return &agentStopClose{Outcome: "not_closed", Reason: agentStopNotObserved, At: deadline.UTC().Format(time.RFC3339)}, nil
}

// stopAnswer is the answer to the stop request id, which the agent gives
// with ply agent message reply when the stop is blocked, or nil. A reply has
// the request's ID as its ref and Ply's sender as its recipient.
func stopAnswer(project workspace.ProjectRecord, id string) (*assignment.ViewItem, error) {
	dir, err := project.Data().Assignments()
	if err != nil {
		return nil, err
	}
	list, err := assignment.Open(dir).ListAll(assignment.Filter{To: agentStopSender, Refs: []string{id}})
	if err != nil {
		return nil, err
	}
	for i, item := range list.Items {
		if item.ID != id {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

// checkStop gives why the stop request id cannot start or allow the close of
// name's session actor, or "" when it can. It must be a stop request to name
// made for actor (agentStopSessionRef), taken or done by actor, and done when
// done is set; it must not be answered (the agent says the stop is blocked
// with ply agent message reply) and have no logged close (agent_close with
// its ID): a stop request is used once.
func checkStop(project workspace.ProjectRecord, id, name, actor string, done bool) (string, error) {
	dir, err := project.Data().Assignments()
	if err != nil {
		return "", err
	}
	list, err := assignment.Open(dir).ListAll(assignment.Filter{Refs: []string{id}})
	if err != nil {
		return "", err
	}
	var request *assignment.ViewItem
	for i, item := range list.Items {
		if item.ID == id {
			request = &list.Items[i]
		}
	}
	answer, err := stopAnswer(project, id)
	if err != nil {
		return "", err
	}
	switch {
	case request == nil || request.To != name || request.From != agentStopSender || !slices.Contains(request.Refs, agentStopRef(name)):
		return fmt.Sprintf("%s is no stop request to %s", id, name), nil
	case !slices.Contains(request.Refs, agentStopSessionRef(actor)):
		made := "another session"
		for _, ref := range request.Refs {
			if session, ok := strings.CutPrefix(ref, agentStopSessionPrefix); ok {
				made = session
			}
		}
		return fmt.Sprintf("the stop request %s was made for %s, not %s", id, made, actor), nil
	case request.State == assignment.StateAvailable || request.Actor != actor:
		return fmt.Sprintf("the stop request %s is not taken or done by %s", id, actor), nil
	case done && request.State != assignment.StateDone:
		return fmt.Sprintf("the stop request %s is %s, not done", id, request.State), nil
	case answer != nil:
		return fmt.Sprintf("the stop request %s was answered, so the agent stays", id), nil
	}
	choices, err := project.Data().AgentChoice()
	if err != nil {
		return "", err
	}
	entries, _, err := agentchoice.Read(choices, name)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.Event == agentchoice.EventAgentClose && e.Message == id {
			return fmt.Sprintf("the stop request %s already has a logged close", id), nil
		}
	}
	return "", nil
}

// lastAgentStop is the last stop request to name, or nil when there is none.
func lastAgentStop(store assignment.Store, name, actor string) (*assignment.ViewItem, error) {
	refs := []string{agentStopRef(name)}
	if actor != "" {
		refs = append(refs, agentStopSessionRef(actor))
	}
	list, err := store.ListAll(assignment.Filter{To: name, From: agentStopSender, Refs: refs})
	if err != nil {
		return nil, err
	}
	if len(list.Invalid) != 0 {
		return nil, fmt.Errorf("read assignments: %s", list.Invalid[0].Error)
	}
	if len(list.Items) == 0 {
		return nil, nil
	}
	return &list.Items[len(list.Items)-1], nil
}

// writeAgentStop writes whether the agent runs, the request and the close,
// one line each.
func writeAgentStop(cmd *cobra.Command, r agentStopResult) error {
	request := "none"
	if r.Request != nil {
		request = r.Request.Assignment + " " + r.Request.State + ", delivery " + r.Request.Delivery.Outcome
		if r.Request.Delivery.Reason != nil {
			request += " (" + *r.Request.Delivery.Reason + ")"
		}
	}
	closed := "none"
	if r.Close != nil {
		closed = r.Close.Outcome + " at " + r.Close.At
		if r.Close.Detail != nil {
			closed += ": " + *r.Close.Detail
		} else if r.Close.Outcome != agentCloseClosed {
			closed += ": " + r.Close.Reason
		}
	}
	_, err := fmt.Fprintf(cmd.OutOrStdout(), "Running: %t\nRequest: %s\nClose: %s\n", r.Running, request, closed)
	return err
}
