package cmd

import (
	"fmt"
	"io"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	agentPlanKind = "PlyAgentPlan@1"
	// agentPlanEnv gives an agent Ply starts its plan as <project>:PLAN-<n>.
	agentPlanEnv = "PLY_AGENT_PLAN"
)

// newAgentPlanCommand is ply agent plan: set and clear the plan of this
// session's post.
func newAgentPlanCommand(d agentRegisterDependencies) *cobra.Command {
	var format string
	command := &cobra.Command{
		Use:   "plan",
		Short: "Set or clear the plan this agent works on now",
		Long: "The plan is a field of this session's post in the register (see ply agent hello), shown as plan in ply agent list:\n" +
			"{\"project\": \"<project-id>\", \"id\": \"PLAN-<n>\"}, or null. The session comes from CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID;\n" +
			"without a post, run ply agent hello first. set and clear change only the plan; registered_at and every other field stay.\n" +
			"A planner sets its plan when it starts and when it chooses or changes work. Ply never derives the plan from a plan's owner\n" +
			"or from an earlier session, and never checks it again: a plan that is later done or removed stays until the agent changes it.",
		Example: "  ply agent plan set PLAN-391\n  ply agent plan set agents:PLAN-1\n  ply agent plan clear",
		Args:    cobra.NoArgs,
		RunE:    func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}
	write := func(cmd *cobra.Command, r agentregister.Record) error {
		if format == "json" {
			return writeAssignmentJSON(cmd.OutOrStdout(), struct {
				Kind          string              `json:"kind"`
				SchemaVersion int                 `json:"schema_version"`
				Actor         string              `json:"actor"`
				Name          string              `json:"name"`
				Plan          *agentregister.Plan `json:"plan"`
			}{agentPlanKind, agentRegisterSchemaVersion, r.Actor, r.Name, r.Plan})
		}
		shown := "-"
		if r.Plan != nil {
			shown = r.Plan.String()
		}
		_, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s plan %s\n", r.Name, r.Actor, shown)
		return err
	}
	run := func(cmd *cobra.Command, value *string) error {
		if format != "text" && format != "json" {
			return agentRegisterInvalidArguments("--format must be text or json")
		}
		provider, session, err := agentSession()
		if err != nil {
			return err
		}
		actor := provider + ":" + session
		store, err := d.store()
		if err != nil {
			return err
		}
		var chosen *agentregister.Plan
		// The Project a bare ID was read in, which the post must still have.
		readIn := ""
		if value != nil {
			post, err := agentPost(store, actor)
			if err != nil {
				return err
			}
			p, ok := agentregister.ParsePlan(*value, post.Project)
			if !ok {
				return agentRegisterInvalidArguments("plan must be PLAN-<n> of the post's project or <project>:PLAN-<n>")
			}
			if err = agentPlanExists(d.workspace, p); err != nil {
				return err
			}
			chosen = &p
			if !strings.Contains(*value, ":") {
				readIn = post.Project
			}
		}
		r, err := store.SetPlan(actor, chosen, readIn)
		if err != nil {
			return err
		}
		return write(cmd, r)
	}
	flagError := func(*cobra.Command, error) error { return agentRegisterInvalidArguments("invalid flag") }
	set := &cobra.Command{
		Use:   "set [<project>:]PLAN-<n>",
		Short: "Set the plan of this session's post",
		Long:  "A bare PLAN-<n> is a plan of the post's project. The plan must exist (as ply plan show finds it), or nothing is written.",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return agentRegisterInvalidArguments(fmt.Sprintf("expected 1 positional argument, got %d", len(args)))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return run(cmd, &args[0]) },
	}
	clearCommand := &cobra.Command{
		Use:   "clear",
		Short: "Clear the plan of this session's post",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return agentRegisterInvalidArguments(fmt.Sprintf("expected no positional arguments, got %d", len(args)))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error { return run(cmd, nil) },
	}
	for _, c := range []*cobra.Command{set, clearCommand} {
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
		// Flag errors from pflag repeat the raw input, so only a fixed detail is kept.
		c.SetFlagErrorFunc(flagError)
		command.AddCommand(c)
	}
	return command
}

// agentPost is the post of actor; without one the error says to run hello.
func agentPost(store agentregister.Store, actor string) (agentregister.Record, error) {
	records, _, err := store.List()
	if err != nil {
		return agentregister.Record{}, err
	}
	for _, r := range records {
		if r.Actor == actor {
			return r, nil
		}
	}
	return agentregister.Record{}, agentRegisterInvalidArguments("this session has no post; run ply agent hello first")
}

// agentPlanExists reports an error when p is not a plan of its Project.
func agentPlanExists(d workspace.Dependencies, p agentregister.Plan) error {
	project, err := resolvePlanProject(d, p.Project)
	if err != nil {
		return err
	}
	directory, err := project.Data().Plans()
	if err != nil {
		return err
	}
	_, err = plan.Open(directory).Show(p.ID, 0)
	return err
}

// assignmentPlan is the first ref of Assignment id in project that names a
// plan, PLAN-<n> of project or <project>:PLAN-<n>, when that plan exists.
// found is false when no ref names a plan.
func assignmentPlan(d workspace.Dependencies, project, id string) (p agentregister.Plan, found bool, err error) {
	resolved, err := resolveAssignmentProject(d, project)
	if err != nil {
		return p, false, err
	}
	directory, err := resolved.Data().Assignments()
	if err != nil {
		return p, false, err
	}
	a, err := assignment.Open(directory).Read(id)
	if err != nil {
		return p, false, err
	}
	for _, ref := range a.Refs {
		if p, ok := agentregister.ParsePlan(ref, project); ok {
			return p, true, agentPlanExists(d, p)
		}
	}
	return p, false, nil
}

// assignmentPlanEnv gives the agent of Assignment id its plan, or nothing
// with one warning when the Assignment or its plan cannot be read.
func assignmentPlanEnv(stderr io.Writer, d workspace.Dependencies, project, id string) []string {
	p, found, err := assignmentPlan(d, project, id)
	if err != nil {
		fmt.Fprintf(stderr, "Warning: %s gives the agent no plan: %v\n", id, err)
		return nil
	}
	if !found {
		return nil
	}
	return []string{agentPlanEnv + "=" + p.String()}
}
