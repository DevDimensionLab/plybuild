package cmd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/knowledge"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/plantrace"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// Fixed JSON contract names of the plan readbacks.
const (
	planReadbackKind  = "PlyPlanReadback@1"
	planListKind      = "PlyPlanList@1"
	planHistoryKind   = "PlyPlanHistory@1"
	planSchemaVersion = 1
)

// planStdinLimit reads one byte past the store's 128 KiB snapshot limit so
// the store, not the CLI, rejects an oversized snapshot.
const planStdinLimit = 128*1024 + 1

func newPlanCommand(d workspace.Dependencies) *cobra.Command {
	command := &cobra.Command{
		Use:   "plan",
		Short: "Add, update, show, list and trace the plans of a Project",
		Long: "A plan describes one larger piece of work for agents and humans: PLAN-<n>, a goal, scope, owner, status and ordered steps. It grants no mandate, starts nothing and is never derived from Task, Assignment or agent status.\n" +
			"Each JSON file in <project wrapper>/data/plans/ holds the latest plan and the revision number, time, actor and reason for every revision.\n" +
			"Without --project the single Project whose wrapper contains the current directory or selected workspace root is used.\n" +
			"add and update read one complete snapshot as JSON from stdin. To change a plan, read it with show --format json, edit .plan and write it back with update --revision <the revision read>. To change the status, next action, result or attention of one step, use step set.",
		Example: "  ply plan add --project ply --actor ply-epic --reason 'Brukeren valgte oppdraget' < plan.json\n" +
			"  ply plan list --project ply\n" +
			"  ply plan show PLAN-1 --project ply --format json\n" +
			"  ply plan update PLAN-1 --project ply --revision 1 --actor ply-epic --reason 'Spec ferdig' < updated-plan.json\n" +
			"  ply plan step set PLAN-1 spec --project ply --actor ply-epic --reason 'Spec ferdig' --status done\n" +
			"  ply plan history PLAN-1 --project ply",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return planInvalidArguments("unknown plan command")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	// Flag errors from pflag repeat the raw input, so the detail names only the flag.
	command.SetFlagErrorFunc(func(_ *cobra.Command, err error) error {
		return planInvalidArguments(flagErrorDetail(err))
	})

	var root, project, format, actor, reason, status string
	var refs []string
	var revision int
	var details bool
	command.PersistentFlags().StringVar(&root, "workspace", "", "physical workspace root (default: the workspace containing the current directory)")
	addFlags := func(c *cobra.Command) *cobra.Command {
		if c.Flags().Lookup("project") == nil {
			c.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
		}
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		command.AddCommand(c)
		return c
	}
	validate := func(positional int, required ...string) cobra.PositionalArgs {
		return func(cmd *cobra.Command, args []string) error {
			if len(args) != positional {
				return planInvalidArguments(fmt.Sprintf("expected %d positional arguments, got %d", positional, len(args)))
			}
			if format != "text" && format != "json" {
				return planInvalidArguments("--format must be text or json")
			}
			for _, name := range required {
				if !cmd.Flags().Changed(name) {
					return planInvalidArguments("--" + name + " is required")
				}
			}
			if cmd.Flags().Changed("revision") && revision < 1 {
				return planInvalidArguments("--revision must be a positive number")
			}
			return nil
		}
	}
	var resolved workspace.ProjectRecord
	var rooted workspace.Dependencies
	var workspaceRoot string
	rootedAt := func() (workspace.Dependencies, error) {
		if root == "" {
			return d, nil
		}
		selected, err := workspace.AtRoot(d, root)
		if err != nil {
			return workspace.Dependencies{}, planInvalidArguments("workspace must be its physical root")
		}
		return selected, nil
	}
	open := func() (plan.Store, error) {
		var err error
		if rooted, err = rootedAt(); err != nil {
			return plan.Store{}, err
		}
		if resolved, workspaceRoot, err = resolvePlanProject(rooted, project); err != nil {
			return plan.Store{}, err
		}
		directory, err := resolved.Data().Plans()
		if err != nil {
			return plan.Store{}, err
		}
		return plan.Open(directory), nil
	}

	// readback writes v; shared is the shared experience that only show gives.
	readback := func(cmd *cobra.Command, v plan.View, shared []knowledge.Item) error {
		waiting, invalid := waitingPlanQuestions(resolved, workspaceRoot)
		if ids := waiting[v.ID]; len(ids) > 0 {
			v.WaitingQuestions, v.NeedsHuman = ids, true
			for _, step := range v.Plan.Steps {
				if ids := waiting[v.ID+"/"+step.ID]; len(ids) > 0 {
					v.StepWaitingQuestions[step.ID] = ids
				}
			}
		}
		if format == "json" {
			return writeAssignmentJSON(cmd.OutOrStdout(), struct {
				Kind          string              `json:"kind"`
				SchemaVersion int                 `json:"schema_version"`
				Project       workspace.ProjectID `json:"project"`
				plan.View
				Knowledge []knowledge.Item   `json:"knowledge,omitempty"`
				Invalid   []plan.InvalidFile `json:"invalid,omitempty"`
			}{planReadbackKind, planSchemaVersion, resolved.ID, v, shared, invalid})
		}
		text := planText(v, details)
		var b strings.Builder
		writeSharedExperience(&b, shared)
		writeInvalidQuestions(&b, invalid)
		_, err := io.WriteString(cmd.OutOrStdout(), text+b.String())
		return err
	}
	write := func(cmd *cobra.Command, store func(plan.Store, []byte) (plan.View, error)) error {
		s, err := open()
		if err != nil {
			return err
		}
		snapshot, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), planStdinLimit))
		if err != nil {
			return &plan.Error{Class: plan.ClassIOError, Detail: "read stdin; no plan file changed"}
		}
		v, err := store(s, snapshot)
		if err != nil {
			return err
		}
		if readback(cmd, v, nil) != nil {
			// The writer's error may carry paths; the stored result is what matters.
			return &plan.Error{Class: plan.ClassIOError, Detail: fmt.Sprintf("%s revision %d was stored; writing its readback failed; run show before writing again", v.ID, v.Revision)}
		}
		return nil
	}

	addCommand := addFlags(&cobra.Command{
		Use:   "add --actor <actor> --reason <reason> < plan.json",
		Short: "Add a plan from a complete JSON snapshot on stdin",
		Long: "Add a plan as revision 1 from one complete JSON snapshot on stdin (at most 128 KiB). Unknown or duplicate keys and trailing data are refused. It prints the stored revision.\n" +
			"--actor names who writes (attribution, not authentication); --reason says why. If the answer is lost or the result is unknown, run list before trying again.",
		Args: validate(0, "actor", "reason"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return write(cmd, func(s plan.Store, snapshot []byte) (plan.View, error) {
				return s.Add(snapshot, actor, reason)
			})
		},
	})
	addCommand.Flags().StringVar(&actor, "actor", "", "who writes, one line (required)")
	addCommand.Flags().StringVar(&reason, "reason", "", "why, one line (required)")

	updateCommand := addFlags(&cobra.Command{
		Use:   "update <PLAN-n> --revision <r> --actor <actor> --reason <reason> < plan.json",
		Short: "Store a complete JSON snapshot on stdin as the next revision",
		Long: "Store the snapshot as the next revision when --revision is the current revision. Otherwise plan_conflict is returned and nothing is written: read the plan again and decide; there is no merge or retry.\n" +
			"Only the latest snapshot is kept. Even an identical snapshot adds a history entry. If the result is unknown, run show before writing again.",
		Args: validate(1, "revision", "actor", "reason"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return write(cmd, func(s plan.Store, snapshot []byte) (plan.View, error) {
				return s.Update(args[0], revision, snapshot, actor, reason)
			})
		},
	})
	updateCommand.Flags().IntVar(&revision, "revision", 0, "current revision read with show (required)")
	updateCommand.Flags().StringVar(&actor, "actor", "", "who writes, one line (required)")
	updateCommand.Flags().StringVar(&reason, "reason", "", "why, one line (required)")

	var stepStatus, stepNext, resultAppend, attentionReason, attentionWho string
	var clearAttention bool
	stepCommand := &cobra.Command{Use: "step", Short: "Change one step of a plan"}
	command.AddCommand(stepCommand)
	stepSetCommand := &cobra.Command{
		Use:   "set <PLAN-n> <step-id> --actor <actor> --reason <reason> [--status <status>] [--next <text>] [--result-append <text>] [--attention-reason <text> --attention-who <text>] [--clear-attention]",
		Short: "Change the status, next action, result or attention of one step as the next revision",
		Long: "Read the latest plan, change only the named step and store the plan as the next revision with the same checks as update; waiting, blocked and unknown still require attention. No --revision is needed: reading, changing and writing happen under the plans lock, so changes to other steps made at the same time are kept.\n" +
			"At least one change is required. --result-append adds its text to the step's result on a new line and creates the result when there is none. --attention-reason and --attention-who replace the step's attention; --clear-attention removes it. To request a human answer for this step, use workflow input ask --plan PLAN-n/step.\n" +
			"The answer is the plan as show gives it, with the new revision. If the result is unknown, run show before writing again.",
		Example: "  ply plan step set PLAN-1 implement --project ply --actor ply-planner --reason 'Tester grønne' --status done --result-append 'Levert i abc1234'\n" +
			"  ply plan step set PLAN-1 review --project ply --actor ply-planner --reason 'Venter på review' --status waiting --attention-reason 'Kontroller endringen' --attention-who reviewer",
		Args: validate(2, "actor", "reason"),
		RunE: func(cmd *cobra.Command, args []string) error {
			change := plan.StepChange{ResultAppend: resultAppend, ClearAttention: clearAttention}
			if cmd.Flags().Changed("status") {
				change.Status = &stepStatus
			}
			if cmd.Flags().Changed("next") {
				change.NextAction = &stepNext
			}
			setReason, setWho := cmd.Flags().Changed("attention-reason"), cmd.Flags().Changed("attention-who")
			switch {
			case setReason != setWho:
				return planInvalidArguments("--attention-reason and --attention-who go together")
			case setReason:
				change.Attention = &plan.Attention{Reason: attentionReason, Who: attentionWho}
			}
			s, err := open()
			if err != nil {
				return err
			}
			v, err := s.SetStep(args[0], args[1], change, actor, reason)
			if err != nil {
				return err
			}
			if readback(cmd, v, nil) != nil {
				return &plan.Error{Class: plan.ClassIOError, Detail: fmt.Sprintf("%s revision %d was stored; writing its readback failed; run show before writing again", v.ID, v.Revision)}
			}
			return nil
		},
	}
	stepSetCommand.Flags().StringVar(&project, "project", "", "Project ID (default: the Project whose wrapper contains the current directory)")
	stepSetCommand.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	stepSetCommand.Flags().StringVar(&actor, "actor", "", "who writes, one line (required)")
	stepSetCommand.Flags().StringVar(&reason, "reason", "", "why, one line (required)")
	stepSetCommand.Flags().StringVar(&stepStatus, "status", "", "new step status: "+strings.Join(plan.Statuses, ", "))
	stepSetCommand.Flags().StringVar(&stepNext, "next", "", "new next action of the step")
	stepSetCommand.Flags().StringVar(&resultAppend, "result-append", "", "text added to the step's result on a new line")
	stepSetCommand.Flags().StringVar(&attentionReason, "attention-reason", "", "why someone must act (with --attention-who)")
	stepSetCommand.Flags().StringVar(&attentionWho, "attention-who", "", "who must act (with --attention-reason)")
	stepSetCommand.Flags().BoolVar(&clearAttention, "clear-attention", false, "remove the step's attention")
	stepCommand.AddCommand(stepSetCommand)

	showCommand := addFlags(&cobra.Command{
		Use:   "show <PLAN-n> [--revision <r>] [--details]",
		Short: "Show the latest revision of a plan",
		Long: "The text view is short: title, status, goal, summary, owner, next action, attention and the ordered steps with their next action and attention. --details adds scope, details, results, decisions, learning, dependencies and refs.\n" +
			"JSON holds the complete latest plan. waiting_questions lists unanswered cards linked to the plan or its steps. step_waiting_questions groups those linked to specific steps by step ID. A card linked to a removed step still counts toward the plan and is omitted from step_waiting_questions. Invalid entries in the question directory and unreadable cards that wait for an answer are listed under invalid. needs_human is true while at least one card waits. Only the latest revision can be shown.",
		Args: validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			v, err := s.Show(args[0], revision)
			if err != nil {
				return err
			}
			return readback(cmd, v, sharedExperience(resolved, planWords(v.Plan)))
		},
	})
	showCommand.Flags().IntVar(&revision, "revision", 0, "require the latest plan to have this revision")
	showCommand.Flags().BoolVar(&details, "details", false, "add scope, details, results, decisions, learning and refs to the text view")

	var projects []string
	listCommand := &cobra.Command{
		Use:   "list [--status <status>] [--ref <text>]...",
		Short: "List the latest revision of every plan, most recently updated first",
		Long: "Unreadable plans, invalid entries in the question directory and unreadable cards that wait for an answer are listed under invalid, also with --status and --ref. --ref matches refs on the plan or any step exactly; repeated values match when any one is present.\n" +
			"Text lines are <id> <status>/<selection> revision <n> <updated_at> <title>, with the next action below and a mark when a linked card waits for an answer. Each JSON item lists these card IDs in waiting_questions.\n" +
			"Repeat --project to list several Projects in the given order. JSON has projects instead of project a project_outcomes result for each Project, and project_id on every item and invalid entry. Text lines start with the Project ID.",
		Args: validate(0),
		RunE: func(cmd *cobra.Command, args []string) error {
			if problem := repeatedFlagProblem("project", projects); problem != "" {
				return planInvalidArguments(problem)
			}
			if len(projects) > 1 {
				rooted, err := rootedAt()
				if err != nil {
					return err
				}
				return listPlansOfProjects(cmd.OutOrStdout(), rooted, projects, status, refs, format)
			}
			project = strings.Join(projects, "")
			s, err := open()
			if err != nil {
				return err
			}
			result, invalid, err := listProjectPlans(s, resolved, workspaceRoot, status, refs)
			if err != nil {
				return err
			}
			if format == "json" {
				result.Invalid = append(result.Invalid, invalid...)
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string              `json:"kind"`
					SchemaVersion int                 `json:"schema_version"`
					Project       workspace.ProjectID `json:"project"`
					plan.ListResult
				}{planListKind, planSchemaVersion, resolved.ID, result})
			}
			var out strings.Builder
			out.WriteString(planListText(result))
			writeInvalidQuestions(&out, invalid)
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	}
	listCommand.Flags().StringArrayVar(&projects, "project", nil, "Project ID, repeatable (default: the Project whose wrapper contains the current directory)")
	addFlags(listCommand)
	listCommand.Flags().StringVar(&status, "status", "", "only plans with this status: "+strings.Join(plan.Statuses, ", "))
	listCommand.Flags().StringArrayVar(&refs, "ref", nil, "only plans with this exact ref on the plan or a step (repeatable; any match)")

	command.AddCommand(newPlanJournalCommand(&project, open))

	addFlags(&cobra.Command{
		Use:   "trace <PLAN-n>",
		Short: "Read the recorded workflow of a plan: revisions, linked Tasks and their journal events",
		Long: "A Task belongs to the plan when the latest plan link in its journal names it (goal register or task create with --plan). Records of ply plan journal have an empty task_id.\n" +
			"JSON is " + plantrace.Kind + ": the plan revisions, the linked Tasks with their plan step, and every event of their journals with actor, role, step, outcome and time, ordered by occurred, else recorded time. Nothing is interpreted.",
		Args: validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			trace, err := plantrace.Read(rooted, resolved.ID, s, args[0])
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), trace)
			}
			var out strings.Builder
			fmt.Fprintf(&out, "%s %s (%s): %d revisions, %d Tasks, %d events\n", trace.Plan.ID, trace.Plan.Title, trace.Plan.Status, len(trace.Plan.Revisions), len(trace.Tasks), len(trace.Events))
			for _, e := range trace.Events {
				when, who := "unknown", "unknown"
				if t := at(e.OccurredAt, e.RecordedAt); t != nil {
					when = *t
				}
				if e.ActorID != nil {
					who = *e.ActorID + "/" + *e.Role
				}
				fmt.Fprintf(&out, "%s %s %s %s: %s\n", when, e.TaskID, who, e.Type, e.Title)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	})

	addFlags(&cobra.Command{
		Use:   "history <PLAN-n>",
		Short: "List revision, time, actor and reason of every revision",
		Long:  "History lists metadata for every revision in ascending order. Only the latest plan is stored.",
		Args:  validate(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			s, err := open()
			if err != nil {
				return err
			}
			history, err := s.History(args[0])
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string              `json:"kind"`
					SchemaVersion int                 `json:"schema_version"`
					Project       workspace.ProjectID `json:"project"`
					ID            string              `json:"id"`
					Revisions     []plan.HistoryEntry `json:"revisions"`
				}{planHistoryKind, planSchemaVersion, resolved.ID, args[0], history})
			}
			var out strings.Builder
			for _, entry := range history {
				fmt.Fprintf(&out, "%d %s %s: %s\n", entry.Revision, entry.At, entry.Actor, entry.Reason)
			}
			_, err = io.WriteString(cmd.OutOrStdout(), out.String())
			return err
		},
	})
	return command
}

// resolvePlanProject maps Project lookup failures to fixed details without
// paths, as resolveAssignmentProject does.
func waitingPlanQuestions(project workspace.ProjectRecord, root string) (map[string][]string, []plan.InvalidFile) {
	dir, err := project.Data().Work()
	if err != nil {
		return nil, []plan.InvalidFile{{File: "questions", Error: "cannot resolve question inventory"}}
	}
	return humaninput.WaitingPlanQuestions(workspace.ProjectWork{Workspace: root, Project: project.ID, Dir: dir})
}

func listProjectPlans(s plan.Store, project workspace.ProjectRecord, root, status string, refs []string) (plan.ListResult, []plan.InvalidFile, error) {
	result, err := s.List(status, refs)
	if err != nil {
		return result, nil, err
	}
	waiting, invalid := waitingPlanQuestions(project, root)
	for i := range result.Items {
		item := &result.Items[i]
		if ids := waiting[item.ID]; len(ids) > 0 {
			item.WaitingQuestions, item.NeedsHuman = ids, true
		}
	}
	return result, invalid, nil
}

func listPlansOfProjects(out io.Writer, d workspace.Dependencies, projects []string, status string, refs []string, format string) error {
	records, root, err := workspace.ResolveDefinedProjectsWithRoot(d, projects)
	if err != nil {
		return err
	}
	type item struct {
		ProjectID workspace.ProjectID `json:"project_id"`
		plan.ListItem
	}
	type invalid struct {
		ProjectID workspace.ProjectID `json:"project_id"`
		plan.InvalidFile
	}
	items, invalidEntries := []item{}, []invalid{}
	var output strings.Builder
	outcomes := make([]workspace.ProjectOutcome, 0, len(records))
	for _, record := range records {
		directory, err := record.Data().Plans()
		var result plan.ListResult
		var questionErrors []plan.InvalidFile
		if err == nil {
			result, questionErrors, err = listProjectPlans(plan.Open(directory), record, root, status, refs)
		}
		var code string
		if typed, ok := errors.AsType[*plan.Error](err); ok {
			code = typed.Class
		}
		outcomes = append(outcomes, workspace.NewProjectOutcome(record.ID, code, err))
		if err != nil {
			var invalidArguments *plan.Error
			if errors.As(err, &invalidArguments) && invalidArguments.Class == plan.ClassInvalidArguments {
				return err
			}
			result = plan.ListResult{Invalid: []plan.InvalidFile{{Error: err.Error()}}}
		}
		for _, v := range result.Items {
			items = append(items, item{record.ID, v})
		}
		if format == "text" {
			var listing strings.Builder
			listing.WriteString(planListText(result))
			writeInvalidQuestions(&listing, questionErrors)
			writeProjectListText(&output, record.ID, listing.String())
		}
		for _, entry := range append(result.Invalid, questionErrors...) {
			invalidEntries = append(invalidEntries, invalid{record.ID, entry})
		}
	}
	if format == "json" {
		return writeAssignmentJSON(out, struct {
			Kind            string                     `json:"kind"`
			SchemaVersion   int                        `json:"schema_version"`
			Projects        []string                   `json:"projects"`
			ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes"`
			Items           []item                     `json:"items"`
			Invalid         []invalid                  `json:"invalid"`
		}{planListKind, planSchemaVersion, projects, outcomes, items, invalidEntries})
	}
	_, err = io.WriteString(out, output.String())
	return err
}

func resolvePlanProject(d workspace.Dependencies, value string) (workspace.ProjectRecord, string, error) {
	project, root, err := workspace.ResolveDefinedProjectWithRoot(d, workspace.ProjectID(value))
	if err == nil {
		return project, root, nil
	}
	var projectError *workspace.ProjectError
	if !errors.As(err, &projectError) {
		return workspace.ProjectRecord{}, "", &plan.Error{Class: plan.ClassIOError, Detail: "could not resolve the project"}
	}
	return workspace.ProjectRecord{}, "", assignmentProjectError(value, err)
}

// planWords is the text of p that shared experience is looked up from: the
// title, goal, scope and step titles. Status text that changes with every
// revision is left out. A plan has no repository.
func planWords(p plan.Plan) string {
	parts := []string{p.Title, p.Goal, p.Scope}
	for _, step := range p.Steps {
		parts = append(parts, step.Title)
	}
	return strings.Join(parts, "\n")
}

func planText(v plan.View, details bool) string {
	var out strings.Builder
	p := v.Plan
	fmt.Fprintf(&out, "%s %s\n", v.ID, p.Title)
	fmt.Fprintf(&out, "status: %s (%s)\n", p.Status, p.Selection)
	writeField(&out, "", "goal", p.Goal)
	writeField(&out, "", "summary", p.Summary)
	fmt.Fprintf(&out, "owner: %s; revision %d, updated %s by %s (created %s)\n", p.Owner, v.Revision, v.UpdatedAt, v.Actor, v.CreatedAt)
	writeField(&out, "", "next", p.NextAction)
	writeAttention(&out, "", p.Attention)
	if v.NeedsHuman {
		out.WriteString("needs human: yes\n")
	}
	if details {
		writeField(&out, "", "scope", p.Scope)
		writeField(&out, "", "details", p.Details)
		writeList(&out, "decisions", p.Decisions)
		writeField(&out, "", "learning", p.Learning)
		writeField(&out, "", "refs", strings.Join(p.Refs, ", "))
	}
	progress := v.Progress
	fmt.Fprintf(&out, "steps (%d: %d planned, %d active, %d waiting, %d blocked, %d done, %d unknown):\n",
		progress.Total, progress.Planned, progress.Active, progress.Waiting, progress.Blocked, progress.Done, progress.Unknown)
	for i, step := range p.Steps {
		fmt.Fprintf(&out, "  %d. [%s] %s: %s (owner %s)\n", i+1, step.Status, step.ID, step.Title, step.Owner)
		writeField(&out, "     ", "next", step.NextAction)
		writeAttention(&out, "     ", step.Attention)
		if details {
			writeField(&out, "     ", "outcome", step.Outcome)
			writeField(&out, "     ", "result", step.Result)
			writeField(&out, "     ", "depends on", strings.Join(step.DependsOn, ", "))
			writeField(&out, "     ", "refs", strings.Join(step.Refs, ", "))
		}
	}
	return out.String()
}

// writeField writes a non-empty value, indenting its further lines.
func writeField(out *strings.Builder, indent, name, value string) {
	if value == "" {
		return
	}
	value = strings.ReplaceAll(strings.TrimRight(value, "\n"), "\n", "\n"+indent+"  ")
	fmt.Fprintf(out, "%s%s: %s\n", indent, name, value)
}

func writeList(out *strings.Builder, name string, values []string) {
	if len(values) == 0 {
		return
	}
	fmt.Fprintf(out, "%s:\n", name)
	for _, value := range values {
		writeField(out, "  ", "-", value)
	}
}

func writeAttention(out *strings.Builder, indent string, a *plan.Attention) {
	if a == nil {
		return
	}
	writeField(out, indent, "attention", fmt.Sprintf("%s (who: %s)", a.Reason, a.Who))
}

func planListText(result plan.ListResult) string {
	var out strings.Builder
	if len(result.Items) == 0 {
		out.WriteString("no plans\n")
	}
	for _, item := range result.Items {
		mark := ""
		if item.NeedsHuman {
			mark = " [needs human]"
		}
		fmt.Fprintf(&out, "%s %s/%s revision %d %s %s%s\n", item.ID, item.Status, item.Selection, item.Revision, item.UpdatedAt, item.Title, mark)
		writeField(&out, "  ", "next", item.NextAction)
	}
	for _, invalid := range result.Invalid {
		fmt.Fprintf(&out, "warning: invalid plan file %s: %s\n", invalid.File, invalid.Error)
	}
	return out.String()
}

func writeInvalidQuestions(out *strings.Builder, invalid []plan.InvalidFile) {
	for _, f := range invalid {
		fmt.Fprintf(out, "warning: invalid question file %s: %s\n", f.File, f.Error)
	}
}

// at is the first of the times that is known.
func at(times ...*string) *string {
	for _, t := range times {
		if t != nil {
			return t
		}
	}
	return nil
}

func planInvalidArguments(detail string) error {
	return &plan.Error{Class: plan.ClassInvalidArguments, Detail: detail}
}

func init() {
	RootCmd.AddCommand(newPlanCommand(workspace.SystemDependencies()))
}
