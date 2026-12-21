package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/issuesources"
	"github.com/spf13/cobra"
)

const issuesListHelp = `Read issue sources from issue_sources in the active profile's local-config.yaml.

Each source has a unique name matching ^[a-z0-9][a-z0-9-]{0,39}$ and a nonempty
command list of strings. The executable is an absolute path or a name on PATH.
For example:

  issue_sources:
    - name: jira
      command: ["pflyt", "issues", "mine", "--format", "ply-json"]

Costs one call to each configured source per run, unless that source is rate
limited. Sources run in parallel, without a shell, extra arguments, or stdin,
using Ply's environment and working directory. Each has 30 seconds to finish.
Ply kills the process group on timeout. Stderr is discarded. Stdout must contain
one JSON document of at most 4 MiB.

PlyIssueSource@1 stdout contract
  All documents contain kind "PlyIssueSource@1", schema_version 1, and status.
  Exit 0 with status "ok" and an issues array of at most 200 entries. Set the
  boolean truncated to true if the array was cut short. The source decides
  which issues are assigned to you and excludes completed work as appropriate.
  Each issue must have nonempty key, title, url (https), status, status_category
  (todo, in_progress, or done), and updated_at (RFC 3339). Keys must be unique
  within the source.
  Optional fields may be omitted or null: project, type, priority (strings),
  created_at (RFC 3339), due_date (YYYY-MM-DD), and pull_requests (an array of
  objects with a required https url and an optional string or null title).
  Exit 1 with status "error" and an error object containing code and description.
  Code matches ^[a-z][a-z_]{0,39}$. Known codes are auth, rate_limited and failed.
  Other valid codes pass through. Description is a string cut to 500 characters.
  Optional retry_after is an RFC 3339 timestamp or null.
  Unknown fields are ignored at every level. An invalid known field invalidates
  the entire source response.

Ply issues list output
  JSON uses PlyIssueList@1. Sources and issues follow configuration order, and
  issues within a source keep the source's order. Each issue includes source.
  Optional issue fields are null when absent, except pull_requests, which is [].
  Text lists source statuses followed by source, key, status, and title per issue.
  No configured sources means empty lists and exit 0. Some successful sources
  means exit 0. If all configured sources fail, exit 1.
  Invalid configuration produces config_invalid and exit 1 without running a
  source. Source errors include source_missing (executable not found), timeout
  (deadline reached), and source_invalid (invalid or oversized output, an
  unexpected process failure, or an exit status inconsistent with the document).
  A future rate_limited retry_after is saved per source. Before it expires,
  Ply returns rate_limited with duration_ms 0 and skips the call. An ok response
  clears the remembered limit. A local rate limit state failure reports failed.`

func newIssuesCommand(state stateDirectory) *cobra.Command {
	parent := &cobra.Command{
		Use:               "issues",
		Short:             "Read issues from configured sources",
		Args:              cobra.NoArgs,
		RunE:              func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	}
	var format string
	list := &cobra.Command{
		Use:   "list",
		Short: "List issues from configured sources",
		Long:  issuesListHelp,
		Args: func(cmd *cobra.Command, args []string) error {
			if err := cobra.NoArgs(cmd, args); err != nil {
				return err
			}
			if format != "text" && format != "json" {
				return errors.New("--format must be text or json")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, stateErr := state()
			result := issuesources.ReadList(cmd.Context(), root, stateErr)
			out := cmd.OutOrStdout()
			var err error
			if format == "json" {
				err = json.NewEncoder(out).Encode(result)
			} else {
				err = writeIssuesText(out, result)
			}
			if err != nil {
				return err
			}
			if result.Error != nil {
				return errors.New(result.Error.Description)
			}
			if result.Status == "error" {
				return errors.New("all configured issue sources failed")
			}
			return nil
		},
	}
	list.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	parent.AddCommand(list)
	return parent
}

func writeIssuesText(out io.Writer, result issuesources.List) error {
	var text strings.Builder
	if result.Error != nil {
		fmt.Fprintf(&text, "%s %s\n", result.Error.Code, result.Error.Description)
	}
	for _, source := range result.Sources {
		fmt.Fprintf(&text, "%s %s", source.Name, source.Status)
		if source.Error != nil {
			fmt.Fprintf(&text, " %s", source.Error.Code)
		}
		text.WriteByte('\n')
	}
	singleLine := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")
	for _, issue := range result.Issues {
		fmt.Fprintf(&text, "%s %s %s %s\n", issue.Source, singleLine.Replace(issue.Key),
			singleLine.Replace(issue.Status), singleLine.Replace(issue.Title))
	}
	_, err := io.WriteString(out, text.String())
	return err
}

func init() {
	RootCmd.AddCommand(newIssuesCommand(systemStateDirectory))
}
