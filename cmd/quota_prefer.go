package cmd

import (
	"fmt"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/spf13/cobra"
)

func newQuotaPreferCommand(env quotaEnv) *cobra.Command {
	var until, reason string
	var clear bool
	c := &cobra.Command{Use: "prefer [codex|claude]", Short: "Prefer a provider until a given time", RunE: func(c *cobra.Command, args []string) error {
		if clear {
			if len(args) != 0 || c.Flags().Changed("until") || c.Flags().Changed("reason") {
				return quotaInvalid("--clear takes no provider, --until or --reason")
			}
			if err := env.state().ClearPreference(); err != nil {
				return err
			}
			fmt.Fprintln(c.OutOrStdout(), "Quota preference cleared")
			return nil
		}
		if len(args) != 1 || (args[0] != string(quota.SourceCodex) && args[0] != string(quota.SourceClaude)) {
			return quotaInvalid("expected codex or claude")
		}
		if strings.TrimSpace(reason) == "" {
			return quotaInvalid("--reason is required")
		}
		expires, err := time.Parse(time.RFC3339, until)
		if err != nil {
			expires, err = time.Parse(time.DateOnly, until)
		}
		if err != nil {
			return quotaInvalid("--until must be RFC 3339 or YYYY-MM-DD (00:00 UTC)")
		}
		now := env.now().UTC()
		if !expires.After(now) {
			return quotaInvalid("--until must be in the future")
		}
		p := quota.Preference{Kind: quota.PreferenceKind, Provider: quota.Source(args[0]), Until: expires.UTC(), Reason: reason, SetAt: now}
		if err := env.state().WritePreference(p); err != nil {
			return err
		}
		fmt.Fprintf(c.OutOrStdout(), "%s preferred until %s: %s\n", p.Provider, agentTime(p.Until), p.Reason)
		return nil
	}}
	c.Flags().StringVar(&until, "until", "", "future expiry, RFC 3339 or YYYY-MM-DD (00:00 UTC)")
	c.Flags().StringVar(&reason, "reason", "", "owner's reason for the preference")
	c.Flags().BoolVar(&clear, "clear", false, "remove the current preference")
	return c
}
