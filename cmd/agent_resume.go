package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// agentResumeBudget bounds the start of a closed agent's session: the
// delivery holds the recipient's lock while the tab opens and Herdr shows the
// agent.
const agentResumeBudget = 30 * time.Second

// resumeArguments are the agent CLI arguments that continue session, before
// the flags of every start: claude --resume <id>, codex resume <id>.
func resumeArguments(provider, session string) []string {
	if provider == agentstart.ProviderClaude {
		return []string{"--resume", session}
	}
	return []string{"resume", session}
}

// resume is agentmessage.Delivery.Resume for the messages of project: how a
// delegate or reviewer Ply closed when it was done (closeWhenIdle) gets a
// new message. Without launch nothing starts.
func (d agentMessageDependencies) resume(stderr io.Writer, project workspace.ProjectRecord) func(agentregister.Record, string, string) (agentmessage.Resumed, error) {
	if d.launch == nil {
		return nil
	}
	return func(closed agentregister.Record, id, line string) (agentmessage.Resumed, error) {
		return d.startClosed(stderr, project, closed, id, line)
	}
}

// startClosed takes the mark of the closed post, so no later attempt starts
// the session too, and starts the session in a new tab of the Herdr workspace
// the mark names, in the directory and with the model and effort of the post
// and with line as its prompt, and waits within agentResumeBudget for Herdr
// to show it working. Once Herdr shows the agent, the start is
// logged as agent_resume for the message id and the session is registered
// in its new pane. Herdr may show another session ID than the post's; then
// the session gets a post of its own.
func (d agentMessageDependencies) startClosed(stderr io.Writer, project workspace.ProjectRecord, closed agentregister.Record, id, line string) (agentmessage.Resumed, error) {
	nothingSent := func(err error) (agentmessage.Resumed, error) {
		return agentmessage.Resumed{}, fmt.Errorf("%w: %w", agentmessage.ErrNothingSent, err)
	}
	cwd, err := filepath.EvalSymlinks(closed.Cwd)
	if err != nil {
		return nothingSent(fmt.Errorf("resolve the delegate's working directory: %w", err))
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return nothingSent(fmt.Errorf("read the delegate's working directory: %w", err))
	}
	if !info.IsDir() {
		return nothingSent(errors.New("the delegate's working directory is not a directory"))
	}
	closed.Cwd = cwd

	store, err := d.register.store()
	if err != nil {
		return nothingSent(err)
	}
	if closed.StartedBy == agentregister.StartedByPly {
		if err := store.CheckStartBinding(closed.Actor, ""); err != nil {
			return nothingSent(err)
		}
	}
	herdrWorkspace, err := store.TakeResume(closed.Actor, string(project.ID))
	if err == nil && herdrWorkspace == "" {
		err = errors.New("the post has no mark, or is no longer the only newest post with the name in the Project")
	}
	if err != nil {
		return nothingSent(err)
	}
	observed, err := workspace.ObserveContaining(d.register.workspace)
	if err != nil {
		return nothingSent(err)
	}
	executable, err := d.executable(closed.Provider)
	if err != nil {
		return nothingSent(err)
	}
	herdr, err := d.executable("herdr")
	if err != nil {
		return nothingSent(err)
	}
	_, session, _ := strings.Cut(closed.Actor, ":")
	startID := rand.Text()
	socket := os.Getenv("HERDR_SOCKET_PATH")
	if socket == "" && d.socket != nil {
		resolved, err := d.socket()
		if err != nil {
			fmt.Fprintf(stderr, "Warning: could not resolve the Herdr socket for %s's temp files: %v\n", closed.Name, err)
		}
		socket = resolved
	}
	result, err := delegateLaunch{
		record: closed, startID: startID, label: closed.Name, workspaceRoot: observed.Root, herdrWorkspace: herdrWorkspace,
		executable: executable, herdr: herdr, socket: socket,
		before: resumeArguments(closed.Provider, session), prompt: line, timeout: agentResumeBudget, status: agentmessage.ResumeWorking,
	}.start(context.Background(), stderr, d.register.state, d.trust, d.launch)
	resumed := agentmessage.Resumed{Pane: result.Pane, State: result.AgentStatus}
	switch {
	case err != nil && !result.CommandSubmitted():
		return resumed, fmt.Errorf("%w: %w", agentmessage.ErrNothingSent, err)
	case err != nil:
		return resumed, err
	}
	logAgentChoice(d.register.workspace, string(project.ID), d.now(), stderr, agentchoice.Entry{Event: agentchoice.EventAgentResume, By: agentChoiceBy(""),
		Target: closed.Name, Provider: closed.Provider, Model: closed.Model, Effort: closed.Effort, Message: id})
	if result.Session == "" {
		fmt.Fprintf(stderr, "Warning: %s has no session ID from Herdr; it is not registered in its new tab until it runs ply agent hello.\n", closed.Name)
		return resumed, nil
	}
	if err := registerAgentStart(store, closed, result.Session, result.Pane, startID, true, false); err != nil {
		fmt.Fprintf(stderr, "Warning: could not register %s in its new tab: %v\n", closed.Name, err)
	}
	resumed.Session = closed.Provider + ":" + result.Session
	return resumed, nil
}
