package cmd

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/taskactor"
	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func newWorkspaceTaskGoalCommand(d taskwork.Dependencies) *cobra.Command {
	goal := &cobra.Command{Use: "goal", Short: "Register supplied first Goals without constructing native envelopes"}
	var in taskwork.FirstGoalInput
	var project, repo, epic, task, document, format, confirmation, provider, model, effort, planID, planStep, actor, role string
	var additional []string
	var apply bool
	c := &cobra.Command{Use: "register TASK_ID", Short: "Preview or publish a supplied first Goal and append its exact queue reference", Long: "Supply an explicit title, objective, observable criteria, registered target; supplied UTF-8 documents are optional. --provider, --model and --effort are all required. Provider defaults are never used. Preview is read-only. Apply with its confirmation publishes the first Goal and appends its exact queue reference. An existing Task keeps its identity and current Problem. A new Task or an unused Task without a Problem gets an initial Problem. Unrelated queue entries are preserved. Identical retries recover native publications; changed real inputs conflict. Registration never starts an agent or creates a worktree. Choose subsequent operations explicitly.", Example: "  ply workspace task goal register explain-errors --spec explain-errors-v1 --title 'Explain errors' --objective 'Make failures actionable' --criterion 'Invalid input names the missing choice' --project ply --repo ply --epic workflow --provider codex --model gpt-6.2-astra --effort high --format json\n  # Repeat the same flags with --apply --confirmation <preview confirmation>", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
		if e := validateWorkFormat(format); e != nil {
			return e
		}
		if role != taskactor.RoleDeveloper && role != taskactor.RoleReviewer {
			return workspace.WorkInvalidArguments("--role must be developer or reviewer")
		}
		task = args[0]
		in.TaskID = taskwork.TaskID(task)
		in.Target = taskwork.QueueTargetInput{ProjectID: workspace.ProjectID(project), RepoID: workspace.RepoID(repo), EpicID: taskwork.EpicID(epic)}
		if c.Flags().Changed("document") {
			in.Documents = []taskwork.GoalDocumentInput{{ID: "spec", Locator: document}}
		}
		for _, doc := range additional {
			id, path, ok := strings.Cut(doc, "=")
			if !ok {
				return workspace.WorkInvalidArguments("--extra-document requires id=/absolute/path")
			}
			in.Documents = append(in.Documents, taskwork.GoalDocumentInput{ID: id, Locator: path})
		}
		in.Executor = taskwork.TaskExecutorAssignment{Provider: &provider, Model: &model, Effort: &effort}
		link, err := taskPlanLink(d, workspace.ProjectID(project), planID, planStep, in.Title)
		if err != nil {
			return err
		}
		out, err := taskwork.RegisterFirstGoal(d, in, apply, confirmation)
		if err != nil {
			return err
		}
		if apply && out.Applied {
			records := []taskjournal.PlyAction{{Operation: "goal_register", Refs: map[string]string{"spec_id": out.Goal.SpecID, "spec_revision": fmt.Sprint(out.Goal.Spec.Revision), "role": role}}}
			if link != nil {
				records = append(records, *link)
			}
			if err := recordPly(d, task, namedActor(actor), "the Goal is registered", records...); err != nil {
				return err
			}
		}
		if format == "json" {
			return json.NewEncoder(c.OutOrStdout()).Encode(out)
		} else if out.Kind != "" {
			fmt.Fprintf(c.OutOrStdout(), "Task: %s; Goal: %s@%d %s\nPhase: %s; registered: %t; queue revision: %d\nReturn: %s at %s\nConfirmation: %s\nNo execution started.\n", out.TaskID, out.Goal.SpecID, out.Goal.Spec.Revision, out.Goal.Spec.ManifestSHA256, out.Phase, out.Applied, out.Queue.Revision, out.Target.ParentRef, out.Target.ParentLocator, out.Confirmation)
			if out.Problem != nil {
				fmt.Fprintf(c.OutOrStdout(), "Problem: revision %d %s\n", out.Problem.Revision, out.Problem.ManifestSHA256)
			} else if out.Phase == "preview" {
				fmt.Fprintf(c.OutOrStdout(), "Effect: %s\n", out.Effects[0])
			}
			for _, src := range out.Sources {
				fmt.Fprintf(c.OutOrStdout(), "Source: %s %s (%s, %d bytes)\n", src.ID, src.Locator, src.SHA256, src.SizeBytes)
			}
		}
		return nil
	}}
	c.Flags().StringVar(&in.SpecID, "spec", "", "explicit fresh Spec ID")
	c.Flags().StringVar(&document, "document", "", "optional primary supplied UTF-8 Spec document (absolute physical path)")
	c.Flags().StringArrayVar(&additional, "extra-document", nil, "additional supplied design input as id=/absolute/path (repeatable)")
	c.Flags().StringVar(&in.Title, "title", "", "supplied product title")
	c.Flags().StringVar(&in.Objective, "objective", "", "supplied product objective")
	c.Flags().StringArrayVar(&in.Criteria, "criterion", nil, "observable acceptance criterion (repeatable; no Markdown inference)")
	c.Flags().StringArrayVar(&in.Constraints, "constraint", nil, "supplied constraint (repeatable)")
	c.Flags().StringVar(&project, "project", "", "explicit registered Project")
	c.Flags().StringVar(&repo, "repo", "", "explicit registered repository")
	c.Flags().StringVar(&epic, "epic", "", "explicit registered Epic")
	c.Flags().StringVar(&provider, "provider", "", "required native provider (codex or claude)")
	c.Flags().StringVar(&model, "model", "", "required native model")
	c.Flags().StringVar(&effort, "effort", "", "required native effort")
	c.Flags().BoolVar(&apply, "apply", false, "publish and append only after exact preview confirmation")
	c.Flags().StringVar(&confirmation, "confirmation", "", "exact preview confirmation")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	c.Flags().StringVar(&planID, "plan", "", "PLAN-<n> of the Project the Task belongs to, recorded in the Task journal")
	c.Flags().StringVar(&planStep, "plan-step", "", "step ID of --plan the Task carries")
	c.Flags().StringVar(&actor, "actor", "", "who registers, recorded in the Task journal (default: PLY_ACTOR, else the owner of the Task's plan)")
	c.Flags().StringVar(&role, "role", taskactor.RoleDeveloper, "the role the Task's agent works in, developer or reviewer; its journal steps get it")
	setWorkFlagErrors(c)
	goal.AddCommand(c)
	return goal
}
