package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

// quotaHistoryPeriod is the period ply quota history reads without --since.
const quotaHistoryPeriod = 8 * 24 * time.Hour

// quotaEnv supplies the stores, clock and quota readers for ply quota.
type quotaEnv struct {
	state      func() quota.State
	policy     func() quota.PolicyStore
	historyDir func() (string, error)
	now        func() time.Time
	codex      func(context.Context) (*quota.Snapshot, error)
	claude     func() (*quota.Snapshot, error)
}

func systemQuotaHistoryDirectory() (string, error) {
	return quotahistory.DefaultDir(os.Getenv, os.UserHomeDir)
}

// recordQuotaHistory appends p to series in this machine's quota history.
func recordQuotaHistory(series string, p quotahistory.Point) error {
	dir, err := systemQuotaHistoryDirectory()
	if err == nil {
		_, err = quotahistory.Open(dir).Record(series, p)
	}
	return err
}

// logHistoryError keeps a failed history write out of the command's output and exit status.
func logHistoryError(err error) {
	if err != nil {
		logrus.Debugf("quota history not written: %v", err)
	}
}

// recordActionsHistory adds the used minutes of a read GitHub Actions quota to the history.
func recordActionsHistory(record func(string, quotahistory.Point) error, q githubActionsQuota) {
	if record == nil || q.Used == nil {
		return
	}
	at, err := time.Parse(time.RFC3339, q.ObservedAt)
	if err != nil {
		logHistoryError(err)
		return
	}
	p := quotahistory.Point{At: at, Used: float64(*q.Used)}
	if q.Limit != nil {
		limit := float64(*q.Limit)
		p.Limit = &limit
	}
	if reset, err := time.Parse(time.RFC3339, q.ResetsAt); err == nil {
		p.ResetsAt = &reset
	}
	logHistoryError(record(q.ID, p))
}

func quotaInvalid(detail string) error { return fmt.Errorf("quota_invalid_arguments: %s", detail) }

func newQuotaCommand(env quotaEnv) *cobra.Command {
	command := &cobra.Command{
		Use:               "quota",
		Short:             "Read the quota history of this machine and report a used-up model",
		Args:              cobra.NoArgs,
		RunE:              func(c *cobra.Command, args []string) error { return c.Help() },
		PersistentPreRunE: func(*cobra.Command, []string) error { return nil },
	}
	var series []string
	var since, until, format string
	history := &cobra.Command{
		Use:   "history",
		Short: "Show the quota points ply agent and ply github actions quota have recorded on this machine",
		Long: "Read the quota history in $XDG_STATE_HOME/" + quotahistory.StateFile + " (by default below ~/.local/state). ply agent, the commands\n" +
			"that read the quota to choose or start an agent (ply agent choose, ply agent start, ply agent list --advice, ply workflow goal-start) and\n" +
			"ply github actions quota add a point when a value changed or the last point is ten minutes older, but in codex.weekly not a\n" +
			"point whose reset time is more than a minute before that of the last point, which belongs to an older window; this command only reads,\n" +
			"without network or workspace. Series: claude.five_hour, claude.weekly, codex.five_hour and codex.weekly (used percent) and\n" +
			"github.actions (used minutes this month, with the included minutes as limit). After them comes one series per model limit of\n" +
			"Claude that Ply has measured: " + quotahistory.ClaudeModelSeries + "<label> (used percent), such as claude.model.fable, sorted by ID; the label is\n" +
			"Claude Code's name of the limit in lower case, with a-z, 0-9 and hyphens. ply agent, ply agent choose, ply agent start and\n" +
			"ply workflow goal-start add a point to it for each new measurement, which they make at most every 10 minutes (see\n" +
			"ply agent --help). --series may name such a series that has no points. Without --since the last 8 days are read;\n" +
			"both bounds are inclusive RFC 3339 times. Lines that cannot be read are listed under invalid.\n\n" +
			"In JSON each series has jumps: the falls between two read points that Ply classifies, with at (the later point), kind,\n" +
			"from and to (the used values) and reserve_id. kind early_reset is a fall to almost nothing well before the reset time of\n" +
			"the point before; Ply uses no reserve for it, so reserve_id is null, except for a reserve an older Ply used for it (ply\n" +
			"quota reserve list, used with reason observed_reset). kind reset is a fall observed at or after the reset time of the\n" +
			"point before. Other falls are not listed, nor a jump to the first point read, which has no point before it in the period.",
		Example: "  ply quota history --format json\n  ply quota history --series claude.weekly --since 2026-11-01T00:00:00Z --format json\n" +
			"  ply quota history --series claude.model.fable --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 0 {
				return quotaInvalid("expected no positional arguments")
			}
			if format != "text" && format != "json" {
				return quotaInvalid("--format must be text or json")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			from, to, err := quotaPeriod(env.now(), since, until)
			if err != nil {
				return err
			}
			dir, err := env.historyDir()
			if err != nil {
				return err
			}
			h, err := quotahistory.Open(dir).Read(series, from, to)
			if err != nil {
				if errors.Is(err, quotahistory.ErrUnknownSeries) {
					return quotaInvalid(err.Error())
				}
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(cmd.OutOrStdout(), struct {
					Kind          string                 `json:"kind"`
					SchemaVersion int                    `json:"schema_version"`
					Since         string                 `json:"since"`
					Until         string                 `json:"until"`
					Series        []quotaHistorySeries   `json:"series"`
					Invalid       []quotahistory.Invalid `json:"invalid"`
				}{quotahistory.Kind, 1, from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), quotaHistoryJumps(env.state(), cmd.ErrOrStderr(), h.Series), h.Invalid})
			}
			return writeQuotaHistoryText(cmd.OutOrStdout(), h)
		},
	}
	history.Flags().StringArrayVar(&series, "series", nil, "series ID; repeat for more (default: every series)")
	history.Flags().StringVar(&since, "since", "", "first time, RFC 3339 (default: 8 days ago)")
	history.Flags().StringVar(&until, "until", "", "last time, RFC 3339 (default: now)")
	history.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	command.AddCommand(history, newQuotaReportCommand(env), newQuotaPreferCommand(env), newQuotaReserveCommand(env))
	return command
}

const quotaReportKind = "PlyQuotaReport@1"

func newQuotaReportCommand(env quotaEnv) *cobra.Command {
	var provider, model, resetsAt, format string
	var exhausted, clear bool
	var remaining float64
	report := &cobra.Command{
		Use:   "report",
		Short: "Report remaining quota or exhaustion of a Codex or Claude model",
		Long: "Store remaining model quota (--remaining) or exhaustion (--exhausted) in $XDG_STATE_HOME/ply/quota-reports.json (by default below ~/.local/state), one report per\n" +
			"provider and model on this machine; a new report replaces the earlier one. ply agent shows the reports that hold, and\n" +
			"ply workflow goal-start refuses a reported model at or below the policy floor. The model is compared as the exact\n" +
			"text of the Goal's executor model. reporter is PLY_ACTOR when it is set. ply agent choose and ply agent start rank\n" +
			"models by the lower of the provider's capacity and the report's remaining per day until --resets-at.\n\n" +
			"A report holds until --resets-at (RFC 3339, in the future), or until a fresh snapshot shows a shared weekly window that\n" +
			"started after the report, and is then no longer shown or counted. Without --resets-at Ply\n" +
			"reads the provider's quota and uses its future shared weekly reset; the answer shows the chosen time.\n" +
			"When no weekly reset is known the command fails with resets_at_unknown. --clear removes a report that was wrong.\n\n" +
			"Ply measures Claude's model limits (such as Fable) itself; a measured model's report replaces a report from this\n" +
			"command for the same model, which then counts only while the measurement is missing or fails.",
		Example: "  ply quota report --provider claude --model claude-fable-5-2 --exhausted\n" +
			"  ply quota report --provider codex --model gpt-6.2-astra --exhausted --resets-at 2026-12-07T09:00:00Z --format json\n" +
			"  ply quota report --provider claude --model claude-fable-5-2 --clear",
		Args: func(cmd *cobra.Command, args []string) error {
			switch {
			case len(args) != 0:
				return quotaInvalid("expected no positional arguments")
			case format != "text" && format != "json":
				return quotaInvalid("--format must be text or json")
			case provider != string(quota.SourceClaude) && provider != string(quota.SourceCodex):
				return quotaInvalid("--provider must be claude or codex")
			case strings.TrimSpace(model) == "":
				return quotaInvalid("--model is required")
			case cmd.Flags().Changed("remaining") && (math.IsNaN(remaining) || math.IsInf(remaining, 0) || remaining < 0 || remaining > 100):
				return quotaInvalid("--remaining must be between 0 and 100")
			case clear && (exhausted || resetsAt != "" || cmd.Flags().Changed("remaining")):
				return quotaInvalid("--clear takes neither --exhausted, --remaining nor --resets-at")
			case exhausted && cmd.Flags().Changed("remaining"):
				return quotaInvalid("choose either --exhausted or --remaining")
			case !clear && !exhausted && !cmd.Flags().Changed("remaining"):
				return quotaInvalid("--exhausted or --remaining is required")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			now := env.now().UTC().Truncate(time.Second)
			source := quota.Source(provider)
			state := env.state()
			doc := quotaReportDoc{Kind: quotaReportKind, SchemaVersion: 1, Provider: provider, Model: model}
			if clear {
				warnUnreadableQuotaReports(state, cmd.ErrOrStderr(), now, "so nothing was cleared")
				removed, err := state.ClearReport(source, model, now)
				if err != nil {
					return err
				}
				doc.Cleared = &removed
				return writeQuotaReport(cmd.OutOrStdout(), format, doc)
			}
			resets, err := quotaReportReset(cmd.Context(), env, source, resetsAt, now)
			if err != nil {
				return err
			}
			r := quota.Report{Provider: source, Model: model, ReportedAt: now, ResetsAt: resets.UTC(), Reporter: os.Getenv("PLY_ACTOR")}
			if cmd.Flags().Changed("remaining") {
				r.RemainingPercent = &remaining
				doc.RemainingPercent = &remaining
			}
			warnUnreadableQuotaReports(state, cmd.ErrOrStderr(), now, "and are replaced by this report")
			if err := state.WriteReport(r, now); err != nil {
				return err
			}
			policy := readAgentPolicyOrDefault(env.policy(), cmd.ErrOrStderr())
			doc.Exhausted, doc.ReportedAt, doc.ResetsAt, doc.Reporter = r.Exhausted(policy.MinRemainingPercent), agentTime(r.ReportedAt), agentTime(r.ResetsAt), &r.Reporter
			return writeQuotaReport(cmd.OutOrStdout(), format, doc)
		},
	}
	report.Flags().StringVar(&provider, "provider", "", "provider of the model: claude or codex")
	report.Flags().StringVar(&model, "model", "", "model ID, exactly as in the Goal's executor model")
	report.Flags().Float64Var(&remaining, "remaining", 0, "report the remaining model quota, from 0 to 100 percent")
	report.Flags().BoolVar(&exhausted, "exhausted", false, "report the model as used up")
	report.Flags().StringVar(&resetsAt, "resets-at", "", "when the model is available again, RFC 3339 (default: the provider's shared weekly reset)")
	report.Flags().BoolVar(&clear, "clear", false, "remove the report for the model")
	report.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return report
}

// warnUnreadableQuotaReports writes a warning on stderr when the report file
// cannot be read; effect says what that means for the command.
func warnUnreadableQuotaReports(state quota.State, stderr io.Writer, now time.Time, effect string) {
	if _, err := state.ReadReports(now); err != nil {
		fmt.Fprintf(stderr, "warning: quota reports could not be read, %s: %v\n", effect, err)
	}
}

type quotaReportDoc struct {
	RemainingPercent *float64 `json:"remaining_percent,omitempty"`
	Kind             string   `json:"kind"`
	SchemaVersion    int      `json:"schema_version"`
	Provider         string   `json:"provider"`
	Model            string   `json:"model"`
	Exhausted        bool     `json:"exhausted"`
	ReportedAt       string   `json:"reported_at,omitempty"`
	ResetsAt         string   `json:"resets_at,omitempty"`
	Reporter         *string  `json:"reporter,omitempty"`
	Cleared          *bool    `json:"cleared,omitempty"`
}

// quotaReportReset is the time a report holds until: --resets-at, or the
// future shared weekly reset the provider reports now.
func quotaReportReset(ctx context.Context, env quotaEnv, source quota.Source, resetsAt string, now time.Time) (time.Time, error) {
	if resetsAt != "" {
		resets, err := time.Parse(time.RFC3339, resetsAt)
		if err != nil {
			return resets, quotaInvalid("--resets-at must be an RFC 3339 time")
		}
		if !resets.After(now) {
			return resets, quotaInvalid("--resets-at must be in the future")
		}
		return resets, nil
	}
	var snapshot *quota.Snapshot
	var err error
	if source == quota.SourceCodex {
		snapshot, err = env.codex(ctx)
	} else {
		snapshot, err = env.claude()
	}
	if err != nil {
		snapshot = nil
	}
	resets, ok := quota.DefaultResetsAt(snapshot, now)
	if !ok {
		return resets, fmt.Errorf("resets_at_unknown: %s reports no future reset of a shared weekly window; pass --resets-at <RFC 3339 time>", source)
	}
	return resets, nil
}

func writeQuotaReport(w io.Writer, format string, doc quotaReportDoc) error {
	if format == "json" {
		return writeAssignmentJSON(w, doc)
	}
	line := fmt.Sprintf("%s %s reported exhausted, resets %s\n", doc.Provider, doc.Model, doc.ResetsAt)
	if doc.RemainingPercent != nil {
		line = fmt.Sprintf("%s %s reported %g%% remaining, resets %s\n", doc.Provider, doc.Model, *doc.RemainingPercent, doc.ResetsAt)
	}
	if doc.Cleared != nil {
		line = fmt.Sprintf("%s %s had no report\n", doc.Provider, doc.Model)
		if *doc.Cleared {
			line = fmt.Sprintf("%s %s report cleared\n", doc.Provider, doc.Model)
		}
	}
	_, err := io.WriteString(w, line)
	return err
}

// quotaPeriod is the period to read: --since and --until, by default the last eight days.
func quotaPeriod(now time.Time, since, until string) (time.Time, time.Time, error) {
	to := now.UTC().Truncate(time.Second)
	from := to.Add(-quotaHistoryPeriod)
	var err error
	if since != "" {
		if from, err = time.Parse(time.RFC3339, since); err != nil {
			return from, to, quotaInvalid("--since must be an RFC 3339 time")
		}
	}
	if until != "" {
		if to, err = time.Parse(time.RFC3339, until); err != nil {
			return from, to, quotaInvalid("--until must be an RFC 3339 time")
		}
	}
	return from, to, nil
}

// quotaHistoryJump is a fall between two points of a series that Ply
// classifies (see quota.ClassifyJump).
type quotaHistoryJump struct {
	At        string  `json:"at"`
	Kind      string  `json:"kind"`
	From      float64 `json:"from"`
	To        float64 `json:"to"`
	ReserveID *string `json:"reserve_id"`
}

// quotaHistorySeries is a series of ply quota history with its jumps.
type quotaHistorySeries struct {
	quotahistory.SeriesView
	Jumps []quotaHistoryJump `json:"jumps"`
}

// quotaHistoryJumps classifies the jumps of each series. An early reset gets
// the reserve whose observed_reset use, by an older Ply, names its series and
// the second of its point; a used list that cannot be read gives a warning and no IDs.
func quotaHistoryJumps(state quota.State, stderr io.Writer, series []quotahistory.SeriesView) []quotaHistorySeries {
	used, err := state.ReadUsedReserves()
	if err != nil {
		fmt.Fprintln(stderr, "warning: the used quota reserves could not be read; early resets have no reserve_id")
		logrus.Debugf("quota reserves: %v", err)
	}
	out := make([]quotaHistorySeries, 0, len(series))
	for _, s := range series {
		view := quotaHistorySeries{SeriesView: s, Jumps: []quotaHistoryJump{}}
		for i := 1; i < len(s.Points); i++ {
			previous, next := s.Points[i-1], s.Points[i]
			kind := quota.ClassifyJump(previous, next)
			if kind == "" {
				continue
			}
			jump := quotaHistoryJump{At: agentTime(next.At), Kind: kind, From: previous.Used, To: next.Used}
			for _, u := range used {
				if kind == quota.JumpEarlyReset && u.Reason == quota.UsedObservedReset && u.Series == s.ID && u.ObservedAt != nil && u.ObservedAt.Equal(next.At.Truncate(time.Second)) {
					id := u.ID
					jump.ReserveID = &id
				}
			}
			view.Jumps = append(view.Jumps, jump)
		}
		out = append(out, view)
	}
	return out
}

func writeQuotaHistoryText(w io.Writer, h quotahistory.History) error {
	var out strings.Builder
	for _, s := range h.Series {
		fmt.Fprintf(&out, "%s (%s): %d points", s.ID, s.Unit, len(s.Points))
		if n := len(s.Points); n > 0 {
			last := s.Points[n-1]
			fmt.Fprintf(&out, ", last %g at %s", last.Used, last.At.UTC().Format(time.RFC3339))
		}
		out.WriteString("\n")
	}
	for _, invalid := range h.Invalid {
		fmt.Fprintf(&out, "warning: %s line %d: %s\n", invalid.File, invalid.Line, invalid.Error)
	}
	_, err := io.WriteString(w, out.String())
	return err
}

func init() {
	readers := systemAgentQuotaReaders()
	RootCmd.AddCommand(newQuotaCommand(quotaEnv{state: readers.state, policy: readers.policy, historyDir: systemQuotaHistoryDirectory, now: time.Now, codex: readers.codex, claude: readers.claude}))
}
