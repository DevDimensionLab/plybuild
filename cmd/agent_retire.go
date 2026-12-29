package cmd

import (
	"io"
	"os"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentretire"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func agentCannotResume(r agentregister.Record) bool {
	return r.ResumeWorkspace == "" || r.WorkingDirectoryGone()
}

func (d agentRegisterDependencies) retireAgentPosts(projects []workspace.ProjectRecord, closedActor string, rule agentregister.RetirementRule, warnings io.Writer) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	_, _, err = agentretire.Posts(store, func() agentregister.Herdr { return d.readHerdr().register() }, projects, rule, closedActor, true, warnings)
	return err
}

func systemWorktreeDependencies() taskwork.Dependencies {
	d := taskwork.SystemDependencies()
	d.RetireWorktreeAgents = systemAgentRegisterDependencies().retireWorktreeAgents
	return d
}

func (d agentRegisterDependencies) retireWorktreeAgents(projects []workspace.ProjectRecord, path string) error {
	return d.retireAgentPosts(projects, "", agentregister.RetirementRule{Match: func(r agentregister.Record) bool { return workspace.PathWithin(path, r.Cwd) }}, os.Stderr)
}

func (d agentRegisterDependencies) preserveConversation(projects []workspace.ProjectRecord, actor string) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	return store.WithRecords(func(records []agentregister.Record) error {
		conversations := agentretire.RegisteredConversations(records, func() agentregister.Herdr { return d.readHerdr().register() }, actor)
		return agentretire.PreserveMetadata(projects, conversations, false, nil)
	})
}
