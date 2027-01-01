package plannerusage

import (
	"cmp"
	"slices"
	"time"
)

const (
	Kind     = "PlyPlannerUsage@1"
	TimeZone = "Europe/Oslo"
	Dates    = 14
)

const (
	CoverageKnown   = "known"
	CoveragePartial = "partial"
	CoverageNone    = "none"
)

const (
	OutcomeOK    = "ok"
	OutcomeError = "error"
)

type Report struct {
	Kind            string           `json:"kind"`
	ObservedAt      string           `json:"observed_at"`
	TimeZone        string           `json:"time_zone"`
	From            string           `json:"from"`
	To              string           `json:"to"`
	ProjectOutcomes []ProjectOutcome `json:"project_outcomes"`
	Agents          []AgentUsage     `json:"agents"`
}

type ProjectOutcome struct {
	Project       string  `json:"project"`
	Outcome       string  `json:"outcome"`
	Error         string  `json:"error,omitempty"`
	MeasuredSince *string `json:"measured_since"`
}

type AgentUsage struct {
	Project string     `json:"project"`
	Name    string     `json:"name"`
	Repo    string     `json:"repo"`
	Days    []DayUsage `json:"days"`
}

type DayUsage struct {
	Date     string           `json:"date"`
	Coverage string           `json:"coverage"`
	Usage    []Row            `json:"usage"`
	Inferred []Row            `json:"inferred_usage"`
	Context  []ContextReading `json:"context"`
}

type ContextReading struct {
	At                 string `json:"at"`
	ContextUsedPercent int    `json:"context_used_percent"`
}

type Row struct {
	Provider  string  `json:"provider"`
	Model     *string `json:"model"`
	New       *int64  `json:"new_tokens"`
	CacheRead *int64  `json:"cache_read_tokens"`
	Total     *int64  `json:"total_tokens"`
}

type Agent struct {
	Name string
	Repo string
}

type Project struct {
	ID            string
	Agents        []Agent
	Measured      Measured
	Starts        []Start
	LogBrokenFrom *time.Time
	Err           string
}

func NewReport(now time.Time, zone *time.Location, projects []Project, context []ContextChange) Report {
	now = now.UTC().Truncate(time.Second)
	from := FirstDate(now, zone)
	report := Report{
		Kind: Kind, ObservedAt: now.Format(time.RFC3339), TimeZone: TimeZone,
		From: from.Format(time.DateOnly), To: from.AddDate(0, 0, Dates-1).Format(time.DateOnly),
		ProjectOutcomes: []ProjectOutcome{}, Agents: []AgentUsage{},
	}
	for _, project := range projects {
		outcome := ProjectOutcome{Project: project.ID, Outcome: OutcomeOK, Error: project.Err}
		if project.Err != "" {
			outcome.Outcome = OutcomeError
			project.Measured = Measured{}
		}
		if since := project.Measured.MeasuredSince; !since.IsZero() {
			outcome.MeasuredSince = new(since.UTC().Format(time.RFC3339))
		}
		report.ProjectOutcomes = append(report.ProjectOutcomes, outcome)
		for _, agent := range project.Agents {
			usage := AgentUsage{Project: project.ID, Name: agent.Name, Repo: agent.Repo}
			for i := range Dates {
				usage.Days = append(usage.Days, project.day(agent.Name, from.AddDate(0, 0, i), now, context))
			}
			report.Agents = append(report.Agents, usage)
		}
	}
	return report
}

func (p Project) day(name string, start, now time.Time, context []ContextChange) DayUsage {
	date := start.Format(time.DateOnly)
	day := DayUsage{Date: date, Coverage: CoverageNone, Usage: p.rows(name, date, BindingDirect), Inferred: p.rows(name, date, BindingInferred),
		Context: p.context(name, date, start.Location(), now, context)}
	switch {
	case p.covered(name, start, now):
		day.Coverage = CoverageKnown
	case len(day.Usage) > 0:
		day.Coverage = CoveragePartial
	}
	return day
}

func (p Project) context(name, date string, zone *time.Location, now time.Time, changes []ContextChange) []ContextReading {
	readings := []ContextReading{}
	for _, change := range changes {
		direct := slices.ContainsFunc(p.Measured.Sessions, func(session Session) bool {
			return session.Actor == change.Actor && session.Name == name && session.Binding == BindingDirect
		})
		if direct && !change.At.After(now) && change.At.In(zone).Format(time.DateOnly) == date {
			readings = append(readings, ContextReading{At: change.At.UTC().Format(time.RFC3339), ContextUsedPercent: change.Percent})
		}
	}
	return readings
}

func (p Project) rows(name, date string, binding Binding) []Row {
	type key struct{ provider, model string }
	sums := map[key]*parts{}
	for _, session := range p.Measured.Sessions {
		if session.Name != name || session.Binding != binding {
			continue
		}
		for _, held := range session.Held {
			for _, day := range held.Days {
				if day.Date != date {
					continue
				}
				k := key{session.provider(), modelName(day.Model)}
				if sums[k] == nil {
					sums[k] = &parts{}
				}
				sums[k].fresh.add(day.New)
				sums[k].cacheRead.add(day.CacheRead)
				sums[k].total.add(day.Total)
			}
		}
	}
	rows := make([]Row, 0, len(sums))
	for k, sum := range sums {
		row := Row{Provider: k.provider, New: sum.fresh.value(), CacheRead: sum.cacheRead.value(), Total: sum.total.value()}
		if k.model != "" {
			row.Model = &k.model
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b Row) int {
		return cmp.Or(cmp.Compare(a.Provider, b.Provider), cmp.Compare(modelName(a.Model), modelName(b.Model)))
	})
	return rows
}

func (p Project) covered(name string, start, now time.Time) bool {
	measured := p.Measured
	end := start.AddDate(0, 0, 1)
	if measured.MeasuredSince.IsZero() || measured.MeasuredSince.After(start) || measured.RecordedAt.Before(end) {
		return false
	}
	if p.LogBrokenFrom != nil && p.LogBrokenFrom.Before(end) {
		return false
	}
	var starts []Start
	for _, logged := range p.Starts {
		if logged.Name == name && !logged.At.Before(measured.StartsFrom(now, start.Location())) && !logged.At.Before(measured.MeasuredSince) {
			starts = append(starts, logged)
		}
	}
	slices.SortStableFunc(starts, func(a, b Start) int { return a.At.Compare(b.At) })
	found := paired(starts, measured.Sessions, BindingDirect)
	if at, waiting := measured.Open[name]; waiting {
		starts, found = append([]Start{{Name: name, At: at}}, starts...), append([]bool{false}, found...)
	}
	for i, logged := range starts {
		if found[i] || logged.At.After(end) {
			continue
		}
		replaced := false
		for j := i + 1; j < len(starts) && !replaced; j++ {
			if found[j] {
				replaced = starts[j].At.Before(start)
				break
			}
		}
		if !replaced {
			return false
		}
	}
	for _, session := range measured.Sessions {
		if session.Name != name || session.Binding != BindingDirect {
			continue
		}
		if session.FirstEventAt.IsZero() {
			return false
		}
		if !session.FirstEventAt.After(end) && session.CurrentAt.Before(end) {
			return false
		}
		for _, held := range session.Held {
			if !held.GoneAt.IsZero() && held.CurrentAt.Before(end) && held.GoneAt.After(start) {
				return false
			}
		}
	}
	return true
}
