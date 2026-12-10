package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// assignmentSkillMention is how each supported provider invokes a skill from its initial prompt.
var assignmentSkillMention = map[string]string{"claude": "/ply-assignment", "codex": "$ply-assignment"}

func newAgentAssignmentCommand(start func(context.Context, agentlaunch.Request) (agentlaunch.Result, error), now func() time.Time) *cobra.Command {
	var provider, project, cwd, herdrWorkspace, label, claude, codex, herdr, model, effort string
	var timeout time.Duration
	command := &cobra.Command{
		Use: "assignment ASSIGNMENT-ID", Short: "Start Claude or Codex with the Assignment skill in a new visible Herdr tab",
		Long: "Start one Claude (/ply-assignment) or Codex ($ply-assignment) process with the Assignment skill as its initial prompt. The skill reads and takes the Assignment in the workspace containing the current directory, passed as --workspace, so --cwd may be outside it. --model and --effort, each optional, are passed to the agent CLI as goal-start does (Claude --model and --effort, Codex --model and -c model_reasoning_effort) as native values the agent CLI checks at start. The start is logged in the Project's agent choice log (ply agent choose log). No Task binding or durable launch receipt is created. Never retry an uncertain launch without inspecting the returned pane. The pilot supports sh/bash/zsh/fish; foreground shell observation does not prove shell initialization has finished.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !regexp.MustCompile(`^ASSIGNMENT-[1-9][0-9]*$`).MatchString(args[0]) {
				return fmt.Errorf("expected ASSIGNMENT-N")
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
			observed, err := workspace.ObserveContaining(workspace.SystemDependencies())
			if err != nil {
				return err
			}
			physical, err := filepath.Abs(cwd)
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
			var modelFlag, effortFlag *string
			if model != "" {
				modelFlag = &model
			}
			if effort != "" {
				effortFlag = &effort
			}
			launchArgs := agentstart.AgentFlags(provider, modelFlag, effortFlag)
			executable, err := exec.LookPath(binary)
			if err != nil {
				return err
			}
			executable, err = filepath.Abs(executable)
			if err != nil {
				return err
			}
			runtime, err := exec.LookPath(herdr)
			if err != nil {
				return err
			}
			runtime, err = filepath.Abs(runtime)
			if err != nil {
				return err
			}
			if label == "" {
				label = args[0]
			}
			env, bindTemp := agentBuildEnv(physical, observed.Root, "", cmd.ErrOrStderr())
			result, startErr := start(cmd.Context(), agentlaunch.Request{Agent: provider, Herdr: runtime, Executable: executable, Args: launchArgs, Cwd: physical, Workspace: herdrWorkspace, Label: label, Env: env, InitialPrompt: mention + " " + args[0] + " --project " + project + " --workspace " + observed.Root, Timeout: timeout})
			bindTemp(result.Terminal)
			if startErr == nil {
				logAgentChoice(workspace.SystemDependencies(), project, now(), cmd.ErrOrStderr(), agentchoice.Entry{Event: agentchoice.EventAssignmentStart, By: agentChoiceBy(""), Target: args[0], Provider: provider, Model: model, Effort: effort})
			}
			if err = json.NewEncoder(cmd.OutOrStdout()).Encode(result); err != nil {
				return err
			}
			return startErr
		},
	}
	command.Flags().StringVar(&provider, "provider", "claude", "Agent provider: claude or codex")
	command.Flags().StringVar(&project, "project", "", "Explicit Ply project identifier")
	command.Flags().StringVar(&cwd, "cwd", ".", "Existing working directory; no worktree is created")
	command.Flags().StringVar(&herdrWorkspace, "herdr-workspace", "", "Explicit Herdr workspace ID")
	command.Flags().StringVar(&label, "label", "", "New tab label (defaults to Assignment ID)")
	command.Flags().StringVar(&model, "model", "", "Native model for the agent CLI (Claude and Codex --model)")
	command.Flags().StringVar(&effort, "effort", "", "Native reasoning effort for the agent CLI (Claude --effort, Codex -c model_reasoning_effort)")
	command.Flags().StringVar(&claude, "claude-bin", "claude", "Claude executable")
	command.Flags().StringVar(&codex, "codex-bin", "codex", "Codex executable")
	command.Flags().StringVar(&herdr, "herdr-bin", "herdr", "Herdr executable")
	command.Flags().DurationVar(&timeout, "timeout", 45*time.Second, "Total launch/observation budget")
	_ = command.MarkFlagRequired("project")
	_ = command.MarkFlagRequired("herdr-workspace")
	return command
}
