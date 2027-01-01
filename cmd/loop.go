package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentretire"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const loopRunHelp = `Run one enabled job now. --trigger schedule|manual is required and records why the job ran.
One model job run costs one agent execution and uses the provider's quota. Ply passes the
prompt on stdin in the job's cwd and stops the process group at max_duration.
When a headless job exits, Ply retires its registered sessions after checking Herdr
and preserving their conversation metadata and messages.

A ply job runs in the workspace root and executes this Ply binary with args and
PLY_LOOP_RUN_ID. It uses no model or shell. Exit 0 gives status ok, with the
command's receipt as result when it writes one (see below). A nonzero exit gives
command_failed with the last stderr line. max_duration bounds the process group.

A failed model or ply run sends its owner a message unless waking is off for
the plan agent or an earlier failure message for this job and owner is unfinished.
delivery records the attempt.

A wake job checks whether to compact its owner or send a message about available work.
It starts no agent.
At each scheduled or manual run, Ply checks these conditions in order:
  1. Exactly one live session is registered with the owner's name.
  2. Herdr reports that session as idle or done (otherwise owner_not_idle,
     described with the state Herdr shows).
     While the owner's unexpired Ply status post is done and was reported at
     most 15 minutes ago, an owner_not_idle run has outcome wake_renewed and
     requests the job again.
  3. Ply checks today's compaction preparation in Europe/Oslo. An unfinished
     preparation gives compact_preparation_pending. When it is done and
     compaction is still due, Ply tries to compact the owner. If no preparation
     exists today and the owner has a registered repo, Ply sends one at 40%
     context use, or at 20% after 30 minutes with the same Ply status post.
     When one of the owner's backlog items that an Epic named was set done
     after the owner's latest compacted attempt in ply agent compact log,
     Ply sends a new preparation and compacts the owner at any context use;
     only a preparation made after that item was set done counts.
     Context is read as in ply agent list. A new preparation is checked for up to four minutes in the same run.
     Once it is done, Ply compacts when Herdr no longer shows the owner
     working, at the latest when no further poll fits in the four minutes.
     The run outcome is compact_prepared if it is still pending; such a run
     sends no backlog message. When compaction succeeded, the run outcome is
     compacted and the run continues with step 4.
  4. No unfinished work message from this job remains in the owner's Project.
  5. A loop Epic for the same owner in the wake job's Project awaits review,
     or the owner has a next item in the owner's queue of its Project: the
     first of its items there that waits neither on an unanswered question nor
     on an open backlog item (ply backlog queue list). The backlog message
     names that item in its text and as a ref. For each pending Epic, the
     message includes its repo, target ref, target commit and Epic commit when
     recorded, and asks the owner to check the preview before using --apply.
     Without a pending Epic, the reason is backlog_in_work when active Epics
     name two queued items of the owner that wait on no question to the
     owner, the most it can have in work, also when the queue has more items.
     With one in work the owner is woken for its next item.
     Otherwise, with no next item, the reason is backlog_waiting_on_owner
     when the owner has items in the queue, which then all wait, and
     otherwise no_backlog_item. An unreadable backlog item file
     that may hold a queued item of the owner fails the run with wake_failed
     and the file's name.
  6. The machine is not busy: load_percent 1m at most 100 and memory_pressure
     not warn or critical, as ply machine status reads them (otherwise
     machine_busy). When the job's runs have been only machine_busy for at
     least one hour, Ply sends anyway and flags the run machine_busy_override.
     When the status cannot be read, Ply sends and writes a warning on stderr.
The first unmet condition gives a skipped run with the reason in error.code.
After a delivery attempt, delivery records the outcome, reason and Assignment ID.
For a work message, only delivered is ok.
A backlog message's run also records result, a PlyLoopResult@1 with since null
whose backlog_items is the owner's next item in the queue at the time of the
decision. Every other wake run has result null.

The schedule says when a job is due. A due job runs the next time the clock calls run.

The wake object on the run and in job show/list reports consecutive_skips,
first_skipped_at and flag_reasons. A run skipped with no_backlog_item,
backlog_waiting_on_owner, backlog_in_work or machine_busy ends the skip streak,
and so does backlog_not_actionable on runs from before the owner's queue.
A skipped run right after a wake_renewed run does not count in the streak.
The flag reasons are message_not_taken (delivered
at least one hour ago and never taken), delivery_failed (the most recent
delivery was not_delivered or unknown) and, on the run only,
machine_busy_override. An empty list means no flags.
Ply checks message state at run time.

A model job with repo, base_ref and worktree_parent (and an empty cwd) runs on its own
branch. Ply creates an Epic <job>-<YYYYMMDD> (or -2, -3 the same day) from
base_ref, in worktree_parent/<epic>, reads prompt_file from that worktree and
runs the agent there. The agent may commit; base_ref must not move. After the
agent Ply checks that base_ref is unchanged, that head is base_ref or a
descendant of it and that the worktree is clean (base_changed,
head_not_on_base, worktree_dirty). Without a commit Ply discards the Epic.
Otherwise it stays until the owner runs ply workspace epic integrate --apply or
ply workspace epic discard --apply; until then the job is skipped (status
skipped, pending_review). A worktree run that leaves an Epic awaiting review
requests the owner's wake job in the same Project when one exists. A request
failure prints a warning on stderr. The run's worktree field records repo,
branch, base and head.

Environment for a model job
  PLY_LOOP_RUN_ID is the ID of this run.
  PLY_LOOP_LAST_OK_AT is the ended_at of the previous successful run, or empty.
  PLY_LOOP_EPIC is the Epic of this run, for a job with a worktree.

The last nonempty line of a model job answer must be this JSON receipt:
  {"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Open items","value":3}]}
backlog_items lists IDs that exist in this project's backlog. since is the
RFC 3339 starting timestamp used by the agent, or null.
counts is optional and preserves the order of up to 32 entries, each with a
one-line label of 1 to 100 characters, a nonnegative integer value and an
optional effect: created, changed, removed or read.

A ply job's command gets PLY_LOOP_RUN_ID and PLY_LOOP_RESULT, the path of a
file for its receipt. When the command exits 0 and has written a PlyLoopResult@1
receipt of at most 64 KiB to that file, the run records it as result, read as a
model job's receipt is; without the file, result is null. Ply never reads the
command's stdout. agent message deliver --pending, workspace commit, workspace
clean and quota reserve alert write such a receipt when PLY_LOOP_RESULT is set.
Ply removes PLY_LOOP_RESULT from its environment at start, so a process the
command starts, also another ply command, does not inherit it.

Exit 0 means the run finished with status ok.`

type loopJobList struct {
	Kind          string          `json:"kind"`
	SchemaVersion int             `json:"schema_version"`
	Heartbeat     *loop.Heartbeat `json:"heartbeat"`
	Jobs          []loop.JobView  `json:"jobs"`
}

const loopJobListHelp = `List jobs across workspace projects, or in one with --project.

Use --owner NAME to list jobs owned by that agent. Wake jobs
include the skip count, first skip and flag reasons in wake.
A wake job stored with title or text has an error on its row. Replace it with
ply loop job update using job JSON without title or text.

heartbeat is the last time a caller passed --heartbeat, with that caller's
process ID (pid, null when unknown) and the IANA name of its time zone
(time_zone, null in a heartbeat stored before the field existed), or null. Only the scheduler (plyloop)
passes --heartbeat; Ply stores one heartbeat per machine and does not judge
whether the scheduler is alive. A list without --heartbeat writes nothing.`

func newLoopJobListCommand(d workspace.Dependencies, state stateDirectory) *cobra.Command {
	var heartbeat bool
	var owner string
	command := loopLeaf("list", "List jobs across workspace projects", 0, false, func(_ *cobra.Command, _ []string, id string) (any, error) {
		return listLoopJobs(d, state, id, owner, heartbeat)
	})
	command.Long = loopJobListHelp
	command.Flags().StringVar(&owner, "owner", "", "only jobs owned by this agent name")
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

func newLoopCommand(messages agentMessageDependencies, state stateDirectory, executable func() (string, error)) *cobra.Command {
	d := messages.register.workspace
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
	parent.AddCommand(jobs, newLoopPlannerCommand(d))
	work := systemWorktreeDependencies()
	var worktrees loopWorktrees
	open := func(id string) (loop.Store, error) {
		project, root, err := workspace.ResolveDefinedProjectWithRoot(d, workspace.ProjectID(id))
		if err != nil {
			return loop.Store{}, err
		}
		worktrees = loopWorktrees{d: work, project: project.ID}
		store, err := loop.Open(string(project.ID), project.Data())
		return store.WithWorktrees(worktrees).WithPlyCommand(root, executable), err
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
	withEditor := func(action func(*cobra.Command, []string, loop.Store) (any, error)) loopAction {
		return withStore(func(cmd *cobra.Command, args []string, store loop.Store) (any, error) {
			if os.Getenv(intelligenceSessionVariables["claude"]) != "" || os.Getenv(intelligenceSessionVariables["codex"]) != "" {
				records, err := messages.records()
				if err != nil {
					return nil, err
				}
				editor, err := registeredRequester(records)
				if err != nil {
					return nil, err
				}
				store = store.WithEditor(editor.name)
			}
			return action(cmd, args, store)
		})
	}
	decodeJob := func(cmd *cobra.Command) (loop.Job, error) {
		job, err := loop.DecodeJob(cmd.InOrStdin())
		if err != nil {
			return job, err
		}
		if job.Owner != "" && !agentregister.NamePattern.MatchString(job.Owner) {
			return job, loop.InvalidJob("owner must match " + agentregister.NamePattern.String())
		}
		return job, worktrees.checkJob(job)
	}

	add := loopLeaf("add", "Add a job from JSON on stdin", 0, true, withEditor(func(cmd *cobra.Command, _ []string, store loop.Store) (any, error) {
		job, err := decodeJob(cmd)
		if err != nil {
			return nil, err
		}
		return store.Add(job)
	}))
	add.Long = `Add a model, ply or wake job from JSON on stdin.
A ply job uses type "ply", args (for example ["workspace","commit","--push"])
and max_duration (1m to 12h). args must be a nonempty list of strings starting
with a command name other than "loop". Put flags after the command name. A ply job takes no provider, prompt, cwd, text or worktree fields.
A wake job uses type "wake", id, owner (a registered agent name), schedule and
enabled. Ply supplies the work message title and text. To replace a wake
job, pass its job JSON without title or text to ply loop job update.
A job's schedule says when it is due; a due job runs the next time the clock calls run.
Model and ply jobs may also have an owner. Outside an agent session you may add,
update or remove any job. Inside a session, first run ply agent hello. Your
registered name must match the input owner on add and update, and the stored
owner on update and remove.`
	jobs.AddCommand(add,
		loopLeaf("update <id>", "Replace a job from JSON on stdin", 1, true, withEditor(func(cmd *cobra.Command, args []string, store loop.Store) (any, error) {
			job, err := decodeJob(cmd)
			if err != nil {
				return nil, err
			}
			return store.Update(args[0], job)
		})),
		loopLeaf("show <id>", "Show one job", 1, true, withStore(func(_ *cobra.Command, args []string, store loop.Store) (any, error) {
			return store.Details(args[0])
		})),
		loopLeaf("remove <id>", "Remove a job and keep its run history", 1, true, withEditor(func(_ *cobra.Command, args []string, store loop.Store) (any, error) {
			return loopJobRemoval{args[0]}, store.Remove(args[0])
		})),
		loopLeaf("request-run <id>", "Record a request to run a job", 1, true, withStore(func(_ *cobra.Command, args []string, store loop.Store) (any, error) {
			return store.RequestRun(args[0])
		})),
		newLoopJobListCommand(d, state),
	)
	var trigger string
	run := loopLeaf("run <id>", "Run one job and wait for its result", 1, true, withStore(func(cmd *cobra.Command, args []string, store loop.Store) (any, error) {
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		store = store.WithWake(messages.wake(cmd.ErrOrStderr())).WithFailureNotifier(messages.notifyFailure(cmd.ErrOrStderr()))
		store = store.WithAgentRetirement(func(id string) error {
			stateRoot, err := messages.register.state()
			if err != nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not resolve agent posts for loop run %s: %v\n", id, err)
				return err
			}
			projects, err := dataUsageProjects(d, "")
			if err == nil {
				register := agentregister.OpenState(stateRoot, messages.register.now)
				_, _, err = agentretire.EndLoop(register, func() agentregister.Herdr { return messages.register.readHerdr().register() }, projects, id, true, cmd.ErrOrStderr())
			}
			if err != nil {
				err = fmt.Errorf("%s: %w", filepath.Join(stateRoot, "ply", "agents"), err)
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: could not retire agents of loop run %s: %v\n", id, err)
			}
			return err
		})
		store = store.WithWakeRequestWarning(func(job loop.Job, err error) {
			warnWakeRequest(cmd.ErrOrStderr(), job.Project, err)
		})
		result, err := store.Run(ctx, args[0], trigger)
		if result.ID == "" {
			return nil, err
		}
		return result, err
	}))
	run.Long = loopRunHelp
	run.Flags().StringVar(&trigger, "trigger", "", "required: why to run the job (schedule or manual)")
	parent.AddCommand(run)

	var jobID string
	var limit int
	runs := loopLeaf("runs", "List recent runs, newest first", 0, false, func(_ *cobra.Command, _ []string, id string) (any, error) {
		return listLoopRuns(d, id, jobID, limit)
	})
	runs.Long = "List recent runs, newest first. ply workspace clean deletes runs that ended more than 48 hours ago, with their material, except each job's newest run, newest successful run and newest run with a worktree.\n\n" + loopMaterialHelp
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

func listLoopJobs(d workspace.Dependencies, state stateDirectory, only, owner string, heartbeat bool) (loopJobList, error) {
	result := loopJobList{Kind: loop.JobListKind, SchemaVersion: 1, Jobs: []loop.JobView{}}
	root, err := state()
	if err != nil {
		return result, err
	}
	if heartbeat {
		result.Heartbeat, err = loop.WriteHeartbeat(root, time.Now(), os.Getppid(), loop.LocalZoneName())
	} else {
		result.Heartbeat, err = loop.ReadHeartbeat(root)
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
		for _, job := range jobs {
			if owner == "" || owner == job.Owner {
				result.Jobs = append(result.Jobs, job)
			}
		}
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
	case loop.Job, loop.JobDetails:
		data, err := json.MarshalIndent(result, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, string(data))
		return err
	case loopJobList:
		for _, row := range result.Jobs {
			label := row.Title
			if row.Error != nil {
				label = row.Error.Error()
			} else if row.Type == loop.WakeJob {
				label = wakeMessageTitle
			}
			if _, err := fmt.Fprintf(out, "%s %s %s\n", row.Project, row.ID, label); err != nil {
				return err
			}
		}
	case loop.Run:
		status := string(result.Status)
		if result.Outcome != "" {
			status += " " + result.Outcome
		}
		_, err := fmt.Fprintf(out, "%s %s %s %s %s\n", result.StartedAt.Format("2006-01-02T15:04:05Z07:00"), result.Project, result.Job, result.ID, status)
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
	RootCmd.AddCommand(newLoopCommand(systemAgentMessageDependencies(), systemStateDirectory, os.Executable))
}
