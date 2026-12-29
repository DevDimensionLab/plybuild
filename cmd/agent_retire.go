package cmd

import (
	"fmt"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func agentCannotResume(r agentregister.Record) bool {
	return r.ResumeWorkspace == "" || r.WorkingDirectoryGone()
}

func retireAgentPosts(store agentregister.Store, read func() agentregister.Herdr, projects []workspace.ProjectRecord, match func(agentregister.Record) bool, closedActor string, apply bool) ([]agentregister.Removed, int, error) {
	archived := 0
	byProject := map[string]workspace.ProjectRecord{}
	for _, project := range projects {
		byProject[string(project.ID)] = project
	}
	busy := func(r agentregister.Record) (bool, error) {
		if r.Actor == closedActor || r.Project == "" {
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
	removed, err := store.CleanAbsent(read, closedActor, match, busy, apply, func(group agentregister.Retirement) error {
		agents := make(map[string]inbox.AgentMetadata, len(group.Conversations))
		for id, posts := range group.Conversations {
			agents[id] = sharedAgentMetadata(posts)
		}
		if apply {
			for _, project := range projects {
				dir, err := project.Data().Inbox()
				if err != nil {
					return err
				}
				if err := inbox.PreserveAgentMetadata(dir, string(project.ID), agents); err != nil {
					return fmt.Errorf("preserve conversations in %s: %w", dir, err)
				}
			}
		}
		for _, project := range projects {
			count, err := retireAgentMessages(project, group, apply)
			archived += count
			if err != nil {
				return err
			}
		}
		return nil
	})
	return removed, archived, err
}

func retireAgentMessages(project workspace.ProjectRecord, group agentregister.Retirement, apply bool) (int, error) {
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
		successors := remaining[message.To]
		if message.Actor != "" {
			holder := dead[message.Actor]
			if holder.Name != message.To {
				return message.State
			}
			if holder.Role == agentregister.RolePlanner && len(successors) == 0 {
				return assignment.StateAvailable
			}
		}
		bound := agentmessage.BoundSession(message.Refs)
		if message.Actor != "" && (successors[bound] || (bound == "" && len(successors) > 0)) {
			return assignment.StateAvailable
		}
		if bound != "" {
			if r := dead[bound]; r.Name == message.To && r.Role != agentregister.RolePlanner {
				return assignment.StateDone
			}
		} else if archiveName[message.To] && !plannerNames[message.To] && len(successors) == 0 {
			return assignment.StateDone
		}
		return message.State
	}, apply)
}

func (d agentRegisterDependencies) retireAgentPosts(projects []workspace.ProjectRecord, closedActor string, match func(agentregister.Record) bool) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	_, _, err = retireAgentPosts(store, func() agentregister.Herdr { return d.readHerdr().register() }, projects, match, closedActor, true)
	return err
}

func systemWorktreeDependencies() taskwork.Dependencies {
	d := taskwork.SystemDependencies()
	d.RetireWorktreeAgents = systemAgentRegisterDependencies().retireWorktreeAgents
	return d
}

func (d agentRegisterDependencies) retireWorktreeAgents(projects []workspace.ProjectRecord, path string) error {
	return d.retireAgentPosts(projects, "", func(r agentregister.Record) bool { return workspace.PathWithin(path, r.Cwd) })
}

func sharedAgentMetadata(posts []agentregister.Record) inbox.AgentMetadata {
	first := posts[0]
	metadata := inbox.AgentMetadata{AgentName: first.Name, AgentProject: first.Project, Model: first.Model}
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
