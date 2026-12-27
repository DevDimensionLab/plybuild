package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/loop"
	notification "github.com/devdimensionlab/plybuild/internal/workflownotification"
	"github.com/spf13/cobra"
)

const quotaAlertWouldSend = "would_send"

type quotaReserveAlert struct {
	ReserveID  string `json:"reserve_id"`
	EventID    string `json:"event_id,omitempty"`
	Status     string `json:"status"`
	Title      string `json:"title,omitempty"`
	Summary    string `json:"summary,omitempty"`
	NextAction string `json:"next_action,omitempty"`
}

type quotaReserveAlertResult struct {
	Reserves int                 `json:"reserves"`
	Alerts   []quotaReserveAlert `json:"alerts"`
}

func readQuotaAlertProviders(ctx context.Context, env quotaEnv, now time.Time) ([]agentProvider, error) {
	codex, codexErr := env.codex(ctx)
	claude, claudeErr := env.claude()
	providers := []agentProvider{
		agentProviderResult(quota.SourceCodex, codex, codexErr, now),
		agentProviderResult(quota.SourceClaude, claude, claudeErr, now),
	}
	for _, p := range providers {
		if p.Status == agentStatusError {
			return nil, errAgentQuotaFailed
		}
	}
	return providers, nil
}

func quotaAlertRemaining(providers []agentProvider, source quota.Source) string {
	for _, p := range providers {
		if p.Source != string(source) || p.Status != agentStatusOK || p.Snapshot == nil || len(p.Snapshot.Windows) == 0 {
			continue
		}
		windows := make([]string, 0, len(p.Snapshot.Windows))
		for _, w := range p.Snapshot.Windows {
			windows = append(windows, fmt.Sprintf("%s %g %% igjen", w.Label, w.RemainingPercent))
		}
		return strings.Join(windows, ", ")
	}
	return "ukjent"
}

func quotaAlertText(text string, maxChars int) string {
	for i := range text {
		if maxChars == 0 {
			return text[:i]
		}
		maxChars--
	}
	return text
}

func newQuotaReserveAlertCommand(env quotaEnv) *cobra.Command {
	var route, at, format string
	var dryRun bool
	c := &cobra.Command{
		Use:   "alert",
		Short: "Warn when a stored quota reset is about to expire",
		Long: "Send one notification per reserve within 48 hours of expiry and again within 6 hours. " +
			"Only the tightest reached threshold applies. An event is never sent twice. " +
			"Use --dry-run to show the notices without sending.",
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return quotaInvalid("--format must be text or json")
			}
			now := env.now()
			if c.Flags().Changed("now") {
				var err error
				now, err = time.Parse(time.RFC3339, at)
				if err != nil {
					return quotaInvalid("--now must be an RFC 3339 time")
				}
			}
			reserves, err := env.state().ReadReserves(now)
			if err != nil {
				return err
			}
			result := quotaReserveAlertResult{Reserves: len(reserves), Alerts: make([]quotaReserveAlert, 0, len(reserves))}
			var providers []agentProvider
			zone, err := time.LoadLocation("Europe/Oslo")
			if err != nil {
				return err
			}
			for _, reserve := range reserves {
				alert := quotaReserveAlert{ReserveID: reserve.ID, Status: notification.QuotaAlertSkipped}
				switch left := reserve.ExpiresAt.Sub(now); {
				case left <= 6*time.Hour:
					alert.EventID = reserve.ID + "-6h"
					alert.Title = "Kvote går ut innen 6h: "
				case left <= 48*time.Hour:
					alert.EventID = reserve.ID + "-48h"
					alert.Title = "Kvote går ut innen 48h: "
				default:
					result.Alerts = append(result.Alerts, alert)
					continue
				}
				if providers == nil {
					providers, err = readQuotaAlertProviders(c.Context(), env, now)
					if err != nil {
						return err
					}
				}
				kind := reserve.Kind
				if reserve.Model != "" {
					kind += " " + reserve.Model
				}
				name := string(reserve.Provider) + " " + kind
				alert.Title = quotaAlertText(alert.Title+name, 60)
				alert.Summary = quotaAlertText(fmt.Sprintf("%s går ut %s. Nå: %s", name,
					reserve.ExpiresAt.In(zone).Format("02.01 kl. 15:04"),
					quotaAlertRemaining(providers, reserve.Provider)), 100)
				alert.NextAction = "Bruk kvoten før den går ut, hvis det lønner seg."
				if dryRun {
					alert.Status = quotaAlertWouldSend
				} else {
					deps := notification.SystemDependencies()
					if c.Flags().Changed("now") {
						deps.Now = func() time.Time { return now }
					}
					alert.Status, err = notification.SendQuotaAlert(deps, route, notification.QuotaAlert{
						ReserveID: alert.ReserveID, EventID: alert.EventID,
						Title: alert.Title, Summary: alert.Summary, NextAction: alert.NextAction,
					})
					if err != nil {
						alert.Status = "failed"
						err = fmt.Errorf("quota reserve alert %s: %w", alert.EventID, err)
					}
				}
				result.Alerts = append(result.Alerts, alert)
				if err != nil {
					break
				}
			}
			if err != nil {
				return errors.Join(err, writeQuotaReserveAlerts(c, format, result))
			}
			if err := writeQuotaReserveAlerts(c, format, result); err != nil {
				return err
			}
			sent := 0
			for _, alert := range result.Alerts {
				if alert.Status == notification.QuotaAlertSent {
					sent++
				}
			}
			return writeLoopReceipt(loop.Count{Label: "Sendte varsler", Value: sent, Effect: loop.Created})
		},
	}
	c.Flags().StringVar(&route, "route", "", "notification route JSON file (default ply-log)")
	c.Flags().StringVar(&at, "now", "", "current time, RFC 3339 (defaults to the system clock)")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "show due notices without sending or writing notification state")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

func writeQuotaReserveAlerts(c *cobra.Command, format string, result quotaReserveAlertResult) error {
	out := c.OutOrStdout()
	if format == "json" {
		return writeAssignmentJSON(out, result)
	}
	for _, a := range result.Alerts {
		var err error
		switch {
		case a.Status == quotaAlertWouldSend:
			_, err = fmt.Fprintf(out, "%s %s: %s — %s %s\n", a.EventID, a.Status, a.Title, a.Summary, a.NextAction)
		case a.EventID != "":
			_, err = fmt.Fprintf(out, "%s %s\n", a.EventID, a.Status)
		default:
			_, err = fmt.Fprintf(out, "%s %s\n", a.ReserveID, a.Status)
		}
		if err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(out, "Reserves: %d\n", result.Reserves)
	return err
}
