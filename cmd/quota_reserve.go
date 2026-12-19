package cmd

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
	"github.com/sirupsen/logrus"
	"github.com/spf13/cobra"
)

func readQuotaReserves(stderr io.Writer, now time.Time) []quota.Reserve {
	reserves, err := quota.ReadReserves(now)
	if err != nil {
		fmt.Fprintln(stderr, "warning: quota reserves could not be read; none are shown or counted")
		logrus.Debugf("quota reserves: %v", err)
		return []quota.Reserve{}
	}
	return reserves
}

// useObservedQuotaReset uses the stored reset that an early reset between two
// written points of a weekly history series consumed. It says so on stderr,
// and warns there when it fails; the command's result never changes.
func useObservedQuotaReset(stderr io.Writer, series string, previous, next quotahistory.Point, now time.Time) {
	used, ok, err := quota.UseObservedReset(series, previous, next, now)
	if ok {
		fmt.Fprintf(stderr, "quota reserve %s used: %s was reset early at %s\n", used.ID, used.Series, agentTime(*used.ObservedAt))
	}
	if err != nil {
		fmt.Fprintf(stderr, "warning: quota reserve after the early reset of %s: %v\n", series, err)
	}
}

func newQuotaReserveCommand(env quotaEnv) *cobra.Command {
	root := &cobra.Command{Use: "reserve", Short: "Manage stored quota resets on this machine", Args: cobra.NoArgs,
		Long: "A stored reset counts as extra weekly capacity in ply agent choose until it is used, removed or expired.\n\n" +
			"Ply uses one itself when a command that records the weekly quota (see ply quota history) sees an early reset: the used\n" +
			"percent fell to almost nothing well before the reset time of the point before. The earliest unexpired claude weekly reset\n" +
			"(series claude.weekly) is then used as by use, with the reason observed_reset, and the command says so on stderr. If\n" +
			"Claude reset early for another reason, add the stored reset again with add. A codex full or model reset is never used\n" +
			"this way, since Codex also resets early without using a stored reset.\n\n" +
			"use is for a reset you used yourself (reason manual), and the only way a codex full or model reset is used. remove\n" +
			"takes out an entry that should not be there and keeps it under removed with removed_at. list shows the stored, the used\n" +
			"and the removed resets: JSON has reserves, used (with used_at, reason and, for observed_reset, series and observed_at)\n" +
			"and removed (with removed_at)."}
	for _, action := range []string{"add", "use", "list"} {
		root.AddCommand(newQuotaReserveAction(env, action))
	}
	root.AddCommand(newQuotaReserveRemoveCommand(env))
	root.AddCommand(newQuotaReserveAlertCommand(env))
	return root
}

func newQuotaReserveRemoveCommand(env quotaEnv) *cobra.Command {
	var id, format string
	c := &cobra.Command{Use: "remove", Short: "Remove one stored reset by ID without counting it as used", Args: cobra.NoArgs,
		Long: "Take the stored reset with --id out of the list, also when it has expired or has a type this Ply does not know.\n" +
			"It is for an entry that was registered by mistake. Unlike use, remove tells of no reset: the model reports stay,\n" +
			"and the entry is not added to the used resets. It is kept, with removed_at, in the removed resets that list shows.\n" +
			"The answer is the removed entry as it was stored.",
		RunE: func(c *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return quotaInvalid("--format must be text or json")
			}
			if id == "" {
				return quotaInvalid("--id is required")
			}
			removed, err := quota.RemoveReserve(id, env.now())
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(c.OutOrStdout(), removed)
			}
			_, err = fmt.Fprintf(c.OutOrStdout(), "%s removed\n", id)
			return err
		}}
	c.Flags().StringVar(&id, "id", "", "reserve ID (required)")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

func newQuotaReserveAction(env quotaEnv, action string) *cobra.Command {
	var provider, kind, model, id, expires, format string
	c := &cobra.Command{Use: action, Short: map[string]string{"add": "Add one stored reset", "use": "Remove the earliest matching reset or a specific ID, and the model reports it resets", "list": "Show unexpired stored resets and the used and removed ones"}[action], Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if format != "text" && format != "json" {
			return quotaInvalid("--format must be text or json")
		}
		now := env.now()
		if action == "list" {
			reserves, err := quota.ReadReserves(now)
			if err != nil {
				return err
			}
			used, err := quota.ReadUsedReserves()
			if err != nil {
				return err
			}
			removed, err := quota.ReadRemovedReserves()
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(c.OutOrStdout(), struct {
					Kind     string                 `json:"kind"`
					Reserves []quota.Reserve        `json:"reserves"`
					Used     []quota.UsedReserve    `json:"used"`
					Removed  []quota.RemovedReserve `json:"removed"`
				}{quota.ReservesKind, reserves, used, removed})
			}
			if err := writeQuotaReservesText(c.OutOrStdout(), reserves); err != nil {
				return err
			}
			if err := writeQuotaUsedReservesText(c.OutOrStdout(), used); err != nil {
				return err
			}
			return writeQuotaRemovedReservesText(c.OutOrStdout(), removed)
		}
		source := quota.Source(provider)
		if err := quota.ValidateReserveType(source, kind, model); err != nil {
			return quotaInvalid(err.Error())
		}
		var r quota.Reserve
		var err error
		if action == "add" {
			at, parseErr := time.Parse(time.RFC3339, expires)
			if parseErr != nil {
				return quotaInvalid("--expires must be an RFC 3339 time")
			}
			r, err = quota.AddReserve(quota.Reserve{Provider: source, Kind: kind, Model: model, ExpiresAt: at}, now)
		} else {
			r, err = quota.UseReserve(source, kind, model, id, now)
		}
		if errors.Is(err, quota.ErrReserveExpired) {
			return quotaInvalid(err.Error())
		}
		if err != nil {
			return err
		}
		if format == "json" {
			return writeAssignmentJSON(c.OutOrStdout(), r)
		}
		return writeQuotaReservesText(c.OutOrStdout(), []quota.Reserve{r})
	}}
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	if action != "list" {
		c.Flags().StringVar(&provider, "provider", "", "provider: claude or codex")
		c.Flags().StringVar(&kind, "kind", "", "reset type: claude weekly/model or codex full")
		c.Flags().StringVar(&model, "model", "", "model ID (required for kind model)")
	}
	if action == "add" {
		c.Flags().StringVar(&expires, "expires", "", "expiry time, RFC 3339")
	}
	if action == "use" {
		c.Flags().StringVar(&id, "id", "", "reserve ID (default: earliest matching expiry)")
	}
	return c
}

func writeQuotaReservesText(w io.Writer, reserves []quota.Reserve) error {
	for _, r := range reserves {
		if _, err := fmt.Fprintf(w, "%s %s\n", r.ID, quotaReserveDetails(r)); err != nil {
			return err
		}
	}
	return nil
}

// writeQuotaUsedReservesText writes a used reset as its stored line followed
// by used, the time, the reason and, when it was observed, the series and the
// observation time of the early reset.
func writeQuotaUsedReservesText(w io.Writer, used []quota.UsedReserve) error {
	for _, u := range used {
		line := fmt.Sprintf("%s %s used %s %s", u.ID, quotaReserveDetails(u.Reserve), agentTime(u.UsedAt), u.Reason)
		if u.ObservedAt != nil {
			line += fmt.Sprintf(" %s %s", u.Series, agentTime(*u.ObservedAt))
		}
		if _, err := fmt.Fprintln(w, line); err != nil {
			return err
		}
	}
	return nil
}

// writeQuotaRemovedReservesText writes a removed reset as its stored line
// followed by removed and the time.
func writeQuotaRemovedReservesText(w io.Writer, removed []quota.RemovedReserve) error {
	for _, r := range removed {
		if _, err := fmt.Fprintf(w, "%s %s removed %s\n", r.ID, quotaReserveDetails(r.Reserve), agentTime(r.RemovedAt)); err != nil {
			return err
		}
	}
	return nil
}

func quotaReserveDetails(r quota.Reserve) string {
	kind := r.Kind
	if r.Model != "" {
		kind += " " + r.Model
	}
	return fmt.Sprintf("%s %s expires %s", r.Provider, kind, agentTime(r.ExpiresAt))
}
