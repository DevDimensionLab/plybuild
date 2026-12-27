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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

var agentStartSkillMention = map[quota.Source]string{
	quota.SourceClaude: "/ply-agent-start",
	quota.SourceCodex:  "$ply-agent-start",
}

type agentStartDependencies struct {
	trustConfig  folderTrustConfig
	resolveHerdr func() (agentstart.HerdrBinary, error)
	start        func(context.Context, agentstart.StartInput) (agentstart.Receipt, error)
	resume       func(context.Context, agentstart.StartInput) (agentstart.Receipt, error)
	register     agentRegisterDependencies
	quota        agentQuotaReaders
	here         func(cwd, provider, model, effort, prompt, name string, env []string) error
}

func systemAgentStartDependencies(readers agentQuotaReaders) agentStartDependencies {
	register := systemAgentRegisterDependencies()
	return agentStartDependencies{trustConfig: systemFolderTrustConfig, register: register, quota: readers, here: register.execAgentHere, resolveHerdr: agentstart.ResolveHerdr, start: agentstart.StartAgent, resume: agentstart.ResumeAgent}
}

type agentStartPlan struct {
	QuotaOverride *agentregister.QuotaOverride `json:"quota_override,omitempty"`

	Name      string `json:"name"`
	Project   string `json:"project"`
	Cwd       string `json:"cwd"`
	State     string `json:"state,omitempty"`
	Workspace string `json:"herdr_workspace"`
	// NewWorkspace selects the workspace by the configured space label.
	NewWorkspace bool               `json:"new_herdr_workspace,omitempty"`
	Choice       quota.AgentChoice  `json:"choice"`
	Guard        goalQuotaGuardView `json:"quota_guard"`
	definition   workspacedef.Agent
	rolePlan     *agentregister.Plan
	// root is the workspace root.
	root                string
	receipt             string
	earlierStartUnknown bool
	// before is the receipt a resume continues; a new start has none.
	before *agentstart.Receipt
	// begun is when the command started and seconds what each step took,
	// for the log of the start.
	begun   time.Time
	seconds map[string]float64
}

// timed runs step and records its seconds under name.
func (p agentStartPlan) timed(name string, step func()) {
	began := time.Now()
	step()
	if p.seconds != nil {
		p.seconds[name] = roundedSeconds(time.Since(began))
	}
}

func roundedSeconds(d time.Duration) float64 { return d.Round(time.Millisecond).Seconds() }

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
		// Reading the workspace never fails on these values; only this start does.
		return agentStartPlan{}, fmt.Errorf("agent %s: %w; run ply agent define to correct its definition", a.Name, err)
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

func (p agentStartPlan) prompt() string {
	provider := p.Choice.Provider
	if provider == "" {
		provider = quota.Source(p.definition.Provider)
		if provider == "" {
			provider = quota.SourceClaude
		}
	}
	prompt := agentStartSkillMention[provider] + " " + p.Name + " --project " + p.Project
	if p.earlierStartUnknown {
		prompt += " --earlier-start-unknown"
	}
	return prompt
}

// plyAgentEnv is what ply agent hello reads from an agent Ply started: its
// actor and that Ply started it when the actor is given, then the model and effort
// that are given.
func plyAgentEnv(actor, model, effort string) []string {
	var env []string
	if actor != "" {
		env = append(env, "PLY_ACTOR="+actor, "PLY_AGENT_STARTED_BY="+agentregister.StartedByPly)
	}
	if model != "" {
		env = append(env, agentModelEnv+"="+model)
	}
	if effort != "" {
		env = append(env, agentEffortEnv+"="+effort)
	}
	return env
}

// launchMetadataEnv supplies hello, with the agent's identity when name is
// given, and returns the same quota override for the tab receipt.
func (p agentStartPlan) launchMetadataEnv(env []string, name string) ([]string, *json.RawMessage) {
	env = append(env, plyAgentEnv(name, p.Choice.Model, p.Choice.Effort)...)
	env = launchPlanEnv(env, p.rolePlan)
	if p.QuotaOverride == nil {
		return env, nil
	}
	raw, _ := json.Marshal(p.QuotaOverride)
	audit := json.RawMessage(raw)
	return append(env, agentQuotaOverrideEnv+"="+string(raw)), &audit
}

func agentStartQuotaRefusal(guard quota.Guard, choice quota.AgentChoice, definition workspacedef.Agent, now time.Time) string {
	provider := choice.Provider
	reason := fmt.Sprintf("%s %s is blocked by the quota guard", provider, choice.Model)
	var reset time.Time
	switch guard.Code {
	case quota.CodeFloor:
		if w := guard.FloorWindow; w != nil {
			reason = fmt.Sprintf("%s has %.4g%% remaining in a window at or below the quota floor", provider, w.Remaining())
			reset = *w.ResetsAt
		}
	case quota.CodeModelExhausted:
		reason = fmt.Sprintf("%s %s is reported exhausted", provider, choice.Model)
		if remaining := guard.Report.RemainingPercent; remaining != nil {
			reason = fmt.Sprintf("%s %s is at %.4g%% (reported), at or below the floor", provider, choice.Model, *remaining)
		}
		reset = guard.Report.ResetsAt
	case quota.CodeSkewed:
		other := quota.SourceClaude
		if provider == quota.SourceClaude {
			other = quota.SourceCodex
		}
		var capacity, otherCapacity float64
		for _, p := range guard.Providers {
			switch p.Source {
			case provider:
				capacity = p.CapacityPerDay
				reset, _ = time.Parse(time.RFC3339, p.CapacityResetsAt)
			case other:
				otherCapacity = p.CapacityPerDay
			}
		}
		reason = fmt.Sprintf("%s has %.4g%%/day of quota capacity, less than one third of %s's %.4g%%/day", provider, capacity, other, otherCapacity)
	}

	message := fmt.Sprintf("%s: %s.", guard.Code, reason)
	if !reset.IsZero() {
		layout := "2006-01-02 15:04 UTC"
		if reset.Second() != 0 || reset.Nanosecond() != 0 {
			layout = "2006-01-02 15:04:05.999999999 UTC"
		}
		message += fmt.Sprintf("\nQuota resets %s", reset.UTC().Format(layout))
		if left := reset.Sub(now); left > 0 {
			switch {
			case left < time.Minute:
				message += " (in less than 1 min)"
			case left < time.Hour:
				message += fmt.Sprintf(" (in about %.0f min)", left.Minutes())
			default:
				message += fmt.Sprintf(" (in about %.0f h)", left.Hours())
			}
		}
		message += ". Run the same command again after the reset."
	}
	message += `
To start now, use --quota-override "<reason>".`
	switch guard.Code {
	case quota.CodeFloor, quota.CodeSkewed:
		if definition.Provider != "" || definition.Model != "" {
			message += "\nRemove provider and model from the definition and save it with ply agent define --file so Ply can choose another provider."
		}
	case quota.CodeModelExhausted:
		if definition.Model != "" {
			message += "\nRemove model from the definition and save it with ply agent define --file so Ply can choose by quota."
		}
	}
	return message
}

func chooseDefinedAgent(a workspacedef.Agent, assessment quota.Assessment, policy quota.Policy) (quota.AgentChoice, error) {
	if a.Provider == "" {
		return quota.Choose(assessment, a.Work, "", "")
	}
	source := quota.Source(a.Provider)
	models := policy.Providers[source][a.Work]
	if len(models) == 0 {
		return quota.AgentChoice{}, fmt.Errorf("no policy models for pinned provider %s and level %s", source, a.Work)
	}
	model := models[0]
	reason := "pinned provider"
	if a.Model != "" {
		model.Model = a.Model
		for _, m := range models {
			if m.Model == a.Model {
				model = m
				break
			}
		}
	} else if best, clause, ok := quota.ChooseModel(assessment, source, a.Work, a.Role == taskactor.RoleReviewer); ok {
		// Keep the provider pinned; rank its eligible models as choose does.
		model = best
		if clause != "" {
			reason += "; " + clause
		}
	}
	return quota.AgentChoice{Kind: quota.AgentChoiceKind, SchemaVersion: 2, Level: a.Work, Provider: source, Model: model.Model, Effort: model.Effort, Reason: reason, Assessment: assessment}, nil
}

var errAgentHerdrUnavailable = errors.New("Herdr unavailable")

// A read failure is not evidence that a previous agent has stopped. A tab
// label is display only and never evidence of a running agent. The result
// reports whether an earlier start had an unknown effect and no recorded pane.
func (d agentStartDependencies) checkRunning(p agentStartPlan, resume bool, herePane string, warn io.Writer) (bool, error) {
	agents, listErr := d.register.herdr.List()
	tabs, tabsErr := d.register.herdr.Tabs()
	store, err := d.register.store()
	if err != nil {
		return false, agentObservationError{err}
	}
	records, invalid, err := store.List()
	if err != nil {
		return false, agentObservationError{err}
	}
	if len(invalid) > 0 {
		return false, agentObservationError{fmt.Errorf("agent register has unreadable posts; cannot establish whether %s is running; run ply agent list, then repair the post with ply agent hello or remove it with ply agent forget --actor <provider:session>", p.Name)}
	}
	receipt, err := readAgentStartReceipt(p.receipt)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	bound := bindLiveAgents(records, agents)
	for i, live := range agents {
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
			return false, agentRunningError(p.Name, live.Pane)
		}
		liveTab := live.Tab
		for _, tab := range tabs {
			if tab.ID == live.Tab {
				liveTab = fmt.Sprintf("%s %q", tab.ID, tab.Label)
			}
		}
		if nameBoundTo(records, bound, p.Name, i) {
			return false, agentRunningError(p.Name, live.Pane)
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
	earlierStartUnknown := err == nil && receipt.EffectUnknown() && receipt.Pane == ""
	if earlierStartUnknown {
		if resume {
			return false, fmt.Errorf("agent_start_unknown: the earlier start of %s left no tab to resume; run the start again without --resume", p.Name)
		}
		fmt.Fprintf(warn, "Warning: an earlier start of %s has an unknown effect and may have left an agent tab running; check `herdr agent list` and `herdr tab list` and close a duplicate\n", p.Name)
	}
	if listErr != nil || tabsErr != nil {
		return earlierStartUnknown, errors.Join(errAgentHerdrUnavailable, listErr, tabsErr)
	}
	return earlierStartUnknown, nil
}

// bindLiveAgents binds the register posts to the agents Herdr shows.
func bindLiveAgents(records []agentregister.Record, agents []agentwork.Observation) map[string]agentregister.Binding {
	shown := make([]agentregister.LiveAgent, len(agents))
	for i, a := range agents {
		shown[i] = agentregister.LiveAgent{Provider: a.Provider, Session: a.Session, Pane: a.Pane}
	}
	return agentregister.Bind(records, shown)
}

// nameBoundTo reports whether a post named name is bound to the live agent i.
func nameBoundTo(records []agentregister.Record, bound map[string]agentregister.Binding, name string, i int) bool {
	for _, r := range records {
		if r.Name == name && slices.Contains(bound[r.Actor].Indexes, i) {
			return true
		}
	}
	return false
}

// namedLivePane returns the pane of a live agent registered as name, or ""
// when none is. A gone post binds no agent and an unreadable post is skipped.
func (d agentRegisterDependencies) namedLivePane(name string) (string, error) {
	agents, err := d.herdr.List()
	if err != nil {
		return "", errors.Join(errAgentHerdrUnavailable, err)
	}
	store, err := d.store()
	if err != nil {
		return "", err
	}
	records, _, err := store.List()
	if err != nil {
		return "", err
	}
	bound := bindLiveAgents(records, agents)
	for i, live := range agents {
		if nameBoundTo(records, bound, name, i) {
			return live.Pane, nil
		}
	}
	return "", nil
}

func agentRunningError(name, pane string) error {
	return fmt.Errorf("agent_running: %s in %s; close that tab before starting another agent", name, pane)
}

// agentStartReceiptPath is the start receipt of the agent name below Ply's
// state directory.
func agentStartReceiptPath(state, name string) string {
	return filepath.Join(state, "agent-starts", name+".json")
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
	var check, printPrompt, here, resume, newWorkspace bool
	c := &cobra.Command{Use: "start [name]", Short: "Start a defined agent with quota and workspace checks", Long: "With a name the agent starts in a new Herdr tab. With --new-herdr-workspace it starts in the first tab of a new Herdr workspace labelled with its defined space (by default its name), or in a new tab of the one workspace that already has that label; --resume continues in the workspace the start created. Without a name the agent is the one defined for the repo that holds the working directory, and it starts in this shell. The initial prompt contains the definition and the files to read. Ply registers an observed session and supplies its Role plan. With --here or without an observed session ID, the prompt gives the hello command. A planner gets an hourly wake job if it has none. A new start is refused when the quota guard of ply workflow goal-start refuses it, unless --quota-override gives a reason; an agent whose definition has role reviewer and names its provider is not refused for quota_skewed." + folderTrustHelp + folderTrustResumeHelp, Args: cobra.MaximumNArgs(1), RunE: func(c *cobra.Command, args []string) error {
		begun := time.Now()
		fromFolder := len(args) == 0
		if (check && printPrompt) || (here && (check || printPrompt || resume)) || (printPrompt && resume) {
			return fmt.Errorf("--check, --print-prompt and --here are mutually exclusive")
		}
		name := ""
		if fromFolder {
			if resume || c.Flags().Changed("herdr-workspace") || newWorkspace {
				return fmt.Errorf("--resume, --herdr-workspace and --new-herdr-workspace require an agent name")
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
		p.begun, p.seconds = begun, map[string]float64{}
		if fromFolder {
			fmt.Fprintf(c.ErrOrStderr(), "Agent %s, Project %s, working directory %s\n", p.Name, p.Project, p.Cwd)
		}
		if printPrompt {
			_, err = fmt.Fprintln(c.OutOrStdout(), p.startupPrompt(fromFolder))
			return err
		}
		if marker := rolePlanMarker.FindStringSubmatch(p.definition.Prompt); marker != nil {
			p.rolePlan, err = launchPlan(d.register.workspace, p.Project, marker[1:])
			if err != nil {
				fmt.Fprintf(c.ErrOrStderr(), "Warning: %s gives the agent no plan: %v\n", marker[1], err)
			}
		}
		if c.Flags().Changed("quota-override") {
			if err = validQuotaOverride(override); err != nil {
				return err
			}
		}
		state, err := d.register.state.plyDir()
		if err != nil {
			return err
		}
		p.receipt = agentStartReceiptPath(state, p.Name)
		if resume {
			receipt, err := readAgentStartReceipt(p.receipt)
			if err != nil {
				return err
			}
			p.before = &receipt
			if receipt.Model == "" || receipt.Effort == "" {
				return fmt.Errorf("agent receipt has no model or effort for resume")
			}
			if receipt.QuotaOverride != nil {
				if err := json.Unmarshal(*receipt.QuotaOverride, &p.QuotaOverride); err != nil {
					return fmt.Errorf("invalid quota_override in receipt %s: %w", p.receipt, err)
				}
			}
			p.Choice = quota.AgentChoice{Provider: quota.Source(receipt.Provider), Model: receipt.Model, Effort: receipt.Effort, Reason: "continue the existing agent", Level: p.definition.Work}
		} else {
			// As goal-start: an agent that cannot start is worse than a warning.
			policy := readAgentPolicyOrDefault(d.quota.policy(), c.ErrOrStderr())
			var assessment quota.Assessment
			p.timed("quota", func() {
				if assessment, err = readAgentAssessment(c.Context(), c.ErrOrStderr(), d.quota, policy, true); err == nil {
					p.Choice, err = chooseDefinedAgent(p.definition, assessment, policy)
				}
			})
			if err != nil {
				return err
			}
			guard := quota.CheckStart(assessment, p.Choice.Provider, p.Choice.Model, p.definition.Role == taskactor.RoleReviewer)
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
			if guard.Status == quota.GuardRefused {
				message := agentStartQuotaRefusal(guard, p.Choice, p.definition, d.quota.now())
				if check {
					fmt.Fprintln(c.ErrOrStderr(), message)
				} else if override == "" {
					return errors.New(message)
				}
			}
			warnUnknownQuota(c.ErrOrStderr(), guard)
		}
		if here || (check && fromFolder) {
			if p.earlierStartUnknown, err = d.checkRunning(p, false, os.Getenv("HERDR_PANE_ID"), c.ErrOrStderr()); err != nil {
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
			starter, err := d.register.launchStarter()
			if err != nil {
				return err
			}
			if err := p.ensureWake(d.register.workspace); err != nil {
				return err
			}
			// agentHereEnv adds the identity.
			var built []string
			p.timed("prepare", func() { built = agentBuildEnvHere(p.Cwd, p.root, agentStartKey(p.Name), p.Name, c.ErrOrStderr()) })
			env, _ := p.launchMetadataEnv(built, "")
			env = append(env, agentstart.StarterEnv(starter))
			// The agent replaces this process, so the start is logged first.
			d.logStart(p, c.ErrOrStderr())
			ensureFolderTrust(c.Context(), c.ErrOrStderr(), d.register.state, d.trustConfig, string(p.Choice.Provider), p.Cwd, env)
			return d.here(p.Cwd, string(p.Choice.Provider), p.Choice.Model, p.Choice.Effort, p.startupPrompt(true), p.Name, env)
		}
		// A resume continues in the workspace its start created.
		p.NewWorkspace = newWorkspace || p.before != nil && p.before.NewWorkspace
		if p.NewWorkspace && c.Flags().Changed("herdr-workspace") {
			return fmt.Errorf("--new-herdr-workspace and --herdr-workspace are mutually exclusive")
		}
		if !p.NewWorkspace {
			p.Workspace = herdrWorkspace
			if p.Workspace == "" {
				p.Workspace = os.Getenv("HERDR_WORKSPACE_ID")
			}
			if p.Workspace == "" {
				return fmt.Errorf("--herdr-workspace, --new-herdr-workspace or HERDR_WORKSPACE_ID is required")
			}
		}
		if _, err = d.checkRunning(p, resume, "", c.ErrOrStderr()); err != nil {
			return err
		}
		if check {
			return writeAssignmentJSON(c.OutOrStdout(), p)
		}
		receipt, err := d.startTab(c.Context(), p, resume, c.ErrOrStderr())
		// The log follows whether the agent started, not later failures.
		if agentstart.StartedNow(p.before, receipt) {
			d.logStart(p, c.ErrOrStderr())
		}
		if writeErr := writeAssignmentJSON(c.OutOrStdout(), receipt); writeErr != nil {
			return errors.Join(err, writeErr)
		}
		return err
	}}
	c.Flags().StringVar(&project, "project", "", "Project ID")
	c.Flags().StringVar(&herdrWorkspace, "herdr-workspace", "", "Herdr workspace (default HERDR_WORKSPACE_ID)")
	c.Flags().BoolVar(&newWorkspace, "new-herdr-workspace", false, "use the workspace labelled with the defined space (default agent name), creating it when needed")
	c.Flags().StringVar(&override, "quota-override", "", "reason to start despite the quota guard")
	c.Flags().BoolVar(&check, "check", false, "check the proposed start without changing anything")
	c.Flags().BoolVar(&printPrompt, "print-prompt", false, "print the startup prompt without Herdr or quota reads (Claude form if the provider is unpinned)")
	c.Flags().BoolVar(&resume, "resume", false, "continue the same receipt without creating another agent")
	c.Flags().BoolVar(&here, "here", false, "replace this process with the agent in its registered working directory")
	return c
}

// logStart logs the start of p with its choice; a resumed start has made no
// new choice and has no quota.
func (d agentStartDependencies) logStart(p agentStartPlan, stderr io.Writer) {
	logAgentChoice(d.register.workspace, p.Project, d.register.now(), stderr, agentchoice.Entry{Event: agentchoice.EventAgentStart, By: agentChoiceBy(""), Target: p.Name, Level: p.definition.Work,
		Provider: string(p.Choice.Provider), Model: p.Choice.Model, Effort: p.Choice.Effort, ChoiceReason: p.Choice.Reason, Quota: agentChoiceQuota(p.Choice.Assessment), Seconds: p.loggedSeconds()})
}

// loggedSeconds are the steps' seconds and the total until now, or none for
// a plan that did not time its start.
func (p agentStartPlan) loggedSeconds() map[string]float64 {
	if p.seconds == nil {
		return nil
	}
	logged := map[string]float64{"total": roundedSeconds(time.Since(p.begun))}
	for name, seconds := range p.seconds {
		logged[name] = seconds
	}
	return logged
}

// agentStartKey names the start of a defined agent, in its receipt and for
// its temp dir; a start in a new tab and a start here share it.
func agentStartKey(name string) string { return "agent-start:" + name }

func agentHereArgs(provider, model, effort, prompt string) []string {
	return append(append([]string{provider}, agentstart.AgentFlags(provider, &model, &effort)...), prompt)
}

// agentHereEnv is the environment of an agent that replaces this process:
// the inherited one with the caller's session identity and launch metadata
// removed, and the agent's own identity and supplied environment added.
func agentHereEnv(inherited []string, name string, set []string) []string {
	set = append(plyAgentEnv(name, "", ""), set...)
	replaced := map[string]bool{
		"CLAUDE_CODE_SESSION_ID": true,
		"CODEX_THREAD_ID":        true,
		agentModelEnv:            true,
		agentRoleEnv:             true,
		agentEffortEnv:           true,
		agentQuotaOverrideEnv:    true,
		agentPlanEnv:             true,
		agentProjectEnv:          true,
		agentRepoEnv:             true,
		agentTaskEnv:             true,
		agentCwdEnv:              true,

		agentstart.StartedByAgentEnv: true,
	}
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
	if p.earlierStartUnknown, err = d.checkRunning(p, resume, "", io.Discard); err != nil {
		return agentstart.Receipt{}, err
	}
	herdr, err := d.resolveHerdr()
	if err != nil {
		return agentstart.Receipt{}, err
	}
	in := agentstart.StartInput{Key: agentStartKey(p.Name), ReceiptPath: p.receipt, Provider: string(p.Choice.Provider), Model: &p.Choice.Model, Effort: &p.Choice.Effort, Cwd: p.Cwd, Workspace: p.Workspace, NewWorkspace: p.NewWorkspace, Label: p.Name, WorkspaceLabel: p.definition.Space, Prompt: p.startupPrompt(false), SessionlessPrompt: p.startupPrompt(true), Herdr: herdr}
	// Resume uses the workspace identity recorded by the original creation.
	if p.NewWorkspace && (p.before == nil || !p.before.NewWorkspace) {
		if in.Workspace, err = agentstart.FindWorkspace(ctx, herdr, p.definition.SpaceLabel()); err != nil {
			if errors.Is(err, agentstart.ErrAmbiguousWorkspace) {
				return agentstart.Receipt{}, err
			}
			return agentstart.Receipt{}, agentObservationError{err}
		}
		in.NewWorkspace = in.Workspace == ""
	}
	in.Env, in.QuotaOverride = p.launchMetadataEnv(nil, p.Name)
	run := d.start
	if resume {
		run = d.resume
	} else {
		in.StartedByAgent, err = d.register.launchStarter()
		if err != nil {
			return agentstart.Receipt{}, agentObservationError{err}
		}
		if e := os.Remove(p.receipt); e != nil && !errors.Is(e, fs.ErrNotExist) {
			return agentstart.Receipt{}, e
		}
	}
	var env []string
	var bindTemp func(string)
	p.timed("prepare", func() { env, bindTemp = agentBuildEnv(p.Cwd, p.root, in.Key, p.Name, stderr) })
	in.Env = append(in.Env, env...)
	// Check once before the first launch effect. A receipt-only resume skips it.
	in.Precondition = sync.OnceValue(func() error { return p.ensureWake(d.register.workspace) })
	in.BeforeAgentStart = func() { ensureFolderTrust(ctx, stderr, d.register.state, d.trustConfig, in.Provider, in.Cwd, in.Env) }
	// Register before submitting work so the first status or message can
	// already resolve this session. Here and sessionless tabs use hello.
	registrationAttempted := false
	in.BeforePrompt = func(receipt agentstart.Receipt) error {
		if receipt.Session == "" {
			return nil
		}
		registrationAttempted = true
		return d.registerStarted(p, receipt, resume)
	}
	receipt, startErr := run(ctx, in)
	bindTemp(receipt.Terminal)
	// A start stopped before the prompt can still have an observed session.
	// A read of a completed receipt repairs only a missing post.
	if !registrationAttempted && agentStartRegistrationMatches(receipt, startErr) {
		startErr = errors.Join(startErr, d.registerStarted(p, receipt, resume))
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
