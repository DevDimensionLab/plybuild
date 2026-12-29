package cmd

import (
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentretire"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func agentCannotResume(r agentregister.Record) bool {
	return r.ResumeWorkspace == "" || r.WorkingDirectoryGone()
}

func (d agentRegisterDependencies) retireAgentPosts(projects []workspace.ProjectRecord, closedActor string, rule agentregister.RetirementRule) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	_, _, err = agentretire.Posts(store, func() agentregister.Herdr { return d.readHerdr().register() }, projects, rule, closedActor, true, nil)
	return err
}

func systemWorktreeDependencies() taskwork.Dependencies {
	d := taskwork.SystemDependencies()
	d.RetireWorktreeAgents = systemAgentRegisterDependencies().retireWorktreeAgents
	return d
}

func (d agentRegisterDependencies) retireWorktreeAgents(projects []workspace.ProjectRecord, path string) error {
	return d.retireAgentPosts(projects, "", agentregister.RetirementRule{Match: func(r agentregister.Record) bool { return workspace.PathWithin(path, r.Cwd) }})
}

func (d agentRegisterDependencies) preserveConversation(projects []workspace.ProjectRecord, actor string, namedOnly bool) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	return store.WithRecords(func(records []agentregister.Record) error {
		conversations := agentretire.RegisteredConversations(records, func() agentregister.Herdr { return d.readHerdr().register() }, actor)
		return agentretire.PreserveMetadata(projects, conversations, namedOnly)
	})
}
