package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

type agentStartDependencies struct {
	resolveHerdr func() (agentstart.HerdrBinary, error)
	start        func(context.Context, agentstart.StartInput) (agentstart.Receipt, error)
	resume       func(context.Context, agentstart.StartInput) (agentstart.Receipt, error)
	register     agentRegisterDependencies
	quota        agentQuotaReaders
	here         func(cwd, provider, model, effort, prompt, name string, env []string) error
}

func systemAgentStartDependencies(readers agentQuotaReaders) agentStartDependencies {
	return agentStartDependencies{register: systemAgentRegisterDependencies(), quota: readers, here: execAgentHere, resolveHerdr: agentstart.ResolveHerdr, start: agentstart.StartAgent, resume: agentstart.ResumeAgent}
}

type agentStartPlan struct {
	QuotaOverride *agentregister.QuotaOverride `json:"quota_override,omitempty"`

	Name       string             `json:"name"`
	Project    string             `json:"project"`
	Cwd        string             `json:"cwd"`
	State      string             `json:"state,omitempty"`
	Workspace  string             `json:"herdr_workspace"`
	Choice     quota.AgentChoice  `json:"choice"`
	Guard      goalQuotaGuardView `json:"quota_guard"`
	definition workspacedef.Agent
	// root is the workspace root.
	root    string
	receipt string
	// warning is what checkRunning warned the started agent about, or "".
	warning string
}

func (d agentStartDependencies) plan(name, project string) (agentStartPlan, error) {
	root, defs, err := agentDefinitions(d.register.workspace)
	if err != nil {
		return agentStartPlan{}, err
	}
	p, err := selectNamedAgentProject(defs, project, name)
	if err != nil {
		return agentStartPlan{}, err
	}
	a, err := findAgentDefinition(p, name)
	if err != nil {
		return agentStartPlan{}, err
	}
	if err = validateAgentDefinition(a, *p); err != nil {
		return agentStartPlan{}, err
	}
	if !a.Enabled {
		return agentStartPlan{}, fmt.Errorf("agent_disabled: %s", name)
	}
	plan := agentStartPlan{Name: a.Name, Project: p.ID, definition: a, root: root}
	for _, r := range p.Repos {
		if r.ID == a.Repo {
			plan.Cwd = r.Path
			break
		}
	}
	if !filepath.IsAbs(plan.Cwd) {
		plan.Cwd = filepath.Join(root, plan.Cwd)
	}
	plan.Cwd, err = filepath.EvalSymlinks(plan.Cwd)
	if err != nil {
		return plan, err
	}
	info, err := os.Stat(plan.Cwd)
	if err != nil {
		return plan, err
	}
	if !info.IsDir() {
		return plan, fmt.Errorf("agent working directory is not a directory")
	}
	if a.Handoff != nil {
		plan.State, err = readAgentHandoff(plan.Cwd, *a.Handoff)
	}
	return plan, err
}

// folderAgent names the agent of the shell's physical working directory.
func (d agentStartDependencies) folderAgent(project string) (agentStartPlan, error) {
	root, defs, err := agentDefinitions(d.register.workspace)
	if err != nil {
		return agentStartPlan{}, err
	}
	cwd, err := workspace.ProjectPhysicalWorkingDirectory(d.register.workspace.Files)
	if err != nil {
		return agentStartPlan{}, err
	}
	p, name, err := selectFolderAgent(root, defs, project, cwd)
	if err != nil {
		return agentStartPlan{}, err
	}
	return agentStartPlan{Name: name, Project: p.ID}, nil
}

func readAgentHandoff(cwd string, h workspacedef.AgentHandoff) (string, error) {
	path := h.File
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("handoff: %w", err)
	}
	state := ""
	if h.Form == "mission" {
		var mission struct {
			State string `json:"state"`
		}
		if err = json.Unmarshal(raw, &mission); err != nil {
			return "", fmt.Errorf("handoff: %w", err)
		}
		state = mission.State
	} else {
		count := 0
		for _, line := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(line, "Status:") {
				state = strings.TrimSpace(strings.TrimPrefix(line, "Status:"))
				count++
			}
		}
		if count != 1 {
			return "", fmt.Errorf("handoff must have exactly one Status: line")
		}
	}
	if state != "ready" && state != "idle" && state != "blocked" {
		return "", fmt.Errorf("handoff state must be ready, idle or blocked")
	}
	return state, nil
}

// prompt contains the state, never the potentially large handoff contents.
func (p agentStartPlan) prompt() string {
	a := p.definition
	hello := []string{"ply", "agent", "hello", "--name", a.Name, "--role", a.Role, "--project", p.Project, "--repo", a.Repo}
	model, effort := p.Choice.Model, p.Choice.Effort
	if model == "" {
		model = a.Model
	}
	if model != "" {
		hello = append(hello, "--model", model)
	}
	if effort != "" {
		hello = append(hello, "--effort", effort)
	}
	if p.QuotaOverride != nil {
		raw, _ := json.Marshal(p.QuotaOverride)
		hello = append([]string{"env", "PLY_AGENT_QUOTA_OVERRIDE=" + string(raw)}, hello...)
	}
	for i, arg := range hello {
		hello[i] = agentPromptArg(arg)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "First run: %s\nYou are %s, %s for %s. Working directory: %s.\nRead, in order: %s\n", strings.Join(hello, " "), a.Name, a.Role, a.Repo, p.Cwd, strings.Join(a.Read, ", "))
	if a.Handoff != nil {
		if !containsAgentRead(a.Read, a.Handoff.File) {
			fmt.Fprintf(&b, "Then read: %s\n", a.Handoff.File)
		}
		fmt.Fprintf(&b, "State: %s (from %s).\n", p.State, a.Handoff.File)
	}
	b.WriteString("ready: continue the selected task. idle: ask for an assignment and wait.\nblocked: explain the blocker and the next actor; do no blocked work.\n")
	fmt.Fprintf(&b, "Then run: ply agent learning list %s\nRecord learning when it happens (a correction, a failed assumption, unexpected tool behaviour, a finished plan step):\nply agent learning add %s --what ... --evidence ... --next ...\nUse ply-knowledge-capture only to share across agents or report something that does not work.\n", agentPromptArg(a.Name), agentPromptArg(a.Name))
	b.WriteString("Do not start launchers, nested sessions or loops.\n")
	b.WriteString(a.Prompt)
	b.WriteByte('\n')
	b.WriteString(p.warning)
	return b.String()
}
func containsAgentRead(read []string, file string) bool {
	for _, s := range read {
		if s == file {
			return true
		}
	}
	return false
}
func agentPromptArg(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n\r'\"\\$`;|&()<>{}[]*?!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func chooseDefinedAgent(a workspacedef.Agent, assessment quota.Assessment, policy quota.Policy) (quota.AgentChoice, error) {
	if a.Provider == "" {
		return quota.Choose(assessment, a.Work, "", "")
	}
	source := quota.Source(a.Provider)
	models := policy.Providers[source][a.Work]
	if len(models) == 0 {
		return quota.AgentChoice{}, fmt.Errorf("no policy models for pinned provider %s and work %s", source, a.Work)
	}
	model := models[0]
	if a.Model != "" {
		model.Model = a.Model
		for _, m := range models {
			if m.Model == a.Model {
				model = m
				break
			}
		}
	} else {
		// Keep the provider pinned; choose the first eligible model within it.
		for _, m := range models {
			if quota.CheckStart(assessment, source, m.Model).Status != quota.GuardRefused {
				model = m
				break
			}
		}
	}
	return quota.AgentChoice{Kind: "PlyAgentChoice@1", SchemaVersion: 1, Work: a.Work, Provider: source, Model: model.Model, Effort: model.Effort, Reason: "pinned provider", Assessment: assessment}, nil
}

var errAgentHerdrUnavailable = errors.New("Herdr unavailable")

// A read failure is not evidence that a previous agent has stopped. A tab
// label is display only and never evidence of a running agent. The returned
// warning, already written to warn, is also for the prompt of the started agent.
func (d agentStartDependencies) checkRunning(p agentStartPlan, resume bool, herePane string, warn io.Writer) (string, error) {
	agents, listErr := d.register.herdr.List()
	tabs, tabsErr := d.register.herdr.Tabs()
	store, err := d.register.store()
	if err != nil {
		return "", err
	}
	records, invalid, err := store.List()
	if err != nil {
		return "", err
	}
	if len(invalid) > 0 {
		return "", fmt.Errorf("agent register has unreadable posts; cannot establish whether %s is running; run ply agent list, then repair the post with ply agent hello or remove it with ply agent forget --actor <provider:session>", p.Name)
	}
	receipt, err := readAgentStartReceipt(p.receipt)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	for _, live := range agents {
		if herePane != "" && live.Pane == herePane {
			continue
		}
		if live.Provider != agentregister.Providers[0] && live.Provider != agentregister.Providers[1] {
			continue
		}
		if resume && receipt.Pane != "" && live.Pane == receipt.Pane {
			continue
		}
		if receipt.Pane != "" && live.Pane == receipt.Pane {
			return "", agentRunningError(p.Name, live.Pane)
		}
		liveTab := live.Tab
		for _, tab := range tabs {
			if tab.ID == live.Tab {
				liveTab = fmt.Sprintf("%s %q", tab.ID, tab.Label)
			}
		}
		for _, r := range records {
			if r.Name == p.Name && live.Session != "" && r.Actor == live.Provider+":"+live.Session {
				return "", agentRunningError(p.Name, live.Pane)
			}
		}
		// Herdr reports the directory of the pane's last shell cd, not the
		// agent's working directory, so this is no evidence of a running agent.
		if filepath.IsAbs(live.ForegroundCwd) && workspace.PathWithin(p.Cwd, live.ForegroundCwd) {
			fmt.Fprintf(warn, "Warning: the agent in pane %s (tab %s) has its shell in the working directory of %s; it does not stop this start\n", live.Pane, liveTab, p.Name)
		}
	}
	// An earlier start with an unknown effect and no pane never stops the start
	// (owner's choice 2026-12-08: an agent that cannot start is the crisis), so
	// the started agent is told and can help locate a duplicate.
	warning := ""
	if err == nil && receipt.EffectUnknown() && receipt.Pane == "" {
		if resume {
			return "", fmt.Errorf("agent_start_unknown: the earlier start of %s left no tab to resume; run the start again without --resume", p.Name)
		}
		warning = fmt.Sprintf("Warning: an earlier start of %s has an unknown effect and may have left an agent tab running; check `herdr agent list` and `herdr tab list` and close a duplicate\n", p.Name)
		fmt.Fprint(warn, warning)
	}
	if listErr != nil || tabsErr != nil {
		return warning, errors.Join(errAgentHerdrUnavailable, listErr, tabsErr)
	}
	return warning, nil
}

func agentRunningError(name, pane string) error {
	return fmt.Errorf("agent_running: %s in %s; close that tab before starting another agent", name, pane)
}

func readAgentStartReceipt(path string) (agentstart.Receipt, error) {
	receipt, err := agentstart.ReadReceipt(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return receipt, fmt.Errorf("%w; inspect the previous start and remove unreadable receipt %s before starting again", err, path)
	}
	return receipt, err
}

func newAgentStartCommand(d agentStartDependencies) *cobra.Command {
	var project, herdrWorkspace, override string
	var check, printPrompt, here, resume bool
	c := &cobra.Command{Use: "start [name]", Short: "Start a defined agent with quota and workspace checks", Long: "With a name the agent starts in a new Herdr tab. Without a name the agent is the one defined for the repo that holds the working directory, and it starts in this shell.", Args: cobra.MaximumNArgs(1), RunE: func(c *cobra.Command, args []string) error {
		fromFolder := len(args) == 0
		if (check && printPrompt) || (here && (check || printPrompt || resume)) || (printPrompt && resume) {
			return fmt.Errorf("--check, --print-prompt and --here are mutually exclusive")
		}
		name := ""
		if fromFolder {
			if resume || c.Flags().Changed("herdr-workspace") {
				return fmt.Errorf("--resume and --herdr-workspace require an agent name")
			}
			// The live check skips the own pane, so an agent would start itself again.
			if !printPrompt && (os.Getenv("CLAUDE_CODE_SESSION_ID") != "" || os.Getenv("CODEX_THREAD_ID") != "") {
				return fmt.Errorf("agent_start_inside_agent: this is an agent session; start with the agent name, which opens a new tab")
			}
			found, err := d.folderAgent(project)
			if err != nil {
				return err
			}
			name, project = found.Name, found.Project
			here = !check && !printPrompt
		} else {
			name = args[0]
		}
		p, err := d.plan(name, project)
		if err != nil {
			return err
		}
		if fromFolder {
			fmt.Fprintf(c.ErrOrStderr(), "Agent %s, Project %s, working directory %s\n", p.Name, p.Project, p.Cwd)
		}
		if printPrompt {
			_, err = fmt.Fprint(c.OutOrStdout(), p.prompt())
			return err
		}
		if c.Flags().Changed("quota-override") {
			if err = validQuotaOverride(override); err != nil {
				return err
			}
		}
		state, err := plyStateDir()
		if err != nil {
			return err
		}
		p.receipt = filepath.Join(state, "agent-starts", p.Name+".json")
		if resume {
			receipt, err := readAgentStartReceipt(p.receipt)
			if err != nil {
				return err
			}
			if receipt.Model == "" || receipt.Effort == "" {
				return fmt.Errorf("agent receipt has no model or effort for resume")
			}
			if receipt.QuotaOverride != nil {
				if err := json.Unmarshal(*receipt.QuotaOverride, &p.QuotaOverride); err != nil {
					return fmt.Errorf("invalid quota_override in receipt %s: %w", p.receipt, err)
				}
			}
			p.Choice = quota.AgentChoice{Provider: quota.Source(receipt.Provider), Model: receipt.Model, Effort: receipt.Effort, Reason: "continue the existing agent", Work: p.definition.Work}
		} else {
			policy, _, err := quota.ReadPolicy()
			if err != nil {
				return err
			}
			assessment := readAgentAssessment(c.Context(), c.ErrOrStderr(), d.quota, policy)
			p.Choice, err = chooseDefinedAgent(p.definition, assessment, policy)
			if err != nil {
				return err
			}
			guard := quota.CheckStart(assessment, p.Choice.Provider, p.Choice.Model)
			p.Guard = goalQuotaView(guard)
			if override != "" {
				refs := map[string]string{}
				quotaOverrideRefs(refs, guard, override)
				rates := map[string]string{}
				for key, value := range refs {
					if strings.HasPrefix(key, "quota_rate_") {
						rates[strings.TrimPrefix(key, "quota_rate_")] = value
					}
				}
				p.QuotaOverride = &agentregister.QuotaOverride{Reason: override, Code: guard.Code, Rates: rates}
			}
			if !check && guard.Status == quota.GuardRefused && override == "" {
				return fmt.Errorf("%s: %s %s is not advised; choose another definition or use --quota-override %s", guard.Code, p.Choice.Provider, p.Choice.Model, strconv.Quote("reason"))
			}
			warnUnknownQuota(c.ErrOrStderr(), guard)
		}
		if here || (check && fromFolder) {
			if p.warning, err = d.checkRunning(p, false, os.Getenv("HERDR_PANE_ID"), c.ErrOrStderr()); err != nil {
				if !errors.Is(err, errAgentHerdrUnavailable) {
					return err
				}
				fmt.Fprintf(c.ErrOrStderr(), "Warning: cannot check whether %s is running: %v\n", p.Name, err)
			}
			if check {
				return writeAssignmentJSON(c.OutOrStdout(), p)
			}
			if p.QuotaOverride != nil {
				if err := writeAssignmentJSON(c.OutOrStdout(), p); err != nil {
					return err
				}
			}
			return d.here(p.Cwd, string(p.Choice.Provider), p.Choice.Model, p.Choice.Effort, p.prompt(), p.Name, agentBuildEnvHere(p.Cwd, p.root, agentStartKey(p.Name), c.ErrOrStderr()))
		}
		p.Workspace = herdrWorkspace
		if p.Workspace == "" {
			p.Workspace = os.Getenv("HERDR_WORKSPACE_ID")
		}
		if p.Workspace == "" {
			return fmt.Errorf("--herdr-workspace or HERDR_WORKSPACE_ID is required")
		}
		if _, err = d.checkRunning(p, resume, "", c.ErrOrStderr()); err != nil {
			return err
		}
		if check {
			return writeAssignmentJSON(c.OutOrStdout(), p)
		}
		receipt, err := d.startTab(c.Context(), p, resume, c.ErrOrStderr())
		if writeErr := writeAssignmentJSON(c.OutOrStdout(), receipt); writeErr != nil {
			return errors.Join(err, writeErr)
		}
		return err
	}}
	c.Flags().StringVar(&project, "project", "", "Project ID")
	c.Flags().StringVar(&herdrWorkspace, "herdr-workspace", "", "Herdr workspace (default HERDR_WORKSPACE_ID)")
	c.Flags().StringVar(&override, "quota-override", "", "reason to start despite the quota guard")
	c.Flags().BoolVar(&check, "check", false, "check the proposed start without changing anything")
	c.Flags().BoolVar(&printPrompt, "print-prompt", false, "print the start prompt without Herdr or quota reads")
	c.Flags().BoolVar(&resume, "resume", false, "continue the same receipt without creating another agent")
	c.Flags().BoolVar(&here, "here", false, "replace this process with the agent in its registered working directory")
	return c
}

// agentStartKey names the start of a defined agent, in its receipt and for
// its temp dir; a start in a new tab and a start here share it.
func agentStartKey(name string) string { return "agent-start:" + name }

func agentHereArgs(provider, model, effort, prompt string) []string {
	args := []string{provider, "--model", model}
	if provider == "claude" {
		args = append(args, "--effort", effort)
	} else {
		args = append(args, "--no-daemon", "-c", "model_reasoning_effort="+strconv.Quote(effort))
	}
	return append(args, prompt)
}

// agentHereEnv is the environment of an agent that replaces this process:
// the inherited one without the caller's session identity, where the agent's
// own identity and the write locations in set replace inherited values.
func agentHereEnv(inherited []string, name string, set []string) []string {
	set = append([]string{"PLY_ACTOR=" + name, "PLY_AGENT_STARTED_BY=ply"}, set...)
	replaced := map[string]bool{"CLAUDE_CODE_SESSION_ID": true, "CODEX_THREAD_ID": true}
	for _, value := range set {
		key, _, _ := strings.Cut(value, "=")
		replaced[key] = true
	}
	env := []string{}
	for _, value := range inherited {
		if key, _, _ := strings.Cut(value, "="); !replaced[key] {
			env = append(env, value)
		}
	}
	return append(env, set...)
}

// The outer lock serializes the live check and replacement of a finished receipt.
// agentstart owns its separate receipt/resume lock and every startup effect.
func (d agentStartDependencies) startTab(ctx context.Context, p agentStartPlan, resume bool, stderr io.Writer) (_ agentstart.Receipt, err error) {
	if err = os.MkdirAll(filepath.Dir(p.receipt), 0700); err != nil {
		return agentstart.Receipt{}, err
	}
	lock, err := filelock.Acquire(p.receipt+".start.lock", filelock.Options{Nonblocking: true})
	if err != nil {
		return agentstart.Receipt{}, err
	}
	defer func() {
		if releaseErr := lock.Release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	// The command has already stated the warnings of this check.
	if p.warning, err = d.checkRunning(p, resume, "", io.Discard); err != nil {
		return agentstart.Receipt{}, err
	}
	herdr, err := d.resolveHerdr()
	if err != nil {
		return agentstart.Receipt{}, err
	}
	in := agentstart.StartInput{Key: agentStartKey(p.Name), ReceiptPath: p.receipt, Provider: string(p.Choice.Provider), Model: &p.Choice.Model, Effort: &p.Choice.Effort, Cwd: p.Cwd, Workspace: p.Workspace, Label: p.Name, Env: []string{"PLY_ACTOR=" + p.Name, "PLY_AGENT_STARTED_BY=ply"}, Prompt: p.prompt(), Herdr: herdr}
	if p.QuotaOverride != nil {
		raw, _ := json.Marshal(p.QuotaOverride)
		audit := json.RawMessage(raw)
		in.QuotaOverride = &audit
	}
	run := d.start
	if resume {
		run = d.resume
	} else if e := os.Remove(p.receipt); e != nil && !errors.Is(e, fs.ErrNotExist) {
		return agentstart.Receipt{}, e
	}
	env, bindTemp := agentBuildEnv(p.Cwd, p.root, in.Key, stderr)
	in.Env = append(in.Env, env...)
	receipt, startErr := run(ctx, in)
	bindTemp(receipt.Terminal)
	if agentStartRegistrationMatches(receipt, startErr) {
		store, e := d.register.store()
		if e != nil {
			return receipt, errors.Join(startErr, e)
		}
		_, e = store.RegisterStart(agentregister.Record{QuotaOverride: p.QuotaOverride, Actor: in.Provider + ":" + receipt.Session, Name: p.Name, Role: p.definition.Role, Project: p.Project, Repo: p.definition.Repo, Cwd: p.Cwd, Provider: in.Provider, Model: p.Choice.Model, Effort: p.Choice.Effort, StartedBy: agentregister.StartedByPly}, resume)
		startErr = errors.Join(startErr, e)
	}
	return receipt, startErr
}

// Input-mismatch returns the old receipt for diagnosis, not as a binding of
// the current request. Its session must never be registered with new metadata.
func agentStartRegistrationMatches(receipt agentstart.Receipt, err error) bool {
	if receipt.Session == "" || receipt.Legacy {
		return false
	}
	var failure *agentstart.Error
	return !errors.As(err, &failure) || failure.Code != agentstart.CodeInputMismatch
}
