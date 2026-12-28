package cmd

import (
	"context"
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
	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// delegateLaunch is one start of a delegate in a new Herdr tab: the start of
// an Assignment, or of the session of a closed delegate again.
type delegateLaunch struct {
	provider, name, label string
	// model and effort are native values, each "" when not given.
	model, effort string
	// cwd is the physical working directory, workspaceRoot the root of the Ply
	// workspace and herdrWorkspace the Herdr workspace that gets the tab.
	cwd, workspaceRoot, herdrWorkspace string
	// executable is the agent CLI and herdr is Herdr, both absolute.
	executable, herdr string
	starter           *string
	plan              *agentregister.Plan
	// role is reviewer for a start from a review choice, given to hello as
	// PLY_AGENT_ROLE, and "" otherwise.
	role string
	// before are the agent CLI arguments before the flags of every start,
	// such as resume <session>.
	before  []string
	prompt  string
	timeout time.Duration
	// status, when set, is the Herdr status the start waits for within
	// timeout, as working for the session of a closed delegate.
	status string
}

// start gives the agent its environment (the write locations, what ply agent
// hello reads, its starter and its plan), registers folder trust, starts the
// agent CLI with the flags of every start and binds the agent's temp dir to
// the terminal it got.
func (in delegateLaunch) start(ctx context.Context, stderr io.Writer, state stateDirectory, config folderTrustConfig, start func(context.Context, agentlaunch.Request) (agentlaunch.Result, error)) (agentlaunch.Result, error) {
	var model, effort *string
	if in.model != "" {
		model = &in.model
	}
	if in.effort != "" {
		effort = &in.effort
	}
	env, bindTemp := agentBuildEnv(in.cwd, in.workspaceRoot, "", in.name, stderr)
	env = append(env, plyAgentEnv(in.name, in.model, in.effort)...)
	if in.role != "" {
		env = append(env, agentRoleEnv+"="+in.role)
	}
	env = append(env, agentstart.StarterEnv(in.starter), agentCwdEnv+"="+in.cwd)
	env = launchPlanEnv(env, in.plan)
	ensureFolderTrust(ctx, stderr, state, config, in.provider, in.cwd, env)
	result, err := start(ctx, agentlaunch.Request{Agent: in.provider, Herdr: in.herdr, Executable: in.executable,
		Args: slices.Concat(in.before, agentstart.AgentFlags(in.provider, model, effort)), Cwd: in.cwd, Workspace: in.herdrWorkspace,
		Label: in.label, Env: env, InitialPrompt: in.prompt, Timeout: in.timeout, WaitForSession: true, WaitForStatus: in.status})
	bindTemp(result.Terminal)
	return result, err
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
		Long: "Start one Claude (/ply-assignment) or Codex ($ply-assignment) process with the Assignment skill as its initial prompt. The skill reads and takes the Assignment in the workspace containing the current directory, passed as --workspace, so --cwd may be outside it. --model and --effort, each optional, are passed to the agent CLI as goal-start does (Claude --model and --effort, Codex --model and -c model_reasoning_effort) as native values the agent CLI checks at start. The agent's name in the register is --label in lower case, by default the Assignment ID in lower case (assignment-7); it must match " + agentregister.NamePattern.String() + " or the start is refused. The initial prompt passes it as --name, and the agent gets PLY_ACTOR=<name>, PLY_AGENT_STARTED_BY=ply, PLY_AGENT_CWD=<the physical --cwd> and, when given, PLY_AGENT_MODEL and PLY_AGENT_EFFORT, which ply agent hello reads. After Herdr observes the agent, Ply waits within --timeout for its session ID and registers the delegate. JSON includes registered: true when it is registered. If the budget expires with the agent observed but without a session ID, the command succeeds with agent_observed and registered: false, and warns that the delegate must run ply agent hello. The first ref of the Assignment that names a plan (PLAN-<n> of --project or <project>:PLAN-<n>; PLAN-<n>/<step> does not) gives PLY_AGENT_PLAN=<project>:PLAN-<n>, which is stored as the agent's plan; when the Assignment cannot be read or that plan does not exist, the agent starts without it and one warning is written. A name that a live agent is registered with is refused before the tab opens; a gone post does not hold its name. The start is logged in the Project's agent choice log (ply agent choose log); --choice names the choice_id from ply agent choose it was made from, and an id the log does not hold as a choice gives a warning, never a stop. The agent is registered with role reviewer when --choice names a choice the log marks as a review (ply agent choose --author-provider and --author-model), and with role delegate otherwise; such a start gets PLY_AGENT_ROLE=reviewer, so its own ply agent hello --role delegate keeps reviewer, also when the start got no session ID. " + delegateStartLimitHelp("ply agent assignment") + " No Task binding or durable launch receipt is created. Never retry an uncertain launch without inspecting the returned pane. The pilot supports sh/bash/zsh/fish; foreground shell observation does not prove shell initialization has finished." + folderTrustHelp,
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
			role, launchRole := agentregister.RoleDelegate, ""
			if reviewChoice(workspaceDeps, project, choice) {
				role, launchRole = taskactor.RoleReviewer, taskactor.RoleReviewer
			}
			if role == agentregister.RoleDelegate && starterRecord != nil && starterRecord.Role == agentregister.RolePlanner {
				lock, err := register.lockDelegateStart(starterRecord.Name)
				if err != nil {
					return err
				}
				defer func() { _ = lock.Release() }()
				if err := register.checkDelegateSlot(starterRecord.Name); err != nil {
					return err
				}
			}
			pane, err := register.namedLivePane(name)
			if err != nil {
				return fmt.Errorf("cannot establish whether an agent named %s is running: %w", name, err)
			}
			if pane != "" {
				return fmt.Errorf("agent_running: %s in %s; choose another --label or close that tab", name, pane)
			}
			starter := launchStarterName(starterRecord)
			result, startErr := delegateLaunch{
				provider: provider, name: name, label: label, model: model, effort: effort, role: launchRole,
				cwd: physical, workspaceRoot: observed.Root, herdrWorkspace: herdrWorkspace,
				executable: executable, herdr: runtime, starter: starter, plan: plan,
				prompt:  mention + " " + args[0] + " --project " + project + " --workspace " + observed.Root + " --name " + name,
				timeout: timeout,
			}.start(cmd.Context(), cmd.ErrOrStderr(), state, config, start)
			registered := false
			if startErr == nil {
				logAgentChoice(workspaceDeps, project, now(), cmd.ErrOrStderr(), agentchoice.Entry{Event: agentchoice.EventAssignmentStart, By: agentChoiceBy(""), Target: args[0], Provider: provider, Model: model, Effort: effort, Choice: choice})
				if result.Session == "" {
					fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s has no session ID from Herdr; the delegate is not registered until it runs ply agent hello.\n", name)
				} else {
					store, err := register.store()
					if err == nil {
						_, _, err = store.Hello(launchedAgent(result.Session, result.Pane, agentregister.Record{
							Name: name, Role: role,
							Project: project, Repo: repo, Cwd: physical, Provider: provider,
							Model: model, Effort: effort,
							StartedByAgent: starter, Plan: plan,
						}), nil)
					}
					if err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not register %s %s: %v\n", role, name, err)
					}
					registered = err == nil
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
