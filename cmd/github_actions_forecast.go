package cmd

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/quotahistory"
)

const (
	actionsForecastDay      = 24 * time.Hour
	actionsForecastLookback = 7 * actionsForecastDay
)

type githubActionsForecast struct {
	State                 string   `json:"state"`
	Reason                string   `json:"reason,omitempty"`
	Period                string   `json:"period,omitempty"`
	ResetsAt              string   `json:"resets_at,omitempty"`
	OldestAt              string   `json:"oldest_at,omitempty"`
	MinutesPerDay         *float64 `json:"minutes_per_day,omitempty"`
	ProjectedTotalMinutes *float64 `json:"projected_total_minutes,omitempty"`
	EventID               string   `json:"event_id,omitempty"`
}

func forecastGitHubActionsQuota(env githubActionsEnv, q githubActionsQuota, period time.Time) githubActionsForecast {
	f := githubActionsForecast{State: "deferred", Reason: "quota_unavailable"}
	if q.Error != nil {
		return f
	}
	f.Period, f.ResetsAt = period.Format("2006-01"), q.ResetsAt
	if q.Limit == nil {
		f.Reason = "missing_limit"
		return f
	}
	now := env.now().UTC()
	reset := period.AddDate(0, 1, 0)
	observed, err := time.Parse(time.RFC3339, q.ObservedAt)
	if err != nil || observed.Before(period) || observed.After(now) || !now.Before(reset) || observed.Before(now.Add(-actionsForecastLookback)) {
		f.Reason = "quota_outside_current_window"
		return f
	}
	if *q.Used < 0 {
		f.Reason = "conflicting_quota"
		return f
	}
	if *q.Remaining == 0 {
		f.State, f.Reason, f.EventID = "exhausted", "", "github-actions-"+f.Period
		return f
	}
	dir, err := env.historyDir()
	if err != nil {
		f.Reason = "history_unavailable"
		return f
	}
	history, err := quotahistory.Open(dir).Read([]string{q.ID}, now.Add(-quotaHistoryPeriod), now)
	if err != nil {
		f.Reason = "history_unavailable"
		return f
	}
	if len(history.Invalid) != 0 {
		f.Reason = "invalid_history"
		return f
	}
	since := now.Add(-actionsForecastLookback)
	if since.Before(period) {
		since = period
	}
	oldest, delta, reason := actionsForecastUsage(history.Series[0].Points, since, observed, reset, float64(*q.Limit), float64(*q.Used))
	if reason != "" {
		f.Reason = reason
		return f
	}
	span := observed.Sub(oldest)
	additional := delta * (float64(reset.Sub(now)) / float64(span))
	rate := math.Round(delta*(float64(actionsForecastDay)/float64(span))*100) / 100
	total := math.Round((float64(*q.Used)+additional)*100) / 100
	f.State, f.Reason = "within_quota", ""
	if additional > float64(*q.Remaining) {
		f.State, f.EventID = "risk", "github-actions-"+f.Period
	}
	f.OldestAt = githubActionsTime(oldest)
	f.MinutesPerDay, f.ProjectedTotalMinutes = &rate, &total
	return f
}

// The history store returns points in observation order. Use the current billing
// reading as the endpoint even when the history store did not add it.
func actionsForecastUsage(points []quotahistory.Point, since, observed, reset time.Time, limit, used float64) (time.Time, float64, string) {
	oldest, oldestUsed := observed, used
	var previousUsed float64
	for _, p := range points {
		if p.At.Before(since) || p.At.After(observed) {
			continue
		}
		if p.ResetsAt == nil || !p.ResetsAt.Equal(reset) {
			return time.Time{}, 0, "conflicting_history_period"
		}
		if p.Limit == nil || *p.Limit != limit || p.Used < 0 || math.Trunc(p.Used) != p.Used || p.At.Equal(observed) && p.Used != used {
			return time.Time{}, 0, "conflicting_history_limit_or_usage"
		}
		if p.Used < previousUsed || p.Used > used {
			return time.Time{}, 0, "decreasing_usage"
		}
		if oldest.Equal(observed) {
			oldest, oldestUsed = p.At, p.Used
		}
		previousUsed = p.Used
	}
	if observed.Sub(oldest) < actionsForecastDay {
		return time.Time{}, 0, "less_than_one_day_of_history"
	}
	return oldest, used - oldestUsed, ""
}

func (f githubActionsForecast) text() string {
	switch {
	case f.ProjectedTotalMinutes != nil:
		return fmt.Sprintf("Forecast: %s, %.2f minutes at reset\n", strings.ReplaceAll(f.State, "_", " "), *f.ProjectedTotalMinutes)
	case f.Reason != "":
		return fmt.Sprintf("Forecast: %s (%s)\n", f.State, strings.ReplaceAll(f.Reason, "_", " "))
	default:
		return fmt.Sprintf("Forecast: %s\n", f.State)
	}
}
