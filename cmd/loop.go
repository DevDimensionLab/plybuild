package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const loopRunHelp = `Run one enabled job now. The trigger records why the job ran.
One run costs one agent execution and uses the provider's quota. Ply passes the
prompt on stdin in the job's cwd and stops the process group at max_duration.

A job with repo, base_ref and worktree_parent (and an empty cwd) runs on its own
branch. Ply creates an Epic <job>-<YYYYMMDD> (or -2, -3 the same day) from
base_ref, in worktree_parent/<epic>, reads prompt_file from that worktree and
runs the agent there. The agent may commit; base_ref must not move. After the
agent Ply checks that base_ref is unchanged, that head is base_ref or a
descendant of it and that the worktree is clean (base_changed,
head_not_on_base, worktree_dirty). Without a commit Ply discards the Epic.
Otherwise it stays until the owner runs ply workspace epic integrate --apply or
ply workspace epic discard --apply; until then the job is skipped (status
skipped, pending_review). The run's worktree field records repo, branch, base
and head.

Environment for the agent
  PLY_LOOP_RUN_ID is the ID of this run.
  PLY_LOOP_LAST_OK_AT is the ended_at of the previous successful run, or empty.
  PLY_LOOP_EPIC is the Epic of this run, for a job with a worktree.

The last nonempty line of the answer must be this JSON receipt:
  {"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Open items","value":3}]}
backlog_items lists IDs that exist in this project's backlog. since is the
RFC 3339 starting timestamp used by the agent, or null.
counts is optional and preserves the order of up to 32 entries, each with a
one-line label of 1 to 100 characters and a nonnegative integer value.

Exit 0 means the run finished with status ok.`

type loopJobList struct {
	Kind          string          `json:"kind"`
	SchemaVersion int             `json:"schema_version"`
	Heartbeat     *loop.Heartbeat `json:"heartbeat"`
	Jobs          []loop.JobView  `json:"jobs"`
}

const loopJobListHelp = `List jobs across workspace projects, or in one with --project.

heartbeat is the last time a caller passed --heartbeat, with that caller's
process ID (pid, null when unknown), or null. Only the scheduler (plyloop)
passes --heartbeat; Ply stores one heartbeat per machine and does not judge
whether the scheduler is alive. A list without --heartbeat writes nothing.`

func newLoopJobListCommand(d workspace.Dependencies) *cobra.Command {
	var heartbeat bool
	command := loopLeaf("list", "List jobs across workspace projects", 0, false, func(_ *cobra.Command, _ []string, id string) (any, error) {
		return listLoopJobs(d, id, heartbeat)
	})
	command.Long = loopJobListHelp
	command.Flags().BoolVar(&heartbeat, "heartbeat", false, "record that the scheduler is alive (plyloop only)")
	return command
}

type loopRunList struct {
	Kind          string     `json:"kind"`
	SchemaVersion int        `json:"schema_version"`
	Runs          []loop.Run `json:"runs"`
}

type loopJobRemoval struct {
	ID string `json:"id"`
}

type loopAction func(*cobra.Command, []string, string) (any, error)

func newLoopCommand(d workspace.Dependencies) *cobra.Command {
	parent := &cobra.Command{
		Use: "loop", Short: "Manage project jobs and run agents on demand",
		Args:              cobra.NoArgs,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
		RunE:              func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	jobs := &cobra.Command{
		Use: "job", Short: "Manage project jobs",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	parent.AddCommand(jobs)
	work := taskwork.SystemDependencies()
	var worktrees loopWorktrees
	open := func(id string) (loop.Store, error) {
		project, err := workspace.ResolveDefinedProject(d, workspace.ProjectID(id))
		if err != nil {
			return loop.Store{}, err
		}
		worktrees = loopWorktrees{d: work, project: project.ID}
		store, err := loop.Open(string(project.ID), project.Data())
		return store.WithWorktrees(worktrees), err
	}
	withStore := func(action func(*cobra.Command, []string, loop.Store) (any, error)) loopAction {
		return func(cmd *cobra.Command, args []string, id string) (any, error) {
			store, err := open(id)
			if err != nil {
				return nil, err
			}
			return action(cmd, args, store)
		}
	}
	decodeJob := func(cmd *cobra.Command) (loop.Job, error) {
		job, err := loop.DecodeJob(cmd.InOrStdin())
		if err != nil {
			return job, err
		}
		return job, worktrees.checkJob(job)
	}

	jobs.AddCommand(
		loopLeaf("add", "Add a job from JSON on stdin", 0, true, withStore(func(cmd *cobra.Command, _ []string, store loop.Store) (any, error) {
			job, err := decodeJob(cmd)
			if err != nil {
				return nil, err
			}
			return store.Add(job)
		})),
		loopLeaf("update <id>", "Replace a job from JSON on stdin", 1, true, withStore(func(cmd *cobra.Command, args []string, store loop.Store) (any, error) {
			job, err := decodeJob(cmd)
			if err != nil {
				return nil, err
			}
			return store.Update(args[0], job)
		})),
		loopLeaf("show <id>", "Show one job", 1, true, withStore(func(_ *cobra.Command, args []string, store loop.Store) (any, error) {
			return store.Show(args[0])
		})),
		loopLeaf("remove <id>", "Remove a job and keep its run history", 1, true, withStore(func(_ *cobra.Command, args []string, store loop.Store) (any, error) {
			return loopJobRemoval{args[0]}, store.Remove(args[0])
		})),
		loopLeaf("request-run <id>", "Record a request to run a job", 1, true, withStore(func(_ *cobra.Command, args []string, store loop.Store) (any, error) {
			return store.RequestRun(args[0])
		})),
		newLoopJobListCommand(d),
	)
	var trigger string
	run := loopLeaf("run <id>", "Run one job and wait for its result", 1, true, withStore(func(cmd *cobra.Command, args []string, store loop.Store) (any, error) {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		result, err := store.Run(ctx, args[0], trigger)
		if result.ID == "" {
			return nil, err
		}
		return result, err
	}))
	run.Long = loopRunHelp
	run.Flags().StringVar(&trigger, "trigger", "", "why to run the job (schedule or manual)")
	parent.AddCommand(run)

	var jobID string
	var limit int
	runs := loopLeaf("runs", "List recent runs, newest first", 0, false, func(_ *cobra.Command, _ []string, id string) (any, error) {
		return listLoopRuns(d, id, jobID, limit)
	})
	runs.Flags().StringVar(&jobID, "job", "", "only runs of this job ID")
	runs.Flags().IntVar(&limit, "limit", loop.DefaultLimit, "maximum number of runs (1–200)")
	parent.AddCommand(runs)
	return parent
}

func loopLeaf(use, short string, positional int, projectRequired bool, action loopAction) *cobra.Command {
	var id, format string
	command := &cobra.Command{
		Use: use, Short: short,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.ExactArgs(positional)(cmd, args); err != nil {
				return err
			}
			if projectRequired && id == "" {
				return errors.New("--project is required")
			}
			if format != "text" && format != "json" {
				return errors.New("--format must be text or json")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			value, err := action(cmd, args, id)
			if _, run := value.(loop.Run); err != nil && !run {
				var failure *loop.Error
				if format != "json" || !errors.As(err, &failure) {
					return err
				}
				value = struct {
					Error *loop.Error `json:"error"`
				}{failure}
			}
			out := cmd.OutOrStdout()
			if format == "json" {
				return errors.Join(err, json.NewEncoder(out).Encode(value))
			}
			return errors.Join(err, writeLoopText(out, value))
		},
	}
	command.Flags().StringVar(&id, "project", "", "project ID")
	command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return command
}

func listLoopJobs(d workspace.Dependencies, only string, heartbeat bool) (loopJobList, error) {
	result := loopJobList{Kind: loop.JobListKind, SchemaVersion: 1, Jobs: []loop.JobView{}}
	var err error
	if heartbeat {
		result.Heartbeat, err = loop.WriteHeartbeat(time.Now(), os.Getppid())
	} else {
		result.Heartbeat, err = loop.ReadHeartbeat()
	}
	if err != nil {
		return result, err
	}
	projects, err := dataUsageProjects(d, only)
	if err != nil {
		return result, err
	}
	for _, project := range projects {
		store, err := loop.Open(string(project.ID), project.Data())
		if err != nil {
			return result, err
		}
		jobs, err := store.Jobs()
		if err != nil {
			return result, err
		}
		result.Jobs = append(result.Jobs, jobs...)
	}
	return result, nil
}

func listLoopRuns(d workspace.Dependencies, only, id string, limit int) (loopRunList, error) {
	result := loopRunList{Kind: loop.RunListKind, SchemaVersion: 1, Runs: []loop.Run{}}
	if limit < 1 || limit > loop.MaxLimit {
		return result, fmt.Errorf("--limit must be between 1 and %d", loop.MaxLimit)
	}
	if id != "" {
		if err := loop.ValidateJobID(id); err != nil {
			return result, err
		}
	}
	projects, err := dataUsageProjects(d, only)
	if err != nil {
		return result, err
	}
	for _, project := range projects {
		store, err := loop.Open(string(project.ID), project.Data())
		if err != nil {
			return result, err
		}
		runs, err := store.Runs(id, limit)
		if err != nil {
			return result, err
		}
		result.Runs = append(result.Runs, runs...)
	}
	loop.SortRuns(result.Runs)
	result.Runs = result.Runs[:min(limit, len(result.Runs))]
	return result, nil
}

func writeLoopText(out io.Writer, value any) error {
	switch result := value.(type) {
	case loop.Job:
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(data))
		return err
	case loopJobList:
		for _, row := range result.Jobs {
			if _, err := fmt.Fprintf(out, "%s %s %s\n", row.Project, row.ID, row.Title); err != nil {
				return err
			}
		}
	case loop.Run:
		_, err := fmt.Fprintf(out, "%s %s %s %s %s\n", result.StartedAt.Format("2006-01-02T15:04:05Z07:00"), result.Project, result.Job, result.ID, result.Status)
		return err
	case loopRunList:
		for _, row := range result.Runs {
			if err := writeLoopText(out, row); err != nil {
				return err
			}
		}
	case loopJobRemoval:
		_, err := fmt.Fprintf(out, "Removed %s\n", result.ID)
		return err
	}
	return nil
}

func init() {
	RootCmd.AddCommand(newLoopCommand(workspace.SystemDependencies()))
}
