package agentretire

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func Posts(store agentregister.Store, read func() agentregister.Herdr, projects []workspace.ProjectRecord, rule agentregister.RetirementRule, requiresFinished func(agentregister.Record) bool, lockedActor string, apply bool, warnings io.Writer) ([]agentregister.Removed, int, error) {
	archived := 0
	byProject := map[string]workspace.ProjectRecord{}
	for _, project := range projects {
		byProject[string(project.ID)] = project
	}
	views := map[string]projectAssignments{}
	if requiresFinished != nil {
		rule.Eligible = func(r agentregister.Record) (bool, error) {
			if !requiresFinished(r) {
				return true, nil
			}
			project, exists := byProject[r.Project]
			if !exists {
				return false, nil
			}
			view, loaded := views[r.Project]
			if !loaded {
				var err error
				view, err = readProjectAssignments(project)
				if err != nil {
					return false, err
				}
				views[r.Project] = view
			}
			return view.startingAssignment(r) == assignment.StateDone && !view.hasOpenMessage(r.Name), nil
		}
	}
	busy := func(r agentregister.Record) (bool, error) {
		if r.Actor == lockedActor || r.Project == "" {
			return false, nil
		}
		project, ok := byProject[r.Project]
		if !ok {
			return false, nil
		}
		dir, err := project.Data().Assignments()
		if err != nil {
			return false, err
		}
		return agentmessage.RecipientBusy(dir, r.Name)
	}
	removed, err := store.CleanAbsent(read, rule, busy, apply, func(group agentregister.Retirement) error {
		if apply {
			WarnMetadata(warnings, PreserveMetadata(projects, group.Conversations, false, nil))
		}
		for _, project := range projects {
			count, err := retireAgentMessages(project, group, views[string(project.ID)], apply)
			archived += count
			if err != nil {
				return err
			}
		}
		return nil
	})
	return removed, archived, err
}

func EndLoop(store agentregister.Store, read func() agentregister.Herdr, projects []workspace.ProjectRecord, id string, apply bool, warnings io.Writer) ([]agentregister.Removed, int, error) {
	matched := map[string]bool{}
	match := func(r agentregister.Record) bool {
		if r.LoopRunID != id || r.RegisteredPane != "" {
			return false
		}
		matched[r.Actor] = true
		return true
	}
	var observation string
	removed, archived, err := Posts(store, func() agentregister.Herdr {
		h := read()
		observation = h.Error
		return h
	}, projects, agentregister.RetirementRule{Match: match, Ended: match, AllowIncompleteRegister: true}, nil, "", apply, warnings)
	if err == nil && len(removed) < len(matched) {
		if observation != "" {
			err = fmt.Errorf("Herdr: %s", observation)
		} else {
			err = fmt.Errorf("Herdr or message delivery still protects %d session(s)", len(matched)-len(removed))
		}
	}
	return removed, archived, err
}

func retireAgentMessages(project workspace.ProjectRecord, group agentregister.Retirement, snapshot projectAssignments, apply bool) (int, error) {
	remaining := make(map[string]map[string]bool)
	for _, r := range group.Remaining {
		if r.Project == string(project.ID) {
			if remaining[r.Name] == nil {
				remaining[r.Name] = make(map[string]bool)
			}
			remaining[r.Name][r.Actor] = true
		}
	}
	dead := make(map[string]agentregister.Record)
	archiveName := make(map[string]bool)
	plannerNames := make(map[string]bool)
	for _, r := range group.Dead {
		if r.Project != string(project.ID) {
			continue
		}
		if r.Role == agentregister.RolePlanner {
			plannerNames[r.Name] = true
		} else {
			archiveName[r.Name] = true
		}
		dead[r.Actor] = r
	}
	if len(dead) == 0 {
		return 0, nil
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		return 0, err
	}
	return assignment.Open(dir).RetireMessages(func(message assignment.ViewItem) assignment.State {
		if _, seen := snapshot[message.ID]; snapshot != nil && !seen {
			return message.State
		}
		successors := remaining[message.To]
		bound := agentmessage.BoundSession(message.Refs)
		fromLoop := strings.HasPrefix(message.From, "loop:") && !slices.Contains(message.Refs, agentmessage.CompactionPreparationRef)
		if message.Actor != "" {
			holder := dead[message.Actor]
			if holder.Name != message.To {
				return message.State
			}
			if holder.Role == agentregister.RolePlanner && fromLoop {
				return assignment.StateDone
			}
			if holder.Role == agentregister.RolePlanner && len(successors) == 0 {
				return assignment.StateAvailable
			}
		}
		unknownSuccessor := group.IncompleteRegister && dead[bound].Actor == ""
		if message.Actor != "" && (unknownSuccessor || successors[bound] || (bound == "" && len(successors) > 0)) {
			return assignment.StateAvailable
		}
		if fromLoop && message.Actor == "" && !group.IncompleteRegister && plannerNames[message.To] && len(successors) == 0 {
			return assignment.StateDone
		}
		if bound != "" {
			if r := dead[bound]; r.Name == message.To && r.Role != agentregister.RolePlanner {
				return assignment.StateDone
			}
		} else if !group.IncompleteRegister && archiveName[message.To] && !plannerNames[message.To] && len(successors) == 0 {
			return assignment.StateDone
		}
		return message.State
	}, apply)
}

func RegisteredConversations(records []agentregister.Record, read func() agentregister.Herdr, actor string) map[string][]agentregister.Record {
	herdr := agentregister.Herdr{}
	if slices.ContainsFunc(records, func(r agentregister.Record) bool {
		return r.Role == agentregister.RolePlanner && (actor == "" || r.Actor == actor)
	}) {
		herdr = read()
	}
	conversations := make(map[string][]agentregister.Record)
	for _, a := range agentregister.Merge(records, herdr, nil, nil) {
		if a.Name != "" && a.ConversationID != "" && (actor == "" || a.Actor == actor) {
			conversations[a.ConversationID] = append(conversations[a.ConversationID], a.Record)
		}
	}
	return conversations
}

func PreserveMetadata(projects []workspace.ProjectRecord, conversations map[string][]agentregister.Record, missingOnly bool, skip *inbox.Conversations) error {
	if len(conversations) == 0 {
		return nil
	}
	agents := make(map[string]inbox.AgentMetadata, len(conversations))
	for id, posts := range conversations {
		agents[id] = sharedMetadata(posts)
	}
	var failures []error
	for _, project := range projects {
		dir, err := project.Data().Inbox()
		if err == nil {
			err = inbox.PreserveAgentMetadata(dir, string(project.ID), agents, missingOnly, skip)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("project %s: %w", project.ID, err))
		}
	}
	return errors.Join(failures...)
}

func WarnMetadata(warnings io.Writer, err error) {
	if err != nil {
		fmt.Fprintf(warnings, "warning: could not save conversation metadata: %v\n", err)
	}
}

func Metadata(r agentregister.Record) inbox.AgentMetadata {
	return inbox.AgentMetadata{AgentName: r.Name, AgentProject: r.Project, Model: r.Model}
}

func sharedMetadata(posts []agentregister.Record) inbox.AgentMetadata {
	first := posts[0]
	metadata := Metadata(first)
	for _, post := range posts[1:] {
		if post.Name != first.Name {
			metadata.AgentName = ""
		}
		if post.Model != first.Model {
			metadata.Model = ""
		}
	}
	return metadata
}
