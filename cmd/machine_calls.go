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

const machineCallsHelp = "Count the runs of ply on this machine per period and caller, and per command and caller with mean and 95th percentile duration and the bytes written to stdout.\n" +
	"Every run of ply appends one JSON line when the command is done: at (start, RFC 3339 UTC), command (the command path without ply, such as backlog queue list), caller, duration_ms, exit, error (Ply's error code, or null) and stdout_bytes (what the command wrote through its output; legacy commands that print directly to the terminal count less). Arguments, flag values and content are never logged.\n" +
	"The lines are in $XDG_STATE_HOME/" + calls.Dir + "/YYYY-MM-DD.jsonl (by default below ~/.local/state), one file per UTC day. When the day's file is created, files older than 7 days are deleted. A run whose line cannot be written prints a warning on stderr and keeps its result and exit code.\n" +
	"caller is the first rule that holds: env:<value> from PLY_CALLER when it is a short token [a-z0-9-]{1,40}; loop-run:<id> from PLY_LOOP_RUN_ID; <provider>:<session> from CLAUDE_CODE_SESSION_ID or CODEX_THREAD_ID; otherwise owner. No file is read to find it.\n" +
	"The read shows the caller by name: env:<value> as <value>, loop-run:<id> as loop:<job> from the ply loop run records of the workspace's Projects (loop when the run is not found), a session as its name in the agent register (the session when it has none), and owner as owner.\n" +
	"--format json prints " + calls.Kind + ": from, to, bucket_minutes, buckets (start, caller, calls; one row per period and caller with calls), commands (command, caller, calls, mean_ms, p95_ms, stdout_bytes) and unreadable (file, and line when one line could not be read)."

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
			if err != nil || bucket < time.Minute || bucket%time.Minute != 0 {
				return errors.New("invalid_arguments: --bucket must be a whole number of minutes such as 30m")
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
	c.Flags().StringVar(&bucketFlag, "bucket", bucketFlag, "length of each period, whole minutes such as 30m")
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
