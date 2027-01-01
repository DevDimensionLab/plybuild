package cmd

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const (
	wakeMessageTitle = "Backlogrunde: ta din neste backlogsak"
	wakeMessageText  = "Ta backlogsak %s fra køen etter ply-backlog-review, Woken with a backlog item"
)

func (d agentMessageDependencies) wake(stderr io.Writer) loop.Wake {
	return func(job loop.Job, runID string, busySince *time.Time) (loop.WakeResult, error) {
		var result loop.WakeResult
		store, err := d.register.store()
		if err != nil {
			return result, err
		}
		records, invalid, err := store.List()
		if err != nil {
			return result, err
		}
		if len(invalid) != 0 {
			return result, fmt.Errorf("read agent register: %s", invalid[0].Error)
		}
		choices, err := readPlannerChoices(d.register.workspace)
		if err != nil {
			return result, err
		}
		project := choices.wakeOwnerProject(records, job.Owner)
		preflight, err := choices.planner(project, job.Owner)
		if err != nil {
			return result, err
		}
		if !preflight.Wake {
			result.Skip = loop.WakeOff
			return result, nil
		}
		observed, err := d.register.herdr.List()
		if err != nil {
			return result, err
		}
		h := agentHerdrReading{agents: observed, listed: true}
		owner, skip := wakeOwner(agentregister.Merge(records, h.register(), nil, nil), job.Owner)
		if owner.Project == "" {
			result.Skip = skip
			if skip == "" {
				return result, errors.New("wake job owner is registered without a Project")
			}
			return result, nil
		}
		planner := preflight
		if owner.Project != project && skip != "owner_ambiguous" {
			planner, err = choices.planner(owner.Project, owner.Name)
			if err != nil {
				return result, err
			}
			if !planner.Wake {
				result.Skip = loop.WakeOff
				return result, nil
			}
		}
		mail, err := d.readLoopMail(owner.Project, job, "")
		if err != nil {
			return result, err
		}
		result.Messages = &mail.observed
		if skip == "" && planner.Compact {
			err := d.wakeCompact(stderr, store, records, h, owner, job, runID, &result)
			if err != nil || result.Outcome == loop.CompactPrepared || result.Skip != "" {
				return result, err
			}
			if result.Outcome == loop.Compacted {
				if choices, err = readPlannerChoices(d.register.workspace); err != nil {
					return result, err
				}
				if preflight, err = choices.planner(project, job.Owner); err != nil {
					return result, err
				}
				planner = preflight
				if owner.Project != project {
					if planner, err = choices.planner(owner.Project, owner.Name); err != nil {
						return result, err
					}
				}
				if !preflight.Wake || !planner.Wake {
					result.Skip = loop.WakeOff
					return result, nil
				}
				if mail, err = d.readLoopMail(owner.Project, job, ""); err != nil {
					return result, err
				}
				result.Messages = &mail.observed
			}
		}
		if skip == "" && mail.pending {
			skip = "message_pending"
		}
		title, text := wakeMessageTitle, ""
		var items []string
		if skip == "" {
			pending, err := d.pendingLoopEpics(job)
			if err != nil {
				return result, err
			}
			if len(pending) != 0 {
				title = "Loop-Epic venter på gjennomgang"
				var body strings.Builder
				for _, item := range pending {
					fmt.Fprintf(&body, "Epic %s fra loop-jobben %s/%s venter på gjennomgang. Før neste kjøring, bruk ply workspace epic integrate eller ply workspace epic discard for Epicen. Bruk --repo %s for begge, og --target-ref %s --expected-target-oid %s ved integrering. ",
						item.Epic, job.Project, item.Job, item.Repo, item.BaseRef, item.BaseOID)
					if item.HeadOID != nil {
						fmt.Fprintf(&body, "Bruk --expected-epic-oid %s ved integrering eller --expected-oid %s ved forkasting. ", *item.HeadOID, *item.HeadOID)
					} else {
						fmt.Fprintf(&body, "Se tilstanden med ply workspace epic show %s. ", item.Epic)
					}
					body.WriteString("Bruk --apply etter at du har kontrollert forhåndsvisningen.\n")
				}
				text = strings.TrimSpace(body.String())
			} else if !planner.Backlog {
				skip = loop.BacklogOff
			} else if skip, items, err = d.wakeBacklog(owner.Record); err != nil {
				return result, err
			}
		}
		if skip == "" {
			skip, result.MachineBusyOverride = d.wakeMachine(stderr, busySince)
		}
		if skip == loop.OwnerNotIdle {
			if result.Renew, err = d.renewWake(owner.Record); err != nil {
				return result, err
			}
		}
		if skip != "" {
			result.Skip = skip
			if skip == loop.OwnerNotIdle {
				result.Detail = "Herdr shows the job owner " + owner.Observed.State
			}
			return result, nil
		}

		if len(items) != 0 {
			if text, err = backlogRoundText(d.register.workspace, owner.Project, items[0]); err != nil {
				return result, err
			}
		}
		result.BacklogItems = items
		result.Delivery, err = d.sendLoopMessage(stderr, records, job, runID, title, text, items...)
		return result, err
	}
}

func (d agentMessageDependencies) renewWake(owner agentregister.Record) (bool, error) {
	statuses, err := d.register.readEveningStatuses([]agentregister.Record{owner})
	if err != nil {
		return false, err
	}
	status, found := statuses[owner.Actor]
	if !found || status.Expired || status.State != agentstatus.StateDone {
		return false, nil
	}
	reported, err := time.Parse(time.RFC3339, status.ReportedAt)
	if err != nil {
		return false, fmt.Errorf("invalid status timestamp: %w", err)
	}
	return d.now().Sub(reported) <= loop.WakeRenewLimit, nil
}

func (d agentMessageDependencies) pendingLoopEpics(job loop.Job) ([]loop.PendingEpic, error) {
	project, err := resolveAssignmentProject(d.register.workspace, job.Project)
	if err != nil {
		return nil, err
	}
	store, err := loop.Open(job.Project, project.Data())
	if err != nil {
		return nil, err
	}
	work := taskwork.SystemDependencies()
	work.Files = d.register.workspace.Files
	return store.WithWorktrees(loopWorktrees{d: work, project: project.ID}).PendingEpics(job.Owner)
}

func warnWakeRequest(stderr io.Writer, project string, err error) {
	if err != nil {
		fmt.Fprintf(stderr, "warning: could not request wake in project %s: %q\n", project, err.Error())
	}
}

func (d agentMessageDependencies) wakeCompact(stderr io.Writer, store agentregister.Store, records []agentregister.Record, reading agentHerdrReading, owner agentregister.Agent, job loop.Job, runID string, result *loop.WakeResult) error {
	started := d.now()
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		return err
	}
	by := agentRequester{name: "loop:" + job.ID, loopRunID: runID}
	history := d.readEveningHistory(owner.Project, by.name, started.In(oslo))
	history.allCompactionRequesters = true
	if history.err != nil {
		return history.err
	}
	if history.deliveredAt, err = d.deliveredSinceCompaction(history.project, owner.Name); err != nil {
		return err
	}
	owner.Observed.ContextUsedPercent = reading.readPaneContext(d.register.herdr, store, started, owner.Actor, owner.Observed.Pane)
	if _, found := history.preparation(owner.Name); !found {
		if context := owner.Observed.ContextUsedPercent; context != nil && *context >= eveningLow && *context < eveningThreshold {
			statuses, err := d.register.readEveningStatuses([]agentregister.Record{owner.Record})
			if err != nil {
				return err
			}
			if status, found := statuses[owner.Actor]; found {
				owner.Status = &status
			}
		}
	}
	rows := []eveningAgentResult{{Name: owner.Name, Project: owner.Project, ContextUsedPercent: owner.Observed.ContextUsedPercent}}
	row := &rows[0]
	rule := eveningRule{threshold: eveningThreshold, low: eveningLow, idleFor: eveningIdleFor}
	err = d.processEveningAgent(stderr, records, by, started, rule, false, history, owner, row, loopJobRef(job), "loop-run:"+runID)
	result.Delivery = row.preparation
	if err != nil {
		return err
	}
	if result.Delivery != nil {
		if err := errors.Join(d.waitEveningPreparations(store, records, by, started, map[string]eveningHistory{owner.Project: history}, &reading, rows)...); err != nil {
			return err
		}
	}
	switch {
	case row.Reason == loop.WakeOff:
		result.Skip = row.Reason
	case row.Outcome == "compacted":
		result.Outcome = loop.Compacted
	case result.Delivery != nil && (row.Reason == "preparation_pending" || row.Reason == "already_attempted" || row.Reason == loop.CompactOff):
		result.Outcome = loop.CompactPrepared
	case row.Reason == "preparation_pending":
		result.Skip = loop.CompactPreparationPending
	case row.Reason == compactionInProgress:
		result.Skip, result.Detail = loop.CompactNotCompleted, row.Reason
	case row.Message == "" || row.Reason == "already_attempted" || row.Reason == alreadyCompacted:
		// The agent can take a backlog item.
	default:
		result.Skip, result.Detail = loop.CompactNotCompleted, row.Reason
	}
	return nil
}

func (d agentMessageDependencies) notifyFailure(stderr io.Writer) loop.FailureNotifier {
	return func(job loop.Job, run loop.Run) *loop.Delivery {
		delivery, err := d.sendFailure(stderr, job, run)
		if err != nil && delivery == nil {
			return &loop.Delivery{Outcome: agentmessage.OutcomeNotDelivered, Reason: err.Error()}
		}
		return delivery
	}
}

func (d agentMessageDependencies) sendFailure(stderr io.Writer, job loop.Job, run loop.Run) (*loop.Delivery, error) {
	records, err := d.records()
	if err != nil {
		return nil, err
	}
	project, _, err := agentmessage.Recipient(records, job.Owner)
	if err != nil {
		return nil, err
	}
	choices, err := readPlannerChoices(d.register.workspace)
	if err != nil {
		return nil, err
	}
	planner, err := choices.planner(project, job.Owner)
	if err != nil || !planner.Wake {
		return nil, err
	}
	title := "Loop-jobb " + job.ID + " feilet: "
	mail, err := d.readLoopMail(project, job, title)
	if err != nil || mail.pending {
		return nil, err
	}
	body := fmt.Sprintf("%s: %s\nRun-ID: %s", run.Error.Code, run.Error.Description, run.ID)
	return d.sendLoopMessage(stderr, records, job, run.ID, title+run.Error.Code, body)
}

func loopJobRef(job loop.Job) string { return "loop:" + job.Project + "/" + job.ID }

func (d agentMessageDependencies) sendLoopMessage(stderr io.Writer, records []agentregister.Record, job loop.Job, runID, title, body string, refs ...string) (*loop.Delivery, error) {
	sent, err := d.sendMessage(stderr, records, job.Owner, "loop:"+job.ID, title, strings.NewReader(body), nil, append([]string{loopJobRef(job), "loop-run:" + runID}, refs...), nil)
	if sent.Assignment.ID == "" {
		return nil, err
	}
	return loopMessageDelivery(sent), err
}

func loopMessageDelivery(sent sentMessage) *loop.Delivery {
	delivery := &loop.Delivery{AssignmentID: sent.Assignment.ID}
	switch {
	case sent.Delivery == nil:
		delivery.Outcome, delivery.Reason = agentmessage.OutcomeUnknown, "delivery_error"
	case sent.Delivery.Outcome == "":
		delivery.Outcome, delivery.Reason = "no_attempt", "assignment_"+string(sent.Delivery.State)
	default:
		delivery.Outcome, delivery.Reason = sent.Delivery.Outcome, sent.Delivery.Reason
	}
	return delivery
}

// Retain the registered Project for message observations even when no session is live.
func wakeOwner(agents []agentregister.Agent, name string) (agentregister.Agent, string) {
	var owner agentregister.Agent
	live := 0
	for _, a := range agents {
		if a.Name != name {
			continue
		}
		if a.Observed.Pane != "" {
			live++
			owner = a
		} else if owner.Name == "" {
			owner = a
		}
	}
	switch {
	case live == 0:
		return owner, "owner_not_running"
	case live > 1:
		return owner, "owner_ambiguous"
	case owner.Observed.State != "idle" && owner.Observed.State != "done":
		return owner, loop.OwnerNotIdle
	}
	return owner, ""
}

// wakeBacklog gives the owner's next item in the queue of its Project, or the skip for having none.
func (d agentMessageDependencies) wakeBacklog(owner agentregister.Record) (string, []string, error) {
	project, err := resolveAssignmentProject(d.register.workspace, owner.Project)
	if err != nil {
		return "", nil, err
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		return "", nil, err
	}
	others := backlogStores(func(id workspace.ProjectID) (workspace.ProjectResult, error) {
		return workspace.ShowProject(d.register.workspace, id)
	})
	projectWork, err := d.projectWork(project)
	if err != nil {
		return "", nil, err
	}
	queue, err := backlog.Open(dir).WithProjects(others).Queue(func() (waiting, inWork map[string]bool, err error) {
		if waiting, err = humaninput.WaitingBacklogItems(projectWork); err != nil {
			return nil, nil, fmt.Errorf("read questions in %s: %w", project.ID, err)
		}
		if inWork, err = taskwork.ActiveEpicBacklogItems(projectWork); err != nil {
			return nil, nil, fmt.Errorf("read active Epics in %s: %w", project.ID, err)
		}
		return waiting, inWork, nil
	})
	if err != nil {
		return "", nil, err
	}
	if file, uncertain := queue.Uncertain(owner.Name); uncertain {
		return "", nil, fmt.Errorf("read backlog in %s: %s: %s", project.ID, file.File, file.Error)
	}
	if queue.Full(owner.Name) {
		return loop.BacklogInWork, nil, nil
	}
	if next, found := queue.Next(owner.Name); found {
		return "", []string{next}, nil
	}
	switch {
	case queue.Has(owner.Name):
		return loop.BacklogWaitingOnOwner, nil, nil
	}
	return loop.NoBacklogItem, nil, nil
}

func (d agentMessageDependencies) projectWork(project workspace.ProjectRecord) (workspace.ProjectWork, error) {
	ws, err := workspace.ObserveContaining(d.register.workspace)
	if err != nil {
		return workspace.ProjectWork{}, fmt.Errorf("workspace: %s", agentWorkspaceError(err))
	}
	work, err := project.Data().Work()
	if err != nil {
		return workspace.ProjectWork{}, err
	}
	return workspace.ProjectWork{Workspace: ws.Root, Project: project.ID, Dir: work}, nil
}

// deliveredSinceCompaction gives when the latest item of the agent that was in
// work in an Epic was set done after the agent's latest completed compaction,
// or the zero time for none.
func (d agentMessageDependencies) deliveredSinceCompaction(project workspace.ProjectRecord, name string) (time.Time, error) {
	var delivered, compacted time.Time
	logs, err := project.Data().AgentCompact()
	if err != nil {
		return delivered, err
	}
	attempts, invalid, err := agentmessage.CompactLog(logs, name)
	if err != nil {
		return delivered, err
	}
	if len(invalid) > 0 {
		return delivered, fmt.Errorf("read compaction log %s: %s", invalid[0].File, invalid[0].Error)
	}
	for _, attempt := range attempts {
		if attempt.Outcome != agentmessage.OutcomeCompacted {
			continue
		}
		at, err := time.Parse(time.RFC3339, attempt.At)
		if err != nil {
			return delivered, fmt.Errorf("invalid compaction timestamp: %w", err)
		}
		if at.After(compacted) {
			compacted = at
		}
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		return delivered, err
	}
	items, _, err := backlog.Open(dir).ReadAll()
	if err != nil {
		return delivered, err
	}
	work, err := d.projectWork(project)
	if err != nil {
		return delivered, err
	}
	periods, err := taskwork.EpicBacklogPeriods(work)
	if err != nil {
		return delivered, err
	}
	for _, item := range items {
		if item.Agent != name || item.Status != backlog.StatusDone || len(item.StatusChanges) == 0 || len(periods[item.ID])+len(item.InWork) == 0 {
			continue
		}
		at, err := time.Parse(time.RFC3339, item.StatusChanges[len(item.StatusChanges)-1].At)
		if err != nil {
			return delivered, fmt.Errorf("invalid status timestamp of backlog item %s: %w", item.ID, err)
		}
		if at.After(compacted) && at.After(delivered) {
			delivered = at
		}
	}
	return delivered, nil
}

// wakeMachine gives machine_busy while the machine is busy, the same
// condition as the ply-machine-load skill: load_percent 1m above 100 or memory
// pressure warn or critical. After MachineBusyLimit of machine_busy runs it
// sends anyway and reports the override. A failed read does not hold the wake back.
func (d agentMessageDependencies) wakeMachine(stderr io.Writer, busySince *time.Time) (skip string, override bool) {
	s, err := d.machine()
	if err != nil {
		fmt.Fprintf(stderr, "warning: wake sent without machine status: %v\n", err)
		return "", false
	}
	pressure := s.MemoryPressure != nil && (*s.MemoryPressure == "warn" || *s.MemoryPressure == "critical")
	if s.LoadPercent.M1 <= 100 && !pressure {
		return "", false
	}
	if busySince != nil && d.now().Sub(*busySince) >= loop.MachineBusyLimit {
		return "", true
	}
	return loop.MachineBusy, false
}

type wakeMail struct {
	pending  bool
	observed loop.WakeMessages
}

// The list returns messages in Assignment order. The delivery log also includes
// retries made independently with ply agent message deliver.
func (d agentMessageDependencies) readLoopMail(projectID string, job loop.Job, titlePrefix string) (wakeMail, error) {
	var mail wakeMail
	project, err := resolveAssignmentProject(d.register.workspace, projectID)
	if err != nil {
		return mail, err
	}
	now := d.now()
	dir, err := project.Data().Assignments()
	if err != nil {
		return mail, err
	}
	list, err := assignment.Open(dir).ListAll(assignment.Filter{To: job.Owner, From: "loop:" + job.ID, Refs: []string{loopJobRef(job)}})
	if err != nil {
		return mail, err
	}
	if len(list.Invalid) != 0 {
		return mail, fmt.Errorf("read assignments in %s: %s", project.ID, list.Invalid[0].Error)
	}
	for _, item := range list.Items {
		if !strings.HasPrefix(item.Title, titlePrefix) {
			continue
		}
		attempts, err := agentmessage.Log(dir, item.ID)
		if err != nil {
			return mail, err
		}
		var last agentmessage.Attempt
		if len(attempts) > 0 {
			last = attempts[len(attempts)-1]
		}
		mail.observed.LastOutcome = last.Outcome
		if item.State != assignment.StateDone && !slices.Contains(item.Refs, eveningRef) {
			mail.pending = true
		}
		// Revision zero means no take has ever occurred, including a take later released.
		if item.Revision == 0 && last.Outcome == agentmessage.OutcomeDelivered {
			at, err := time.Parse(time.RFC3339, last.At)
			if err != nil {
				return mail, err
			}
			if now.Sub(at) >= loop.MessageNotTakenThreshold {
				mail.observed.NotTaken = true
			}
		}
	}
	return mail, nil
}
