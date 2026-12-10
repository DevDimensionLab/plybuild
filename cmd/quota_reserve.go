package cmd

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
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

func newQuotaReserveCommand(env quotaEnv) *cobra.Command {
	root := &cobra.Command{Use: "reserve", Short: "Manage stored quota resets on this machine", Args: cobra.NoArgs}
	for _, action := range []string{"add", "use", "list"} {
		root.AddCommand(newQuotaReserveAction(env, action))
	}
	return root
}

func newQuotaReserveAction(env quotaEnv, action string) *cobra.Command {
	var provider, kind, model, id, expires, format string
	c := &cobra.Command{Use: action, Short: map[string]string{"add": "Add one stored reset", "use": "Remove the earliest matching reset or a specific ID, and the model reports it resets", "list": "Show unexpired stored resets"}[action], Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if format != "text" && format != "json" {
			return quotaInvalid("--format must be text or json")
		}
		now := env.now()
		if action == "list" {
			reserves, err := quota.ReadReserves(now)
			if err != nil {
				return err
			}
			if format == "json" {
				return writeAssignmentJSON(c.OutOrStdout(), struct {
					Kind     string          `json:"kind"`
					Reserves []quota.Reserve `json:"reserves"`
				}{quota.ReservesKind, reserves})
			}
			return writeQuotaReservesText(c.OutOrStdout(), reserves)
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

func quotaReserveDetails(r quota.Reserve) string {
	kind := r.Kind
	if r.Model != "" {
		kind += " " + r.Model
	}
	return fmt.Sprintf("%s %s expires %s", r.Provider, kind, agentTime(r.ExpiresAt))
}
