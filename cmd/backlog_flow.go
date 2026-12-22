package cmd

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	flowNoOwner         = "no_owner"
	flowNoWakeJob       = "no_wake_job"
	flowWakeJobDisabled = "wake_job_disabled"
	flowNewNotAssessed  = "new_not_assessed"
	flowReadyUntouched  = "ready_untouched"
	flowWakeWithoutWork = "wake_without_work"
	flowOwnerCardAge    = "owner_card_age"

	flowNewLimit   = time.Hour
	flowReadyLimit = 12 * time.Hour
	flowWakeLimit  = 3
	flowCardLimit  = 48 * time.Hour
)

type flowRule struct {
	ID    string `json:"id"`
	Text  string `json:"text"`
	Limit any    `json:"limit,omitempty"`
}

var flowRules = []flowRule{
	{flowNoOwner, "The open item has no owner", nil},
	{flowNoWakeJob, "The owner has no enabled wake job in this project", nil},
	{flowNewNotAssessed, "The item has stayed new without an assessment", flowAge(flowNewLimit)},
	{flowReadyUntouched, "The ready item has no recent phase change, assessment or note", flowAge(flowReadyLimit)},
	{flowWakeWithoutWork, "The owner's most recent wake runs found no actionable work", flowWakeLimit},
	{flowOwnerCardAge, "The question has waited for the owner", flowAge(flowCardLimit)},
}

type flowDependency struct {
	Item  string        `json:"item"`
	Title string        `json:"title"`
	Phase backlog.Phase `json:"phase"`
}

type flowQuestion struct {
	ID    string   `json:"id"`
	Age   string   `json:"age"`
	Items []string `json:"items"`
}

type flowWaiting struct {
	Item     *string         `json:"item"`
	Agent    *string         `json:"agent"`
	Phase    backlog.Phase   `json:"phase"`
	Since    string          `json:"since"`
	Age      string          `json:"age"`
	WaitsOn  *flowDependency `json:"waits_on"`
	Question *flowQuestion   `json:"question"`
}

type flowStuck struct {
	Item     *string         `json:"item"`
	Title    string          `json:"title,omitempty"`
	Agent    *string         `json:"agent"`
	Phase    backlog.Phase   `json:"phase,omitempty"`
	Rule     string          `json:"rule"`
	Since    *string         `json:"since"`
	Cause    string          `json:"cause"`
	WaitsOn  *flowDependency `json:"waits_on"`
	Question *flowQuestion   `json:"question"`
}

type backlogFlow struct {
	Kind          string        `json:"kind"`
	SchemaVersion int           `json:"schema_version"`
	Project       string        `json:"project"`
	ObservedAt    time.Time     `json:"observed_at"`
	Rules         []flowRule    `json:"rules"`
	Stuck         []flowStuck   `json:"stuck"`
	Waiting       []flowWaiting `json:"waiting"`
	Burndown      []flowDay     `json:"burndown"`
}

func newBacklogFlowCommand(resolve func(string) (backlogPaths, error), now func() time.Time) *cobra.Command {
	var project, filter string
	var format string
	check := func(n int) cobra.PositionalArgs {
		return func(_ *cobra.Command, args []string) error {
			switch {
			case len(args) != n:
				return backlogInvalidArguments(fmt.Sprintf("expected %d positional arguments, got %d", n, len(args)))
			case project == "":
				return backlogInvalidArguments("--project is required")
			case format != "json":
				return backlogInvalidArguments("--format must be json")
			}
			return backlog.ValidateAgent(filter)
		}
	}
	command := &cobra.Command{
		Use:   "flow",
		Short: "Show stuck and waiting backlog items and daily burndown",
		Long: `Read the project's backlog, wake runs and unanswered questions.
Each burndown row gives the day, its local midnight (start, RFC 3339 with
offset), intake (in), departures (out), open count and oldest open item.

Stuck rows give the rule, cause and since, which can be null when there is no
start time. A missing or disabled wake job has cause no_wake_job or
wake_job_disabled. Every waiting row includes age. Agent is null when unknown.
An item waiting on another item has item and waits_on. An unanswered question
has item set to null and question with id, age and the list of open items
mentioned on the card. Cards older than 48 hours also appear in stuck.`,
		Example: "  ply backlog flow --project ply --format json",
		Args:    check(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			view, err := readBacklogFlow(resolve, project, now())
			if err != nil {
				return err
			}
			flow, err := view.overview(filter)
			if err != nil {
				return err
			}
			return writeBacklogJSON(cmd.OutOrStdout(), flow)
		},
	}
	command.PersistentFlags().StringVar(&project, "project", "", "project ID")
	command.PersistentFlags().StringVar(&format, "format", "json", "output format (json)")
	command.Flags().StringVar(&filter, "agent", "", "only items and wake runs of this owner")
	command.AddCommand(&cobra.Command{
		Use:   "item <item-id>",
		Short: "Show the recorded timeline of a backlog item",
		Long: `Show recorded events for one backlog item. Agent is null when unknown.
Wake runs appear during open periods. Integrated marks a Task integrated into
an Epic. Delivered marks an accepted delivery and reverted marks its reversal.`,
		Example: "  ply backlog flow item 20261222-a3edbe31 --project ply --format json",
		Args:    check(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !backlog.ValidID(args[0]) {
				return backlogInvalidArguments("invalid item id")
			}
			view, err := readBacklogFlow(resolve, project, now())
			if err != nil {
				return err
			}
			timeline, err := view.timeline(args[0])
			if err != nil {
				return err
			}
			return writeBacklogJSON(cmd.OutOrStdout(), timeline)
		},
	})
	return command
}

type backlogFlowView struct {
	now       time.Time
	project   string
	area      projectdata.Area
	work      workspace.ProjectWork
	bindings  taskwork.EpicBacklogBindings
	history   []backlog.HistoryItem
	questions []humaninput.Question
	jobs      []loop.Job
	store     loop.Store
}

func readBacklogFlow(resolve func(string) (backlogPaths, error), project string, now time.Time) (backlogFlowView, error) {
	paths, err := resolve(project)
	if err != nil {
		return backlogFlowView{}, err
	}
	work, err := paths.work()
	if err != nil {
		return backlogFlowView{}, err
	}
	area := projectdata.For(project, paths.wrapper)
	view := backlogFlowView{now: now.UTC(), project: project, area: area, work: work}
	archive := backlog.OpenArchive(paths.archive, paths.wrapper)
	items, err := backlog.Open(paths.directory).List()
	if err != nil {
		return view, err
	}
	waiting, questions, err := humaninput.BacklogQuestionHistory(work)
	if err != nil {
		return view, fmt.Errorf("read backlog question history: %w", err)
	}
	view.bindings, err = taskwork.ReadEpicBacklogBindings(work)
	if err != nil {
		return view, fmt.Errorf("read backlog Epic bindings: %w", err)
	}
	history, err := items.History(archive, waiting, view.bindings.Periods(), time.Time{}, view.now)
	if err != nil {
		return view, err
	}
	if len(history.Invalid) != 0 {
		return view, &backlog.Error{Class: backlog.ClassItemInvalid, Detail: history.Invalid[0].File + ": " + history.Invalid[0].Error}
	}
	view.history, view.questions = history.Items, questions
	view.store, err = loop.Open(project, area)
	if err != nil {
		return view, err
	}
	view.jobs, err = view.store.ObserveWakeJobs()
	return view, err
}

func (v backlogFlowView) overview(filter string) (backlogFlow, error) {
	result := backlogFlow{
		Kind: "PlyBacklogFlow@1", SchemaVersion: 1, Project: v.project, ObservedAt: v.now,
		Rules: flowRules, Stuck: []flowStuck{}, Waiting: []flowWaiting{},
		Burndown: backlogBurndown(v.history, filter, v.now.In(time.Local)),
	}
	wakeJobsEnabled := map[string]bool{}
	runs := map[string][]loop.Run{}
	for _, job := range v.jobs {
		if filter != "" && job.Owner != filter {
			continue
		}
		wakeJobsEnabled[job.Owner] = wakeJobsEnabled[job.Owner] || job.Enabled
		if !job.Enabled {
			continue
		}
		jobRuns, err := v.store.ObserveRuns(job.ID)
		if err != nil {
			return result, err
		}
		for _, run := range jobRuns {
			if !run.StartedAt.Before(job.CreatedAt) && run.Status != loop.Running && !run.StartedAt.After(v.now) {
				runs[job.Owner] = append(runs[job.Owner], run)
			}
		}
	}
	for owner, history := range runs {
		loop.SortRuns(history)
		count := 0
		for _, run := range history {
			if run.Status != loop.Skipped || run.Error == nil || run.Error.Code != loop.BacklogNotActionable {
				break
			}
			count++
		}
		if count >= flowWakeLimit {
			result.Stuck = append(result.Stuck, flowStuck{
				Agent: &owner, Rule: flowWakeWithoutWork,
				Since: flowSince(history[count-flowWakeLimit].StartedAt), Cause: loop.BacklogNotActionable,
			})
		}
	}
	byID := make(map[string]backlog.HistoryItem, len(v.history))
	for _, item := range v.history {
		byID[item.ID] = item
	}
	cardAgents, err := flowCardAgents(v.project, v.questions)
	if err != nil {
		return result, err
	}
	for _, q := range v.questions {
		openItems := []string{}
		owners := map[string]struct{}{}
		for _, id := range q.BacklogItems {
			if item := byID[id]; item.Summary.Status == backlog.StatusOpen {
				openItems = append(openItems, id)
				if item.Agent != "" {
					owners[item.Agent] = struct{}{}
				}
			}
		}
		agent := cardAgents[q.QuestionID]
		if len(owners) == 1 {
			for owner := range owners {
				agent = owner
			}
		}
		_, ownsLinkedItem := owners[filter]
		if filter == "" || agent == filter || ownsLinkedItem {
			result.addWaitingQuestion(agent, q, openItems, v.now)
		}
	}
	for _, item := range v.history {
		if item.Summary.Status != backlog.StatusOpen || filter != "" && item.Agent != filter || len(item.Phases) == 0 {
			continue
		}
		status := item.Phases[len(item.Phases)-1]
		base := flowStuck{Item: &item.ID, Title: item.Summary.Title, Agent: flowAgent(item.Agent), Phase: status.Phase}
		addStuck := func(rule string, since time.Time, cause string) {
			row := base
			row.Rule, row.Since, row.Cause = rule, flowSince(since), cause
			result.Stuck = append(result.Stuck, row)
		}
		created := parseFlowTime(item.CreatedAt)
		switch cause := flowWakeJobCause(item.Agent, wakeJobsEnabled); cause {
		case flowNoOwner:
			addStuck(flowNoOwner, created, cause)
		case flowNoWakeJob, flowWakeJobDisabled:
			addStuck(flowNoWakeJob, time.Time{}, cause)
		}
		since := parseFlowTime(status.At)
		if item.WaitsOn != nil && status.Phase == backlog.PhaseWaitingOnItem {
			other := byID[item.WaitsOn.Item]
			if len(other.Phases) != 0 {
				target := &flowDependency{other.ID, other.Summary.Title, other.Phases[len(other.Phases)-1].Phase}
				result.Waiting = append(result.Waiting, flowWaiting{
					Item: &item.ID, Agent: base.Agent, Phase: status.Phase, Since: status.At,
					Age: flowAge(v.now.Sub(since)), WaitsOn: target,
				})
			}
		}
		switch status.Phase {
		case backlog.PhaseNew:
			if v.now.Sub(since) > flowNewLimit {
				addStuck(flowNewNotAssessed, since, flowLatestCause(item.Agent, wakeJobsEnabled, runs, flowNewNotAssessed))
			}
		case backlog.Phase(backlog.OutcomeReady):
			for _, note := range item.Summary.NoteTimes {
				if !strings.HasPrefix(note.Author, "loop:") {
					since = flowLatestTouch(since, parseFlowTime(note.At), v.now)
				}
			}
			for _, assessment := range item.Summary.Assessments {
				since = flowLatestTouch(since, parseFlowTime(assessment.At), v.now)
			}
			if v.now.Sub(since) > flowReadyLimit {
				addStuck(flowReadyUntouched, since, flowLatestCause(item.Agent, wakeJobsEnabled, runs, flowReadyUntouched))
			}
		}
	}
	slices.SortFunc(result.Stuck, func(a, b flowStuck) int {
		return cmp.Or(cmp.Compare(flowString(a.Agent), flowString(b.Agent)), cmp.Compare(flowString(a.Item), flowString(b.Item)), cmp.Compare(a.Rule, b.Rule), cmp.Compare(flowString(a.Since), flowString(b.Since)))
	})
	slices.SortStableFunc(result.Waiting, func(a, b flowWaiting) int {
		return cmp.Or(cmp.Compare(flowString(a.Agent), flowString(b.Agent)), cmp.Compare(flowString(a.Item), flowString(b.Item)), cmp.Compare(a.Since, b.Since))
	})
	return result, nil
}

func (result *backlogFlow) addWaitingQuestion(agent string, q humaninput.Question, items []string, now time.Time) {
	start := parseFlowTime(q.CreatedAtUTC)
	if start.After(now) {
		return
	}
	age := now.Sub(start)
	card := &flowQuestion{ID: q.QuestionID, Age: flowAge(age), Items: items}
	result.Waiting = append(result.Waiting, flowWaiting{
		Agent: flowAgent(agent), Phase: backlog.PhaseWaitingOnOwner, Since: flowTime(start), Age: card.Age, Question: card,
	})
	if age > flowCardLimit {
		result.Stuck = append(result.Stuck, flowStuck{
			Agent: flowAgent(agent), Phase: backlog.PhaseWaitingOnOwner, Rule: flowOwnerCardAge,
			Since: flowSince(start), Cause: string(backlog.PhaseWaitingOnOwner), Question: card,
		})
	}
}

// Use the registered agent in this project or the session recorded on the card
// when its linked open items do not identify one owner.
func flowCardAgents(project string, questions []humaninput.Question) (map[string]string, error) {
	actors := map[string]string{}
	for _, q := range questions {
		if q.Source.SessionID != nil {
			actors[q.QuestionID] = q.Source.Provider + ":" + *q.Source.SessionID
		}
	}
	if len(actors) == 0 {
		return actors, nil
	}
	store, err := systemAgentRegisterDependencies().store()
	if err != nil {
		return nil, err
	}
	records, _, err := store.List()
	if err != nil {
		return nil, err
	}
	names := map[string]string{}
	for _, record := range records {
		if record.Project == project {
			names[record.Actor] = record.Name
		}
	}
	for question, actor := range actors {
		if name := names[actor]; name != "" {
			actors[question] = name
		}
	}
	return actors, nil
}

func flowAgent(agent string) *string {
	if agent == "" {
		return nil
	}
	return &agent
}

func flowString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func flowSince(at time.Time) *string {
	if at.IsZero() {
		return nil
	}
	value := flowTime(at)
	return &value
}

func flowLatestTouch(current, candidate, now time.Time) time.Time {
	if candidate.After(current) && !candidate.After(now) {
		return candidate
	}
	return current
}

func flowWakeJobCause(agent string, jobs map[string]bool) string {
	if agent == "" {
		return flowNoOwner
	}
	enabled, exists := jobs[agent]
	switch {
	case !exists:
		return flowNoWakeJob
	case !enabled:
		return flowWakeJobDisabled
	default:
		return ""
	}
}

func flowLatestCause(agent string, jobs map[string]bool, runs map[string][]loop.Run, fallback string) string {
	if cause := flowWakeJobCause(agent, jobs); cause != "" {
		return cause
	}
	if history := runs[agent]; len(history) != 0 && history[0].Error != nil {
		return history[0].Error.Code
	}
	return fallback
}

func parseFlowTime(value string) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, value)
	return at
}

func flowTime(at time.Time) string {
	return at.UTC().Format(time.RFC3339Nano)
}

func flowAge(age time.Duration) string {
	hours, minutes := age/time.Hour, age%time.Hour/time.Minute
	if hours == 0 {
		return fmt.Sprintf("%dm", minutes)
	}
	if minutes == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, minutes)
}
