package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/knowledge"
	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func goalAgentPrompt(task, role string) string {
	if role == "" {
		role = taskactor.RoleDeveloper
	}
	return "Your Ply agent name is " + task + ". First run ply agent hello --name " + task + " --role " + role + ". You own this explicit Ply Task. Read repository instructions and the preserved Goal below, including its required_inputs. Work only within its scope in this Task worktree. Send the final report and questions with ply agent message send under this name. The Goal decides return, notification, delivery and delegation; this start grants no authority beyond it and does not attest runtime permissions. Goal:\n"
}

type goalAgentPlan struct {
	Task      string          `json:"task"`
	Worktree  string          `json:"worktree"`
	Ref       string          `json:"ref"`
	OID       string          `json:"oid"`
	Workspace string          `json:"herdr_workspace"`
	Provider  string          `json:"provider,omitempty"`
	Model     *string         `json:"model,omitempty"`
	Effort    *string         `json:"effort,omitempty"`
	Goal      json.RawMessage `json:"goal"`
	Documents string          `json:"document_instruction,omitempty"`
	Journal   string          `json:"journal_instruction,omitempty"`
	// Key names the start in its receipt. It is empty for the receipt kept
	// per Task, whose key is the Task.
	Key           string `json:"-"`
	project, repo string
	role          string
	linkedPlan    *agentregister.Plan

	startedByAgent *string
	// buildEnv is agentBuildEnv of the worktree, set when the start is applied.
	buildEnv []string
}

// startKey names the start in its receipt and for its temp dir.
func (p goalAgentPlan) startKey() string {
	if p.Key == "" {
		return p.Task
	}
	return p.Key
}

// goalStartShared is the shared experience of a Task's Goal; a Project that
// cannot be resolved gives none.
func goalStartShared(d taskwork.Dependencies, task taskwork.TaskRecord, goal json.RawMessage) []knowledge.Item {
	project, err := resolveIntelligenceProject(d.Dependencies, string(task.ProjectID))
	if err != nil {
		return nil
	}
	return sharedExperience(project, goalWords(task, goal), string(task.RepoID))
}

// goalWords is the text of a Task and its Goal that shared experience is
// looked up from. A Goal without title or objective gives fewer words.
func goalWords(task taskwork.TaskRecord, goal json.RawMessage) string {
	var g struct{ Title, Objective string }
	_ = json.Unmarshal(goal, &g)
	return strings.Join([]string{task.Title, task.Description, g.Title, g.Objective}, "\n")
}

// journalInstruction asks the agent of a Task linked to a plan to record its
// steps, so that ply plan trace shows them; a Task without link gets none.
func journalInstruction(task string, link *taskjournal.PlyAction) string {
	if link == nil || link.Plan == nil {
		return ""
	}
	belongs := *link.Plan
	if link.PlanStep != nil {
		belongs += " step " + *link.PlanStep
	}
	return fmt.Sprintf("\n\nThis Task belongs to %s. Record each work step in the Task journal: ply workspace task journal step start %s --id <id> --kind <kind> --title <title> when it starts, and ply workspace task journal step finish %s with the same --id, --kind and --title plus --outcome <outcome> when it ends. Use --parent <id> for a step inside another, such as a correction or review. Kinds: %s; final reporting and cleanup use kind coordination. Outcomes: %s. When you return, record ply workspace task journal note %s --title <title>. Ply sets PLY_ACTOR in this terminal, so these entries name you; do not pass --actor.",
		belongs, task, task, strings.Join(taskjournal.StepKinds, ", "), strings.Join(taskjournal.Outcomes, ", "), task)
}

// goalDocumentInstruction names the ply command for each required document
// from the Goal Spec or its referenced problem revision.
func goalDocumentInstruction(task, spec string, revision int, goal json.RawMessage) (string, error) {
	var g struct {
		Problem        taskwork.TaskRevisionRef `json:"problem"`
		RequiredInputs []struct {
			ID string `json:"id"`
		} `json:"required_inputs"`
	}
	if err := json.Unmarshal(goal, &g); err != nil {
		return "", err
	}
	var reads []string
	for _, in := range g.RequiredInputs {
		if id, ok := strings.CutPrefix(in.ID, taskwork.GoalDocumentInputID); ok {
			reads = append(reads, fmt.Sprintf("\n  ply workspace task spec show %s --spec %s --revision %d --document %s", task, spec, revision, id))
		} else if id, ok := strings.CutPrefix(in.ID, taskwork.ProblemDocumentInputID); ok {
			reads = append(reads, fmt.Sprintf("\n  ply workspace task problem show %s --revision %d --document %s", task, g.Problem.Revision, id))
		}
	}
	if len(reads) == 0 {
		return "", nil
	}
	return "\n\nRead each Goal document with ply:" + strings.Join(reads, ""), nil
}

func goalExecutorOf(goal json.RawMessage) (taskwork.TaskExecutorAssignment, error) {
	var g struct {
		Executor taskwork.TaskExecutorAssignment `json:"executor"`
	}
	err := json.Unmarshal(goal, &g)
	return g.Executor, err
}

func missingGoalExecutor(missing []string) error {
	return fmt.Errorf("%s: Goal is missing %s. Register it again with a new Task ID, a new Spec ID and --provider, --model and --effort",
		taskwork.GoalExecutorRequired, strings.Join(missing, ", "))
}

// A historical Goal can resume through its bound receipt once the agent start
// was attempted. ResumeAgent checks the receipt key and input before any effect.
func resumeGoalProvider(receipt string, missing []string) (string, error) {
	r, err := agentstart.ReadReceipt(receipt)
	if errors.Is(err, fs.ErrNotExist) {
		return "", missingGoalExecutor(missing)
	}
	if err != nil {
		return "", err
	}
	switch r.Reached {
	case agentstart.ReachedAgentStarted, agentstart.ReachedSessionBound, agentstart.ReachedPromptSubmitted:
		return r.Provider, nil
	case agentstart.ReachedTabCreated:
		if r.Pending == agentstart.StageAgentStart {
			return r.Provider, nil
		}
	}
	return "", missingGoalExecutor(missing)
}

// goalAgentActor is the actor the started agent's Ply commands record.
func goalAgentActor(plan goalAgentPlan) string {
	return taskactor.Agent(plan.Provider, plan.Task)
}

func goalStartInput(plan goalAgentPlan, receipt string, herdr agentstart.HerdrBinary, precondition func() error) agentstart.StartInput {
	var model, effort string
	if plan.Model != nil {
		model = *plan.Model
	}
	if plan.Effort != nil {
		effort = *plan.Effort
	}
	env := plyAgentEnv(goalAgentActor(plan), model, effort)
	env = append(env, agentProjectEnv+"="+plan.project, agentRepoEnv+"="+plan.repo, agentTaskEnv+"="+plan.Task)
	if plan.linkedPlan != nil {
		env = append(env, agentPlanEnv+"="+plan.linkedPlan.String())
	}
	return agentstart.StartInput{
		Key:          plan.startKey(),
		ReceiptPath:  receipt,
		Provider:     plan.Provider,
		Model:        plan.Model,
		Effort:       plan.Effort,
		Cwd:          plan.Worktree,
		Workspace:    plan.Workspace,
		Label:        plan.Task,
		Env:          append(env, plan.buildEnv...),
		Prompt:       goalAgentPrompt(plan.Task, plan.role) + string(plan.Goal) + plan.Documents + plan.Journal,
		Herdr:        herdr,
		Precondition: precondition,

		StartedByAgent: plan.startedByAgent,
	}
}

func startGoal(ctx context.Context, state stateDirectory, config folderTrustConfig, plan goalAgentPlan, receipt string, herdr agentstart.HerdrBinary, precondition func() error, stderr io.Writer, resume bool) (agentstart.Receipt, error) {
	in := goalStartInput(plan, receipt, herdr, precondition)
	in.BeforeAgentStart = func() { ensureFolderTrust(ctx, stderr, state, config, in.Provider, in.Cwd, in.Env) }
	if resume {
		return agentstart.ResumeAgent(ctx, in)
	}
	return agentstart.StartAgent(ctx, in)
}

func checkGoalGit(wt *taskwork.TaskWorktreeBinding) error {
	git := func(a ...string) (string, error) {
		b, e := exec.Command("git", append([]string{"--no-optional-locks", "-C", wt.Locator}, a...)...).Output()
		return string(b), e
	}
	status, e := git("status", "--porcelain=v2", "--branch", "--no-ahead-behind", "-z")
	if e != nil {
		return e
	}
	var branch, oid string
	for entry := range strings.SplitSeq(status, "\x00") {
		if name, ok := strings.CutPrefix(entry, "# branch.head "); ok {
			branch = name
		} else if object, ok := strings.CutPrefix(entry, "# branch.oid "); ok {
			oid = object
		} else if entry != "" && !strings.HasPrefix(entry, "# ") {
			return fmt.Errorf("Task worktree must be clean before initial start")
		}
	}
	ref := "refs/heads/" + branch
	// These markers also make valid branch names. Ask Git for the full
	// ref in those cases, preserving its error for a detached HEAD.
	if branch == "(detached)" || branch == "(null)" {
		symbolic, err := git("symbolic-ref", "HEAD")
		if err != nil {
			return err
		}
		ref = strings.TrimSuffix(symbolic, "\n")
	}
	if branch == "" || ref != wt.Ref {
		return fmt.Errorf("Task ref changed before initial start")
	}
	// Keep Git's error when HEAD is unborn.
	if oid == "(initial)" {
		resolved, err := git("rev-parse", "HEAD")
		if err != nil {
			return err
		}
		oid = strings.TrimSuffix(resolved, "\n")
	}
	if oid == "" || oid != wt.OID {
		return fmt.Errorf("Task HEAD changed before initial start")
	}
	return nil
}

// goalStartProjects reuses the Git-resolved Project snapshot within one
// command, while journal reads and appends still read their own Task state.
type goalStartProjects struct {
	workspace.ProjectStore
	root     string
	snapshot workspace.ProjectSnapshot
	err      error
}

func (p *goalStartProjects) Snapshot(root string) ([]workspace.ProjectRecord, []workspace.RepoRecord, error) {
	if p.root == "" {
		p.root = root
		p.snapshot.Projects, p.snapshot.Repos, p.err = p.ProjectStore.Snapshot(root)
	}
	if root != p.root {
		return p.ProjectStore.Snapshot(root)
	}
	return p.snapshot.Projects, p.snapshot.Repos, p.err
}

func newWorkflowGoalStartCommand(deps taskwork.Dependencies, readers agentQuotaReaders, state stateDirectory, config folderTrustConfig) *cobra.Command {
	var spec, herdrWorkspace, actor, quotaOverride, choice string
	var revision int
	var apply, resume bool
	c := &cobra.Command{Use: "goal-start TASK_ID", Short: "Start an explicitly assigned Goal in its bound Task worktree", Long: "Preview a registered Goal and existing Task worktree. The worktree must be clean on its bound ref, at the bound commit or a descendant of it. A Goal missing a provider, model or effort is stopped before a new start. --apply starts one visible Claude or Codex agent, chosen by the Goal executor provider. The executor model and effort are passed to the agent CLI (Claude --model and --effort, Codex --model and -c model_reasoning_effort) as native values the agent CLI checks at start. " + delegateStartLimitHelp("ply workflow goal-start --apply") + " Ply registers the agent when the start identifies its session. The prompt names the agent after the Task ID and tells it to run ply agent hello --name <task> --role <role> first, using the role from the Task journal (developer by default). Hello can register the agent using its own session even when the start did not identify it. The tab gets PLY_ACTOR=<provider>:<task> for Ply command attribution and PLY_AGENT_STARTED_BY=ply. Hello reads PLY_AGENT_PROJECT, PLY_AGENT_REPO, PLY_AGENT_TASK, PLY_AGENT_MODEL, PLY_AGENT_EFFORT and, for a Task linked to a plan, PLY_AGENT_PLAN. When Git ignores .build/ in the Task worktree, the tab also gets GOCACHE=<worktree>/.build/go-build. When Git ignores .build/ in the workspace root, it gets TMPDIR, GOTMPDIR and CLAUDE_CODE_TMPDIR=<workspace>/.build/tmp/<id>, a directory of this Goal revision's own that a later start removes once Herdr no longer lists the agent's terminal. GIT_CEILING_DIRECTORIES names <workspace>/.build/tmp. Where .build/ is not ignored, --apply warns and starts without that part. The prompt names the ply workspace task spec show --document command that reads each Goal document; everything else is inherited runtime policy. A durable reservation per Goal revision prevents duplicate launches after failure or unknown effects; inspect its receipt and pane. A later revision of the same Task starts its own agent; a Task whose receipt names no revision, written by an earlier Ply, keeps that one receipt and starts no further revision: the next revision needs a new Task. --apply answers two startup dialogs when the pane shows exactly that dialog: Yes in Claude's folder trust for the Task worktree (receipt folder_trust_accepted) and Skip in Codex's update prompt (receipt codex_update_skipped). When the start stopped before its prompt on any other screen, settle the pane yourself and rerun with --apply --resume: it sends the same Goal prompt at most once to the same agent and never resends an unknown prompt.\n\nBefore a new start, also in the preview, Ply reads the quota as ply agent does (the Codex read can take up to 15 s). --apply refuses with quota_model_exhausted when the executor's model is reported used up with ply quota report, with quota_floor when a shared window is at or below the policy minimum, and with quota_skewed when the executor's provider has under a third of the other provider's rate while the other has at least 10 % left in every shared window. A provider's rate is its lowest shared window rate: percent left per day until the reset, where a reset under an hour ahead counts as one hour. A current ply quota prefer for the executor provider bypasses skew only. A Task registered with --role reviewer is a review start and is not refused for skew; the floor and a model reported used up still refuse it. The policy, reports and preference are assessed by the same function used by ply agent choose. If the policy file cannot be read, goal-start uses the default policy and warns; choose still fails with the filename. Skew is compared only against a provider above the floor with at least one policy model not reported exhausted. The preview shows the result as quota_guard (ok, refused with its code, or unknown) without refusing. A provider whose quota cannot be read, is stale, waits for a reset or lacks a reset time is unknown: the providers are then not compared and the start goes ahead with a warning. --quota-override \"<reason>\" starts anyway and records the reason, the code and both rates on goal_start_reserved in the Task journal; the Goal and the receipt do not carry it. --resume does not read or check quota.\n\nA start is logged in the Project's agent choice log (ply agent choose log); --choice names the choice_id from ply agent choose it was made from, and an id the log does not hold as a choice gives a warning, never a stop. The answer is the same with or without --choice.\n\nKoordinatorretur velges i Goal.constraints. Goal-start oppretter ingen koordinator og krever ingen retur." + folderTrustHelp + folderTrustResumeHelp, Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		if resume && !apply {
			return fmt.Errorf("--resume requires --apply")
		}
		if c.Flags().Changed("quota-override") {
			if e := validQuotaOverride(quotaOverride); e != nil {
				return e
			}
		}
		id, e := taskwork.ParseTaskID(args[0])
		if e != nil {
			return e
		}
		d := deps
		if d.Projects != nil {
			d.Projects = &goalStartProjects{ProjectStore: d.Projects}
		}
		content, e := taskwork.ShowTaskSpec(d, taskwork.TaskContentQuery{TaskID: id, SpecID: spec, Revision: revision})
		if e != nil {
			return e
		}
		raw, e := canonicaljson.Marshal(content.Value)
		if e != nil {
			return e
		}
		var read struct {
			Goal    json.RawMessage `json:"goal"`
			Reasons []string        `json:"reasons"`
		}
		if e = json.Unmarshal(raw, &read); e != nil {
			return e
		}
		if len(read.Goal) == 0 || string(read.Goal) == "null" || len(read.Reasons) > 0 {
			return fmt.Errorf("registered revision must be an intact Goal")
		}
		executor, e := goalExecutorOf(read.Goal)
		if e != nil {
			return e
		}
		missing := executor.MissingFields()
		if len(missing) > 0 && !resume {
			return missingGoalExecutor(missing)
		}
		task, e := taskwork.ShowTaskForGoalStart(d, id)
		if e != nil {
			return e
		}
		var receipt, key string
		if apply {
			work, err := taskwork.LocateTask(d, task.Workspace, id)
			if err != nil {
				return err
			}
			receipt, key, e = goalStartReceipt(work, id, spec, revision)
			if e != nil {
				return e
			}
		}
		var provider string
		if len(missing) > 0 {
			provider, e = resumeGoalProvider(receipt, missing)
			if e != nil {
				return e
			}
		} else {
			provider = *executor.Provider
		}
		if provider != agentstart.ProviderClaude && provider != agentstart.ProviderCodex {
			return fmt.Errorf("goal-start supports Claude and Codex Goals only")
		}
		if e = validateGoalTask(d, task); e != nil {
			return e
		}
		// The start is held to the commit observed in the worktree: the bound
		// commit, or a descendant of it.
		start := *task.Task.Worktree
		start.OID = *task.Target.OID
		wt := &start
		if apply {
			if e = checkGoalGit(wt); e != nil {
				return e
			}
		}
		if herdrWorkspace == "" {
			return fmt.Errorf("--herdr-workspace is required")
		}
		link, e := taskjournal.New(d).PlanLink(args[0])
		if e != nil {
			return e
		}
		documents, e := goalDocumentInstruction(args[0], spec, revision, read.Goal)
		if e != nil {
			return e
		}
		plan := goalAgentPlan{Key: key, Task: args[0], Worktree: wt.Locator, Ref: wt.Ref, OID: wt.OID, Workspace: herdrWorkspace, Provider: provider, Model: executor.Model, Effort: executor.Effort, Goal: read.Goal, Documents: documents, Journal: journalInstruction(args[0], link)}
		plan.project, plan.repo = string(task.Task.ProjectID), string(task.Task.RepoID)
		if link != nil && link.Plan != nil {
			plan.linkedPlan = &agentregister.Plan{Project: plan.project, ID: *link.Plan}
		}
		// A journal that cannot be read gives the developer role.
		_, records, _ := taskRecords(d, args[0])
		plan.role = taskactor.Role(records)
		// A start that is continued is not checked again. A new start has a
		// complete executor, so its model is set.
		var guard quota.Guard
		var assessment quota.Assessment
		if !resume {
			var err error
			guard, assessment, err = assessGoalQuota(c.Context(), c.ErrOrStderr(), readers, provider, *executor.Model, plan.role == taskactor.RoleReviewer)
			if err != nil {
				return err
			}
		}
		if !apply {
			// Shared experience goes to the preview only: the prompt and the
			// receipt never depend on the knowledge archive.
			return json.NewEncoder(c.OutOrStdout()).Encode(struct {
				goalAgentPlan
				QuotaGuard goalQuotaGuardView `json:"quota_guard"`
				Knowledge  []knowledge.Item   `json:"knowledge,omitempty"`
			}{plan, goalQuotaView(guard), goalStartShared(d, task.Task, read.Goal)})
		}
		goalRefs := map[string]string{"spec_id": spec, "spec_revision": fmt.Sprint(revision), "provider": provider, "resume": fmt.Sprint(resume)}
		if guard.Status == quota.GuardRefused {
			if quotaOverride == "" {
				return goalQuotaRefusal(guard, provider, *executor.Model)
			}
			// The override goes to the journal only: the Goal is a published
			// revision and the receipt is bound to the input --resume checks.
			quotaOverrideRefs(goalRefs, guard, quotaOverride)
		}
		warnUnknownQuota(c.ErrOrStderr(), guard)
		if os.Getenv("HERDR_ENV") != "1" {
			return fmt.Errorf("goal-start --apply requires the actual Herdr terminal")
		}
		herdr, e := agentstart.ResolveHerdr()
		if e != nil {
			return e
		}
		if !resume {
			register := agentRegisterDependencies{state: state, now: d.WorkClock.Now, herdr: agentwork.HerdrRuntime{Executable: herdr.Path}}
			starter, err := register.launchStarterRecord()
			if err != nil {
				return fmt.Errorf("could not read the agent register to identify the starter: %w", err)
			}
			plan.startedByAgent = launchStarterName(starter)
			if starter != nil && starter.Role == agentregister.RolePlanner && plan.role == taskactor.RoleDeveloper {
				planner := starter.Name
				lock, err := register.lockDelegateStart(planner)
				if err != nil {
					return err
				}
				defer func() { _ = lock.Release() }()
				if _, err := os.Lstat(receipt); errors.Is(err, os.ErrNotExist) {
					if err := register.checkDelegateSlot(planner); err != nil {
						return err
					}
				}
			}
		}
		if e = recordPly(d, args[0], namedActor(actor), "nothing was started", taskjournal.PlyAction{Operation: "goal_start_reserved", Refs: goalRefs}); e != nil {
			return e
		}
		var bindTemp func(terminal string)
		plan.buildEnv, bindTemp = agentBuildEnv(plan.Worktree, task.Workspace, plan.startKey(), plan.Task, c.ErrOrStderr())
		// The Goal carries no level; the log keeps its executor and the quota.
		entry := agentchoice.Entry{Event: agentchoice.EventGoalStart, By: agentChoiceBy(actor), Target: args[0], Provider: provider, Quota: agentChoiceQuota(assessment), Choice: choice}
		if plan.Model != nil {
			entry.Model = *plan.Model
		}
		if plan.Effort != nil {
			entry.Effort = *plan.Effort
		}
		var before *agentstart.Receipt
		if stored, readErr := agentstart.ReadReceipt(receipt); readErr == nil {
			before = &stored
		}
		out, e := startGoal(c.Context(), state, config, plan, receipt, herdr, func() error { return checkGoalGit(wt) }, c.ErrOrStderr(), resume)
		// A repeated start of a finished receipt starts nothing and is not logged.
		if agentstart.StartedNow(before, out) {
			logAgentChoice(d.Dependencies, string(task.Task.ProjectID), d.WorkClock.Now(), c.ErrOrStderr(), entry)
		}
		bindTemp(out.Terminal)
		if agentStartRegistrationMatches(out, e) {
			if registerErr := registerGoalAgent(d, state, plan, out, resume); registerErr != nil {
				fmt.Fprintf(c.ErrOrStderr(), "Warning: could not register started agent: %v; run ply agent hello in the agent session\n", registerErr)
			}
		}
		if key == "" {
			e = olderStartRefusal(e, id, spec, revision)
		}
		reached := taskjournal.PlyAction{Operation: "goal_start_started", Refs: map[string]string{"spec_id": spec, "spec_revision": fmt.Sprint(revision), "reached": out.Reached}}
		if out.Reached == "prompt_submitted" {
			reached.Operation = "goal_start_prompt_submitted"
		}
		for key, value := range map[string]string{"pending": out.Pending, "pane": out.Pane, "session": out.Session} {
			if value != "" {
				reached.Refs[key] = value
			}
		}
		recordErr := recordPly(d, args[0], namedActor(actor), "the start is in its receipt", reached)
		if writeErr := json.NewEncoder(c.OutOrStdout()).Encode(out); writeErr != nil {
			return writeErr
		}
		return errors.Join(e, recordErr)
	}}
	c.Flags().StringVar(&spec, "spec", "", "registered Goal Spec ID")
	c.Flags().IntVar(&revision, "revision", 0, "registered Goal revision")
	c.Flags().StringVar(&herdrWorkspace, "herdr-workspace", "", "explicit Herdr workspace")
	c.Flags().BoolVar(&apply, "apply", false, "start the explicit Goal once")
	c.Flags().BoolVar(&resume, "resume", false, "with --apply, continue a start stopped before its prompt in the same agent")
	c.Flags().StringVar(&choice, "choice", "", "with --apply, the choice_id from ply agent choose that the start was made from")
	c.Flags().StringVar(&quotaOverride, "quota-override", "", "with --apply, the reason to start although the quota guard refuses; recorded in the Task journal")
	c.Flags().StringVar(&actor, "actor", "", "who starts, recorded in the Task journal (default: PLY_ACTOR, else the owner of the Task's plan)")
	return c
}

// goalStartReceipt returns the receipt path and key for the Goal revision.
// An older receipt is kept per Task and uses the Task ID as its key.
func goalStartReceipt(work workspace.ProjectWork, task taskwork.TaskID, spec string, revision int) (path, key string, err error) {
	single := taskwork.TaskGoalStartReceiptPath(work, task)
	if _, e := os.Lstat(single); e == nil {
		return single, "", nil
	} else if !errors.Is(e, fs.ErrNotExist) {
		return "", "", e
	}
	return taskwork.GoalStartReceiptPath(work, task, spec, revision), taskwork.GoalStartKey(task, spec, revision), nil
}

// olderStartRefusal explains an input mismatch against the one receipt of a
// Task started by an older Ply: that receipt names no Goal revision, so only
// its own start can be repeated and another revision needs a new Task.
func olderStartRefusal(err error, task taskwork.TaskID, spec string, revision int) error {
	var mismatch *agentstart.Error
	if !errors.As(err, &mismatch) || mismatch.Code != agentstart.CodeInputMismatch {
		return err
	}
	return &agentstart.Error{Code: mismatch.Code, Stage: mismatch.Stage, Err: fmt.Errorf("Task %s was started by an older Ply and its receipt names no Goal revision, so it repeats only that start; %s revision %d needs a new Task (%w)", task, spec, revision, mismatch.Err)}
}

func validateGoalTask(d taskwork.Dependencies, task taskwork.TaskReadbackResult) error {
	if task.Task.Worktree == nil || !task.WorktreeReady {
		return fmt.Errorf("create this Task worktree explicitly before agent start")
	}
	wt, target := task.Task.Worktree, task.Target
	if task.ProjectFreshness != "fresh" || target.InventoryMatch == nil || !*target.InventoryMatch || target.Clean == nil || !*target.Clean {
		if task.Source.Diagnostic != nil {
			return fmt.Errorf("Task Git identity or inventory is stale or unknown; Task branch could not be observed as checked out in the Task worktree only: %s", *task.Source.Diagnostic)
		}
		return fmt.Errorf("Task Git identity or inventory is stale or unknown")
	}
	match := func(got *string, want string) bool { return got != nil && *got == want }
	differs := fmt.Errorf("Task Git binding differs from the observed worktree")
	if !match(target.Locator, wt.Locator) || !match(target.Ref, wt.Ref) || !match(target.GitCommonDir, wt.GitCommonDir) || wt.GitCommonDir != task.Task.GitCommonDir {
		return differs
	}
	// A failed observation of the Task branch leaves the source empty, as
	// when Git is forced to check the branch out in a second worktree; Git's
	// answer is then the diagnostic.
	if !match(task.Source.CheckedOutAt, wt.Locator) {
		if task.Source.Diagnostic != nil {
			return fmt.Errorf("Task branch could not be observed as checked out in the Task worktree only: %s", *task.Source.Diagnostic)
		}
		return fmt.Errorf("Task branch could not be observed as checked out in the Task worktree only")
	}
	if match(target.OID, wt.OID) {
		if !match(target.Tree, wt.Tree) {
			return differs
		}
		return nil
	}
	// The Task's agent has committed: the worktree may be ahead of its
	// binding, never beside or behind it.
	advanced, e := taskwork.TaskWorktreeAdvanced(d, task)
	if e != nil {
		return e
	}
	if !advanced {
		return differs
	}
	return nil
}

// registerGoalAgent writes the post of the started agent. It gets the plan of
// the Task's plan link only when its post has none (RegisterStart). A call
// that only read a receipt (receipt.Read), with or without --resume and also
// when it lost the reservation to a concurrent start, only writes a post that
// is missing.
func registerGoalAgent(d taskwork.Dependencies, stateRoot stateDirectory, plan goalAgentPlan, receipt agentstart.Receipt, resume bool) error {
	state, err := stateRoot.plyDir()
	if err != nil {
		return err
	}
	r := agentregister.Record{Actor: plan.Provider + ":" + receipt.Session, Name: plan.Task, Role: plan.role, Project: plan.project, Repo: plan.repo, Task: plan.Task, Plan: plan.linkedPlan, Cwd: plan.Worktree, Provider: plan.Provider, StartedBy: agentregister.StartedByPly, StartedByAgent: receipt.StartedByAgent, RegisteredPane: receipt.Pane}
	if plan.Model != nil {
		r.Model = *plan.Model
	}
	if plan.Effort != nil {
		r.Effort = *plan.Effort
	}
	store := agentregister.Open(filepath.Join(state, "agents"), d.WorkClock.Now)
	if receipt.Read {
		_, _, err = store.RepairStart(r)
		return err
	}
	_, err = store.RegisterStart(r, resume)
	return err
}
