package cmd

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// delegateLaunch is one start of a delegate in a new Herdr tab: the start of
// an Assignment, or of the session of a closed delegate again.
type delegateLaunch struct {
	record                        agentregister.Record
	startID                       string
	label                         string
	workspaceRoot, herdrWorkspace string
	executable, herdr, socket     string
	// before are the agent CLI arguments before the flags of every start,
	// such as resume <session>.
	before  []string
	prompt  string
	timeout time.Duration
	// status, when set, is the Herdr status the start waits for within
	// timeout, as working for the session of a closed delegate.
	status string
	// startedFor is the Assignment the start is made for, or nil.
	startedFor *agentregister.StartedFor
}

// start gives the agent its environment (the write locations, what ply agent
// hello reads, its starter and its plan), registers folder trust, starts the
// agent CLI with the flags of every start and binds the agent's temp dir to
// the terminal it got.
func (in delegateLaunch) start(ctx context.Context, stderr io.Writer, state stateDirectory, config folderTrustConfig, start func(context.Context, agentlaunch.Request) (agentlaunch.Result, error)) (agentlaunch.Result, error) {
	r := in.record
	var model, effort *string
	if r.Model != "" {
		model = &r.Model
	}
	if r.Effort != "" {
		effort = &r.Effort
	}
	env, bindTemp := agentWriteLocations(r.Cwd, in.workspaceRoot, "", r.Name, "", cmp.Or(in.socket, os.Getenv("HERDR_SOCKET_PATH")), stderr)
	env = append(env, plyAgentEnv(r.Name)...)
	env = append(env, r.AssignmentStartEnv(r.StartedByAgent, in.startID, in.startedFor))
	ensureFolderTrust(ctx, stderr, state, config, r.Provider, r.Cwd, env)
	result, err := start(ctx, agentlaunch.Request{Agent: r.Provider, Herdr: in.herdr, Executable: in.executable,
		Args: slices.Concat(in.before, agentstart.AgentFlags(r.Provider, model, effort)), Cwd: r.Cwd, Workspace: in.herdrWorkspace,
		Label: in.label, Env: env, InitialPrompt: in.prompt, Timeout: in.timeout, WaitForSession: true, WaitForStatus: in.status})
	bindTemp(result.Terminal)
	return result, err
}

// recordStartedAgent writes the agent of r, with actor as its session, as the
// agent started for the Assignment id of r's Project. A failure is a warning:
// the agent is started and registered without it.
func recordStartedAgent(d workspace.Dependencies, id string, r agentregister.Record, actor string, stderr io.Writer) {
	started := assignment.StartedAgent{Name: r.Name, Project: r.Project, Actor: actor}
	if r.StartedByAgent != nil {
		started.By = *r.StartedByAgent
	}
	resolved, err := resolveAssignmentProject(d, r.Project)
	var directory string
	if err == nil {
		directory, err = resolved.Data().Assignments()
	}
	if err == nil {
		_, err = assignment.Open(directory).SetStartedAgent(id, started)
	}
	if err != nil {
		fmt.Fprintf(stderr, "Warning: %s does not show %s as its started agent: %v\n", id, r.Name, err)
	}
}

// reviewChoice tells whether the agent choice log of project holds choice as
// a choose entry marked as a review. A log that cannot be read holds none.
func reviewChoice(d workspace.Dependencies, project, choice string) bool {
	if choice == "" {
		return false
	}
	_, dir, err := agentChoiceDir(d, project)
	if err != nil {
		return false
	}
	entry, found, err := agentchoice.Find(dir, choice)
	return err == nil && found && entry.Event == agentchoice.EventChoose && entry.Review
}

// assignmentSkillMention is how each supported provider invokes a skill from its initial prompt.
var assignmentSkillMention = map[string]string{"claude": "/ply-assignment", "codex": "$ply-assignment"}

func newAgentAssignmentCommand(workspaceDeps workspace.Dependencies, state stateDirectory, config folderTrustConfig, start func(context.Context, agentlaunch.Request) (agentlaunch.Result, error), now func() time.Time, herdrAt func(executable string) agentHerdr) *cobra.Command {
	var provider, project, cwd, herdrWorkspace, label, claude, codex, herdr, model, effort, choice string
	var timeout time.Duration
	command := &cobra.Command{
		Use: "assignment ASSIGNMENT-ID", Short: "Start Claude or Codex with the Assignment skill in a new visible Herdr tab",
		Long: "Start one Claude (/ply-assignment) or Codex ($ply-assignment) process with the Assignment skill as its initial prompt. The skill reads and takes the Assignment in the workspace containing the current directory, passed as --workspace, so --cwd may be outside it. --model and --effort, each optional, are passed to the agent CLI as goal-start does (Claude --model and --effort, Codex --model and -c model_reasoning_effort) as native values the agent CLI checks at start. The agent's name in the register is --label in lower case, by default the Assignment ID in lower case (assignment-7); it must match " + agentregister.NamePattern.String() + " or the start is refused. The initial prompt passes it as --name, and the start records the selected name, role, directory, model and effort for ply agent hello. After Herdr observes the agent, Ply waits within --timeout for its session ID and registers the delegate. JSON includes registered: true when it is registered. A registered delegate is written on the Assignment as started_agent (ply assignment show); when it is not, its ply agent hello writes it from the start record. If the budget expires with the agent observed but without a session ID, the command succeeds with agent_observed and registered: false, and warns that the delegate must run ply agent hello. The first ref of the Assignment that names a plan (PLAN-<n> of --project or <project>:PLAN-<n>; PLAN-<n>/<step> does not) sets the agent's plan; when the Assignment cannot be read or that plan does not exist, the agent starts without it and one warning is written. A name that a live agent is registered with is refused before the tab opens; a gone post does not hold its name. The start is logged in the Project's agent choice log (ply agent choose log); --choice names the choice_id from ply agent choose it was made from, and an id the log does not hold as a choice gives a warning, never a stop. The agent is registered with role reviewer when --choice names a choice the log marks as a review (ply agent choose --author-provider and --author-model), and with role delegate otherwise. A reviewer keeps that role when its ply agent hello says --role delegate. No Task binding or durable launch receipt is created. Never retry an uncertain launch without inspecting the returned pane. The pilot supports sh/bash/zsh/fish; foreground shell observation does not prove shell initialization has finished." + folderTrustHelp,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !regexp.MustCompile(`^ASSIGNMENT-[1-9][0-9]*$`).MatchString(args[0]) {
				return fmt.Errorf("expected ASSIGNMENT-N")
			}
			if label == "" {
				label = args[0]
			}
			// The agent's name in the register, computed once for the prompt,
			// the environment, the check and the answer.
			name := strings.ToLower(label)
			if !agentregister.NamePattern.MatchString(name) {
				return fmt.Errorf("--label %q gives the agent name %q, which must match %s", label, name, agentregister.NamePattern)
			}
			mention, ok := assignmentSkillMention[provider]
			if !ok {
				return fmt.Errorf("--provider must be claude or codex")
			}
			if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`).MatchString(project) {
				return fmt.Errorf("--project requires an explicit project identifier")
			}
			for _, flag := range []string{"model", "effort"} {
				// A native value the agent CLI checks at start, never a further flag.
				if value, _ := cmd.Flags().GetString(flag); cmd.Flags().Changed(flag) && !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/\[\]-]*$`).MatchString(value) {
					return fmt.Errorf("--%s must be one value", flag)
				}
			}
			observed, err := workspace.ObserveContaining(workspaceDeps)
			if err != nil {
				return err
			}
			physical, err := filesystem.Abs(workspaceDeps.Files.Getwd, cwd)
			if err == nil {
				physical, err = filepath.EvalSymlinks(physical)
			}
			if err != nil {
				return err
			}
			stat, err := os.Stat(physical)
			if err != nil {
				return err
			}
			if !stat.IsDir() {
				return fmt.Errorf("--cwd must be a directory")
			}
			binary := claude
			if provider == "codex" {
				binary = codex
			}
			executable, err := absoluteExecutable(workspaceDeps.Files.Getwd, binary)
			if err != nil {
				return err
			}
			runtime, err := absoluteExecutable(workspaceDeps.Files.Getwd, herdr)
			if err != nil {
				return err
			}
			register := agentRegisterDependencies{state: state, herdr: herdrAt(runtime), now: now}
			starterRecord, err := register.launchStarterRecord()
			if err != nil {
				return err
			}
			repo, plan, err := assignmentLaunchDetails(workspaceDeps, project, args[0])
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s gives the agent no plan: %v\n", args[0], err)
			}
			role := agentregister.RoleDelegate
			if reviewChoice(workspaceDeps, project, choice) {
				role = taskactor.RoleReviewer
			}
			pane, err := register.namedLivePane(name)
			if err != nil {
				return fmt.Errorf("cannot establish whether an agent named %s is running: %w", name, err)
			}
			if pane != "" {
				return fmt.Errorf("agent_running: %s in %s; choose another --label or close that tab", name, pane)
			}
			record := agentregister.Record{
				Name: name, Role: role, Project: project, Repo: repo, Cwd: physical, Provider: provider,
				Model: model, Effort: effort, StartedByAgent: launchStarterName(starterRecord), Plan: plan,
			}
			startID := rand.Text()
			result, startErr := delegateLaunch{
				record: record, startID: startID, label: label, workspaceRoot: observed.Root, herdrWorkspace: herdrWorkspace,
				executable: executable, herdr: runtime,
				startedFor: &agentregister.StartedFor{Assignment: args[0], Workspace: observed.Root},
				prompt:     mention + " " + args[0] + " --project " + project + " --workspace " + observed.Root + " --name " + name,
				timeout:    timeout,
			}.start(cmd.Context(), cmd.ErrOrStderr(), state, config, start)
			registered := false
			if startErr == nil || result.CommandSubmitted() {
				logAgentChoice(workspaceDeps, project, now(), cmd.ErrOrStderr(), agentchoice.Entry{Event: agentchoice.EventAssignmentStart, By: agentChoiceBy(""), Target: args[0], Provider: provider, Model: model, Effort: effort, Choice: choice})
			}
			if startErr == nil {
				if result.Session == "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s has no session ID from Herdr; the delegate is not registered until it runs ply agent hello.\n", name)
				} else {
					store, err := register.store()
					if err == nil {
						err = registerAgentStart(store, record, result.Session, result.Pane, startID, false, false)
					}
					if err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not register %s %s: %v\n", role, name, err)
					}
					registered = err == nil
					if registered {
						recordStartedAgent(workspaceDeps, args[0], record, provider+":"+result.Session, cmd.ErrOrStderr())
					}
				}
			}
			answer := struct {
				agentlaunch.Result
				Name       string `json:"name"`
				Registered bool   `json:"registered"`
			}{result, name, registered}
			if err = json.NewEncoder(cmd.OutOrStdout()).Encode(answer); err != nil {
				return err
			}
			return startErr
		},
	}
	command.Flags().StringVar(&provider, "provider", "claude", "Agent provider: claude or codex")
	command.Flags().StringVar(&project, "project", "", "Explicit Ply project identifier")
	command.Flags().StringVar(&cwd, "cwd", ".", "Existing working directory; no worktree is created")
	command.Flags().StringVar(&herdrWorkspace, "herdr-workspace", "", "Explicit Herdr workspace ID")
	command.Flags().StringVar(&label, "label", "", "New tab label and, in lower case, the agent's name (defaults to Assignment ID)")
	command.Flags().StringVar(&model, "model", "", "Native model for the agent CLI (Claude and Codex --model)")
	command.Flags().StringVar(&effort, "effort", "", "Native reasoning effort for the agent CLI (Claude --effort, Codex -c model_reasoning_effort)")
	command.Flags().StringVar(&choice, "choice", "", "choice_id from ply agent choose that the start was made from")
	command.Flags().StringVar(&claude, "claude-bin", "claude", "Claude executable")
	command.Flags().StringVar(&codex, "codex-bin", "codex", "Codex executable")
	command.Flags().StringVar(&herdr, "herdr-bin", "herdr", "Herdr executable")
	command.Flags().DurationVar(&timeout, "timeout", 45*time.Second, "Total launch/observation budget")
	_ = command.MarkFlagRequired("project")
	_ = command.MarkFlagRequired("herdr-workspace")
	return command
}
