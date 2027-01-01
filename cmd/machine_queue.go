package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/spf13/cobra"
)

// machineQueue is what ply machine run and queue take from their surroundings.
type machineQueue struct {
	dir   func() (string, error)
	now   func() time.Time
	actor func() string
	// poll is how often a waiting run reads the queue.
	poll time.Duration
	// exit ends the process with the exit code of the command that ran.
	exit func(int)
	// after waits for --timeout from the start of the command.
	after func(time.Duration) <-chan time.Time
}

func systemMachineQueue() machineQueue {
	return machineQueue{
		dir:   func() (string, error) { return machine.DefaultQueueDir(os.Getenv, machine.AccountHome) },
		now:   time.Now,
		actor: func() string { return os.Getenv("PLY_ACTOR") },
		poll:  time.Second,
		exit:  os.Exit,
		after: time.After,
	}
}

func (q machineQueue) checkedDir() (string, error) {
	dir, err := q.dir()
	if err != nil {
		return "", fmt.Errorf("%s: home directory for %s: %v", machine.ReasonReadFailed, machine.QueueDir, err)
	}
	return dir, nil
}

func newMachineRunCommand(q machineQueue) *cobra.Command {
	kind, estimate, timeout := "", "", ""
	maxShortEstimate := fmt.Sprintf("%d minutes", machine.ShortJobMaxEstimate/time.Minute)
	c := &cobra.Command{
		Use: "run --kind <kind> [--estimate <duration>] [--timeout <duration>] -- <command> [args...]", Short: "Run a heavy command when this machine has a place for it",
		Long: fmt.Sprintf("Wait in the one queue of heavy jobs on this machine, first come first served, until there is a place; then run the command with the stdin, stdout, stderr, working directory and environment of this process, and free the place when the command ends. There are %d regular places and one short slot. A job uses the short slot when both regular places are taken and its --estimate is at most %s. At most one job of each --kind runs at once; a job with a repo, as ply delivery accept is, runs alone among the jobs with that repo instead. Jobs start in queue order among those that can use a free place. --kind is a short name of your choice in lower-case letters, digits and hyphens, such as playwright, go-test or plycq. --estimate is how long you expect the command to take, such as 20m. Use --timeout to set a time limit. The agent is PLY_ACTOR when it is set, and the job records the working directory as cwd. One line on stderr tells who holds the places when the job has to wait, and one tells how long it waited when it starts and whether it uses the short slot. The command runs in a process group of its own. While it runs, SIGINT, SIGQUIT, SIGTERM and SIGHUP are passed on to that group, once for each that ply machine run gets, so Ctrl-C and Ctrl-\\ reach the command once; they reach also the descendants of the command that are in another process group (setsid or setpgid, as a server a test starts), read from the process tree before the signal is sent. A command that reads from the terminal stops (SIGTTIN), so use ply machine run for jobs that do not read from the terminal. --timeout stops the command when it has run that long, at least one second, such as 15m, counted from when it starts, not from when it began to wait: one line on stderr says so, the process group and the descendants in another group get SIGTERM, and SIGKILL when they are not gone after %s, the place is freed and the exit code is %d. This also stops a process in the group whose parent has ended, as a test binary whose go test ended on SIGTERM; a process outside the group whose parent ended before the stop is no longer in the process tree and is not stopped. The exit code is the command's, or 128 plus the number of the signal the command died of. The place belongs to the process of ply machine run and is free when that process ends, also when it is killed while it waits. SIGKILL on ply machine run therefore frees the place while the command keeps running. The queue is in .local/state/%s below the home directory of the user account, whatever HOME and XDG_STATE_HOME say, so a job run with a HOME of its own waits in the same queue; %s moves it, as Ply's own tests do. macOS and Linux.", machine.RegularJobSlots, maxShortEstimate, machine.TimeoutKillAfter, machine.TimeoutExitCode, machine.QueueDir, machine.QueueDirEnv),
		Args: cobra.ArbitraryArgs,
		RunE: func(c *cobra.Command, args []string) error {
			if err := machine.ValidJobKind(kind); err != nil {
				return err
			}
			var expected time.Duration
			if c.Flags().Changed("estimate") {
				var err error
				if expected, err = time.ParseDuration(estimate); err != nil || expected < time.Second {
					return errors.New("invalid_arguments: --estimate must be a duration of at least one second, such as 20m")
				}
			}
			var limit time.Duration
			if c.Flags().Changed("timeout") {
				var err error
				if limit, err = time.ParseDuration(timeout); err != nil || limit < time.Second {
					return errors.New("invalid_arguments: --timeout must be a duration of at least one second, such as 15m")
				}
			}
			if len(args) == 0 {
				return errors.New("invalid_arguments: give the command to run after --")
			}
			dir, err := q.checkedDir()
			if err != nil {
				return err
			}
			// The job's working directory, physical when it can be resolved.
			cwd, err := os.Getwd()
			if err != nil {
				cwd = ""
			} else if physical, err := filepath.EvalSymlinks(cwd); err == nil {
				cwd = physical
			}
			code, err := machine.RunQueued(machine.QueuedRun{
				Name: "ply machine run", Dir: dir, Job: machine.JobRequest{Kind: kind, Agent: q.actor(), Cwd: cwd, PID: os.Getpid(), Estimate: expected}, Command: args,
				Stdin: c.InOrStdin(), Stdout: c.OutOrStdout(), Stderr: c.ErrOrStderr(), Notice: c.ErrOrStderr(), Now: q.now, Poll: q.poll,
				Timeout: limit, After: q.after, KillAfter: machine.TimeoutKillAfter})
			if err != nil {
				return err
			}
			if code != 0 {
				// The command has reported its own failure; end with its code and no error text from ply.
				q.exit(code)
			}
			return nil
		}}
	c.Flags().SetInterspersed(false) // everything after the first argument is the command
	c.Flags().StringVar(&kind, "kind", "", "kind of job, such as playwright, go-test or plycq (required)")
	c.Flags().StringVar(&estimate, "estimate", "", fmt.Sprintf("expected duration, such as 20m. Estimates of at most %s qualify for the short slot", maxShortEstimate))
	c.Flags().StringVar(&timeout, "timeout", "", "stop the command when it has run this long, at least one second, such as 15m, counted from its start")
	return c
}

func newMachineQueueCommand(q machineQueue) *cobra.Command {
	format := "text"
	completed := false
	c := &cobra.Command{
		Use: "queue", Short: "Show the heavy jobs that run and wait on this machine", Args: cobra.NoArgs,
		Long: "Show the jobs of ply machine run on this machine: running, and waiting in the order they came. Each job has its kind, agent (null when only the process is known), cwd (the working directory of ply machine run, null when the job did not record it), repo (the repository checkout the job runs alone for, null for a job that runs alone for its kind), pid, estimate_seconds (null without --estimate), queued_at, started_at (null while it waits) and waited_seconds: the time from queued_at until it started, or until now while it waits. In JSON, short_slot reports whether a job is running in the short slot. Text marks those jobs. The text shows a running job since it started and a waiting job since it was queued. unreadable names the files of live jobs that cannot be read; each of them holds a place. Entries whose process has ended are removed from the active queue. Use --completed to show completed ply machine run jobs, with the command and its arguments, cwd, Git repository and HEAD at start when available, clean (true when the working copy had no uncommitted tracked or unignored changes at start), exit code, start and end times, and agent. Without a queue directory nothing is created. macOS and Linux.",
		RunE: func(c *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			dir, err := q.checkedDir()
			if err != nil {
				return err
			}
			if completed {
				jobs, err := machine.ReadCompletedJobs(dir)
				if err != nil {
					return err
				}
				return writeMachine(c.OutOrStdout(), format, jobs, jobs.Text())
			}
			queue, err := machine.ReadQueue(dir, q.now())
			if err != nil {
				return err
			}
			return writeMachine(c.OutOrStdout(), format, queue, queue.Text())
		}}
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	c.Flags().BoolVar(&completed, "completed", false, fmt.Sprintf("show the last %d completed ply machine run jobs, newest first", machine.CompletedJobLimit))
	return c
}
