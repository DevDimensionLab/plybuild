package cmd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

type agentLifecycleHerdr interface {
	Get(agentwork.Identity) (agentwork.Observation, error)
	CloseTab(tab string) error
	Wait(context.Context, agentwork.Identity, []string, *uint64) (agentwork.Observation, error)
}

func newAgentCloseCommand(d agentRegisterDependencies) *cobra.Command {
	var project string
	var force bool
	c := &cobra.Command{
		Use:   "close <name>",
		Short: "Close the Herdr tab of a registered agent",
		Long: "Close the Herdr tab of the named agent in the selected Project (by default the Project of the current directory).\n" +
			"The name comes from ply agent list. The name and session must identify one live Herdr pane.\n" +
			"By default, the agent must be idle or done, its Git worktree must be clean (a directory that is gone counts as clean), and the tab must contain only its pane.\n" +
			"--force overrides the state, worktree and other-pane checks. Ply confirms that the tab is gone before reporting success.\n" +
			"The registration stays visible as gone in ply agent list. Use ply agent forget to remove it.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			record, agent, err := d.registeredHerdrAgent(project, name, false)
			if err != nil {
				return err
			}
			if err := d.closeAgentTab(cmd.Context(), record, agent, force); err != nil {
				return fmt.Errorf("close %s: %w", name, err)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s closed\n", name)
			return err
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project of the registered agent")
	c.Flags().BoolVar(&force, "force", false, "close despite the agent's state, uncommitted changes or other panes in the tab")
	return c
}

func (d agentRegisterDependencies) closeAgentTab(ctx context.Context, record agentregister.Record, agent agentwork.Observation, force bool) error {
	if agent.Tab == "" {
		return fmt.Errorf("Herdr did not report the agent's tab")
	}
	if !force {
		root, err := d.workspaceRoot()
		if err != nil {
			return err
		}
		// The workspace root is no agent's work: an agent may register
		// there, and the root can itself be a Git repository.
		cwds := []string{record.Cwd}
		if agent.ForegroundCwd != "" && agent.ForegroundCwd != record.Cwd {
			cwds = append(cwds, agent.ForegroundCwd)
		}
		for _, cwd := range cwds {
			if physical, err := filepath.EvalSymlinks(cwd); err == nil && physical == root {
				continue
			}
			if err := checkAgentWorktree(ctx, cwd, root); err != nil {
				return err
			}
		}
		if err := d.checkOtherPanes(agent.Identity); err != nil {
			return err
		}
	}
	tabs, err := d.herdr.Tabs()
	if err != nil {
		return fmt.Errorf("could not read Herdr tabs: %w", err)
	}
	isTarget := func(tab agentwork.Tab) bool { return tab.ID == agent.Tab }
	if !slices.ContainsFunc(tabs, isTarget) {
		return fmt.Errorf("the agent's tab is no longer present")
	}
	current, err := d.lifecycle.Get(agent.Identity)
	if err != nil {
		return fmt.Errorf("could not check the agent before closing its tab: %w", err)
	}
	if current.Identity != agent.Identity {
		return fmt.Errorf("the agent's Herdr identity changed")
	}
	if !force && current.Status != "idle" && current.Status != "done" {
		return fmt.Errorf("agent state is %q; wait for idle or done, or use --force", current.Status)
	}
	if !force && current.ForegroundCwd != agent.ForegroundCwd {
		return fmt.Errorf("the agent's working directory changed; run close again")
	}
	if err := d.lifecycle.CloseTab(agent.Tab); err != nil {
		return fmt.Errorf("could not confirm the close; check ply agent list: %w", err)
	}
	tabs, err = d.herdr.Tabs()
	if err != nil {
		return fmt.Errorf("could not verify the tab closed; check ply agent list: %w", err)
	}
	if slices.ContainsFunc(tabs, isTarget) {
		return fmt.Errorf("the agent's tab is still present after close")
	}
	return nil
}

func (d agentRegisterDependencies) checkOtherPanes(target agentwork.Identity) error {
	panes, err := d.herdr.Panes()
	if err != nil {
		return fmt.Errorf("could not check the panes in the agent's tab: %w", err)
	}
	for _, pane := range panes {
		if pane.Tab == target.Tab && pane.ID != target.Pane {
			return fmt.Errorf("the agent's tab has other panes; use --force to close the whole tab")
		}
	}
	return nil
}

// workspaceRoot is the physical root of the workspace. Close passes
// agentTempRoot of it as the GIT_CEILING_DIRECTORIES ply agent start gives an
// agent: Ply's own Git calls drop the caller's GIT_ variables, and without it a
// cwd in a temp dir would be checked as the workspace repository above it.
func (d agentRegisterDependencies) workspaceRoot() (string, error) {
	observed, err := workspace.ObserveContaining(d.workspace)
	if err != nil {
		return "", fmt.Errorf("could not find the workspace root: %w", err)
	}
	physical, err := filepath.EvalSymlinks(observed.Root)
	if err != nil {
		return "", fmt.Errorf("could not resolve the workspace root: %w", err)
	}
	return physical, nil
}

func checkAgentWorktree(ctx context.Context, cwd, root string) error {
	unknown := fmt.Errorf("could not check the agent's Git worktree; check it or use --force")
	ceiling := agentTempRoot(root)
	runner := process.SystemRunner().Runner
	if _, err := os.Lstat(cwd); errors.Is(err, fs.ErrNotExist) {
		// A directory that is gone, such as a worktree ply workspace epic
		// integrate removed, holds no work to lose, unless a worktree that
		// still exists contains it: then that worktree is checked.
		dir, err := nearestExistingDirectory(cwd)
		if err != nil {
			return unknown
		}
		id, err := gitrepo.IdentifyWithin(ctx, runner, dir, ceiling)
		switch {
		case errors.Is(err, gitrepo.ErrNotRepository), err == nil && !id.Worktree:
			return nil
		case err != nil:
			return unknown
		}
		if top, err := filepath.EvalSymlinks(id.Toplevel); err == nil && top == root {
			return nil // the workspace root is no agent's work
		}
		cwd = dir
	}
	if id, err := gitrepo.IdentifyWithin(ctx, runner, cwd, ceiling); err != nil || !id.Worktree {
		return unknown
	}
	status, _, code, err := gitrepo.Read(ctx, runner, cwd, "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil || code != 0 {
		return unknown
	}
	if len(status) != 0 {
		return fmt.Errorf("the agent's worktree has uncommitted changes; commit them or use --force")
	}
	return nil
}

// nearestExistingDirectory is the closest ancestor of the missing path that
// exists; it must be a real directory, so a dangling link is not passed over.
func nearestExistingDirectory(path string) (string, error) {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		switch {
		case err == nil && info.IsDir():
			return dir, nil
		case err == nil || !errors.Is(err, fs.ErrNotExist) || dir == filepath.Dir(dir):
			return "", fmt.Errorf("no real directory above %s", path)
		}
	}
}

func newAgentWaitCommand(d agentRegisterDependencies) *cobra.Command {
	var project string
	var until []string
	var timeout uint64
	c := &cobra.Command{
		Use:   "wait <name>",
		Short: "Wait for a registered agent to reach a Herdr state",
		Long: "Wait for the named agent in the selected Project (by default the Project of the current directory).\n" +
			"Ply follows the bound Herdr pane, including when Herdr still reports an older session for that pane.\n" +
			"With no --until, Herdr matches idle, done or blocked. Give one state per --until and repeat the flag to match any of several states.\n" +
			"--timeout is in milliseconds. The wait has no time limit by default.\n" +
			"Herdr can match a state already present, including done from a previous turn. For a newly submitted prompt,\n" +
			"first confirm that Herdr sees the new turn working, for example with --until working.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, state := range until {
				switch state {
				case "idle", agentstatus.StateWorking, "blocked", "done", "unknown":
				default:
					return agentRegisterInvalidArguments("use one --until per state (idle, working, blocked, done or unknown)")
				}
			}
			var limit *uint64
			if cmd.Flags().Changed("timeout") {
				limit = &timeout
			}
			name := args[0]
			_, agent, err := d.registeredHerdrAgent(project, name, true)
			if err != nil {
				return err
			}
			matched, err := d.lifecycle.Wait(cmd.Context(), agent.Identity, until, limit)
			if err != nil {
				return fmt.Errorf("wait for %s: %w", name, err)
			}
			if matched.Identity != agent.Identity {
				return fmt.Errorf("wait for %s: the agent's Herdr identity changed", name)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s %s\n", name, matched.Status)
			return err
		},
	}
	c.Flags().StringVar(&project, "project", "", "Project of the registered agent")
	c.Flags().StringArrayVar(&until, "until", nil, "Herdr state to match (repeatable)")
	c.Flags().Uint64Var(&timeout, "timeout", 0, "fail after this many milliseconds")
	return c
}

// registeredHerdrAgent binds across the whole register before selecting a
// Project and name. Only the read-only wait accepts a stale session binding.
func (d agentRegisterDependencies) registeredHerdrAgent(project, name string, allowStale bool) (agentregister.Record, agentwork.Observation, error) {
	found, err := resolveAssignmentProject(d.workspace, project)
	if err != nil {
		return agentregister.Record{}, agentwork.Observation{}, err
	}
	view, err := d.readCompleteRegister()
	if err != nil {
		return agentregister.Record{}, agentwork.Observation{}, err
	}
	agents, err := d.herdr.List()
	if err != nil {
		return agentregister.Record{}, agentwork.Observation{}, fmt.Errorf("could not read Herdr agents: %w", err)
	}
	bound := agentregister.Bind(view.records, herdrLiveAgents(agents))
	var record agentregister.Record
	var observation agentwork.Observation
	for _, r := range view.records {
		if r.Project != string(found.ID) || r.Name != name {
			continue
		}
		binding, live := bound[r.Actor]
		if !live {
			continue
		}
		if record.Actor != "" || len(binding.Indexes) != 1 {
			return agentregister.Record{}, agentwork.Observation{}, fmt.Errorf("%s identifies more than one Herdr agent in Project %s", name, found.ID)
		}
		if (!allowStale && binding.Stale) || agents[binding.Indexes[0]].Pane == "" {
			return agentregister.Record{}, agentwork.Observation{}, fmt.Errorf("Herdr has not confirmed the current session of %s", name)
		}
		record, observation = r, agents[binding.Indexes[0]]
	}
	if record.Actor == "" {
		return agentregister.Record{}, agentwork.Observation{}, fmt.Errorf("no live registered agent %q in Project %s; check ply agent list", name, found.ID)
	}
	return record, observation, nil
}
