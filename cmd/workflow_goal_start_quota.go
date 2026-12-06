package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

// maxQuotaOverride is the longest reason a Task journal reference holds.
const maxQuotaOverride = 256

type goalQuotaGuardView struct {
	Status    string                  `json:"status"`
	Code      string                  `json:"code,omitempty"`
	Report    *agentModelReport       `json:"report,omitempty"`
	Providers []goalQuotaProviderView `json:"providers"`
}

type goalQuotaProviderView struct {
	Source           string   `json:"source"`
	Unknown          string   `json:"unknown,omitempty"`
	RatePerDay       *float64 `json:"rate_per_day,omitempty"`
	RemainingPercent *float64 `json:"remaining_percent,omitempty"`
	ResetsAt         string   `json:"resets_at,omitempty"`
	ObservedAt       string   `json:"observed_at,omitempty"`
}

// checkGoalQuota reads the quota as ply agent does and the reports that
// hold, and asks the guard about the Goal's executor.
func checkGoalQuota(ctx context.Context, stderr io.Writer, readers agentQuotaReaders, provider, model string) quota.Guard {
	codex, codexErr := readers.codex(ctx)
	claude, claudeErr := readers.claude()
	now := readers.now()
	return quota.CheckStart(quota.Source(provider), model, quota.Reading{Snapshot: codex, Err: codexErr}, quota.Reading{Snapshot: claude, Err: claudeErr}, readQuotaReports(stderr, now), now)
}

func goalQuotaView(g quota.Guard) goalQuotaGuardView {
	view := goalQuotaGuardView{Status: g.Status, Code: g.Code, Providers: []goalQuotaProviderView{}}
	if g.Report != nil {
		view.Report = &agentModelReports(g.Report.Provider, []quota.Report{*g.Report})[0]
	}
	for _, p := range g.Providers {
		provider := goalQuotaProviderView{Source: string(p.Source), Unknown: p.Unknown, ResetsAt: p.ResetsAt, ObservedAt: p.ObservedAt}
		if p.Unknown == "" {
			provider.RatePerDay, provider.RemainingPercent = &p.RatePerDay, &p.RemainingPercent
		}
		view.Providers = append(view.Providers, provider)
	}
	return view
}

// warnUnknownQuota tells that the providers were not compared, once per
// provider whose quota is unknown.
func warnUnknownQuota(stderr io.Writer, g quota.Guard) {
	if g.Status != quota.GuardUnknown {
		return
	}
	for _, p := range g.Providers {
		if p.Unknown != "" {
			fmt.Fprintf(stderr, "warning: quota of %s is unknown (%s); the quota guard did not compare the providers\n", p.Source, p.Unknown)
		}
	}
}

func goalQuotaProviderText(p quota.GuardProvider) string {
	if p.Unknown != "" {
		return fmt.Sprintf("%s unknown (%s)", p.Source, p.Unknown)
	}
	return fmt.Sprintf("%s %.1f %%/day (%.1f%% remaining, resets %s, observed %s)", p.Source, p.RatePerDay, p.RemainingPercent, p.ResetsAt, p.ObservedAt)
}

// goalQuotaRefusal is the error of a refused start: what was found for each
// provider and what the starter can do.
func goalQuotaRefusal(g quota.Guard, provider, model string) error {
	var rates []string
	for _, p := range g.Providers {
		rates = append(rates, goalQuotaProviderText(p))
	}
	found := fmt.Sprintf("%s has under a third of the other provider's quota rate", provider)
	if g.Report != nil {
		found = fmt.Sprintf("%s model %s is reported used up until %s (%s %s", provider, model, agentTime(g.Report.ResetsAt), agentReportSource, agentTime(g.Report.ReportedAt))
		if g.Report.Reporter != "" {
			found += " by " + g.Report.Reporter
		}
		found += ")"
	}
	return fmt.Errorf("%s: %s. Quota left per day until the reset: %s. Choose the other provider or another model with a new Goal revision, or start anyway with --quota-override \"<reason>\"",
		g.Code, found, strings.Join(rates, "; "))
}

// quotaOverrideRefs are the journal references of a start that overrode the
// guard: the reason, the refusal code and the rate of each provider.
func quotaOverrideRefs(refs map[string]string, g quota.Guard, reason string) {
	refs["quota_override"], refs["quota_code"] = reason, g.Code
	for _, p := range g.Providers {
		rate := "unknown"
		if p.Unknown == "" {
			rate = fmt.Sprintf("%.1f", p.RatePerDay)
		}
		refs["quota_rate_"+string(p.Source)] = rate
	}
}

func validQuotaOverride(reason string) error {
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("--quota-override requires a reason")
	}
	if utf8.RuneCountInString(reason) > maxQuotaOverride {
		return fmt.Errorf("--quota-override takes a reason of at most %d characters", maxQuotaOverride)
	}
	return nil
}
