package cmd

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// agentRenameFixture is a workspace where the agent a-app of Project a, named
// as its repository, stands in every store a rename writes, and where the
// same string stands in the fields a rename leaves.
type agentRenameFixture struct {
	root  string
	start agentStartDependencies
	herdr *fakeAgentHerdr
	// item is the backlog item of a-app, activePlan and donePlan its plans,
	// toOld and doneMessage the messages to it in Project a and fromOld the
	// one from it in Project b.
	item, activePlan, donePlan, toOld, doneMessage, fromOld string
	receipt                                                 string
}

const (
	renameActivePlan = `{"title":"a-app","goal":"g","scope":"s","owner":"a-app","selection":"selected","status":"active","summary":"s","next_action":"n","refs":["a-app"],"steps":[` +
		`{"id":"build","title":"t","outcome":"o","owner":"a-app","status":"active","next_action":"n"},` +
		`{"id":"review","title":"t","outcome":"o","owner":"a-plan","status":"planned","next_action":"n"}]}`
	renameDonePlan = `{"title":"a-app","goal":"g","scope":"s","owner":"a-app","selection":"selected","status":"done","summary":"s","next_action":"",` +
		`"steps":[{"id":"build","title":"t","outcome":"o","owner":"a-app","status":"done","next_action":""}]}`
	renameReport = `Agent a-app of Project a is now a-utvikling.
learning: 1 changed, 0 still named a-app
definition: 1 changed, 0 still named a-app
register a: 1 changed, 0 still named a-app
register b: 1 changed, 0 still named a-app
compaction log: 1 changed, 0 still named a-app
loop: 1 changed, 0 still named a-app
backlog: 1 changed, 0 still named a-app
plans: 1 changed, 0 still named a-app
messages a: 1 changed, 0 still named a-app
messages b: 1 changed, 0 still named a-app
start receipt: 1 changed, 0 still named a-app
Herdr tab and workspace labels and the files of the planning repository are not changed.
`
)

func newAgentRenameFixture(t *testing.T) agentRenameFixture {
	t.Helper()
	root, start, herdr := planAgentFixture(t)
	for _, session := range intelligenceSessionVariables {
		t.Setenv(session, "")
	}
	f := agentRenameFixture{root: root, start: start, herdr: herdr}
	agent := func(name, repo string) workspacedef.Agent {
		return workspacedef.Agent{Name: name, Role: "planner", Repo: repo, Work: "expert", Enabled: true, Read: []string{}, Prompt: "Instructions."}
	}
	editFolderAgentDefinitions(t, root, func(d *workspacedef.Definitions) {
		d.Projects[0].Agents = []workspacedef.Agent{agent("a-app", "a-app"), agent("a-plan", "a-lib")}
		d.Projects[1].Agents = []workspacedef.Agent{agent("b-plan", "b-app")}
	})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	learning, err := openAgentLearning(root, "a", "a-app", start.register.now)
	must(err)
	_, err = learning.Add(io.Discard, "what", "evidence", "next")
	must(err)

	compactions := f.data(t, "a", projectdata.Area.AgentCompact)
	must(os.MkdirAll(compactions, 0o755))
	must(os.WriteFile(filepath.Join(compactions, "a-app.json"), []byte(`{"attempts":[{"at":"2026-12-20T19:00:00Z","name":"a-app","requested_by":"owner","outcome":"compacted"}]}`), 0o644))

	register, err := start.register.store()
	must(err)
	old := "a-app"
	for _, r := range []agentregister.Record{
		{Actor: "claude:s-old", Name: old, Role: "planner", Project: "a", Repo: "a-app", Cwd: filepath.Join(root, "a/app"), Provider: "claude", StartedBy: agentregister.StartedByPly},
		{Actor: "claude:s-plan", Name: "a-plan", Role: "planner", Project: "a", Repo: "a-lib", Cwd: filepath.Join(root, "a/lib"), Provider: "claude", StartedBy: agentregister.StartedByPly},
		{Actor: "codex:s-helper", Name: "helper", Role: "delegate", Project: "b", Repo: "b-app", Cwd: filepath.Join(root, "b/app"), Provider: "codex", StartedBy: agentregister.StartedByPly, StartedByAgent: &old},
	} {
		_, err = register.Put(r)
		must(err)
	}

	jobs, err := loop.Open("a", f.project(t, "a").Data())
	must(err)
	must(jobs.EnsurePlannerWake(old))

	items := backlog.Open(f.data(t, "a", projectdata.Area.Backlog))
	item, err := items.AddWithAgentAndPriority("a-app viser feil", "a-app må rettes", old, "", "", []string{"a-app"}, nil)
	must(err)
	_, err = items.AddNoteAs(item.ID, "a-app: sett", old)
	must(err)
	f.item = item.ID

	plans := plan.Open(f.data(t, "a", projectdata.Area.Plans))
	for snapshot, id := range map[string]*string{renameActivePlan: &f.activePlan, renameDonePlan: &f.donePlan} {
		// plyapp-server writes plan revisions as the app, with the same string.
		view, err := plans.Add([]byte(snapshot), old, "opprettet")
		must(err)
		*id = view.ID
	}

	messages := assignment.Open(f.data(t, "a", projectdata.Area.Assignments))
	message := func(store assignment.Store, repo, to, from string) string {
		t.Helper()
		a, err := store.AddMessage("a-app", "a-app\n", []string{repo}, nil, to, from, "a-app")
		must(err)
		return a.ID
	}
	f.toOld = message(messages, "a-app", old, "a-plan")
	f.doneMessage = message(messages, "a-app", old, "a-plan")
	taken, err := messages.Take(f.doneMessage, 0, old)
	must(err)
	_, err = messages.Done(f.doneMessage, taken.Holder.Claim)
	must(err)
	f.fromOld = message(assignment.Open(f.data(t, "b", projectdata.Area.Assignments)), "b-app", "b-plan", old)

	state, err := start.register.state.plyDir()
	must(err)
	f.receipt = filepath.Join(state, "agent-starts", old+".json")
	must(os.MkdirAll(filepath.Dir(f.receipt), 0o700))
	must(os.WriteFile(f.receipt, []byte("{}\n"), 0o600))
	return f
}

func (f agentRenameFixture) project(t *testing.T, id string) workspace.ProjectRecord {
	t.Helper()
	project, err := resolveAssignmentProject(f.start.register.workspace, id)
	if err != nil {
		t.Fatal(err)
	}
	return project
}

// data is the directory of one data category of a Project.
func (f agentRenameFixture) data(t *testing.T, project string, category func(projectdata.Area) (string, error)) string {
	t.Helper()
	directory, err := category(f.project(t, project).Data())
	if err != nil {
		t.Fatal(err)
	}
	return directory
}

func (f agentRenameFixture) rename(t *testing.T, args ...string) (string, error) {
	t.Helper()
	c := newAgentRenameCommand(f.start.register)
	c.SilenceUsage, c.SilenceErrors = true, true
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

// agents are the names of the agents defined in the first Project.
func (f agentRenameFixture) agents(t *testing.T) []string {
	t.Helper()
	defs, _, err := workspacedef.Read(f.root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range defs.Projects[0].Agents {
		names = append(names, a.Name)
	}
	return names
}

func TestAgentRenameMovesWhoActsNowAndKeepsHistoryAndTheSameStringElsewhere(t *testing.T) {
	f := newAgentRenameFixture(t)
	out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a")
	if err != nil || out != renameReport {
		t.Fatalf("rename %v\n%s", err, out)
	}

	defs, _, err := workspacedef.Read(f.root)
	if err != nil {
		t.Fatal(err)
	}
	a := defs.Projects[0]
	if !reflect.DeepEqual(f.agents(t), []string{"a-utvikling", "a-plan"}) || a.Agents[0].Repo != "a-app" || a.Repos[0].ID != "a-app" {
		t.Fatalf("definitions %+v", a)
	}

	if _, err := os.Lstat(filepath.Join(f.root, "agent-data", "a", "a-app")); !os.IsNotExist(err) {
		t.Fatalf("learning of the old name: %v", err)
	}
	learning, _ := openAgentLearning(f.root, "a", "a-utvikling", f.start.register.now)
	if list, err := learning.List(10); err != nil || len(list.Items) != 1 || list.Items[0].What != "what" {
		t.Fatalf("learning %+v %v", list, err)
	}

	compactions, invalid, err := agentmessage.CompactLog(f.data(t, "a", projectdata.Area.AgentCompact), "")
	if err != nil || len(invalid) != 0 || len(compactions) != 1 || compactions[0].Name != "a-utvikling" {
		t.Fatalf("compaction log %+v %v %v", compactions, invalid, err)
	}

	register, _ := f.start.register.store()
	records, _, err := register.List()
	if err != nil || len(records) != 3 || records[0].Name != "a-utvikling" || records[0].Repo != "a-app" || records[1].Name != "a-plan" || *records[2].StartedByAgent != "a-utvikling" {
		t.Fatalf("register %+v %v", records, err)
	}

	jobs, _ := loop.Open("a", f.project(t, "a").Data())
	if job, err := jobs.Show("backlog-round-a-app"); err != nil || job.Owner != "a-utvikling" {
		t.Fatalf("job %+v %v", job, err)
	}

	item, err := backlog.Open(f.data(t, "a", projectdata.Area.Backlog)).Read(f.item)
	if err != nil || item.Agent != "a-utvikling" || item.Notes[0].Author != "a-utvikling" || !reflect.DeepEqual(item.Repos, []string{"a-app"}) ||
		item.Title != "a-app viser feil" || item.Text != "a-app må rettes" || item.Notes[0].Text != "a-app: sett" {
		t.Fatalf("item %+v %v", item, err)
	}

	plans := plan.Open(f.data(t, "a", projectdata.Area.Plans))
	active, err := plans.Show(f.activePlan, 0)
	if err != nil || active.Plan.Owner != "a-utvikling" || active.Plan.Steps[0].Owner != "a-utvikling" || active.Plan.Steps[1].Owner != "a-plan" ||
		active.Plan.Title != "a-app" || !reflect.DeepEqual(active.Plan.Refs, []string{"a-app"}) {
		t.Fatalf("active plan %+v %v", active, err)
	}
	// The revision the old name wrote keeps its actor; the rename adds one.
	history, err := plans.History(f.activePlan)
	if err != nil || len(history) != 2 || history[0].Actor != "a-app" || history[1].Actor != agentregister.OwnerName || history[1].Reason != "agent renamed a-app to a-utvikling" {
		t.Fatalf("history %+v %v", history, err)
	}
	if done, err := plans.Show(f.donePlan, 0); err != nil || done.Revision != 1 || done.Plan.Owner != "a-app" || done.Plan.Steps[0].Owner != "a-app" {
		t.Fatalf("done plan %+v %v", done, err)
	}

	messages := assignment.Open(f.data(t, "a", projectdata.Area.Assignments))
	if m, err := messages.Read(f.toOld); err != nil || m.To != "a-utvikling" || m.From != "a-plan" || !reflect.DeepEqual(m.Repos, []string{"a-app"}) || m.Title != "a-app" || !reflect.DeepEqual(m.Refs, []string{"a-app"}) {
		t.Fatalf("message %+v %v", m, err)
	}
	if m, err := messages.Read(f.doneMessage); err != nil || m.To != "a-app" {
		t.Fatalf("done message %+v %v", m, err)
	}
	if l, err := messages.Lifecycle(f.doneMessage); err != nil || l.Done.Actor != "a-app" {
		t.Fatalf("lifecycle of the done message %+v %v", l, err)
	}
	if m, err := assignment.Open(f.data(t, "b", projectdata.Area.Assignments)).Read(f.fromOld); err != nil || m.From != "a-utvikling" || m.To != "b-plan" {
		t.Fatalf("message in another Project %+v %v", m, err)
	}

	if _, err := os.Lstat(f.receipt); !os.IsNotExist(err) {
		t.Fatalf("start receipt of the old name: %v", err)
	}
}

func TestAgentRenameWritesThePlanRevisionAsTheRegisteredSessionThatRuns(t *testing.T) {
	f := newAgentRenameFixture(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "s-plan")
	if out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a"); err != nil {
		t.Fatalf("rename %v\n%s", err, out)
	}
	history, err := plan.Open(f.data(t, "a", projectdata.Area.Plans)).History(f.activePlan)
	if err != nil || len(history) != 2 || history[1].Actor != "a-plan" {
		t.Fatalf("history %+v %v", history, err)
	}
}

func TestAgentRenameWritesThePlanRevisionAsOwnerFromASessionWithoutAPost(t *testing.T) {
	f := newAgentRenameFixture(t)
	t.Setenv("CODEX_THREAD_ID", "unregistered")
	if out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a"); err != nil {
		t.Fatalf("rename %v\n%s", err, out)
	}
	history, err := plan.Open(f.data(t, "a", projectdata.Area.Plans)).History(f.activePlan)
	if err != nil || len(history) != 2 || history[1].Actor != agentregister.OwnerName {
		t.Fatalf("history %+v %v", history, err)
	}
}

// planDoneAfterList is the plans where another writer finishes a plan after
// List has read it and before Show reads it.
type planDoneAfterList struct {
	plan.Store
	t *testing.T
}

func (s planDoneAfterList) Show(id string, revision int) (plan.View, error) {
	s.t.Helper()
	current, err := s.Store.Show(id, 0)
	if err != nil {
		s.t.Fatal(err)
	}
	if current.Plan.Status != plan.StatusDone {
		if _, err := s.Store.Update(id, current.Revision, []byte(renameDonePlan), "a-plan", "ferdig"); err != nil {
			s.t.Fatal(err)
		}
	}
	return s.Store.Show(id, revision)
}

func TestAgentRenameLeavesAPlanThatIsDoneInTheRevisionItReads(t *testing.T) {
	f := newAgentRenameFixture(t)
	store := plan.Open(f.data(t, "a", projectdata.Area.Plans))
	plans, err := openPlansNaming(planDoneAfterList{store, t}, "a-app")
	if err != nil || len(plans) != 0 {
		t.Fatalf("plans to rename %+v %v", plans, err)
	}
	// The plan was open when it was listed and names the agent.
	if view, err := store.Show(f.activePlan, 0); err != nil || view.Plan.Status != plan.StatusDone || view.Plan.Owner != "a-app" || view.Revision != 2 {
		t.Fatalf("plan %+v %v", view, err)
	}
}

func TestAgentRenameContinuingRefusesTheNewNameRegisteredInAnotherProject(t *testing.T) {
	f := newAgentRenameFixture(t)
	// The definitions have the new name, as after a run that stopped or on a
	// machine that got them from elsewhere.
	editFolderAgentDefinitions(t, f.root, func(d *workspacedef.Definitions) { d.Projects[0].Agents[0].Name = "a-utvikling" })
	register, _ := f.start.register.store()
	other := agentregister.Record{Actor: "codex:s-other", Name: "a-utvikling", Role: "delegate", Project: "b", Repo: "b-app", Cwd: filepath.Join(f.root, "b/app"), Provider: "codex", StartedBy: agentregister.StartedByAgent}
	if _, err := register.Put(other); err != nil {
		t.Fatal(err)
	}
	out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a")
	if err == nil || out != "" || !strings.Contains(err.Error(), "agent name a-utvikling is already registered in Project b by codex:s-other") {
		t.Fatalf("rename %v\n%s", err, out)
	}
	if item, err := backlog.Open(f.data(t, "a", projectdata.Area.Backlog)).Read(f.item); err != nil || item.Agent != "a-app" {
		t.Fatalf("the backlog was written: %+v %v", item, err)
	}
	// A post with the new name in the agent's own Project is one the rename
	// may have written, and does not stop it.
	if _, err := register.Forget(other.Actor); err != nil {
		t.Fatal(err)
	}
	other.Project, other.Repo = "a", "a-lib"
	if _, err := register.Put(other); err != nil {
		t.Fatal(err)
	}
	if out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a"); err != nil {
		t.Fatalf("continued rename %v\n%s", err, out)
	}
}

func TestAgentRenameContinuesAfterARunThatStoppedBetweenTwoStores(t *testing.T) {
	f := newAgentRenameFixture(t)
	// A stored wake job with content stops the loop pass, after the
	// definition and the register and before the backlog.
	legacy := filepath.Join(f.data(t, "a", projectdata.Area.Loop), "jobs", "wake-old.json")
	job := `{"kind":"PlyLoopJob@1","schema_version":1,"project":"a","id":"wake-old","title":"Wake","enabled":true,"schedule":"0 * * * *","type":"wake","owner":"a-app","requested_run_at":null,"created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(legacy, []byte(job), 0o600); err != nil {
		t.Fatal(err)
	}
	items := backlog.Open(f.data(t, "a", projectdata.Area.Backlog))
	out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a")
	if err == nil || !strings.Contains(err.Error(), "job_invalid: wake-old") || out != "" {
		t.Fatalf("stopped run %v\n%s", err, out)
	}
	if item, err := items.Read(f.item); err != nil || item.Agent != "a-app" || !reflect.DeepEqual(f.agents(t), []string{"a-utvikling", "a-plan"}) {
		t.Fatalf("after the stop: item %+v %v, agents %v", item, err, f.agents(t))
	}

	if err := os.WriteFile(legacy, []byte(strings.Replace(job, `"title":"Wake",`, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err = f.rename(t, "a-app", "a-utvikling", "--project", "a")
	want := strings.NewReplacer(
		"learning: 1 changed", "learning: 0 changed",
		"compaction log: 1 changed", "compaction log: 0 changed",
		"definition: 1 changed", "definition: 0 changed",
		"register a: 1 changed", "register a: 0 changed",
		"register b: 1 changed, 0 still named a-app\n", "",
		"loop: 1 changed", "loop: 2 changed",
	).Replace(renameReport)
	if err != nil || out != want {
		t.Fatalf("continued run %v\n%s\nwant\n%s", err, out, want)
	}
	if item, err := items.Read(f.item); err != nil || item.Agent != "a-utvikling" {
		t.Fatalf("after the continued run: item %+v %v", item, err)
	}

	out, err = f.rename(t, "a-app", "a-utvikling", "--project", "a")
	if err == nil || err.Error() != "agent a-app not found in Project a" || out != "" {
		t.Fatalf("run with nothing left %v\n%s", err, out)
	}

	// A rename from before the compaction log moved left it under the old name.
	compactions := f.data(t, "a", projectdata.Area.AgentCompact)
	if err := os.WriteFile(filepath.Join(compactions, "a-app.json"), []byte(`{"attempts":[{"at":"2026-12-21T19:00:00Z","name":"a-app","requested_by":"owner","outcome":"compacted"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = f.rename(t, "a-app", "a-utvikling", "--project", "a")
	if err != nil || !strings.Contains(out, "compaction log: 1 changed, 0 still named a-app\n") || !strings.Contains(out, "backlog: 0 changed") {
		t.Fatalf("run for a compaction log left under the old name %v\n%s", err, out)
	}
	if attempts, _, err := agentmessage.CompactLog(compactions, "a-utvikling"); err != nil || len(attempts) != 2 {
		t.Fatalf("compaction log of the new name %+v %v", attempts, err)
	}
}

func TestAgentRenameRefusesBeforeAnythingIsWritten(t *testing.T) {
	f := newAgentRenameFixture(t)
	definitions, err := os.ReadFile(filepath.Join(f.root, workspacedef.File))
	if err != nil {
		t.Fatal(err)
	}
	both := filepath.Join(f.root, "agent-data", "a", "has-learning")
	if err := os.MkdirAll(both, 0o755); err != nil {
		t.Fatal(err)
	}
	live := herdrAgent("claude", "s-old", "w1:p1", "w1:t1", filepath.Join(f.root, "a/app"))
	register, _ := f.start.register.store()
	// A delegate without a definition has a name too.
	if _, err := register.Put(agentregister.Record{Actor: "codex:s-delegate", Name: "delegate", Role: "delegate", Project: "a", Repo: "a-lib", Cwd: filepath.Join(f.root, "a/lib"), Provider: "codex", StartedBy: agentregister.StartedByAgent}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		args  []string
		setup func()
		want  []string
	}{
		{"old name format", []string{"A-app", "new", "--project", "a"}, nil, []string{"agent name must match"}},
		{"new name format", []string{"a-app", "New", "--project", "a"}, nil, []string{"agent name must match"}},
		{"reserved name", []string{"a-app", "owner", "--project", "a"}, nil, []string{"owner is reserved"}},
		{"reserved old name", []string{"owner", "a-plan", "--project", "a"}, nil, []string{"owner is reserved"}},
		{"old name defined in another Project, new name in the Project", []string{"b-plan", "a-plan", "--project", "a"}, nil, []string{"agent b-plan not found in Project a; it is defined in Project b"}},
		{"new name registered in another Project", []string{"a-app", "helper", "--project", "a"}, nil, []string{"agent name helper is already registered in Project b by codex:s-helper"}},
		{"new name registered in the Project", []string{"a-app", "delegate", "--project", "a"}, nil, []string{"agent name delegate is already registered in Project a by codex:s-delegate"}},
		{"unknown Project", []string{"a-app", "new", "--project", "zzz"}, nil, []string{"select a registered Project with --project"}},
		{"new name defined in the Project", []string{"a-app", "a-plan", "--project", "a"}, nil, []string{"agent name a-plan is already defined in Project a"}},
		{"new name defined in another Project", []string{"a-app", "b-plan", "--project", "a"}, nil, []string{"agent name b-plan is already defined in Project b"}},
		{"neither name defined", []string{"absent", "new", "--project", "a"}, nil, []string{"agent absent not found in Project a"}},
		{"old name of another Project", []string{"b-plan", "new", "--project", "a"}, nil, []string{"agent b-plan not found in Project a; it is defined in Project b"}},
		{"learning under both names", []string{"a-app", "has-learning", "--project", "a"}, nil, []string{filepath.Join(f.root, "agent-data", "a", "a-app"), both}},
		{"live session", []string{"a-app", "new", "--project", "a"}, func() { f.herdr.agents = append(f.herdr.agents, live) }, []string{"agent_running: a-app in w1:p1", "end that session"}},
		{"Herdr unreadable", []string{"a-app", "new", "--project", "a"}, func() { f.herdr.agents, f.herdr.listErr = nil, os.ErrDeadlineExceeded }, []string{"Herdr unavailable"}},
	} {
		if tc.setup != nil {
			tc.setup()
		}
		out, err := f.rename(t, tc.args...)
		if err == nil || out != "" {
			t.Errorf("%s: %v\n%s", tc.name, err, out)
			continue
		}
		for _, want := range tc.want {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", tc.name, err, want)
			}
		}
	}
	after, err := os.ReadFile(filepath.Join(f.root, workspacedef.File))
	if err != nil || string(after) != string(definitions) {
		t.Fatalf("definitions were written: %s %v", after, err)
	}
	if _, err := os.Lstat(filepath.Join(f.root, "agent-data", "a", "a-app", "learning")); err != nil {
		t.Fatalf("learning was moved: %v", err)
	}
	if records, _, err := register.List(); err != nil || records[0].Name != "a-app" {
		t.Fatalf("register was written: %+v %v", records, err)
	}
	if m, err := assignment.Open(f.data(t, "b", projectdata.Area.Assignments)).Read(f.fromOld); err != nil || m.To != "b-plan" || m.From != "a-app" {
		t.Fatalf("a message was written: %+v %v", m, err)
	}
}

func TestTheOldNameOfARenamedAgentIsUnknownToStartMessageBacklogAndLearning(t *testing.T) {
	f := newAgentRenameFixture(t)
	if out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a"); err != nil {
		t.Fatalf("rename %v\n%s", err, out)
	}
	_, err := runPlanAgent(t, f.start, "a-app", "--project", "a", "--print-prompt")
	if err == nil || err.Error() != "agent a-app not found in Project a" {
		t.Errorf("start: %v", err)
	}
	_, err = runMessage(t, &fakeMessageHerdr{}, f.root, "tekst\n", "agent", "message", "send", "a-app", "--title", "Hei")
	if err == nil || err.Error() != "recipient_unknown: no agent is registered as a-app" {
		t.Errorf("message send: %v", err)
	}
	items := newBacklogCommand(workspace.SystemDependenciesAt(f.root))
	items.SilenceUsage, items.SilenceErrors = true, true
	items.SetOut(&bytes.Buffer{})
	items.SetErr(&bytes.Buffer{})
	items.SetArgs([]string{"agent", f.item, "a-app", "--project", "a"})
	if err := items.Execute(); err == nil || !strings.Contains(err.Error(), `unknown agent "a-app" in project a. Valid names are a-plan, a-utvikling`) {
		t.Errorf("backlog agent: %v", err)
	}
	if _, err := runAgentLearning(t, "add", "a-app", "--project", "a", "--what", "w", "--evidence", "e", "--next", "n"); err == nil || err.Error() != "agent a-app not found in Project a" {
		t.Errorf("learning add: %v", err)
	}
	if _, err := runAgentLearning(t, "list", "a-app"); err == nil || err.Error() != "agent a-app not found" {
		t.Errorf("learning list: %v", err)
	}
}

func TestPlannerChoicesFollowRenameAndRemoval(t *testing.T) {
	f := newAgentRenameFixture(t)
	writePlannerOverrides(t, f.root, "a", `{"a-app":["wake","future_option"],"a-plan":["backlog"]}`)
	if out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a"); err != nil {
		t.Fatalf("rename: %v, %s", err, out)
	}
	path := filepath.Join(f.root, "a", "data", "loop", "planners.json")
	check := func(want map[string][]string) {
		t.Helper()
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Off    map[string][]string
			Future map[string]bool
		}
		decodeAssignmentJSON(t, string(body), &got)
		if !reflect.DeepEqual(got.Off, want) || !got.Future["keep"] {
			t.Fatalf("choices = %s, want %+v and future field", body, want)
		}
	}
	check(map[string][]string{"a-utvikling": {"wake", "future_option"}, "a-plan": {"backlog"}})
	if out, err := runAgentDefinition(t, "definition", "remove", "a-utvikling", "--project", "a"); err != nil {
		t.Fatalf("remove: %v, %s", err, out)
	}
	check(map[string][]string{"a-plan": {"backlog"}})
}
