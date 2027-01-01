package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/plannerusage"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

type plannerUsageWorld struct {
	t        *testing.T
	d        taskwork.Dependencies
	root     string
	state    string
	sessions workmeasure.Sessions
	now      time.Time
}

func plannerUsageTime(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func newPlannerUsageWorld(t *testing.T) *plannerUsageWorld {
	t.Helper()
	d, root := viewFixture(t)
	w := &plannerUsageWorld{t: t, d: d, root: root, state: t.TempDir(), sessions: workmeasure.Sessions{Claude: t.TempDir(), Codex: t.TempDir()}}
	t.Setenv("XDG_STATE_HOME", w.state)
	t.Chdir(root)
	for _, wrapper := range []string{"alpha", "beta", "tom"} {
		if err := os.Mkdir(filepath.Join(root, wrapper), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	agent := func(name, role, repo string) workspacedef.Agent {
		return workspacedef.Agent{Name: name, Role: role, Repo: repo, Work: "expert", Enabled: true, Read: []string{}, Prompt: "Instructions."}
	}
	defs := workspacedef.Definitions{FormatVersion: 1, Projects: []workspacedef.Project{
		{ID: "alpha", Name: "Alpha", Wrapper: "alpha", Repos: []workspacedef.Repo{{ID: "r", Path: "alpha/r"}},
			Agents: []workspacedef.Agent{agent("byggeplan", "planner", "r"), agent("stilleplan", "planner", "r"), agent("annenplan", "planner", "r"), agent("bygger", "developer", "r")}},
		{ID: "beta", Name: "Beta", Wrapper: "beta", Repos: []workspacedef.Repo{{ID: "s", Path: "beta/s"}},
			Agents: []workspacedef.Agent{agent("byggeplan", "planner", "s")}},
		{ID: "tom", Name: "Tom", Wrapper: "tom", Repos: []workspacedef.Repo{{ID: "t", Path: "tom/t"}}},
		{ID: "broken", Name: "Broken", Wrapper: "missing-wrapper", Repos: []workspacedef.Repo{{ID: "u", Path: "missing-wrapper/u"}},
			Agents: []workspacedef.Agent{agent("bruddplan", "planner", "u")}},
	}}
	data, err := json.Marshal(defs)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return w
}

func (w *plannerUsageWorld) record(at string) error {
	w.t.Helper()
	w.now = plannerUsageTime(w.t, at)
	store, err := recordingStore(w.root)
	if err != nil {
		w.t.Fatal(err)
	}
	readers := pipelineReaders{
		agents:   func(workspace.ProjectRecord) (pipelineAgents, error) { return pipelineAgents{}, nil },
		jobs:     func() (machine.Queue, error) { return machine.Queue{}, nil },
		sessions: w.sessions,
	}
	return recordPipelineRound(w.t.Context(), w.root, store, readers, func() time.Time { return w.now })
}

func (w *plannerUsageWorld) register() agentregister.Store {
	return agentregister.OpenState(w.state, func() time.Time { return w.now })
}

func (w *plannerUsageWorld) post(project, name, role, actor string) {
	w.t.Helper()
	provider, _, _ := strings.Cut(actor, ":")
	_, err := w.register().Put(agentregister.Record{Actor: actor, Name: name, Role: role, Project: project, Provider: provider, Cwd: w.root, StartedBy: agentregister.StartedByPly})
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *plannerUsageWorld) logStart(project, event, target, provider, model, at string) {
	w.t.Helper()
	result, err := workspace.ShowProject(w.d.Dependencies, workspace.ProjectID(project))
	if err != nil {
		w.t.Fatal(err)
	}
	dir, err := result.Project.Data().AgentChoice()
	if err != nil {
		w.t.Fatal(err)
	}
	if err := agentchoice.Append(dir, agentchoice.Entry{ID: agentchoice.NewID(), At: at, Event: event, By: "owner", Target: target, Provider: provider, Model: model}); err != nil {
		w.t.Fatal(err)
	}
}

func (w *plannerUsageWorld) bindStart(id, actor, at string) {
	w.t.Helper()
	dir := filepath.Join(w.state, "ply", "agents", "start-bindings")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		w.t.Fatal(err)
	}
	path := filepath.Join(dir, id)
	if err := os.WriteFile(path, []byte(actor), 0o600); err != nil {
		w.t.Fatal(err)
	}
	if err := os.Chtimes(path, plannerUsageTime(w.t, at), plannerUsageTime(w.t, at)); err != nil {
		w.t.Fatal(err)
	}
}

func (w *plannerUsageWorld) write(path string, lines ...string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		w.t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		w.t.Fatal(err)
	}
	if _, err := file.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		w.t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		w.t.Fatal(err)
	}
}

func (w *plannerUsageWorld) claude(session string) string {
	return filepath.Join(w.sessions.Claude, "projects", "planrepo", session+".jsonl")
}

func (w *plannerUsageWorld) codex(session, started string) string {
	return filepath.Join(w.sessions.Codex, "sessions", "2026", "12", "29", "rollout-"+started+"-"+session+".jsonl")
}

func plannerClaudeLine(id, model, at string, input, creation, cacheRead, output int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`,
		at, id, model, input, creation, cacheRead, output)
}

func plannerPromptLine(at string) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"content":"start"}}`, at)
}

func plannerCodexLine(at string, input, cached, output int) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}}`,
		at, input, cached, output, input+output)
}

type plannerUsageReport struct {
	Kind            string
	ObservedAt      string `json:"observed_at"`
	TimeZone        string `json:"time_zone"`
	From, To        string
	ProjectOutcomes []struct {
		Project, Outcome, Error string
		MeasuredSince           *string `json:"measured_since"`
	} `json:"project_outcomes"`
	Agents []struct {
		Project, Name, Repo string
		Days                []struct {
			Date, Coverage string
			Usage          []plannerUsageRow
			Inferred       []plannerUsageRow `json:"inferred_usage"`
			Context        []struct {
				At                 string
				ContextUsedPercent int `json:"context_used_percent"`
			}
		}
	}
}

type plannerUsageRow struct {
	Provider  string
	Model     *string
	New       *int64 `json:"new_tokens"`
	CacheRead *int64 `json:"cache_read_tokens"`
	Total     *int64 `json:"total_tokens"`
}

func (w *plannerUsageWorld) report(at string) (plannerUsageReport, string) {
	w.t.Helper()
	command := newAgentUsageCommand(w.d.Dependencies, func() time.Time { return plannerUsageTime(w.t, at) })
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--format", "json"})
	if err := command.Execute(); err != nil {
		w.t.Fatalf("agent usage: %v", err)
	}
	var report plannerUsageReport
	decoder := json.NewDecoder(bytes.NewReader(out.Bytes()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		w.t.Fatalf("report: %v\n%s", err, out.String())
	}
	return report, out.String()
}

func (r plannerUsageReport) days(project, name string) string {
	var b strings.Builder
	rows := func(label string, rows []plannerUsageRow) {
		show := func(n *int64) string {
			if n == nil {
				return "null"
			}
			return fmt.Sprint(*n)
		}
		for _, row := range rows {
			model := "null"
			if row.Model != nil {
				model = *row.Model
			}
			fmt.Fprintf(&b, "  %s %s %s new=%s cache=%s total=%s\n", label, row.Provider, model, show(row.New), show(row.CacheRead), show(row.Total))
		}
	}
	for _, agent := range r.Agents {
		if agent.Project != project || agent.Name != name {
			continue
		}
		none := 0
		for _, day := range agent.Days {
			if day.Coverage == "none" && len(day.Usage) == 0 && len(day.Inferred) == 0 && len(day.Context) == 0 {
				none++
				continue
			}
			fmt.Fprintf(&b, "%s %s\n", day.Date, day.Coverage)
			rows("usage", day.Usage)
			rows("inferred", day.Inferred)
			for _, reading := range day.Context {
				fmt.Fprintf(&b, "  context %s %d%%\n", reading.At, reading.ContextUsedPercent)
			}
		}
		fmt.Fprintf(&b, "%d of %d dates without measurement, repo %s\n", none, len(agent.Days), agent.Repo)
	}
	return b.String()
}

func (w *plannerUsageWorld) registeredPlannerAcrossMidnightWithModelChangeAndHelper() {
	w.t.Helper()
	w.logStart("alpha", agentchoice.EventAgentStart, "byggeplan", "claude", "claude-opus-5-5", "2026-12-28T09:00:00Z")
	w.bindStart("AAAAAAAAAAAAAAAAAAAAAAAAAA", "claude:a1", "2026-12-28T08:59:58Z")
	w.post("alpha", "byggeplan", "planner", "claude:a1")
	w.write(w.claude("a1"),
		plannerPromptLine("2026-12-28T09:00:05Z"),
		plannerClaudeLine("a1-m1", "claude-opus-5-5", "2026-12-28T22:59:57Z", 10, 20, 300, 1),
		plannerClaudeLine("a1-m1", "claude-opus-5-5", "2026-12-28T22:59:58Z", 10, 20, 300, 3),
		plannerClaudeLine("a1-m1", "claude-opus-5-5", "2026-12-28T22:59:59Z", 10, 20, 300, 5),
		plannerClaudeLine("a1-m2", "claude-opus-5-5", "2026-12-28T23:00:01Z", 1, 2, 100, 4),
		plannerClaudeLine("a1-m3", "claude-fable-5-2", "2026-12-29T09:00:00Z", 2, 3, 50, 4),
	)
	w.write(filepath.Join(w.sessions.Claude, "projects", "planrepo", "a1", "subagents", "agent-1.jsonl"),
		plannerClaudeLine("a1-h1", "claude-haiku-5-5", "2026-12-29T09:05:00Z", 7, 0, 70, 3),
	)
}

func (w *plannerUsageWorld) plannerSessionTheRegisterNeverShowed() {
	w.t.Helper()
	w.logStart("alpha", agentchoice.EventAgentStart, "byggeplan", "claude", "claude-opus-5-5", "2026-12-28T12:00:00Z")
	w.bindStart("BBBBBBBBBBBBBBBBBBBBBBBBBB", "claude:a0", "2026-12-28T11:59:57Z")
	w.write(w.claude("a0"),
		plannerPromptLine("2026-12-28T12:00:04Z"),
		plannerClaudeLine("a0-m1", "claude-opus-5-5", "2026-12-28T12:10:00Z", 5, 5, 500, 5),
	)
}

func (w *plannerUsageWorld) plannerContinuesOnCodex() {
	w.t.Helper()
	w.logStart("alpha", agentchoice.EventAgentStart, "byggeplan", "codex", "gpt-6.2-astra", "2026-12-29T08:00:00Z")
	w.post("alpha", "byggeplan", "planner", "codex:c1")
	w.write(w.codex("c1", "2026-12-29T09-00-02"),
		`{"timestamp":"2026-12-29T08:00:02Z","type":"session_meta","payload":{"cwd":"/somewhere"}}`,
		`{"timestamp":"2026-12-29T08:00:03Z","type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`,
		plannerCodexLine("2026-12-29T08:10:00Z", 1000, 900, 50),
		plannerCodexLine("2026-12-29T08:10:01Z", 1000, 900, 50),
	)
}

func (w *plannerUsageWorld) builderForAnAssignmentNextToAPlannerStartWithoutSession() {
	w.t.Helper()
	w.logStart("alpha", agentchoice.EventAgentStart, "annenplan", "claude", "claude-opus-5-5", "2026-12-28T15:00:10Z")
	w.logStart("alpha", agentchoice.EventAssignmentStart, "ASSIGNMENT-7", "claude", "claude-opus-5-5", "2026-12-28T15:00:09Z")
	w.bindStart("CCCCCCCCCCCCCCCCCCCCCCCCCC", "claude:d1", "2026-12-28T15:00:08Z")
	w.write(w.claude("d1"),
		plannerPromptLine("2026-12-28T15:00:12Z"),
		plannerClaudeLine("d1-m1", "claude-opus-5-5", "2026-12-28T15:20:00Z", 9, 9, 900, 9),
	)
}

func (w *plannerUsageWorld) sameNameInAnotherProjectWithOnlyAnInferredSession() {
	w.t.Helper()
	w.logStart("beta", agentchoice.EventAgentStart, "byggeplan", "claude", "claude-fable-5-2", "2026-12-28T10:00:00Z")
	w.bindStart("DDDDDDDDDDDDDDDDDDDDDDDDDD", "claude:b1", "2026-12-28T09:59:57Z")
	w.write(w.claude("b1"),
		plannerPromptLine("2026-12-28T10:00:04Z"),
		plannerClaudeLine("b1-m1", "claude-fable-5-2", "2026-12-28T10:30:00Z", 1, 1, 10, 1),
	)
}

func (w *plannerUsageWorld) readMessageGetsItsLastLineAndTwoNewFollow() {
	w.t.Helper()
	w.write(w.claude("a1"),
		plannerClaudeLine("a1-m3", "claude-fable-5-2", "2026-12-29T09:00:01Z", 2, 3, 50, 6),
		plannerClaudeLine("a1-m4", "claude-fable-5-2", "2026-12-30T09:30:00Z", 1, 1, 20, 1),
		plannerClaudeLine("a1-m5", "claude-fable-5-2", "2026-12-30T09:31:00Z", 1, 1, 20, 1),
	)
}

func TestPlannerUsageFromRecordingToReport(t *testing.T) {
	w := newPlannerUsageWorld(t)
	if err := w.record("2026-12-27T08:00:00Z"); err == nil || strings.Count(err.Error(), "broken") == 0 || strings.Contains(err.Error(), "alpha") {
		t.Fatalf("first recording: %v", err)
	}

	w.registeredPlannerAcrossMidnightWithModelChangeAndHelper()
	w.plannerSessionTheRegisterNeverShowed()
	w.plannerContinuesOnCodex()
	w.builderForAnAssignmentNextToAPlannerStartWithoutSession()
	w.sameNameInAnotherProjectWithOnlyAnInferredSession()

	if err := w.record("2026-12-30T10:00:00Z"); err == nil || strings.Contains(err.Error(), "alpha") || strings.Contains(err.Error(), "beta") {
		t.Fatalf("second recording: %v", err)
	}
	first, _ := w.report("2026-12-30T10:00:30Z")
	wantAlpha := "2026-12-28 partial\n" +
		"  usage claude claude-opus-5-5 new=35 cache=300 total=335\n" +
		"  inferred claude claude-opus-5-5 new=15 cache=500 total=515\n" +
		"2026-12-29 partial\n" +
		"  usage claude claude-fable-5-2 new=9 cache=50 total=59\n" +
		"  usage claude claude-haiku-5-5 new=10 cache=70 total=80\n" +
		"  usage claude claude-opus-5-5 new=7 cache=100 total=107\n" +
		"  usage codex gpt-6.2-astra new=150 cache=900 total=1050\n"
	if got, want := first.days("alpha", "byggeplan"), wantAlpha+"12 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/byggeplan after the second recording:\n%s\nwant:\n%s", got, want)
	}

	w.readMessageGetsItsLastLineAndTwoNewFollow()
	if err := w.record("2026-12-30T10:02:00Z"); err == nil {
		t.Fatal("the broken Project recorded without an error")
	}
	if got, want := func() string { r, _ := w.report("2026-12-30T10:02:30Z"); return r.days("alpha", "byggeplan") }(),
		wantAlpha+"12 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/byggeplan inside the read interval:\n%s\nwant:\n%s", got, want)
	}
	if err := w.record("2026-12-30T10:06:00Z"); err == nil {
		t.Fatal("the broken Project recorded without an error")
	}
	if err := os.RemoveAll(w.sessions.Claude); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(w.sessions.Codex); err != nil {
		t.Fatal(err)
	}
	report, raw := w.report("2026-12-30T10:06:30Z")

	if report.Kind != "PlyPlannerUsage@1" || report.ObservedAt != "2026-12-30T10:06:30Z" || report.TimeZone != "Europe/Oslo" || report.From != "2026-12-17" || report.To != "2026-12-30" {
		t.Fatalf("head: %+v", report)
	}
	var outcomes []string
	for _, outcome := range report.ProjectOutcomes {
		since := "null"
		if outcome.MeasuredSince != nil {
			since = *outcome.MeasuredSince
		}
		outcomes = append(outcomes, fmt.Sprintf("%s %s %s error=%t", outcome.Project, outcome.Outcome, since, outcome.Error != ""))
	}
	if got, want := strings.Join(outcomes, "\n"), "alpha ok 2026-12-27T08:00:00Z error=false\nbeta ok 2026-12-27T08:00:00Z error=false\ntom ok null error=false\nbroken error null error=true"; got != want {
		t.Fatalf("project outcomes:\n%s\nwant:\n%s", got, want)
	}
	var agents []string
	for _, agent := range report.Agents {
		agents = append(agents, agent.Project+"/"+agent.Name)
		if len(agent.Days) != 14 || agent.Days[0].Date != "2026-12-17" || agent.Days[13].Date != "2026-12-30" {
			t.Fatalf("%s/%s: dates %+v", agent.Project, agent.Name, agent.Days)
		}
	}
	if got, want := strings.Join(agents, " "), "alpha/byggeplan alpha/stilleplan alpha/annenplan beta/byggeplan broken/bruddplan"; got != want {
		t.Fatalf("agents: %s, want %s", got, want)
	}
	for agent, want := range map[[2]string]string{
		{"alpha", "byggeplan"}: "2026-12-28 partial\n" +
			"  usage claude claude-opus-5-5 new=35 cache=300 total=335\n" +
			"  inferred claude claude-opus-5-5 new=15 cache=500 total=515\n" +
			"2026-12-29 partial\n" +
			"  usage claude claude-fable-5-2 new=11 cache=50 total=61\n" +
			"  usage claude claude-haiku-5-5 new=10 cache=70 total=80\n" +
			"  usage claude claude-opus-5-5 new=7 cache=100 total=107\n" +
			"  usage codex gpt-6.2-astra new=150 cache=900 total=1050\n" +
			"2026-12-30 partial\n" +
			"  usage claude claude-fable-5-2 new=6 cache=40 total=46\n" +
			"11 of 14 dates without measurement, repo r\n",
		{"alpha", "stilleplan"}: "2026-12-28 known\n2026-12-29 known\n12 of 14 dates without measurement, repo r\n",
		{"alpha", "annenplan"}:  "14 of 14 dates without measurement, repo r\n",
		{"beta", "byggeplan"}: "2026-12-28 none\n" +
			"  inferred claude claude-fable-5-2 new=3 cache=10 total=13\n" +
			"13 of 14 dates without measurement, repo s\n",
		{"broken", "bruddplan"}: "14 of 14 dates without measurement, repo u\n",
	} {
		if got := report.days(agent[0], agent[1]); got != want {
			t.Fatalf("%s/%s:\n%s\nwant:\n%s", agent[0], agent[1], got, want)
		}
	}
	for _, private := range []string{"a1", "a0", "c1", "b1", "d1", w.root, w.state, w.sessions.Claude} {
		if strings.Contains(raw, `"`+private) || strings.Contains(raw, ":"+private) || strings.Contains(raw, private+"/") {
			t.Fatalf("the report shows %q:\n%s", private, raw)
		}
	}
}

func TestPlannerUsageKnowsNoZeroWhenTheRecordingHasStopped(t *testing.T) {
	w := newPlannerUsageWorld(t)
	_ = w.record("2026-12-27T08:00:00Z")
	_ = w.record("2026-12-29T10:00:00Z")
	report, _ := w.report("2026-12-30T10:00:00Z")
	if got, want := report.days("alpha", "stilleplan"), "2026-12-28 known\n13 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/stilleplan a day after the last recording:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlannerUsageKeepsTheReadingAndLosesTheZeroWhenASessionFileBreaks(t *testing.T) {
	w := newPlannerUsageWorld(t)
	_ = w.record("2026-12-27T08:00:00Z")
	w.logStart("alpha", agentchoice.EventAgentStart, "stilleplan", "claude", "claude-opus-5-5", "2026-12-28T09:00:00Z")
	w.post("alpha", "stilleplan", "planner", "claude:q1")
	w.write(w.claude("q1"),
		plannerPromptLine("2026-12-28T09:00:05Z"),
		plannerClaudeLine("q1-m1", "claude-opus-5-5", "2026-12-28T09:10:00Z", 1, 1, 10, 1),
	)
	_ = w.record("2026-12-29T10:00:00Z")
	w.write(w.claude("q1"), `{"type":"assistant","timestamp":"2026-12-29T10:01:00Z","message":{"id":"q1-m2"}}`)
	_ = w.record("2026-12-30T10:00:00Z")
	report, _ := w.report("2026-12-30T10:00:30Z")
	want := "2026-12-28 known\n" +
		"  usage claude claude-opus-5-5 new=3 cache=10 total=13\n" +
		"13 of 14 dates without measurement, repo r\n"
	if got := report.days("alpha", "stilleplan"); got != want {
		t.Fatalf("alpha/stilleplan with a session file of unknown format:\n%s\nwant:\n%s", got, want)
	}
}

func (w *plannerUsageWorld) registeredPlanner(session, model, started, firstEvent string, messages ...string) {
	w.t.Helper()
	w.logStart("alpha", agentchoice.EventAgentStart, "stilleplan", "claude", model, started)
	w.post("alpha", "stilleplan", "planner", "claude:"+session)
	w.write(w.claude(session), append([]string{plannerPromptLine(firstEvent)}, messages...)...)
}

func (w *plannerUsageWorld) plannerPlyStartedOutsideTheRegister(session, model, started, bound, firstEvent string, messages ...string) {
	w.t.Helper()
	w.logStart("alpha", agentchoice.EventAgentStart, "stilleplan", "claude", model, started)
	w.bindStart("EEEEEEEEEEEEEEEEEEEEEEEEEE", "claude:"+session, bound)
	w.write(w.claude(session), append([]string{plannerPromptLine(firstEvent)}, messages...)...)
}

func TestPlannerUsageGivesNoZeroForTheCurrentDateAndKeepsTheFinishedOnes(t *testing.T) {
	w := newPlannerUsageWorld(t)
	_ = w.record("2026-12-27T08:00:00Z")
	w.registeredPlanner("q1", "claude-opus-5-5", "2026-12-28T09:00:00Z", "2026-12-28T09:00:05Z",
		plannerClaudeLine("q1-m1", "claude-opus-5-5", "2026-12-28T09:10:00Z", 1, 1, 10, 1),
		plannerClaudeLine("q1-m2", "claude-fable-5-2", "2026-12-28T11:00:00Z", 2, 2, 30, 2),
	)
	_ = w.record("2026-12-30T10:00:00Z")
	w.write(w.claude("q1"), plannerClaudeLine("q1-m3", "claude-fable-5-2", "2026-12-30T10:00:10Z", 1, 2, 20, 4))
	finished := "2026-12-28 known\n" +
		"  usage claude claude-fable-5-2 new=6 cache=30 total=36\n" +
		"  usage claude claude-opus-5-5 new=3 cache=10 total=13\n" +
		"2026-12-29 known\n"
	report, _ := w.report("2026-12-30T10:00:30Z")
	if got, want := report.days("alpha", "stilleplan"), finished+"12 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/stilleplan with a message after the latest reading:\n%s\nwant:\n%s", got, want)
	}
	_ = w.record("2026-12-30T10:06:00Z")
	report, _ = w.report("2026-12-30T10:06:00Z")
	want := finished + "2026-12-30 partial\n" +
		"  usage claude claude-fable-5-2 new=7 cache=20 total=27\n" +
		"11 of 14 dates without measurement, repo r\n"
	if got := report.days("alpha", "stilleplan"); got != want {
		t.Fatalf("alpha/stilleplan after the message was read:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlannerUsageGivesTheContextOfThePlannersOwnSessionPerOsloDate(t *testing.T) {
	w := newPlannerUsageWorld(t)
	_ = w.record("2026-12-27T08:00:00Z")
	w.registeredPlanner("q1", "claude-opus-5-5", "2026-12-28T09:00:00Z", "2026-12-28T09:00:05Z",
		plannerClaudeLine("q1-m1", "claude-opus-5-5", "2026-12-28T09:10:00Z", 1, 1, 10, 1),
	)
	history := plannerusage.OpenContextHistory(w.state)
	for _, reading := range []struct {
		actor   string
		percent int
		at      string
	}{
		{"claude:q1", 9, "2026-12-28T09:10:00Z"},
		{"claude:q1", 9, "2026-12-28T09:30:00Z"},
		{"claude:q1", 21, "2026-12-28T22:59:59Z"},
		{"claude:q1", 21, "2026-12-28T23:00:01Z"},
		{"claude:someone-else", 50, "2026-12-28T10:00:00Z"},
	} {
		if err := history.Record(reading.actor, reading.percent, plannerUsageTime(t, reading.at)); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.record("2026-12-29T10:00:00Z")
	report, _ := w.report("2026-12-29T10:00:30Z")
	want := "2026-12-28 known\n" +
		"  usage claude claude-opus-5-5 new=3 cache=10 total=13\n" +
		"  context 2026-12-28T09:10:00Z 9%\n" +
		"  context 2026-12-28T22:59:59Z 21%\n" +
		"2026-12-29 none\n" +
		"  context 2026-12-28T23:00:01Z 21%\n" +
		"12 of 14 dates without measurement, repo r\n"
	if got := report.days("alpha", "stilleplan"); got != want {
		t.Fatalf("alpha/stilleplan:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlannerUsageTiesNoSessionToAStartOfAnotherModelOrALaterStart(t *testing.T) {
	message := plannerClaudeLine("m1", "claude-fable-5-2", "2026-12-28T09:10:00Z", 1, 1, 10, 1)
	measured := "  usage claude claude-fable-5-2 new=3 cache=10 total=13\n"
	for name, test := range map[string]struct {
		model, firstEvent string
		registered        bool
		want              string
		bound             string
	}{
		"registered session of the logged model, begun after the start": {"claude-fable-5-2", "2026-12-28T09:00:05Z", true,
			"2026-12-28 known\n" + measured + "2026-12-29 known\n12 of 14 dates without measurement, repo r\n", ""},
		"registered session of another model than the logged one": {"claude-opus-5-5", "2026-12-28T09:00:05Z", true,
			"2026-12-28 partial\n" + measured + "13 of 14 dates without measurement, repo r\n", ""},
		"registered session begun before the logged start": {"claude-fable-5-2", "2026-12-28T08:59:30Z", true,
			"2026-12-28 partial\n" + measured + "13 of 14 dates without measurement, repo r\n", ""},
		"started session of the logged model, begun after the start": {"claude-fable-5-2", "2026-12-28T09:00:05Z", false,
			"2026-12-28 none\n  inferred claude claude-fable-5-2 new=3 cache=10 total=13\n13 of 14 dates without measurement, repo r\n", "2026-12-28T08:59:58Z"},
		"started session of another model than the logged one": {"claude-opus-5-5", "2026-12-28T09:00:05Z", false,
			"14 of 14 dates without measurement, repo r\n", "2026-12-28T08:59:58Z"},
		"started session begun before the logged start": {"claude-fable-5-2", "2026-12-28T08:59:30Z", false,
			"14 of 14 dates without measurement, repo r\n", "2026-12-28T08:59:28Z"},
		"started session bound after the logged start": {"claude-fable-5-2", "2026-12-28T09:00:35Z", false,
			"14 of 14 dates without measurement, repo r\n", "2026-12-28T09:00:30Z"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPlannerUsageWorld(t)
			_ = w.record("2026-12-27T08:00:00Z")
			if test.registered {
				w.registeredPlanner("q1", test.model, "2026-12-28T09:00:00Z", test.firstEvent, message)
			} else {
				w.plannerPlyStartedOutsideTheRegister("q1", test.model, "2026-12-28T09:00:00Z", test.bound, test.firstEvent, message)
			}
			_ = w.record("2026-12-30T10:00:00Z")
			report, _ := w.report("2026-12-30T10:00:30Z")
			if got := report.days("alpha", "stilleplan"); got != test.want {
				t.Fatalf("alpha/stilleplan:\n%s\nwant:\n%s", got, test.want)
			}
		})
	}
}

func TestPlannerUsageKeepsAnOpenStartThatLeavesTheFourteenDates(t *testing.T) {
	w := newPlannerUsageWorld(t)
	_ = w.record("2026-12-15T08:00:00Z")
	w.logStart("alpha", agentchoice.EventAgentStart, "stilleplan", "claude", "claude-opus-5-5", "2026-12-16T12:00:00Z")
	_ = w.record("2026-12-29T10:00:00Z")
	unknown := "14 of 14 dates without measurement, repo r\n"
	for _, at := range []string{"2026-12-29T10:00:30Z", "2026-12-30T10:00:30Z"} {
		report, _ := w.report(at)
		if got := report.days("alpha", "stilleplan"); got != unknown {
			t.Fatalf("alpha/stilleplan at %s, after the recording of 29.12:\n%s\nwant:\n%s", at, got, unknown)
		}
	}
	_ = w.record("2026-12-30T10:06:00Z")
	report, _ := w.report("2026-12-30T10:06:30Z")
	if got := report.days("alpha", "stilleplan"); got != unknown {
		t.Fatalf("alpha/stilleplan after the recording of 30.12:\n%s\nwant:\n%s", got, unknown)
	}
	w.registeredPlanner("q1", "claude-opus-5-5", "2026-12-30T11:00:00Z", "2026-12-30T11:00:05Z",
		plannerClaudeLine("q1-m1", "claude-opus-5-5", "2026-12-30T11:10:00Z", 1, 1, 10, 1))
	_ = w.record("2027-01-01T10:00:00Z")
	report, _ = w.report("2027-01-01T10:00:30Z")
	want := "2026-12-30 partial\n" +
		"  usage claude claude-opus-5-5 new=3 cache=10 total=13\n" +
		"2026-12-31 known\n" +
		"12 of 14 dates without measurement, repo r\n"
	if got := report.days("alpha", "stilleplan"); got != want {
		t.Fatalf("alpha/stilleplan after a start with a session:\n%s\nwant:\n%s", got, want)
	}
}

func (w *plannerUsageWorld) registeredPlannerWithAHelperTheNextDay() (helper, measured string) {
	w.t.Helper()
	_ = w.record("2026-12-27T08:00:00Z")
	w.registeredPlanner("q1", "claude-opus-5-5", "2026-12-28T09:00:00Z", "2026-12-28T09:00:05Z",
		plannerClaudeLine("q1-m1", "claude-opus-5-5", "2026-12-28T09:10:00Z", 1, 1, 10, 1))
	helper = filepath.Join(w.sessions.Claude, "projects", "planrepo", "q1", "subagents", "agent-1.jsonl")
	w.write(helper, plannerClaudeLine("q1-h1", "claude-haiku-5-5", "2026-12-29T09:05:00Z", 3, 0, 50, 3))
	_ = w.record("2026-12-30T10:00:00Z")
	measured = "2026-12-28 known\n" +
		"  usage claude claude-opus-5-5 new=3 cache=10 total=13\n" +
		"2026-12-29 known\n" +
		"  usage claude claude-haiku-5-5 new=6 cache=50 total=56\n"
	report, _ := w.report("2026-12-30T10:00:30Z")
	if got, want := report.days("alpha", "stilleplan"), measured+"12 of 14 dates without measurement, repo r\n"; got != want {
		w.t.Fatalf("alpha/stilleplan with the helper file:\n%s\nwant:\n%s", got, want)
	}
	return helper, measured
}

func TestPlannerUsageKeepsTheHelperTokensWhenTheHelperFileIsGone(t *testing.T) {
	w := newPlannerUsageWorld(t)
	helper, measured := w.registeredPlannerWithAHelperTheNextDay()
	if err := os.Rename(helper, filepath.Join(t.TempDir(), "agent-1.jsonl")); err != nil {
		t.Fatal(err)
	}
	_ = w.record("2026-12-30T10:06:00Z")
	report, _ := w.report("2026-12-30T10:06:30Z")
	if got, want := report.days("alpha", "stilleplan"), measured+"12 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/stilleplan after the helper file was moved away:\n%s\nwant:\n%s", got, want)
	}
	_ = w.record("2026-12-31T10:00:00Z")
	report, _ = w.report("2026-12-31T10:00:30Z")
	if got, want := report.days("alpha", "stilleplan"), measured+"12 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/stilleplan the day after the helper file was moved away:\n%s\nwant:\n%s", got, want)
	}
	_ = w.record("2027-01-01T10:00:00Z")
	report, _ = w.report("2027-01-01T10:00:30Z")
	if got, want := report.days("alpha", "stilleplan"), measured+"2026-12-31 known\n11 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/stilleplan two days after the helper file was moved away:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlannerUsageCountsAReturnedHelperFileOnce(t *testing.T) {
	w := newPlannerUsageWorld(t)
	helper, measured := w.registeredPlannerWithAHelperTheNextDay()
	away := filepath.Join(t.TempDir(), "agent-1.jsonl")
	if err := os.Rename(helper, away); err != nil {
		t.Fatal(err)
	}
	_ = w.record("2026-12-30T10:06:00Z")
	if err := os.Rename(away, helper); err != nil {
		t.Fatal(err)
	}
	_ = w.record("2026-12-30T10:12:00Z")
	_ = w.record("2026-12-31T10:00:00Z")
	report, _ := w.report("2026-12-31T10:00:30Z")
	if got, want := report.days("alpha", "stilleplan"), measured+"2026-12-30 known\n11 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/stilleplan after the helper file came back:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlannerUsageCountsAHelperMessageInTwoFilesOnceWhenAFileIsGone(t *testing.T) {
	for name, gone := range map[string][]string{
		"the first file is gone":  {"agent-1.jsonl"},
		"the second file is gone": {"agent-2.jsonl"},
		"both files are gone":     {"agent-1.jsonl", "agent-2.jsonl"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPlannerUsageWorld(t)
			helper, measured := w.registeredPlannerWithAHelperTheNextDay()
			w.write(filepath.Join(filepath.Dir(helper), "agent-2.jsonl"), plannerClaudeLine("q1-h1", "claude-haiku-5-5", "2026-12-29T09:05:00Z", 3, 0, 50, 3))
			_ = w.record("2026-12-30T10:06:00Z")
			want := measured + "12 of 14 dates without measurement, repo r\n"
			report, _ := w.report("2026-12-30T10:06:30Z")
			if got := report.days("alpha", "stilleplan"); got != want {
				t.Fatalf("alpha/stilleplan with the message in two helper files:\n%s\nwant:\n%s", got, want)
			}
			for _, file := range gone {
				if err := os.Rename(filepath.Join(filepath.Dir(helper), file), filepath.Join(t.TempDir(), file)); err != nil {
					t.Fatal(err)
				}
			}
			_ = w.record("2026-12-30T10:12:00Z")
			report, _ = w.report("2026-12-30T10:12:30Z")
			if got := report.days("alpha", "stilleplan"); got != want {
				t.Fatalf("alpha/stilleplan after the files were moved away:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestPlannerUsageCountsAMovedSessionFileOnce(t *testing.T) {
	later := "2026-12-30 partial\n  usage claude claude-opus-5-5 new=3 cache=10 total=13\n11 of 14 dates without measurement, repo r\n"
	for name, move := range map[string]func(w *plannerUsageWorld, helper string) error{
		"the helper file gets another name": func(w *plannerUsageWorld, helper string) error {
			return os.Rename(helper, filepath.Join(filepath.Dir(helper), "agent-9.jsonl"))
		},
		"the session is moved to another folder": func(w *plannerUsageWorld, helper string) error {
			moved := filepath.Join(w.sessions.Claude, "projects", "moved")
			if err := os.MkdirAll(moved, 0o700); err != nil {
				return err
			}
			if err := os.Rename(w.claude("q1"), filepath.Join(moved, "q1.jsonl")); err != nil {
				return err
			}
			return os.Rename(filepath.Dir(filepath.Dir(helper)), filepath.Join(moved, "q1"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newPlannerUsageWorld(t)
			helper, measured := w.registeredPlannerWithAHelperTheNextDay()
			if err := move(w, helper); err != nil {
				t.Fatal(err)
			}
			_ = w.record("2026-12-30T10:06:00Z")
			main, err := filepath.Glob(filepath.Join(w.sessions.Claude, "projects", "*", "q1.jsonl"))
			if err != nil || len(main) != 1 {
				t.Fatalf("session file: %v, %v", main, err)
			}
			w.write(main[0], plannerClaudeLine("q1-m9", "claude-opus-5-5", "2026-12-30T10:07:00Z", 1, 1, 10, 1))
			_ = w.record("2026-12-30T10:12:00Z")
			report, _ := w.report("2026-12-30T10:12:30Z")
			if got, want := report.days("alpha", "stilleplan"), measured+later; got != want {
				t.Fatalf("alpha/stilleplan after the move and a later message:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

func TestPlannerUsageWithdrawsAnInferredSessionWhenAnotherStartComesToLight(t *testing.T) {
	w := newPlannerUsageWorld(t)
	_ = w.record("2026-12-27T08:00:00Z")
	w.plannerPlyStartedOutsideTheRegister("q1", "claude-opus-5-5", "2026-12-28T10:00:00Z", "2026-12-28T09:59:59Z", "2026-12-28T10:00:02Z",
		plannerClaudeLine("q1-m1", "claude-opus-5-5", "2026-12-28T10:00:08Z", 1, 1, 19, 1))
	_ = w.record("2026-12-28T10:00:10Z")
	report, _ := w.report("2026-12-28T10:00:20Z")
	inferred := "2026-12-28 none\n  inferred claude claude-opus-5-5 new=3 cache=19 total=22\n13 of 14 dates without measurement, repo r\n"
	if got := report.days("alpha", "stilleplan"); got != inferred {
		t.Fatalf("alpha/stilleplan with one start near the session:\n%s\nwant:\n%s", got, inferred)
	}
	w.logStart("beta", agentchoice.EventAssignmentStart, "ASSIGNMENT-9", "claude", "claude-opus-5-5", "2026-12-28T10:00:15Z")
	_ = w.record("2026-12-28T10:01:00Z")
	report, _ = w.report("2026-12-28T10:01:10Z")
	if got, want := report.days("alpha", "stilleplan"), "14 of 14 dates without measurement, repo r\n"; got != want {
		t.Fatalf("alpha/stilleplan after another Project logged a start near the session:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlannerUsageSplitsCodexTokensAgainAfterACounterWithoutTheCachePart(t *testing.T) {
	w := newPlannerUsageWorld(t)
	_ = w.record("2026-12-27T08:00:00Z")
	w.logStart("alpha", agentchoice.EventAgentStart, "stilleplan", "codex", "gpt-6.2-astra", "2026-12-28T22:50:00Z")
	w.post("alpha", "stilleplan", "planner", "codex:c9")
	w.write(w.codex("c9", "2026-12-28T23-50-02"),
		`{"timestamp":"2026-12-28T22:50:02Z","type":"session_meta","payload":{"cwd":"/somewhere"}}`,
		`{"timestamp":"2026-12-28T22:50:03Z","type":"turn_context","payload":{"model":"gpt-6.2-astra"}}`,
		`{"timestamp":"2026-12-28T22:55:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}}`,
		plannerCodexLine("2026-12-28T22:59:00Z", 150, 100, 20),
		`{"timestamp":"2026-12-28T23:00:30Z","type":"turn_context","payload":{"model":"gpt-6.2-nova"}}`,
		plannerCodexLine("2026-12-28T23:01:00Z", 180, 120, 25),
	)
	_ = w.record("2026-12-30T10:00:00Z")
	report, _ := w.report("2026-12-30T10:00:30Z")
	want := "2026-12-28 known\n" +
		"  usage codex gpt-6.2-astra new=null cache=null total=170\n" +
		"2026-12-29 known\n" +
		"  usage codex gpt-6.2-nova new=15 cache=20 total=35\n" +
		"12 of 14 dates without measurement, repo r\n"
	if got := report.days("alpha", "stilleplan"); got != want {
		t.Fatalf("alpha/stilleplan:\n%s\nwant:\n%s", got, want)
	}
}

func TestPlannerUsageRefusesOtherFormats(t *testing.T) {
	w := newPlannerUsageWorld(t)
	command := newAgentUsageCommand(w.d.Dependencies, time.Now)
	command.SetOut(&bytes.Buffer{})
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--format", "text"})
	if err := command.Execute(); err == nil || !strings.Contains(err.Error(), "json") {
		t.Fatalf("error: %v", err)
	}
}

func BenchmarkReadLoggedStartsOfFourteenDays(b *testing.B) {
	dir := b.TempDir()
	from := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	remaining := 40.0
	quota := []agentchoice.Quota{{Provider: "codex", RemainingPercent: &remaining, CapacityPerDay: &remaining, Selectable: true}, {Provider: "claude", RemainingPercent: &remaining, CapacityPerDay: &remaining, Selectable: true}}
	for day := range 14 {
		for n := range 300 {
			entry := agentchoice.Entry{ID: agentchoice.NewID(), At: from.AddDate(0, 0, day).Add(time.Duration(n) * time.Minute).Format(time.RFC3339), Event: agentchoice.EventAssignmentStart,
				By: "plybuild-plan", Target: fmt.Sprintf("ASSIGNMENT-%d", n), Level: "standard", Reason: strings.Repeat("reason ", 60), Provider: "claude", Model: "claude-opus-5-5", Effort: "high",
				ChoiceReason: strings.Repeat("choice ", 30), Quota: quota}
			if n%50 == 0 {
				entry.Event, entry.Target = agentchoice.EventAgentStart, "byggeplan"
			}
			if err := agentchoice.Append(dir, entry); err != nil {
				b.Fatal(err)
			}
		}
	}
	planners := []plannerusage.Agent{{Name: "byggeplan"}}
	for b.Loop() {
		logged := readLoggedStarts(dir, from)
		if starts := logged.starts(planners); len(starts) != 14*300 || logged.brokenFrom != nil {
			b.Fatal(len(starts), logged.brokenFrom)
		}
	}
}

func TestStartBindingsAreKeptAsLongAsPlannerUsageCanPairAStart(t *testing.T) {
	zone, err := time.LoadLocation(plannerusage.TimeZone)
	if err != nil {
		t.Fatal(err)
	}
	for _, now := range []time.Time{
		time.Date(2026, 12, 31, 23, 59, 59, 0, zone),
		time.Date(2027, 4, 9, 23, 59, 59, 0, zone),
		time.Date(2027, 10, 30, 23, 59, 59, 0, zone),
	} {
		oldest := plannerusage.FirstDate(now, zone).Add(-plannerusage.PairWindow)
		if now.Sub(oldest) >= agentregister.StartBindingsKept {
			t.Errorf("at %s planner usage pairs starts from %s, older than the bindings kept", now, oldest)
		}
	}
}
