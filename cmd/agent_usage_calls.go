package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/plannerusage"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const agentUsageCallsLong = "Read one defined plan agent and one of the 14 dates of ply agent usage in Europe/Oslo (kind PlyPlannerCalls@1). The command reads Ply's recorded data and opens no provider file. Calls and compactions are ordered by time. session is a hash, helper identifies a subagent call, and binding matches direct usage or inferred_usage. Inferred calls may belong to another agent.\n" +
	"cache_write_tokens = cache_write_5m_tokens + cache_write_1h_tokens when both are known. Without a known split, the two split fields are null and cache_write_tokens gives any measured total. context_tokens = input_tokens + cache_read_tokens + cache_write_tokens, or null when any part is unknown. Codex gives the fields available in its file. Unknown values are null.\n" +
	"cold_start is true when the call reads at least 2000 fewer tokens from cache than the previous call's context in the same file and the drop exceeds 5%, with no compaction between them. It is null when the comparison lacks a measurement. For a compaction, seconds_since_previous_call excludes the compaction's duration and is null when that duration or the previous call is unknown. cache_ttl_seconds is 300 or 3600 from the last cache write in that file, or null when the last write or its single lifetime is unknown. cache_warm is true when the elapsed seconds are less than the TTL, and null when either is unknown.\n" +
	"cost_usd is an estimate from the embedded price list. It is null when no rate applies to the provider and model on that date, a required token count or a rate for a used token type is missing, positive cache writes lack a complete lifetime split, or reported speed or inference geography differs from standard or global respectively. price_list.valid_from is the latest rate date used for the estimates, or null.\n" +
	"backlog_item is the Project item referenced by a backlog-round message held by the call's session. The window starts at take and ends at done or release. When no such message or several such messages were held, the field is null."

func newAgentUsageCallsCommand(d workspace.Dependencies, now func() time.Time) *cobra.Command {
	var project, agent, date, format string
	command := &cobra.Command{
		Use: "calls", Short: "Read measured calls of one plan agent on one date", Long: agentUsageCallsLong,
		Example: "  ply agent usage calls --project ply --agent plybuild-plan --date 2027-01-02 --format json",
		Args:    cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if format != "json" {
				return fmt.Errorf("--format %s is not supported; agent usage calls has only json", format)
			}
			id, err := workspace.ParseProjectID(project)
			if err != nil {
				return fmt.Errorf("--project must name a registered Project")
			}
			zone, err := time.LoadLocation(plannerusage.TimeZone)
			if err != nil {
				return err
			}
			start, err := time.ParseInLocation(time.DateOnly, date, zone)
			if err != nil || start.Format(time.DateOnly) != date {
				return fmt.Errorf("--date must be YYYY-MM-DD in %s", plannerusage.TimeZone)
			}
			at := now()
			if start.Before(plannerusage.FirstDate(at, zone)) || date > at.In(zone).Format(time.DateOnly) {
				return fmt.Errorf("--date must be one of the last %d dates in %s", plannerusage.Dates, plannerusage.TimeZone)
			}
			result, err := workspace.ShowProject(d, id)
			if err != nil {
				return err
			}
			defs, err := recordingDefinitions(result.Workspace)
			if err != nil {
				return err
			}
			i := slices.IndexFunc(defs.Projects, func(p workspacedef.Project) bool { return p.ID == project })
			if i < 0 || !slices.ContainsFunc(definedPlanners(defs.Projects[i]), func(p plannerusage.Agent) bool { return p.Name == agent }) {
				return fmt.Errorf("%q is not a defined plan agent of Project %q", agent, project)
			}
			data := result.Project.Data()
			dir, err := data.PlannerUsage()
			if err != nil {
				return err
			}
			claims, err := readBacklogCallClaims(data, agent, start, start.AddDate(0, 0, 1))
			if err != nil {
				return err
			}
			report, err := plannerusage.Open(dir).Calls(project, agent, start, at, claims.itemAt)
			if err != nil {
				return err
			}
			return writeAssignmentJSON(c.OutOrStdout(), report)
		},
	}
	command.Flags().StringVar(&project, "project", "", "project ID")
	command.Flags().StringVar(&agent, "agent", "", "defined plan agent name")
	command.Flags().StringVar(&date, "date", "", "date in Europe/Oslo (YYYY-MM-DD)")
	command.Flags().StringVar(&format, "format", "json", "output format (only json)")
	return command
}

type backlogCallClaim struct {
	item     *string
	from, to time.Time
}

type backlogCallClaims map[string][]backlogCallClaim

func (claims backlogCallClaims) itemAt(actor string, at time.Time) *string {
	var found *backlogCallClaim
	for i, claim := range claims[actor] {
		if at.Before(claim.from) || (!claim.to.IsZero() && !at.Before(claim.to)) {
			continue
		}
		if found != nil {
			return nil
		}
		found = &claims[actor][i]
	}
	if found == nil {
		return nil
	}
	return found.item
}

func readBacklogCallClaims(data projectdata.Area, agent string, start, end time.Time) (backlogCallClaims, error) {
	dir, err := data.Assignments()
	if err != nil {
		return nil, err
	}
	store := assignment.Open(dir)
	list, err := store.ListAll(assignment.Filter{To: agent})
	if err != nil {
		return nil, err
	}
	claims := backlogCallClaims{}
	exists := map[string]bool{}
	for _, msg := range list.Items {
		if !strings.HasPrefix(msg.From, "loop:backlog-round-") || !slices.ContainsFunc(msg.Refs, backlog.ValidID) {
			continue
		}
		lifecycle, err := store.Lifecycle(msg.ID)
		if err != nil {
			if failure, ok := errors.AsType[*assignment.Error](err); ok && failure.Class == assignment.ClassNotFound {
				continue
			}
			return nil, err
		}
		var item *string
		count := 0
		for _, ref := range msg.Refs {
			if !backlog.ValidID(ref) {
				continue
			}
			valid, checked := exists[ref]
			if !checked {
				valid, err = backlogCallItemExists(data, ref)
				if err != nil {
					return nil, err
				}
				exists[ref] = valid
			}
			if valid {
				item, count = new(ref), count+1
			}
		}
		if count == 0 {
			continue
		}
		if count > 1 {
			item = nil
		}
		for i, event := range lifecycle.Events {
			if event.Kind != assignment.EventTaken {
				continue
			}
			from, err := time.Parse(time.RFC3339Nano, event.At)
			if err != nil {
				return nil, err
			}
			var to time.Time
			if i+1 < len(lifecycle.Events) {
				to, err = time.Parse(time.RFC3339Nano, lifecycle.Events[i+1].At)
				if err != nil {
					return nil, err
				}
			}
			if from.Before(end) && (to.IsZero() || to.After(start)) {
				claims[event.Actor] = append(claims[event.Actor], backlogCallClaim{item: item, from: from, to: to})
			}
		}
	}
	return claims, nil
}

func backlogCallItemExists(data projectdata.Area, id string) (bool, error) {
	dir, err := data.Backlog()
	if err != nil {
		return false, err
	}
	if _, err := backlog.Open(dir).Read(id); err == nil {
		return true, nil
	} else if failure, ok := errors.AsType[*backlog.Error](err); !ok || failure.Class != backlog.ClassItemNotFound {
		return false, err
	}
	archive, err := data.BacklogArchive()
	if err != nil {
		return false, err
	}
	if _, _, err := backlog.OpenArchive(archive, data.Wrapper()).FindItem(id); err != nil {
		if failure, ok := errors.AsType[*backlog.Error](err); ok && failure.Class == backlog.ClassItemNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
