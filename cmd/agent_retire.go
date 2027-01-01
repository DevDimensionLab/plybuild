package cmd

import (
	"fmt"
	"io"
	"os"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentretire"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func agentCannotResume(r agentregister.Record) bool {
	return r.ResumeWorkspace == "" || r.WorkingDirectoryGone()
}

func (d agentRegisterDependencies) retireAgentPosts(projects []workspace.ProjectRecord, closedActor string, rule agentregister.RetirementRule, requiresFinished func(agentregister.Record) bool, warnings io.Writer) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	_, _, err = agentretire.Posts(store, func() agentregister.Herdr { return d.readHerdr().register() }, projects, rule, requiresFinished, closedActor, true, warnings)
	return err
}

func systemWorktreeDependencies() taskwork.Dependencies {
	d := taskwork.SystemDependencies()
	d.RetireWorktreeAgents = systemAgentRegisterDependencies().retireWorktreeAgents
	return d
}

func (d agentRegisterDependencies) retireWorktreeAgents(projects []workspace.ProjectRecord, path string) error {
	return d.retireAgentPosts(projects, "", agentregister.RetirementRule{Match: func(r agentregister.Record) bool { return workspace.PathWithin(path, r.Cwd) }}, nil, os.Stderr)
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

func (d agentRegisterDependencies) retireAfterDone(store assignment.Store, project workspace.ProjectID, id string, warnings io.Writer) {
	var err error
	defer func() {
		if err != nil {
			fmt.Fprintf(warnings, "warning: %s is done, but its agent post could not be retired: %v\n", id, err)
		}
	}()
	original, err := store.Read(id)
	if err != nil {
		return
	}
	lifecycle, err := store.Lifecycle(id)
	if err != nil {
		return
	}
	started := lifecycle.StartedAgent
	if started == nil && (original.To == "" || original.To == agentregister.OwnerName) {
		return
	}
	match := func(r agentregister.Record) bool {
		isRecipient := original.To == r.Name
		isStartedAgent := started != nil && started.Actor == r.Actor
		return r.Project == string(project) && (isRecipient || isStartedAgent) && !agentCannotResume(r)
	}
	w, err := d.readWorkspace()
	if err != nil {
		return
	}
	err = d.retireAgentPosts(w.projects, "", agentregister.RetirementRule{Match: match}, match, warnings)
}

// closeStartedAgent starts the close of the agent the Assignment id started,
// as a done post of the agent does (see closeWhenDone): the close reads the
// done starting Assignment in place of the post.
func (d agentRegisterDependencies) closeStartedAgent(store assignment.Store, project workspace.ProjectRecord, id string, stderr io.Writer) {
	lifecycle, err := store.Lifecycle(id)
	if err != nil || lifecycle.StartedAgent == nil {
		return
	}
	d.closeWhenDone(stderr, project, lifecycle.StartedAgent.Actor, agentstatus.StateDone)
}
