package cmd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// classNotDelivered is the failure of send and deliver when the message is
// stored but the attempt did not end as delivered.
const classNotDelivered = "message_not_delivered"

// agentMessageDependencies is what sending a message reads and writes.
type agentMessageDependencies struct {
	register agentRegisterDependencies
	herdr    agentmessage.Herdr
	now      func() time.Time
	sleep    func(time.Duration)
	// machine reads the status ply machine status shows; a wake job checks it.
	machine func() (machine.Status, error)
}

func systemAgentMessageDependencies() agentMessageDependencies {
	register := systemAgentRegisterDependencies()
	system := machine.System()
	return agentMessageDependencies{register: register, herdr: agentwork.HerdrRuntime{Executable: "herdr"}, now: time.Now, sleep: time.Sleep,
		machine: func() (machine.Status, error) { return machine.Read(system, time.Now()) }}
}

// records are the posts of the agent register of this machine.
func (d agentMessageDependencies) records() ([]agentregister.Record, error) {
	state, err := plyStateDir()
	if err != nil {
		return nil, &agentregister.Error{Class: agentregister.ClassIOError, Detail: "could not resolve the state directory"}
	}
	records, _, err := agentregister.Open(filepath.Join(state, "agents"), d.now).List()
	return records, err
}

// agentRequester is who sends a message or asks for a compaction, and the
// loop run it comes from.
type agentRequester struct{ name, actor, loopRunID, project string }

// requester is the one rule for who asks. In a run of a ply loop job it is
// loop:<job>: Ply finds the job from PLY_LOOP_RUN_ID, which it gives the job's
// agent, in the run records of the workspace's Projects, and refuses an ID
// that is not a running run whose job holds its run lock. Otherwise it is
// the name this session is registered with.
func (d agentMessageDependencies) requester(records []agentregister.Record) (agentRequester, error) {
	if runID := os.Getenv(loop.RunIDEnv); runID != "" {
		projects, err := dataUsageProjects(d.register.workspace, "")
		if err != nil {
			return agentRequester{}, err
		}
		for _, project := range projects {
			store, err := loop.Open(string(project.ID), project.Data())
			if err != nil {
				return agentRequester{}, err
			}
			run, found, err := store.Running(runID)
			if err != nil {
				return agentRequester{}, err
			}
			if found {
				return agentRequester{name: "loop:" + run.Job, loopRunID: runID, project: string(project.ID)}, nil
			}
		}
		return agentRequester{}, assignmentInvalidArguments(loop.RunIDEnv + " names no running ply loop run in this workspace")
	}
	return registeredRequester(records)
}

func registeredRequester(records []agentregister.Record) (agentRequester, error) {
	provider, session, err := agentSession()
	if err != nil {
		return agentRequester{}, err
	}
	return requesterForSession(records, provider+":"+session)
}

func requesterForSession(records []agentregister.Record, actor string) (agentRequester, error) {
	for _, r := range records {
		if r.Actor == actor {
			if r.Name == agentregister.OwnerName {
				return agentRequester{}, assignmentInvalidArguments("owner is reserved")
			}
			return agentRequester{name: r.Name, actor: r.Actor, project: r.Project}, nil
		}
	}
	return agentRequester{}, assignmentInvalidArguments("this session is not in the agent register; run ply agent hello first")
}

// launchStarter uses the registered-session identity shared with message send.
func (d agentRegisterDependencies) launchStarter() (*string, error) {
	store, err := d.store()
	if err != nil {
		return nil, err
	}
	records, _, err := store.List()
	if err != nil {
		return nil, err
	}
	caller, err := registeredRequester(records)
	if err != nil {
		return nil, nil
	}
	return &caller.name, nil
}

func (d agentMessageDependencies) messageSender(records []agentregister.Record) (agentRequester, error) {
	if os.Getenv(loop.RunIDEnv) != "" {
		return d.requester(records)
	}
	provider, session, err := optionalAgentSession()
	if err != nil {
		return agentRequester{}, err
	}
	if session == "" {
		return agentRequester{name: agentregister.OwnerName}, nil
	}
	return requesterForSession(records, provider+":"+session)
}

// deliver makes one delivery attempt for a stored message.
func (d agentMessageDependencies) deliver(stderr io.Writer, project workspace.ProjectRecord, records []agentregister.Record, id string) (agentmessage.Result, error) {
	directory, err := project.Data().Assignments()
	if err != nil {
		return agentmessage.Result{}, err
	}
	result, err := (agentmessage.Delivery{Dir: directory, Project: string(project.ID), Records: records, Herdr: d.herdr, Now: d.now, Sleep: d.sleep}).Deliver(id)
	// The saved screen is available through assignment show --format json.
	result.InputScreenANSI = nil
	if err != nil || !result.Attempted || result.Outcome != agentmessage.OutcomeDelivered {
		return result, err
	}
	status, err := openAgentStatus(project)
	if err == nil {
		_, err = status.Set(result.Attempt.Session, result.Attempt.Pane, agentstatus.StateWorking, id, 4*time.Hour)
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: delivered %s, but could not set working status for %s in Project %s: %s\n",
			id, result.Attempt.Session, project.ID, agentStatusErrorClass(err))
		return result, nil
	}
	writeAgentTabFailure(stderr, d.register.syncAgentTabWithWarning(result.Attempt.Session, nil, stderr))
	return result, nil
}

// notDelivered is the failure of an attempt that did not end as delivered,
// with the command that tries the same message again.
func notDelivered(id, project string, result agentmessage.Result) error {
	if result.Attempted && result.Outcome != agentmessage.OutcomeDelivered {
		return &assignment.Error{Class: classNotDelivered, Detail: id + " " + deliveryText(result.Attempt) + "; run ply agent message deliver " + id + " --project " + project}
	}
	return nil
}

// storedError is a failure after the message was stored. It keeps the class
// of the cause and says which Assignment to deliver, so the sender does not
// send the message again.
type storedError struct {
	cause       error
	id, project string
}

func (e *storedError) Error() string {
	return e.cause.Error() + "; " + e.id + " is stored in project " + e.project + ": run ply agent message deliver " + e.id + " --project " + e.project
}

func (e *storedError) Unwrap() error { return e.cause }

type sentMessage struct {
	Project    workspace.ProjectID   `json:"project"`
	Assignment assignment.Assignment `json:"assignment"`
	Delivery   *agentmessage.Result  `json:"delivery,omitempty"`
}

// sendMessage stores one Assignment in the recipient's Project and attempts delivery once.
// An empty sender is resolved from the current session or model job.
func (d agentMessageDependencies) sendMessage(stderr io.Writer, records []agentregister.Record, to, from, title string, body io.Reader, repos, refs []string) (sentMessage, error) {
	var sent sentMessage
	recipientProject, repo, err := agentmessage.Recipient(records, to)
	if err != nil {
		return sent, err
	}
	resolved, err := resolveAssignmentProject(d.register.workspace, recipientProject)
	if err != nil {
		return sent, err
	}
	if len(repos) == 0 {
		if repo == "" {
			return sent, assignmentInvalidArguments("--repo is required: " + to + " is not registered with one repo")
		}
		repos = []string{repo}
	}
	for _, repo := range repos {
		if !slices.Contains(resolved.RepoIDs, workspace.RepoID(strings.TrimSpace(repo))) {
			return sent, assignmentInvalidArguments("--repo must be a repo ID of project " + string(resolved.ID))
		}
	}
	if from == "" {
		sender, err := d.messageSender(records)
		if err != nil {
			return sent, err
		}
		from = sender.name
		warnUnprefixedRefs(stderr, sender.project, recipientProject, refs)
	}
	text, err := readMessageBody(body)
	if err != nil {
		return sent, err
	}
	dir, err := resolved.Data().Assignments()
	if err != nil {
		return sent, err
	}
	added, err := assignment.Open(dir).AddMessage(title, text, repos, nil, to, from, refs...)
	if err != nil {
		return sent, err
	}
	return d.deliverStoredMessage(stderr, resolved, records, added)
}

// unprefixedRef matches an Assignment or PLAN ID without a "project:" prefix.
var unprefixedRef = regexp.MustCompile(`^(ASSIGNMENT|PLAN)-\d+`)

// warnUnprefixedRefs warns for each ref that is read in the recipient's
// Project, not the sender's. Storage and exit code are not changed.
func warnUnprefixedRefs(stderr io.Writer, senderProject, recipientProject string, refs []string) {
	if senderProject == "" || senderProject == recipientProject {
		return
	}
	for _, ref := range refs {
		ref = strings.TrimSpace(ref)
		if unprefixedRef.MatchString(ref) {
			fmt.Fprintf(stderr, "ply: warning: ref %s has no prefix and is read in project %s; use %s:%s\n", ref, recipientProject, senderProject, ref)
		}
	}
}

func (d agentMessageDependencies) deliverStoredMessage(stderr io.Writer, project workspace.ProjectRecord, records []agentregister.Record, message assignment.Assignment) (sentMessage, error) {
	sent := sentMessage{Project: project.ID, Assignment: message}
	result, err := d.deliver(stderr, project, records, message.ID)
	if err != nil {
		return sent, &storedError{cause: err, id: message.ID, project: string(project.ID)}
	}
	sent.Delivery = &result
	return sent, nil
}

func readMessageBody(body io.Reader) (string, error) {
	text, err := io.ReadAll(io.LimitReader(body, assignmentStdinLimit))
	if err != nil {
		return "", &assignment.Error{Class: assignment.ClassIOError, Detail: "read stdin"}
	}
	return string(text), nil
}

func (d agentMessageDependencies) replyMessage(stderr io.Writer, records []agentregister.Record, project, id string, title *string, body io.Reader) (sentMessage, error) {
	var sent sentMessage
	sender, err := registeredRequester(records)
	if err != nil {
		return sent, err
	}
	resolved, err := resolveAssignmentProject(d.register.workspace, project)
	if err != nil {
		return sent, err
	}
	dir, err := resolved.Data().Assignments()
	if err != nil {
		return sent, err
	}
	text, err := readMessageBody(body)
	if err != nil {
		return sent, err
	}
	reply, err := assignment.Open(dir).Reply(id, sender.actor, sender.name, text, title)
	if err != nil {
		return sentMessage{Project: resolved.ID, Assignment: reply}, err
	}
	return d.deliverStoredMessage(stderr, resolved, records, reply)
}

func writeSentMessage(cmd *cobra.Command, format string, sent sentMessage, failed error) error {
	var err error
	if sent.Assignment.ID == "" {
		return failed
	}
	if format == "json" {
		err = writeAssignmentJSON(cmd.OutOrStdout(), sent)
	} else {
		answer := sent.Assignment.ID + "\n"
		if sent.Delivery != nil {
			answer += deliveryText(sent.Delivery.Attempt) + "\n"
		}
		_, err = io.WriteString(cmd.OutOrStdout(), answer)
	}
	if failed != nil {
		return failed
	}
	if err != nil {
		return &storedError{cause: err, id: sent.Assignment.ID, project: string(sent.Project)}
	}
	return notDelivered(sent.Assignment.ID, string(sent.Project), *sent.Delivery)
}

// deliveryText is one attempt as "<outcome> [<reason>]", or no_attempt;
// session_not_bound is followed by the panes with the name.
func deliveryText(a agentmessage.Attempt) string {
	switch {
	case a.Outcome == "":
		return "no_attempt"
	case a.Reason == "":
		return a.Outcome
	case a.Reason == agentmessage.ReasonSessionNotBound:
		return a.Outcome + " " + a.Reason + " " + a.Pane
	}
	return a.Outcome + " " + a.Reason
}

// newAgentMessageCommand is ply agent message: send and deliver.
func newAgentMessageCommand(d agentMessageDependencies) *cobra.Command {
	command := &cobra.Command{
		Use:   "message",
		Short: "Send a message to another agent by its name",
		Long: "A message is an Assignment with to and from, stored in the recipient's Project (<project wrapper>/data/assignments/). The recipient reads it with ply assignment show, takes it when it starts and marks it done; reply stores the answer with a reference and marks the held message done.\n" +
			"Ply delivers a message by typing one line that names the Assignment into the recipient's terminal through Herdr, and only when that is safe. Every attempt is logged in data/assignments/.delivery/ and shown by ply assignment show.\n" +
			"Ply never tries again by itself: a message that is not delivered fails with the reason, and the sender decides what happens next.",
		Example: "  printf '%s\\n' 'Kan du se på PLAN-12?' | ply agent message send plybuild-plan --title 'Spørsmål om PLAN-12'\n" +
			"  ply agent message deliver ASSIGNMENT-9 --project ply",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return assignmentInvalidArguments("unknown message command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	var format, title, project string
	var repos, refs []string
	validate := func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return assignmentInvalidArguments(fmt.Sprintf("expected 1 positional argument, got %d", len(args)))
		}
		if format != "text" && format != "json" {
			return assignmentInvalidArguments("--format must be text or json")
		}
		return nil
	}
	add := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		// Flag errors from pflag repeat the raw input, so only a fixed detail is kept.
		c.SetFlagErrorFunc(func(*cobra.Command, error) error { return assignmentInvalidArguments("invalid flag") })
		command.AddCommand(c)
		return c
	}

	send := add(&cobra.Command{
		Use:   "send <name> --title <title> [--repo <repo-id>]... [--ref <ref>]...",
		Short: "Store a message to the agent with that name and deliver it once",
		Long: "The text is read byte for byte from stdin (non-blank UTF-8, at most 64 KiB). <name> is the name the recipient is registered with (ply agent list); from is owner when no agent session is present, the registered name inside an agent session, or loop:<job> in a run of a ply loop job: Ply finds the job from PLY_LOOP_RUN_ID in its run records and refuses an ID that is not a running run whose job holds its run lock.\n" +
			"The posts with the name must share one Project of this workspace; the message is stored there. Without --repo the repo of the recipient's post is used. The title is one line without control characters.\n" +
			"Each --ref is one free-text reference to what the message is about or answers, such as ASSIGNMENT-7 or plyapp:ASSIGNMENT-12, kept in the order given: at most 32 distinct refs, each one line of at most 200 characters without control characters. Ply stores them and never resolves them; ply assignment list --ref finds the message. The line typed into the recipient's terminal does not change.\n" +
			"The message is then delivered once: when exactly one live session has the name, it is not blocked and its input field is empty or holds only a suggestion, Ply types «<sender>: message ASSIGNMENT-<n>: <title>. Run: ply assignment show ASSIGNMENT-<n> --project <project>».\n" +
			"For a working Codex, Ply waits for the line to appear in the input field, presses Tab once, and checks that the line is in the queue and the field is empty.\n" +
			"Output is the new ID and, on the next line, the outcome with its reason: delivered, not_delivered <reason> or unknown <reason>. When it is not delivered send exits with " + classNotDelivered + " and the message stays stored: fix the cause and run deliver, or tell the owner. Do not send the message again.\n" +
			"Once the message is stored its ID is always printed (with --format json together with project), also when the delivery could not start; every error after that ends with the deliver command to run.\n" +
			"Reasons for not_delivered: recipient_not_running, session_not_bound <panes> (no live session has the name, but Herdr has agent panes with the name or in a tab with it as label: the agent may run without the session it registered), recipient_ambiguous (several live sessions with the name), recipient_project_changed (the posts with the name no longer agree on the Project the message is stored in), herdr_unavailable, recipient_blocked, recipient_state_unknown, input_has_text, input_unreadable, delivery_in_progress.\n" +
			"After unknown the line may have been typed. Reasons include already_on_screen (the message was visible before sending), input_message_not_observed (the Codex field never showed the line), tab_failed (Herdr could not confirm sending Tab), not_in_queue (the queue did not show the line), and input_still_has_message (the line remained in the input field). For input_still_has_message or input_unreadable after submitting to Claude and observing working, and for input_unreadable when Claude's field stayed unreadable for 2 s before sending, Ply saves the last ANSI screen it could read, if any. Run ply assignment show ASSIGNMENT-n --format json to read it. Readers must accept reasons they do not know.\n" +
			"delivered means Herdr accepted the line and Ply saw a sign of it; that the recipient has read it shows only when it takes the Assignment.",
		Args: func(cmd *cobra.Command, args []string) error {
			if err := validate(cmd, args); err != nil {
				return err
			}
			if strings.TrimSpace(title) == "" {
				return assignmentInvalidArguments("--title is required")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			to := args[0]
			// Everything about the recipient and the sender is settled before
			// anything is stored.
			records, err := d.records()
			if err != nil {
				return err
			}
			sent, failed := d.sendMessage(cmd.ErrOrStderr(), records, to, "", title, cmd.InOrStdin(), repos, refs)
			return writeSentMessage(cmd, format, sent, failed)
		},
	})
	send.Flags().StringVar(&title, "title", "", "one-line title (required)")
	send.Flags().StringArrayVar(&refs, "ref", nil, "free-text reference to other work (repeatable)")
	send.Flags().StringArrayVar(&repos, "repo", nil, "repo ID of the recipient's Project the message concerns (repeatable; default: the repo of the recipient's register post)")

	reply := add(&cobra.Command{
		Use:   "reply <ASSIGNMENT-n> [--project <project>] [--title <title>]",
		Short: "Answer a message held by this session and mark it done",
		Long:  "Read the answer from stdin under the same text rules as send. --title follows the same rules as send: one non-empty line of at most 200 characters without control characters. Omit it for Svar: <original title>. Store the reply in the original Project with the original ID as its ref. An answer to owner returns stored_for_owner without a terminal delivery. An answer to an agent uses the delivery rules of send.",
		Args:  validate,
		RunE: func(cmd *cobra.Command, args []string) error {
			records, err := d.records()
			if err != nil {
				return err
			}
			var requestedTitle *string
			if cmd.Flags().Changed("title") {
				requestedTitle = &title
			}
			sent, err := d.replyMessage(cmd.ErrOrStderr(), records, project, args[0], requestedTitle, cmd.InOrStdin())
			return writeSentMessage(cmd, format, sent, err)
		},
	})
	reply.Flags().StringVar(&project, "project", "", "Project containing the original message")
	reply.Flags().StringVar(&title, "title", "", "one-line reply title (default: Svar: <original title>)")

	deliver := add(&cobra.Command{
		Use:   "deliver <ASSIGNMENT-n>",
		Short: "Try once more to deliver a message that is not delivered",
		Long: "Make one delivery attempt for a stored message, under the rules of send. It sends only when the message is still available and its last attempt is not delivered; otherwise it prints <id> not sent (<state>): <last outcome> and exits 0. After unknown the line may already be in the recipient's terminal: look before you deliver again.\n" +
			"It prints <id> <outcome> [<reason>] and exits with " + classNotDelivered + " when the attempt did not end as delivered; the error ends with the command to run again.\n" +
			"Without --project the single Project whose wrapper contains the current directory is used; the ID is the one send printed, in the recipient's Project.",
		Args: validate,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolved, err := resolveAssignmentProject(d.register.workspace, project)
			if err != nil {
				return err
			}
			records, err := d.records()
			if err != nil {
				return err
			}
			result, err := d.deliver(cmd.ErrOrStderr(), resolved, records, args[0])
			if err != nil {
				return err
			}
			if format == "json" {
				err = writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Project  workspace.ProjectID `json:"project"`
					ID       string              `json:"id"`
					Delivery agentmessage.Result `json:"delivery"`
				}{resolved.ID, args[0], result})
			} else {
				line := args[0] + " " + deliveryText(result.Attempt)
				if !result.Attempted {
					line = fmt.Sprintf("%s not sent (%s): %s", args[0], result.State, deliveryText(result.Attempt))
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), line)
			}
			if err != nil {
				return err
			}
			return notDelivered(args[0], string(resolved.ID), result)
		},
	})
	deliver.Flags().StringVar(&project, "project", "", "the recipient's Project ID (default: the Project whose wrapper contains the current directory)")
	return command
}
