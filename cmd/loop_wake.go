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
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const wakeIdleTime = 30 * time.Minute

func (d agentMessageDependencies) wake(stderr io.Writer) loop.Wake {
	return func(job loop.Job, runID string, escalate bool) (loop.WakeResult, error) {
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
		observed, err := d.register.herdr.List()
		if err != nil {
			return result, err
		}
		h := agentHerdrReading{agents: observed, listed: true}
		owner, skip := wakeOwner(agentregister.Merge(records, h.register(), nil, nil), job.Owner, escalate)
		if owner.Project == "" {
			result.Skip = skip
			if skip == "" {
				return result, errors.New("wake job owner is registered without a Project")
			}
			return result, nil
		}
		project, err := resolveAssignmentProject(d.register.workspace, owner.Project)
		if err != nil {
			return result, err
		}
		jobRef := "loop:" + job.Project + "/" + job.ID
		from := "loop:" + job.ID
		mail, err := readWakeMail(project, owner, from, jobRef, d.now())
		if err != nil {
			return result, err
		}
		result.Messages = &mail.observed
		if skip == "" && !escalate {
			skip, err = d.wakeAvailability(owner, records, project, mail)
			if err != nil {
				return result, err
			}
		}
		if skip == "" && mail.pending {
			skip = "message_pending"
		}
		if skip != "" {
			result.Skip = skip
			return result, nil
		}

		sent, err := d.sendMessage(stderr, records, job.Owner, from, job.Title, strings.NewReader(job.Text), nil, []string{jobRef, "loop-run:" + runID})
		if sent.Assignment.ID == "" {
			return result, err
		}
		result.Delivery = &loop.Delivery{AssignmentID: sent.Assignment.ID}
		switch {
		case sent.Delivery == nil:
			result.Delivery.Outcome, result.Delivery.Reason = agentmessage.OutcomeUnknown, "delivery_error"
		case sent.Delivery.Outcome == "":
			result.Delivery.Outcome, result.Delivery.Reason = "no_attempt", "assignment_"+string(sent.Delivery.State)
		default:
			result.Delivery.Outcome, result.Delivery.Reason = sent.Delivery.Outcome, sent.Delivery.Reason
		}
		return result, err
	}
}

// Retain the registered Project for message observations even when no session is live.
func wakeOwner(agents []agentregister.Agent, name string, escalate bool) (agentregister.Record, string) {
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
		return owner.Record, "owner_not_running"
	case !escalate && live > 1:
		return owner.Record, "owner_ambiguous"
	case !escalate && owner.Observed.State != "idle" && owner.Observed.State != "done":
		return owner.Record, "owner_not_idle"
	}
	return owner.Record, ""
}

type wakeMail struct {
	taken, pending bool
	observed       loop.WakeMessages
}

// ListView returns messages in Assignment order. The delivery log also includes
// retries made independently with ply agent message deliver.
func readWakeMail(project workspace.ProjectRecord, owner agentregister.Record, from, jobRef string, now time.Time) (wakeMail, error) {
	var mail wakeMail
	dir, err := project.Data().Assignments()
	if err != nil {
		return mail, err
	}
	list, err := assignment.Open(dir).ListView(assignment.ViewAll)
	if err != nil {
		return mail, err
	}
	if len(list.Invalid) != 0 {
		return mail, fmt.Errorf("read assignments in %s: %s", project.ID, list.Invalid[0].Error)
	}
	for _, item := range list.Items {
		if item.State == assignment.StateTaken && (item.Actor == owner.Actor || item.Actor == owner.Name) {
			mail.taken = true
		}
		if item.To != owner.Name || item.From != from || !slices.Contains(item.Refs, jobRef) {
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
		if item.State != assignment.StateDone {
			mail.pending = true
		}
		// Revision zero means no take has ever occurred, including a take later released.
		if item.Revision == 0 && last.Outcome == agentmessage.OutcomeDelivered {
			at, err := time.Parse(time.RFC3339, last.At)
			if err != nil {
				return mail, err
			}
			if now.Sub(at) >= loop.WakeThreshold {
				mail.observed.NotTaken = true
			}
		}
	}
	return mail, nil
}

// wakeStatus uses the same choice of status post across Projects as agent list.
func (d agentRegisterDependencies) wakeStatus(records []agentregister.Record, owner string) (agentstatus.Item, error) {
	projects, err := dataUsageProjects(d.workspace, "")
	if err != nil {
		return agentstatus.Item{}, err
	}
	var posts []agentregister.Status
	for _, p := range projects {
		items, invalid, err := agentStatusPosts(p)
		if err != nil {
			return agentstatus.Item{}, err
		}
		if len(invalid) != 0 {
			return agentstatus.Item{}, fmt.Errorf("read agent status in %s: %s", p.ID, invalid[0].Error)
		}
		posts = append(posts, items...)
	}
	return agentStatuses(records, posts)[owner].Item, nil
}

func (d agentMessageDependencies) wakeAvailability(owner agentregister.Record, records []agentregister.Record, project workspace.ProjectRecord, mail wakeMail) (string, error) {
	status, err := d.register.wakeStatus(records, owner.Actor)
	if err != nil {
		return "", err
	}
	if !status.Expired && (status.State == agentstatus.StateNeedsAnswer || status.State == "waiting_background") {
		return status.State, nil
	}

	if mail.taken {
		return "assignment_taken", nil
	}
	waiting, err := d.register.waitingQuestionActors(project)
	if err != nil {
		return "", err
	}
	if waiting[owner.Actor] {
		return "question_waiting", nil
	}
	if mail.pending {
		return "message_pending", nil
	}
	if status.ReportedAt != "" {
		at, err := time.Parse(time.RFC3339, status.ReportedAt)
		if err != nil {
			return "", err
		}
		if d.now().Sub(at) < wakeIdleTime {
			return "owner_recently_active", nil
		}
	}
	return "", nil
}
