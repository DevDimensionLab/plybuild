package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/spf13/cobra"
)

func newMachineCommand(read func() (machine.Status, error), processes func() ([]machine.Process, error), readHistory func() (machine.History, error), labelsPath func() (string, error)) *cobra.Command {
	group := &cobra.Command{Use: "machine", Short: "Read machine load and run heavy jobs in a queue", Args: cobra.NoArgs,
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil }}
	format, withProcesses := "text", false
	status := &cobra.Command{Use: "status", Short: "Show load per logical core and memory pressure without reading a workspace", Args: cobra.NoArgs,
		Long: "Show the load average for 1, 5 and 15 minutes, as is and as load_percent (load / logical cores x 100, can exceed 100), and macOS memory pressure (normal, warn, critical, or null with a reason). load_percent is queued work per core, not CPU utilisation. cpu_busy_percent is the CPU utilisation: the share of all cores the whole machine used in the latest record of ply machine record (cpu_busy_at), from the kernel's counters, so also processes that came and went; both are null when no record is from the last three minutes. The text line ends with it. With --processes, also the ten processes that use most CPU: pid, program name only (no arguments or path), cpu_percent as ps reports it (100 is one full core; not the same measure as load_percent), rss_bytes, and display_name and category from ply machine process-label (null without a label); processes is null with processes_reason when ps cannot be read, and process_labels_reason says why labels are missing when the label table cannot be read. Every call reads the system; nothing is stored. macOS only.",
		RunE: func(c *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			s, err := read()
			if err != nil {
				return err
			}
			var result interface{ Text() string } = s
			if withProcesses {
				list, err := processes()
				labels, labelsErr := readLabels(labelsPath)
				result = machine.WithLabels(machine.WithProcesses(s, list, err), labels, labelsErr)
			}
			return writeMachine(c.OutOrStdout(), format, result, result.Text())
		}}
	status.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	status.Flags().BoolVar(&withProcesses, "processes", false, "also show the ten processes that use most CPU")
	group.AddCommand(status, newMachineHistoryCommand(readHistory, labelsPath), newProcessLabelCommand(labelsPath))
	return group
}

func newMachineHistoryCommand(read func() (machine.History, error), labelsPath func() (string, error)) *cobra.Command {
	format := "text"
	history := &cobra.Command{
		Use: "history", Short: "Show cumulative CPU time by program since boot", Args: cobra.NoArgs,
		Long: "Show cumulative CPU time since boot for the ten program names with the most CPU time among currently running processes. Processes with the same program name are combined. In cpu_percent_of_uptime, 100 means one logical core for the entire uptime. The whole machine is cores × 100. Every call reads the system and stores nothing. macOS only.",
		RunE: func(c *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			h, err := read()
			if err != nil {
				return err
			}
			if len(h.Processes) > 0 {
				labels, err := readLabels(labelsPath)
				h.ApplyLabels(labels, err)
			}
			return writeMachine(c.OutOrStdout(), format, h, h.Text())
		},
	}
	history.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return history
}

func newMachineRecordCommand(record func(io.Writer) (machine.RecordResult, error)) *cobra.Command {
	format := "text"
	c := &cobra.Command{
		Use: "record", Short: "Store the CPU time each program used since the previous record", Args: cobra.NoArgs,
		Long: "Read every process with ps and store, as one line in ~/.local/state/" + machine.TimelineDir + " ($XDG_STATE_HOME when set), the CPU seconds each program name used since the previous record: the 20 that used most by name, the rest as other_cpu_seconds, with the 1-minute load and the number of logical cores. A process that started and ended between two records is not counted per program, so programs with short-lived processes (for example build tools that start a new java for each step) can show less than they used. cpu_busy_cores has them: the cores the whole machine used on average in the interval, from the kernel's counters of busy time divided by the interval's wall time like cores_used (null when they cannot be read, the previous record has none, or they went back after a restart); what the programs and other_cpu_seconds leave out of it is short-lived processes. All JVMs are named java. The record leaves out its own CPU time. Sleep shorter than 20 minutes counts in the interval and lowers cores_used. The first record, one after more than 20 minutes and one after the clock went back store nothing and take a new baseline. Run it from a loop job; another record running at the same time makes it fail. Nothing leaves the machine. macOS only.",
		RunE: func(c *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			r, err := record(c.ErrOrStderr())
			if errors.Is(err, filelock.ErrBusy) {
				return errors.New("record_running: another ply machine record is running")
			}
			if err != nil {
				return err
			}
			return writeMachine(c.OutOrStdout(), format, r, r.Text())
		},
	}
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

func newMachineTimelineCommand(read func(since, until time.Time) (machine.Timeline, error), now func() time.Time, labelsPath func() (string, error)) *cobra.Command {
	format, since, until := "text", "", ""
	c := &cobra.Command{
		Use: "timeline", Short: "Show the CPU time per program that ply machine record stored", Args: cobra.NoArgs,
		Long: "Show the records ply machine record stored on this machine from --since to --until (RFC 3339; by default the last 24 hours), oldest first. In cores_used, 1 is one logical core for the whole interval of the record; the whole machine is cores. cpu_busy_cores is what the whole machine used, also by processes that came and went between two records. Programs have display_name and category from ply machine process-label. Lines that cannot be read are listed in invalid.",
		RunE: func(c *cobra.Command, _ []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			to, from := now().UTC(), now().UTC().Add(-24*time.Hour)
			for _, flag := range []struct {
				name, value string
				into        *time.Time
			}{{"--since", since, &from}, {"--until", until, &to}} {
				if flag.value == "" {
					continue
				}
				t, err := time.Parse(time.RFC3339, flag.value)
				if err != nil {
					return fmt.Errorf("invalid_arguments: %s must be an RFC 3339 time", flag.name)
				}
				*flag.into = t
			}
			if from.After(to) {
				return errors.New("invalid_arguments: --since must not be after --until")
			}
			t, err := read(from, to)
			if err != nil {
				return err
			}
			if len(t.Records) > 0 {
				labels, err := readLabels(labelsPath)
				t.ApplyLabels(labels, err)
			}
			return writeMachine(c.OutOrStdout(), format, t, t.Text())
		},
	}
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	c.Flags().StringVar(&since, "since", "", "first time, RFC 3339 (default: 24 hours ago)")
	c.Flags().StringVar(&until, "until", "", "last time, RFC 3339 (default: now)")
	return c
}

func newProcessLabelCommand(labelsPath func() (string, error)) *cobra.Command {
	group := &cobra.Command{Use: "process-label", Short: "Give a process name a readable name and category on this machine", Args: cobra.NoArgs,
		Long: "Keep a table, for this machine and user in ~/" + machine.LabelsFile + ", of readable names for the process names ply machine status --processes shows. A name must match the process name exactly."}
	format, displayName, category := "text", "", ""
	set := &cobra.Command{Use: "set <process name> --display-name <name> [--category <category>]", Short: "Add or replace the label for a process name", Args: cobra.ExactArgs(1),
		Long: "Add or replace the label for a process name exactly as ply machine status --processes shows it; quote a name with spaces. --display-name is one line of up to 60 characters. --category is optional, one of " + strings.Join(machine.Categories, ", ") + ".",
		RunE: func(c *cobra.Command, args []string) error {
			path, err := checkedLabelsPath(format, labelsPath)
			if err != nil {
				return err
			}
			l := machine.Label{Name: args[0], DisplayName: displayName}
			if c.Flags().Changed("category") {
				l.Category = &category
			}
			if l, err = machine.SetLabel(c.ErrOrStderr(), path, l); err != nil {
				return err
			}
			return writeMachine(c.OutOrStdout(), format, l, labelText(l))
		}}
	set.Flags().StringVar(&displayName, "display-name", "", "readable name, one line of up to 60 characters")
	set.Flags().StringVar(&category, "category", "", "one of "+strings.Join(machine.Categories, ", "))
	remove := &cobra.Command{Use: "remove <process name>", Short: "Remove the label for a process name", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			path, err := checkedLabelsPath(format, labelsPath)
			if err != nil {
				return err
			}
			removed, err := machine.RemoveLabel(c.ErrOrStderr(), path, args[0])
			if err != nil {
				return err
			}
			text := "Removed the label for " + args[0]
			if !removed {
				text = "No label for " + args[0]
			}
			return writeMachine(c.OutOrStdout(), format, struct {
				Name    string `json:"name"`
				Removed bool   `json:"removed"`
			}{args[0], removed}, text)
		}}
	list := &cobra.Command{Use: "list", Short: "List the labels on this machine", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			path, err := checkedLabelsPath(format, labelsPath)
			if err != nil {
				return err
			}
			labels, err := machine.ListLabels(path)
			if err != nil {
				return err
			}
			lines := make([]string, len(labels))
			for i, l := range labels {
				lines[i] = labelText(l)
			}
			text := strings.Join(lines, "\n")
			if len(labels) == 0 {
				text = "No process labels"
			}
			return writeMachine(c.OutOrStdout(), format, struct {
				Kind          string          `json:"kind"`
				SchemaVersion int             `json:"schema_version"`
				Labels        []machine.Label `json:"labels"`
			}{machine.LabelsKind, 1, labels}, text)
		}}
	for _, c := range []*cobra.Command{set, remove, list} {
		c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	}
	group.AddCommand(set, remove, list)
	return group
}

func checkFormat(format string) error {
	if format != "text" && format != "json" {
		return fmt.Errorf("format must be text or json")
	}
	return nil
}

func checkedLabelsPath(format string, labelsPath func() (string, error)) (string, error) {
	if err := checkFormat(format); err != nil {
		return "", err
	}
	path, err := labelsPath()
	if err != nil {
		return "", fmt.Errorf("%s: home directory for %s: %v", machine.ReasonReadFailed, machine.LabelsFile, err)
	}
	return path, nil
}

func readLabels(labelsPath func() (string, error)) (map[string]machine.Label, error) {
	path, err := labelsPath()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", machine.ErrLabelsRead, err)
	}
	return machine.ReadLabels(path)
}

func labelText(l machine.Label) string {
	if l.Category == nil {
		return l.Name + ": " + l.DisplayName
	}
	return l.Name + ": " + l.DisplayName + " (" + *l.Category + ")"
}

func writeMachine(w io.Writer, format string, doc any, text string) error {
	if format == "json" {
		return json.NewEncoder(w).Encode(doc)
	}
	_, err := fmt.Fprintln(w, text)
	return err
}

func init() {
	system := machine.System()
	timelineDir := func() (string, error) { return machine.DefaultTimelineDir(os.Getenv, os.UserHomeDir) }
	group := newMachineCommand(
		func() (machine.Status, error) {
			now := time.Now()
			s, err := machine.Read(system, now)
			if err != nil {
				return s, err
			}
			// The CPU of the latest record; a timeline that cannot be read leaves it unknown.
			var timeline machine.Timeline
			if dir, dirErr := timelineDir(); dirErr == nil {
				timeline, _ = machine.ReadTimeline(dir, now.Add(-5*time.Minute), now)
			}
			s.AddCPU(timeline, now)
			return s, nil
		},
		system.(machine.ProcessReader).Processes,
		func() (machine.History, error) {
			return machine.ReadHistory(system.(machine.HistoryReader), time.Now())
		},
		func() (string, error) {
			home, err := os.UserHomeDir()
			return filepath.Join(home, filepath.FromSlash(machine.LabelsFile)), err
		})
	group.AddCommand(
		newMachineRecordCommand(func(warnings io.Writer) (machine.RecordResult, error) {
			dir, err := timelineDir()
			if err != nil {
				return machine.RecordResult{}, err
			}
			return machine.Record(warnings, dir, system.(machine.TimelineSystem), time.Now())
		}),
		newMachineTimelineCommand(func(since, until time.Time) (machine.Timeline, error) {
			dir, err := timelineDir()
			if err != nil {
				return machine.Timeline{}, err
			}
			return machine.ReadTimeline(dir, since, until)
		}, time.Now, func() (string, error) {
			home, err := os.UserHomeDir()
			return filepath.Join(home, filepath.FromSlash(machine.LabelsFile)), err
		}))
	queue := machineQueue{
		dir:   func() (string, error) { return machine.DefaultQueueDir(os.Getenv, os.UserHomeDir) },
		now:   time.Now,
		actor: func() string { return os.Getenv("PLY_ACTOR") },
		poll:  time.Second,
		exit:  os.Exit,
		after: time.After,
	}
	group.AddCommand(newMachineRunCommand(queue), newMachineQueueCommand(queue))
	RootCmd.AddCommand(group)
}
