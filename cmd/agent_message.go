package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/origin"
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
	// launch starts an agent in a new Herdr tab, trust is where its folder
	// trust is registered and executable is the absolute path of a program:
	// with them a delivery starts the session of a closed recipient again
	// (see resume). Without launch nothing is started.
	launch     func(context.Context, agentlaunch.Request) (agentlaunch.Result, error)
	trust      folderTrustConfig
	executable func(name string) (string, error)
	socket     func() (string, error)
}

func systemAgentMessageDependencies() agentMessageDependencies {
	register := systemAgentRegisterDependencies()
	system := machine.System()
	herdr := agentwork.HerdrRuntime{Executable: "herdr"}
	return agentMessageDependencies{register: register, herdr: herdr, now: time.Now, sleep: time.Sleep,
		machine: func() (machine.Status, error) { return machine.Read(system, time.Now()) },
		launch:  agentlaunch.StartInWorkspace, trust: systemFolderTrustConfig, socket: herdr.ServerSocket,
		executable: func(name string) (string, error) {
			return absoluteExecutable(register.workspace.Files.Getwd, name)
		}}
}

// records are the posts of the agent register of this machine.
func (d agentMessageDependencies) records() ([]agentregister.Record, error) {
	state, err := d.register.state.plyDir()
	if err != nil {
		return nil, &agentregister.Error{Class: agentregister.ClassIOError, Detail: "could not resolve the state directory"}
	}
	records, _, err := agentregister.Open(filepath.Join(state, "agents"), d.now).List()
	return records, err
}

// agentRequester is who sends a message or asks for a compaction, and the
// loop run it comes from.
type agentRequester struct{ name, actor, loopRunID, project string }

// requester is who asks. In a run of a ply loop job it is loop:<job>: Ply
// finds the job from PLY_LOOP_RUN_ID, which it gives the job's agent, and
// refuses an ID that is not a running run whose job holds its run lock.
// Otherwise it is the name this session is registered with. The rule itself
// is origin.Find.
func (d agentMessageDependencies) requester(records []agentregister.Record) (agentRequester, error) {
	runID := os.Getenv(loop.RunIDEnv)
	if runID == "" {
		return registeredRequester(records)
	}
	found, err := origin.Find(origin.Surroundings{LoopRun: runID, Run: loopRunIn(d.register.workspace)})
	if err != nil {
		return agentRequester{}, err
	}
	if found.LoopRun == "" {
		return agentRequester{}, assignmentInvalidArguments(loop.RunIDEnv + " names no running ply loop run in this workspace")
	}
	return agentRequester{name: "loop:" + found.LoopJob, loopRunID: runID, project: found.LoopProject}, nil
}

func registeredRequester(records []agentregister.Record) (agentRequester, error) {
	provider, session, err := agentSession()
	if err != nil {
		return agentRequester{}, err
	}
	return requesterForSession(records, provider+":"+session)
}

func requesterForSession(records []agentregister.Record, actor string) (agentRequester, error) {
	found, err := origin.Find(origin.Surroundings{Actor: actor, Post: postIn(records)})
	switch {
	case err != nil:
		return agentRequester{}, err
	case found.Agent == "":
		return agentRequester{}, assignmentInvalidArguments("this session is not in the agent register; run ply agent hello first")
	case found.Agent == agentregister.OwnerName:
		return agentRequester{}, assignmentInvalidArguments("owner is reserved")
	}
	return agentRequester{name: found.Agent, actor: actor, project: found.Project}, nil
}

// launchStarter uses the registered-session identity shared with message send.
func (d agentRegisterDependencies) launchStarter() (*string, error) {
	starter, err := d.launchStarterRecord()
	return launchStarterName(starter), err
}

func (d agentRegisterDependencies) launchStarterRecord() (*agentregister.Record, error) {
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
	for _, record := range records {
		if record.Actor == caller.actor {
			return &record, nil
		}
	}
	return nil, nil
}

func launchStarterName(starter *agentregister.Record) *string {
	if starter == nil {
		return nil
	}
	return &starter.Name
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

// completeRecords are the posts of the register read now, or a failure when
// a post cannot be read: an incomplete register cannot say whether a
// recipient exists or is the only one with its name.
func (d agentMessageDependencies) completeRecords() ([]agentregister.Record, error) {
	state, err := d.register.state.plyDir()
	if err != nil {
		return nil, &agentregister.Error{Class: agentregister.ClassIOError, Detail: "could not resolve the state directory"}
	}
	records, invalid, err := agentregister.Open(filepath.Join(state, "agents"), d.now).List()
	if err == nil && len(invalid) != 0 {
		err = fmt.Errorf("read agent register: %s: %s", invalid[0].File, invalid[0].Error)
	}
	return records, err
}

// deliver makes one delivery attempt for a stored message: the one someone
// asked for by hand, or with waiting the first one of a send, which never
// repeats what another delivery may already have sent.
func (d agentMessageDependencies) deliver(stderr io.Writer, project workspace.ProjectRecord, id string, waiting bool) (agentmessage.Result, error) {
	directory, err := project.Data().Assignments()
	if err != nil {
		return agentmessage.Result{}, err
	}
	delivery := d.delivery(stderr, directory, project)
	attempt := delivery.Deliver
	if waiting {
		attempt = delivery.DeliverWaiting
	}
	posts := d.statusVersions(stderr, project, id)
	result, err := attempt(id)
	// The saved screen is available through assignment show --format json.
	result.InputScreenANSI = nil
	if err != nil || !result.Attempted || result.Outcome != agentmessage.OutcomeDelivered {
		return result, err
	}
	d.delivered(stderr, project, id, result.Attempt.Session, result.Attempt.Pane, posts)
	return result, nil
}

// statusVersions reads the status posts of project before a delivery, so the
// delivery sets working only over a post that is still the same (see
// delivered). A failure is a warning, and then no status is set.
func (d agentMessageDependencies) statusVersions(stderr io.Writer, project workspace.ProjectRecord, id string) map[string]agentstatus.Version {
	status, err := openAgentStatus(project)
	var versions map[string]agentstatus.Version
	if err == nil {
		versions, err = status.Versions()
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: could not read the status posts in Project %s before delivering %s: %s\n", project.ID, id, agentStatusErrorClass(err))
		return nil
	}
	return versions
}

// delivery delivers the messages of project. Every attempt reads the whole
// register under the recipient's lock: the posts read before it may be
// changed by a close, a hello or another start.
func (d agentMessageDependencies) delivery(stderr io.Writer, directory string, project workspace.ProjectRecord) agentmessage.Delivery {
	return agentmessage.Delivery{Dir: directory, Project: string(project.ID), Register: d.completeRecords, Herdr: d.herdr, Now: d.now, Sleep: d.sleep,
		Resume: d.resume(stderr, project),
		Defined: func(name string) (bool, error) {
			_, defs, err := agentDefinitions(d.register.workspace)
			if err != nil {
				return false, err
			}
			p, err := selectAgentProject(defs, string(project.ID))
			if err != nil {
				return false, err
			}
			for _, agent := range p.Agents {
				if agent.Name == name {
					return true, nil
				}
			}
			return false, nil
		}}
}

// delivered sets the working status of the recipient a message was delivered
// to and marks its tab, unless the recipient wrote its own post after posts
// were read before the delivery (such as done while a closed session started
// again): that post stays. A failure is a warning. A recipient started again
// without a session ID from Herdr has no session to set it for, and without
// posts read before no status is set. It reports whether it set working.
func (d agentMessageDependencies) delivered(stderr io.Writer, project workspace.ProjectRecord, id, session, pane string, posts map[string]agentstatus.Version) bool {
	if session == "" || posts == nil {
		return false
	}
	status, err := openAgentStatus(project)
	set := false
	if err == nil {
		_, set, err = status.SetUnlessChanged(session, pane, agentstatus.StateWorking, id, 4*time.Hour, posts[session])
	}
	if err == nil && !set {
		return false
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: delivered %s, but could not set working status for %s in Project %s: %s\n",
			id, session, project.ID, agentStatusErrorClass(err))
		return false
	}
	writeAgentDisplayFailure(stderr, d.register.syncAgentDisplayWithWarning(session, stderr, true))
	return true
}

// pendingProject is what deliver --pending did in one Project.
type pendingProject struct {
	Project  workspace.ProjectID    `json:"project"`
	Messages []agentmessage.Pending `json:"messages"`
}

// deliverPending tries the waiting messages of the Project, or of every
// Project of the workspace. Every attempt reads the whole register again, and
// the recipient's status is set as each message is delivered. A Project that
// fails does not stop the others; the first failure is returned with what was
// done.
func (d agentMessageDependencies) deliverPending(stderr io.Writer, project string) ([]pendingProject, error) {
	var projects []workspace.ProjectRecord
	if project != "" {
		resolved, err := resolveAssignmentProject(d.register.workspace, project)
		if err != nil {
			return nil, err
		}
		projects = []workspace.ProjectRecord{resolved}
	} else {
		var err error
		if projects, err = dataUsageProjects(d.register.workspace, ""); err != nil {
			return nil, err
		}
	}
	done := []pendingProject{}
	failed := d.queueSilentDelegateMessages(projects)
	for _, project := range projects {
		directory, err := project.Data().Assignments()
		if err != nil {
			failed = cmp.Or(failed, err)
			continue
		}
		delivery := d.delivery(stderr, directory, project)
		delivery.OnStopped = func(message assignment.Assignment, attempt agentmessage.Attempt) error {
			if err := d.queueDeliveryFailure(project, message, attempt); err != nil {
				return fmt.Errorf("notify %s about %s:%s: %w", message.From, project.ID, message.ID, err)
			}
			return nil
		}
		// Read before the run; only a working post this run set itself is
		// read again, so a post the recipient wrote during the run stays
		// also for a later message.
		posts := d.statusVersions(stderr, project, "the waiting messages")
		messages, err := delivery.DeliverPending(func(message agentmessage.Pending) {
			if !d.delivered(stderr, project, message.ID, message.Session, message.Pane, posts) {
				return
			}
			if status, err := openAgentStatus(project); err == nil {
				if versions, err := status.Versions(); err == nil {
					posts[message.Session] = versions[message.Session]
				}
			}
		})
		failed = cmp.Or(failed, err)
		if messages == nil {
			messages = []agentmessage.Pending{}
		}
		done = append(done, pendingProject{project.ID, messages})
	}
	return done, failed
}

const deliveryFailureSender = "ply:message-delivery"

func (d agentMessageDependencies) queueDeliveryFailure(project workspace.ProjectRecord, message assignment.Assignment, attempt agentmessage.Attempt) error {
	if agentmessage.PlySender(message.From) {
		return nil
	}
	ref := string(project.ID) + ":" + message.ID
	to := message.From
	destination, repos := project, message.Repos
	if to != agentregister.OwnerName {
		records, err := d.completeRecords()
		if err != nil {
			return err
		}
		senderProject, repo, err := d.messageRecipient(records, to)
		var recipientErr *assignment.Error
		switch {
		case errors.As(err, &recipientErr) && (recipientErr.Class == agentmessage.ClassRecipientUnknown ||
			recipientErr.Class == agentmessage.ClassRecipientProject):
			to = agentregister.OwnerName
		case err != nil:
			return err
		default:
			destination, err = resolveAssignmentProject(d.register.workspace, senderProject)
			if err != nil {
				return err
			}
			repos = nil
			if repo != "" {
				repos = []string{repo}
			}
		}
	}
	dir, err := destination.Data().Assignments()
	if err != nil {
		return err
	}
	title := fmt.Sprintf("Ply kunne ikke bekrefte levering av %s til %s", message.ID, message.To)
	body := fmt.Sprintf("%s (%s).\nSe leveringsforsøket med ply assignment show %s --project %s.", title, deliveryText(attempt), message.ID, project.ID)
	return assignment.Open(dir).AddMessageIf(title, body, repos, to, deliveryFailureSender, func(items []assignment.Summary) bool {
		return !slices.ContainsFunc(items, func(item assignment.Summary) bool {
			return item.To == to && item.From == deliveryFailureSender && slices.Contains(item.Refs, ref)
		})
	}, ref)
}

// notDelivered is the failure of an attempt that did not end as delivered.
func notDelivered(id, project string, result agentmessage.Result) error {
	if result.Attempted && result.Outcome != agentmessage.OutcomeDelivered {
		return notDeliveredError(id, project, result.Attempt)
	}
	return nil
}

func notDeliveredError(id, project string, attempt agentmessage.Attempt) error {
	detail := id + " " + deliveryText(attempt)
	if attempt.Error != "" {
		detail += ": " + attempt.Error
	} else {
		detail += "; run ply agent message deliver " + id + " --project " + project
	}
	return &assignment.Error{Class: classNotDelivered, Detail: detail}
}

// notSent is the failure of a send whose message waits for the sender: it is
// still available, has not reached the recipient and Ply does not try again
// by itself. That is also so when another delivery got to the message first
// and may have sent its line.
func notSent(id, project string, result agentmessage.Result) error {
	if result.Retry || result.State != assignment.StateAvailable ||
		result.Outcome == agentmessage.OutcomeDelivered || result.Outcome == agentmessage.OutcomeStoredForOwner || result.Outcome == agentmessage.OutcomeStoredForPly {
		return nil
	}
	return notDeliveredError(id, project, result.Attempt)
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
func (d agentMessageDependencies) sendMessage(stderr io.Writer, records []agentregister.Record, to, from, title string, body io.Reader, repos, refs []string, approval *assignment.Approval) (sentMessage, error) {
	var sent sentMessage
	recipientProject, repo, err := d.messageRecipient(records, to)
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
	if err := requireAccepted(d.register.workspace, approval, d.now); err != nil {
		return sent, err
	}
	text, err := readMessageBody(body)
	if err != nil {
		return sent, err
	}
	dir, err := resolved.Data().Assignments()
	if err != nil {
		return sent, err
	}
	added, err := assignment.Open(dir).WithApproval(approval).AddMessage(title, text, repos, nil, to, from, refs...)
	if err != nil {
		return sent, err
	}
	return d.deliverStoredMessage(stderr, resolved, added)
}

func (d agentMessageDependencies) messageRecipient(records []agentregister.Record, name string) (project, repo string, err error) {
	project, repo, err = agentmessage.Recipient(records, name)
	var unknown *assignment.Error
	if !errors.As(err, &unknown) || unknown.Class != agentmessage.ClassRecipientUnknown {
		return project, repo, err
	}
	defined, err := d.definedIn(name)
	if err != nil {
		return "", "", err
	}
	return agentmessage.DefinedRecipient(defined, name)
}

// definedIn lists the Projects of the workspace that define an agent named name.
func (d agentMessageDependencies) definedIn(name string) ([]agentmessage.Defined, error) {
	_, defs, err := agentDefinitions(d.register.workspace)
	if err != nil {
		return nil, err
	}
	var defined []agentmessage.Defined
	for _, p := range defs.Projects {
		for _, agent := range p.Agents {
			if agent.Name == name {
				defined = append(defined, agentmessage.Defined{Project: p.ID, Repo: agent.Repo})
			}
		}
	}
	return defined, nil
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

func (d agentMessageDependencies) deliverStoredMessage(stderr io.Writer, project workspace.ProjectRecord, message assignment.Assignment) (sentMessage, error) {
	sent := sentMessage{Project: project.ID, Assignment: message}
	result, err := d.deliver(stderr, project, message.ID, true)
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
	store := assignment.Open(dir)
	to, err := d.replyDestination(records, store, resolved.ID, id)
	if err != nil {
		return sent, err
	}
	originalProject := resolved.ID
	var reply assignment.Assignment
	if to == nil {
		reply, err = store.Reply(id, sender.actor, sender.name, text, title)
	} else {
		resolved = to.project
		reply, err = store.ReplyIn(to.Destination, id, sender.actor, sender.name, text, title)
	}
	if err != nil {
		return sentMessage{Project: resolved.ID, Assignment: reply}, err
	}
	d.register.retireAfterDone(store, originalProject, id, stderr)
	return d.deliverStoredMessage(stderr, resolved, reply)
}

type replyDestination struct {
	assignment.Destination
	project workspace.ProjectRecord
}

// replyDestination is the Project the original's sender is registered in, when
// that is another Project than the original's, as send would store a message
// to the sender. It is nil for owner, for a sender in the original's Project,
// and for a sender the register does not place in one Project; delivery then
// reports why it cannot reach the sender.
func (d agentMessageDependencies) replyDestination(records []agentregister.Record, store assignment.Store, project workspace.ProjectID, id string) (*replyDestination, error) {
	original, err := store.Read(id)
	if err != nil || original.From == agentregister.OwnerName {
		return nil, err
	}
	senderProject, repo, err := agentmessage.Recipient(records, original.From)
	if err != nil || senderProject == string(project) {
		return nil, nil
	}
	resolved, err := resolveAssignmentProject(d.register.workspace, senderProject)
	if err != nil {
		return nil, err
	}
	// The repo send would use without --repo.
	if repo == "" || !slices.Contains(resolved.RepoIDs, workspace.RepoID(repo)) {
		return nil, assignmentInvalidArguments(original.From + " is not registered with one repo of project " + senderProject + "; answer with ply agent message send " + original.From + " --repo <repo> --ref " + string(project) + ":" + id + " and run ply assignment done " + id)
	}
	dir, err := resolved.Data().Assignments()
	if err != nil {
		return nil, err
	}
	return &replyDestination{
		Destination: assignment.Destination{Store: assignment.Open(dir), Ref: string(project) + ":" + id, Repos: []string{repo}},
		project:     resolved,
	}, nil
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
			answer += deliveryText(sent.Delivery.Attempt)
			if sent.Delivery.Retry {
				answer += " retry"
			}
			answer += "\n"
		}
		_, err = io.WriteString(cmd.OutOrStdout(), answer)
	}
	if failed != nil {
		return failed
	}
	if err != nil {
		return &storedError{cause: err, id: sent.Assignment.ID, project: string(sent.Project)}
	}
	return notSent(sent.Assignment.ID, string(sent.Project), *sent.Delivery)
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
		if a.Pane == "" {
			return a.Outcome + " " + a.Reason
		}
		return a.Outcome + " " + a.Reason + " " + a.Pane
	}
	return a.Outcome + " " + a.Reason
}

// pendingText is one message of deliver --pending as "<outcome> [<reason>]
// [retry]", or waits when it stands behind an older message to its recipient.
func pendingText(m agentmessage.Pending) string {
	if !m.Attempted {
		return "waits"
	}
	text := deliveryText(agentmessage.Attempt{Outcome: m.Outcome, Reason: m.Reason, Pane: m.Pane})
	if m.Retry {
		text += " retry"
	}
	return text
}

// newAgentMessageCommand is ply agent message: send and deliver.
func newAgentMessageCommand(d agentMessageDependencies) *cobra.Command {
	command := &cobra.Command{
		Use:   "message",
		Short: "Send a message to another agent by its name",
		Long: "A message is an Assignment with to and from, stored in the recipient's Project (<project wrapper>/data/assignments/). The recipient reads it with ply assignment show, takes it when it starts and marks it done; reply stores the answer with a reference and marks the held message done.\n" +
			"Ply delivers a message by typing one line that names the Assignment into the recipient's terminal through Herdr, and only when that is safe. Every attempt is logged in data/assignments/.delivery/ and shown by ply assignment show.\n" +
			"A message that is not delivered for a reason that passes is tried again by deliver --pending, which a ply loop job runs: the sender does nothing. A message whose delivery is unknown is repeated once when its recipient is idle or done and has not taken it. After any other reason, and after the repeat, the sender decides what happens next. ply assignment list --undelivered shows what has not reached its recipient.",
		Example: "  printf '%s\\n' 'Kan du se på PLAN-12?' | ply agent message send plybuild-plan --title 'Spørsmål om PLAN-12'\n" +
			"  ply agent message deliver ASSIGNMENT-9 --project ply\n" +
			"  ply agent message deliver --pending",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return assignmentInvalidArguments("unknown message command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	var format, title, project, approval string
	var repos, refs []string
	var pending bool
	validFormat := func() error {
		if format != "text" && format != "json" {
			return assignmentInvalidArguments("--format must be text or json")
		}
		return nil
	}
	validate := func(cmd *cobra.Command, args []string) error {
		if len(args) != 1 {
			return assignmentInvalidArguments(fmt.Sprintf("expected 1 positional argument, got %d", len(args)))
		}
		return validFormat()
	}
	add := func(c *cobra.Command) *cobra.Command {
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		// Flag errors from pflag repeat the raw input, so the detail names only the flag.
		c.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return assignmentInvalidArguments(flagErrorDetail(err)) })
		command.AddCommand(c)
		return c
	}

	send := add(&cobra.Command{
		Use:   "send <name> --title <title> [--repo <repo-id>]... [--ref <ref>]... [--approval <hiq_id>=<option-id>]",
		Short: "Store a message to the agent with that name and deliver it once",
		Long: "The text is read byte for byte from stdin (non-blank UTF-8, at most 64 KiB). <name> is the name the recipient is registered with (ply agent list); from is owner when no agent session is present, the registered name inside an agent session, or loop:<job> in a run of a ply loop job: Ply finds the job from PLY_LOOP_RUN_ID in its run records and refuses an ID that is not a running run whose job holds its run lock.\n" +
			"The posts with the name must share one Project of this workspace; the message is stored there. Without --repo the repo of the recipient's post is used. When no post has the name, the agent definition decides: a name defined in exactly one Project is stored there with the repo of the definition and delivered when the agent runs, and a name defined in several Projects is refused. The title is one line without control characters.\n" +
			"Each --ref is one free-text reference to what the message is about or answers, such as ASSIGNMENT-7 or plyapp:ASSIGNMENT-12, kept in the order given: at most 32 distinct refs, each one line of at most 200 characters without control characters. Ply stores them and never resolves them; ply assignment list --ref finds the message. The line typed into the recipient's terminal does not change.\n" +
			"The message is then delivered once: when exactly one live session has the name, it is not blocked and its input field is empty or holds only a suggestion, Ply types «<sender>: message ASSIGNMENT-<n>: <title>. Run: ply assignment show ASSIGNMENT-<n> --project <project>».\n" +
			"For a working Codex, Ply waits for the line to appear in the input field, presses Tab once, and checks that the field is empty and the line is queued or submitted.\n" +
			"--approval makes the message an order that rests on the owner's answer to a question: the question ID and the option that is the yes, such as hiq_…=godta. Ply reads the question and refuses with " + classApprovalNotAccepted + ", storing nothing, unless the owner chose that option within the last 48 hours. ply assignment show includes the recorded answer and comment.\n" +
			"When deliver --pending got to the new message first, send makes no attempt of its own unless that one ended with a reason that passes, and prints the outcome of the attempt that was made.\n" +
			"Output is the new ID and, on the next line, the outcome with its reason: delivered, not_delivered <reason> or unknown <reason>, followed by retry when Ply tries again by itself; send then exits 0 and the sender does nothing. Otherwise a message that is not delivered makes send exit with " + classNotDelivered + " and stays stored: fix the cause and run deliver, or tell the owner. Do not send the message again.\n" +
			"Once the message is stored its ID is always printed (with --format json together with project), also when the delivery could not start. If reopening a closed session failed, the error gives the cause. Other delivery errors give the command to retry the stored message.\n" +
			"Reasons for not_delivered that Ply tries again after: recipient_not_running (the agent has a definition and can start again), session_not_bound [<panes>] (no live session has the name, but Herdr has an agent pane with that name or an agent in the pane a post with the name registered from), recipient_ambiguous (several live sessions with the name), herdr_unavailable, recipient_blocked, recipient_state_unknown, input_has_text, input_unreadable, delivery_in_progress. Reasons it does not try again after: recipient_project_changed (the posts with the name no longer agree on the Project the message is stored in), recipient_not_registered (no post, agent definition, or live pane with the name), and recipient_gone (a post exists but the recipient has no agent definition or live session or pane, and its session cannot be started again).\n" +
			"A recipient without a definition whose newest post is of a session Ply closed when it reported done (ply agent close --when-idle) is started again instead of being gone: Ply opens a new tab in the same Herdr workspace and directory and continues the session (claude --resume <session>, codex resume <session>) with the model, effort and flags of a start and the line as its prompt, at most once per close, registers the session in its new pane and logs the start as agent_resume (ply agent choose log). The message is delivered when Herdr shows the agent working in the new tab within " + agentResumeBudget.String() + ". Herdr may show the agent working before its session ID. A session Herdr shows in the tab but not working within that time may stand at a dialog of its own, such as Codex when the conversation is open in another app, with the line not taken: the message is unknown working_not_observed, unless a session registered with the recipient's name has taken the message, or taken it and marked it done, by then; then it is delivered. For a message bound to one session (ref to-session:<actor>), only that session counts, and a start Herdr shows as another session is unknown working_not_observed, not delivered. Both send and deliver, including deliver --pending, can reopen the session from outside a Herdr pane. Every delivery reads the whole register under the lock it holds for the recipient. A session whose directory is gone, one whose start was already used, and a newest post registered in the same second as another post with the name are recipient_gone. A start that fails before the tab got the command is not_delivered recipient_gone; one that fails after is unknown working_not_observed, since the session may have got the line. Both keep why the start failed (error) and the pane of a tab it opened in the attempt that ply assignment show --format json shows.\n" +
			"After unknown the line may have been typed. Reasons include working_not_observed (Herdr did not show the agent working after the line was sent), already_on_screen (the message was visible before submitting), input_message_not_observed (the Codex field never showed the line), tab_failed (Herdr could not confirm sending Tab), not_in_queue (the message was not observed as queued or submitted), and input_still_has_message (the line remained in the input field). A later deliver --pending repeats the message once when Herdr shows its recipient idle or done, the message is still available and the field is empty, so the recipient may get the line twice; the repeat is logged with repeat true. For already_on_screen to Claude, input_still_has_message or input_unreadable after submitting to Claude and observing working, and for input_unreadable when Claude's field stayed unreadable for 2 s before sending, Ply saves the last ANSI screen it could read, if any. Run ply assignment show ASSIGNMENT-n --format json to read it. Readers must accept reasons they do not know.\n" +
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
			var order *assignment.Approval
			if cmd.Flags().Changed("approval") {
				if order, err = parseApproval(approval); err != nil {
					return err
				}
			}
			sent, failed := d.sendMessage(cmd.ErrOrStderr(), records, to, "", title, cmd.InOrStdin(), repos, refs, order)
			return writeSentMessage(cmd, format, sent, failed)
		},
	})
	send.Flags().StringVar(&title, "title", "", "one-line title (required)")
	send.Flags().StringArrayVar(&refs, "ref", nil, "free-text reference to other work (repeatable)")
	send.Flags().StringVar(&approval, "approval", "", "the owner's answer the order rests on: <hiq_id>=<option-id>")
	send.Flags().StringArrayVar(&repos, "repo", nil, "repo ID of the recipient's Project the message concerns (repeatable; default: the repo of the recipient's register post)")

	reply := add(&cobra.Command{
		Use:   "reply <ASSIGNMENT-n> [--project <project>] [--title <title>]",
		Short: "Answer a message held by this session and mark it done",
		Long:  "Read the answer from stdin under the same text rules as send. --title follows the same rules as send: one non-empty line of at most 200 characters without control characters. Omit it for Svar: <original title>. The session that holds the message or marked it done answers it; a session that marked it done stores the reply without a new lifecycle event. A message gets one reply: replying again with the same title and text prints the stored reply, and other title or text is a conflict that names it. Store the reply in the original Project with the original ID as its ref. When the original's sender is registered in another Project, store the reply there, as send stores a message to the sender, with <original Project>:<original ID> as its ref and the sender's repos. An answer to owner returns stored_for_owner, and an answer to a sender of Ply's own (loop:<job>, ply:<command>) stored_for_ply, without a terminal delivery. An answer to an agent uses the delivery rules of send.",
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
		Use:   "deliver (<ASSIGNMENT-n> | --pending)",
		Short: "Try once more to deliver a message that is not delivered",
		Long: "Make one delivery attempt for a stored message, under the rules of send. It sends only when the message is still available and its last attempt is not delivered; otherwise it prints <id> not sent (<state>): <last outcome> and exits 0. After unknown the line may already be in the recipient's terminal: look before you deliver again.\n" +
			"It prints <id> <outcome> [<reason>] and exits with " + classNotDelivered + " when the attempt did not end as delivered; the error ends with the command to run again.\n" +
			"Without --project the single Project whose wrapper contains the current directory is used; the ID is the one send printed, in the recipient's Project.\n" +
			"--pending takes no ID and tries every message that waits: available, to an agent, and either never attempted, not delivered for a reason that passes, or unknown and not yet repeated (see send), oldest first. A run repeats only an unknown attempt it read before it took the recipient's lock, and waits while Herdr shows the recipient working. When a message to a recipient is not delivered, the later ones to it wait for the next run and print waits. Whether a message is tried is decided under the recipient's lock from its log as it stands then, so a line another delivery may have sent during the run is not sent again by it. Every attempt reads the agent register again, and a register with a post that cannot be read fails the message. The recipient's status is set as each message is delivered. An attempt that ends like the last logged one is not logged again; the log keeps last_checked_at. Without --project it covers every Project of the workspace, so a ply loop job with args [\"agent\", \"message\", \"deliver\", \"--pending\"] delivers what waits. When an automatic attempt ends without confirmed delivery and Ply stops trying, it queues a message to the sender with a reference to the original. When the sender cannot be located, it queues the notice for owner in the original message's Project. A message from a Ply command or a loop job does not get a return message. It prints <project> <id> to:<name> <outcome> [<reason>] [retry] per message and exits 0 also when messages still wait.\n" +
			"Before attempting delivery, --pending queues a Ply message to the agent that started a delegate that is idle or done without a message back since it started or received its next assignment. One alert waits or is delivered per silent period, until the delegate sends the starter a message.",
		Args: func(cmd *cobra.Command, args []string) error {
			if !pending {
				return validate(cmd, args)
			}
			if len(args) != 0 {
				return assignmentInvalidArguments("--pending takes no Assignment ID")
			}
			return validFormat()
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if pending {
				done, failed := d.deliverPending(cmd.ErrOrStderr(), project)
				if done == nil {
					return failed
				}
				var err error
				if format == "json" {
					err = writeAssignmentJSON(cmd.OutOrStdout(), struct {
						Projects []pendingProject `json:"projects"`
					}{done})
				} else {
					var out strings.Builder
					for _, p := range done {
						for _, m := range p.Messages {
							fmt.Fprintf(&out, "%s %s to:%s %s\n", p.Project, m.ID, m.To, pendingText(m))
						}
					}
					_, err = io.WriteString(cmd.OutOrStdout(), out.String())
				}
				if err == nil && failed == nil {
					delivered := 0
					for _, p := range done {
						for _, m := range p.Messages {
							if m.Outcome == agentmessage.OutcomeDelivered {
								delivered++
							}
						}
					}
					err = writeLoopReceipt(loop.Count{Label: "Leverte meldinger", Value: delivered, Effect: loop.Changed})
				}
				return cmp.Or(failed, err)
			}
			resolved, err := resolveAssignmentProject(d.register.workspace, project)
			if err != nil {
				return err
			}
			result, err := d.deliver(cmd.ErrOrStderr(), resolved, args[0], false)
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
	deliver.Flags().StringVar(&project, "project", "", "the recipient's Project ID (default: the Project whose wrapper contains the current directory; with --pending every Project of the workspace)")
	deliver.Flags().BoolVar(&pending, "pending", false, "try every message that waits instead of one")
	return command
}
