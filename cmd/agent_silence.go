package cmd

import (
	"errors"
	"fmt"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const delegateSilenceSender = "ply:delegate-silence"

func (d agentMessageDependencies) queueSilentDelegateMessages(projects []workspace.ProjectRecord) error {
	records, err := d.completeRecords()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(records, func(r agentregister.Record) bool {
		return r.Role == "delegate" && r.StartedByAgent != nil
	}) {
		return nil
	}
	agents, err := d.herdr.List()
	if err != nil {
		return fmt.Errorf("check for silent delegates: %w", err)
	}
	bound := bindLiveAgents(records, agents)
	statuses, err := d.register.readEveningStatuses(records)
	if err != nil {
		return fmt.Errorf("check for silent delegates: %w", err)
	}
	liveNames := map[string]int{}
	for _, r := range records {
		if len(bound[r.Actor].Indexes) != 0 {
			liveNames[r.Name]++
		}
	}
	var failed error
	inboxes := map[workspace.ProjectID]delegateMessageInbox{}
	for _, delegate := range records {
		if delegate.Role != "delegate" || delegate.StartedByAgent == nil {
			continue
		}
		binding := bound[delegate.Actor]
		state := ""
		switch {
		case !binding.Stale && len(binding.Indexes) == 1 && liveNames[delegate.Name] == 1:
			agent := agents[binding.Indexes[0]]
			if !agent.LaunchPending && (agent.Ready == nil || *agent.Ready) {
				state = agent.Status
			}
		case len(binding.Indexes) == 0 && liveNames[delegate.Name] == 0 && delegate.ResumeWorkspace != "":
			newest, _, unique := agentregister.Newest(records, delegate.Name)
			if unique && newest.Actor == delegate.Actor {
				state = "done"
			}
		}
		if state != "idle" && state != "done" {
			continue
		}
		if agentHasWorkInProgress(delegate.Name, statuses[delegate.Actor], records, agents) {
			continue
		}
		if err := d.queueSilentDelegateMessage(projects, records, inboxes, delegate, state, len(binding.Indexes) == 0); err != nil {
			failed = errors.Join(failed, fmt.Errorf("check whether %s told its starter: %w", delegate.Name, err))
		}
	}
	return failed
}

func (d agentMessageDependencies) queueSilentDelegateMessage(projects []workspace.ProjectRecord, records []agentregister.Record, inboxes map[workspace.ProjectID]delegateMessageInbox, delegate agentregister.Record, state string, closed bool) error {
	starter := *delegate.StartedByAgent
	project, repo, err := agentmessage.Recipient(records, starter)
	var unknown *assignment.Error
	if errors.As(err, &unknown) && unknown.Class == agentmessage.ClassRecipientUnknown {
		return nil
	}
	if err != nil {
		return err
	}
	i := slices.IndexFunc(projects, func(p workspace.ProjectRecord) bool { return string(p.ID) == project })
	if i < 0 {
		return nil
	}
	inbox, err := resolveAssignmentProject(d.register.workspace, delegate.Project)
	if err != nil {
		return err
	}
	if closed {
		posts, _, err := agentStatusPosts(inbox)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(posts, func(post agentregister.Status) bool {
			return post.Actor == delegate.Actor && post.State == agentstatus.StateDone && !post.Expired
		}) {
			return nil
		}
	}
	coordinator, err := readDelegateMessageInbox(inboxes, projects[i])
	if err != nil {
		return err
	}
	ref := "delegate-silence:" + delegate.Actor
	last := lastDelegateUpdate(coordinator.items, delegate.Name, starter, ref)
	if last.From == delegateSilenceSender {
		return nil
	}
	requests, err := readDelegateMessageInbox(inboxes, inbox)
	if err != nil {
		return err
	}
	since, err := delegateAssignmentSince(requests, delegate)
	if err != nil || last.CreatedAt >= since {
		return err
	}
	text := fmt.Sprintf("%s står %s uten melding til deg siden %s", delegate.Name, state, since)
	return assignment.Open(coordinator.dir).AddMessageIf(text, text, []string{repo}, starter, delegateSilenceSender, func(items []assignment.Summary) bool {
		last := lastDelegateUpdate(items, delegate.Name, starter, ref)
		return last.From != delegateSilenceSender && last.CreatedAt < since
	}, ref)
}

func lastDelegateUpdate(items []assignment.Summary, delegate, starter, ref string) assignment.Summary {
	for _, item := range slices.Backward(items) {
		if item.To == starter && (item.From == delegate || item.From == delegateSilenceSender && slices.Contains(item.Refs, ref)) {
			return item
		}
	}
	return assignment.Summary{}
}

type delegateMessageInbox struct {
	dir   string
	items []assignment.Summary
}

func readDelegateMessageInbox(inboxes map[workspace.ProjectID]delegateMessageInbox, project workspace.ProjectRecord) (delegateMessageInbox, error) {
	if inbox, ok := inboxes[project.ID]; ok {
		return inbox, nil
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		return delegateMessageInbox{}, err
	}
	list, err := assignment.Open(dir).ListAll(assignment.Filter{})
	if err != nil {
		return delegateMessageInbox{}, err
	}
	if len(list.Invalid) != 0 {
		bad := list.Invalid[0]
		return delegateMessageInbox{}, fmt.Errorf("read assignments: %s: %s", bad.File, bad.Error)
	}
	items := make([]assignment.Summary, len(list.Items))
	for i, item := range list.Items {
		items[i] = item.Summary
	}
	inbox := delegateMessageInbox{dir: dir, items: items}
	inboxes[project.ID] = inbox
	return inbox, nil
}

func delegateAssignmentSince(inbox delegateMessageInbox, delegate agentregister.Record) (string, error) {
	since := delegate.RegisteredAt
	for _, item := range inbox.items {
		if item.To != delegate.Name || item.From != *delegate.StartedByAgent {
			continue
		}
		attempts, err := agentmessage.Log(inbox.dir, item.ID)
		if err != nil {
			return "", err
		}
		for _, attempt := range attempts {
			if attempt.Outcome == agentmessage.OutcomeDelivered && attempt.Session == delegate.Actor {
				since = max(since, attempt.At)
			}
		}
	}
	return since, nil
}
