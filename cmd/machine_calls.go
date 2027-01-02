package cmd

import (
	"errors"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/calls"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const machineCallsHelp = "Count the runs of ply on this machine per period and caller, and per command and caller with mean duration and the bytes written to stdout. Both show counts for five duration categories.\n" +
	"Every run of ply appends one JSON line when the command is done: at (start, RFC 3339 UTC), command (the command path without ply, such as backlog queue list), caller, duration_ms, exit, error (Ply's error code, or null) and stdout_bytes (what the command wrote through its output; legacy commands that print directly to the terminal count less). Arguments, flag values and content are never logged.\n" +
	"The files are in $XDG_STATE_HOME/" + calls.Dir + "/ (by default below ~/.local/state), one file per UTC day. When a new day's YYYY-MM-DD.jsonl is created, it keeps today's and yesterday's lines and converts older lines to YYYY-MM-DD.counts.jsonl. Counts cover up to three days back and store totals per half-hour, command and caller. Files for days more than three days back are deleted. A call log write or conversion failure is reported on stderr and keeps the command's result and exit code.\n" +
	"--since defaults to 24h. Line files use the exact time window. For count files, every half-hour overlapping the window is included in full. --bucket defaults to 30m and accepts positive multiples of 30m.\n" +
	"caller is the first rule that holds: env:<value> from PLY_CALLER when it is a short token [a-z0-9-]{1,40}; loop-run:<id> from PLY_LOOP_RUN_ID; <provider>:<session> from CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID; otherwise owner. No file is read to find it.\n" +
	"The caller is stored in both file types as written and resolved by name when read: env:<value> as <value>, loop-run:<id> as loop:<job> from the ply loop run records of the workspace's Projects (loop when the run is not found), a session as its name in the agent register (the session when it has none), and owner as owner.\n" +
	"--format json prints " + calls.Kind + ": from, to, bucket_minutes, buckets (start, caller, calls, durations), commands (command, caller, calls, mean_ms, stdout_bytes, durations), unreadable (file, and line when one line could not be read), and disk (lines_bytes and counts_bytes, summed across the whole directory). durations counts calls in under_50ms, 50ms_to_200ms, 200ms_to_1s, 1s_to_5s and 5s_and_over. Each lower bound is inclusive."

func newMachineCallsCommand(read func(from, to time.Time, bucket time.Duration) (calls.Report, error), now func() time.Time) *cobra.Command {
	format, sinceFlag, bucketFlag := "text", "24h", "30m"
	c := &cobra.Command{
		Use: "calls", Short: "Show how many calls went to ply over time and from whom", Args: cobra.NoArgs,
		Long: machineCallsHelp,
		RunE: func(c *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			since, err := time.ParseDuration(sinceFlag)
			if err != nil || since <= 0 {
				return errors.New("invalid_arguments: --since must be a positive duration such as 24h")
			}
			bucket, err := time.ParseDuration(bucketFlag)
			if err != nil || bucket < calls.HalfHour || bucket%calls.HalfHour != 0 {
				return errors.New("invalid_arguments: --bucket must be a positive multiple of 30m")
			}
			to := now().UTC()
			report, err := read(to.Add(-since), to, bucket)
			if err != nil {
				return err
			}
			return writeMachine(c.OutOrStdout(), format, report, report.Text())
		},
	}
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	c.Flags().StringVar(&sinceFlag, "since", sinceFlag, "how far back to read, a duration such as 24h")
	c.Flags().StringVar(&bucketFlag, "bucket", bucketFlag, "length of each period, a positive multiple of 30m")
	return c
}

func readMachineCalls(ws workspace.Dependencies, state stateDirectory) func(from, to time.Time, bucket time.Duration) (calls.Report, error) {
	return func(from, to time.Time, bucket time.Duration) (calls.Report, error) {
		dir, err := callsDirectory()
		if err != nil {
			return calls.Report{}, err
		}
		return calls.Read(dir, from, to, bucket, calls.Names{Agent: registeredName(state), LoopJob: loopJobOf(ws)}), nil
	}
}

func registeredName(state stateDirectory) func(string) (string, bool) {
	var names map[string]string
	return func(actor string) (string, bool) {
		if names == nil {
			names = map[string]string{}
			dir, err := state.plyDir()
			if err != nil {
				return "", false
			}
			records, _, err := agentregister.Open(filepath.Join(dir, "agents"), time.Now).List()
			if err != nil {
				return "", false
			}
			for _, r := range records {
				names[r.Actor] = r.Name
			}
		}
		name, ok := names[actor]
		return name, ok && name != agentregister.OwnerName
	}
}

func loopJobOf(ws workspace.Dependencies) func(string) (string, bool) {
	var stores []loop.Store
	read := false
	return func(id string) (string, bool) {
		if !read {
			read = true
			projects, _ := dataUsageProjects(ws, "")
			for _, project := range projects {
				if store, err := loop.Open(string(project.ID), project.Data()); err == nil {
					stores = append(stores, store)
				}
			}
		}
		for _, store := range stores {
			if run, found, err := store.Find(id); err == nil && found {
				return run.Job, true
			}
		}
		return "", false
	}
}
