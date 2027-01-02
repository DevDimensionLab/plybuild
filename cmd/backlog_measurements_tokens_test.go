package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type tokenWorld struct {
	*measureWorld
	sessions    workmeasure.Sessions
	assignments assignment.Store
	starts      int
}

func newTokenWorld(t *testing.T) *tokenWorld {
	t.Helper()
	w := newTokenWorldBeforeTheFirstRound(t)
	w.rounds(0, 0)
	return w
}

func newTokenWorldBeforeTheFirstRound(t *testing.T) *tokenWorld {
	t.Helper()
	w := &tokenWorld{measureWorld: newMeasureWorld(t), sessions: workmeasure.Sessions{Claude: t.TempDir(), Codex: t.TempDir()}}
	w.readers.sessions = w.sessions
	w.live = func(int) ([]agentregister.Agent, error) { return nil, nil }
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	w.assignments = assignment.Open(dir)
	w.open(w.first, w.second)
	return w
}

func (w *tokenWorld) assign() string {
	w.t.Helper()
	created, err := w.assignments.Add("Build", "Build it.", []string{"code"}, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	return created.ID
}

func (w *tokenWorld) logStart(second int, id string) {
	w.t.Helper()
	if logged := logAgentChoice(w.d.Dependencies, "example", historyTime(second), io.Discard, agentchoice.Entry{Event: agentchoice.EventAssignmentStart, By: "plan", Target: id, Provider: "codex"}); logged == "" {
		w.t.Fatal("the start was not logged")
	}
}

func (w *tokenWorld) bind(second int, actor, task string) string {
	w.t.Helper()
	state, err := systemAbsoluteStateDirectory()
	if err != nil {
		w.t.Fatal(err)
	}
	register, err := agentRegisterDependencies{state: systemAbsoluteStateDirectory, now: time.Now}.store()
	if err != nil {
		w.t.Fatal(err)
	}
	w.starts++
	id := fmt.Sprintf("%s%c%c", strings.Repeat("A", 24), 'A'+w.starts/26, 'A'+w.starts%26)
	provider, session, _ := strings.Cut(actor, ":")
	record := agentregister.Record{Actor: actor, Name: session, Role: "delegate", Project: "example", Cwd: w.root, Provider: provider, Task: task,
		StartedBy: agentregister.StartedByPly, StartedByAgent: new("plan")}
	if _, err := register.RegisterStart(record, false, id); err != nil {
		w.t.Fatal(err)
	}
	binding := filepath.Join(state, "ply", "agents", "start-bindings", id)
	if err := os.Chtimes(binding, historyTime(second), historyTime(second)); err != nil {
		w.t.Fatal(err)
	}
	return binding
}

func (w *tokenWorld) recordStarted(second int, id, actor string) {
	w.t.Helper()
	w.bind(second, actor, "")
	var warnings strings.Builder
	recordStartedAgent(w.d.Dependencies, id, agentregister.Record{Name: strings.ReplaceAll(actor, ":", "-"), Project: "example", StartedByAgent: new("plan")}, actor, &warnings)
	if warnings.Len() != 0 {
		w.t.Fatal(warnings.String())
	}
}

func (w *tokenWorld) start(second int, actor string) string {
	w.t.Helper()
	id := w.assign()
	w.logStart(second, id)
	w.recordStarted(second, id, actor)
	return id
}

func (w *tokenWorld) finish(ids ...string) {
	w.t.Helper()
	for _, id := range ids {
		taken, err := w.assignments.Take(id, 0, "codex:holder")
		if err == nil {
			_, err = w.assignments.Done(id, taken.Holder.Claim)
		}
		if err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *tokenWorld) write(path string, lines ...string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

func (w *tokenWorld) codex(session string, lines ...string) {
	w.write(filepath.Join(w.sessions.Codex, "sessions", "2026", "12", "20", "rollout-2026-12-20T13-26-34-"+session+".jsonl"), lines...)
}

func stamp(second int) string { return historyTime(second).Format(time.RFC3339Nano) }

func codexStart(second int, cwd string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"timestamp":%q,"cwd":%q}}`+"\n", stamp(second), stamp(second), cwd)
}

func codexTotal(second, total int) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":%d}}}}`+"\n", stamp(second), total)
}

func codexTurn(second int, event string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":%q}}`+"\n", stamp(second), event)
}

func codexSession(start int, cwd string, total int) []string {
	return []string{codexStart(start, cwd), codexTurn(start+1, "task_started"), codexTotal(start+2, total), codexTurn(start+3, "task_complete")}
}

func claudeAnswer(second int, cwd, id, stop string, input, cacheCreation, cacheRead, output int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":%q,"message":{"id":%q,"stop_reason":%q,"content":[{"type":"text","text":"the owner's private words"}],"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`+"\n",
		stamp(second), cwd, id, stop, input, cacheCreation, cacheRead, output)
}

func (w *tokenWorld) tokens(id string) string {
	w.t.Helper()
	return w.read()[id].tokens()
}

func (w *tokenWorld) want(when string, want map[string]string) {
	w.t.Helper()
	items := w.read()
	for id, tokens := range want {
		if got := items[id].tokens(); got != tokens {
			w.t.Fatalf("%s: %s has tokens %s, want %s", when, id, got, tokens)
		}
	}
}

func TestBacklogMeasurementsCountAnAssignmentStartThatBeginsAndEndsBetweenTwoRounds(t *testing.T) {
	w := newTokenWorld(t)
	work := w.epic("work", 10, w.first)
	build := w.start(15, "codex:build")
	w.codex("build", codexSession(15, work, 500)...)
	w.codex("selfregistered", codexSession(15, work, 9000)...)
	w.rounds(30, 60)
	short := w.start(65, "codex:short")
	w.codex("short", codexSession(65, work, 77)...)
	w.finish(short)
	w.want("before a round has seen the second start", map[string]string{w.first: "measured 500"})
	w.rounds(90, 90)
	w.want("the round after the second start", map[string]string{w.first: "measured 577", w.second: "null"})
	w.finish(build)
	w.done(100, w.first)
	w.rounds(150, 480)
	w.backlog(t, "archive", w.first, "--project", "example", "--new-group", "--group", "done")
	w.want("later rounds and archived", map[string]string{w.first: "measured 577"})
}

func TestBacklogMeasurementsFindALateLineOfASessionAtTheNextCheck(t *testing.T) {
	w := newTokenWorld(t)
	work := w.epic("work", 10, w.first)
	build := w.start(15, "codex:build")
	w.codex("build", codexSession(15, work, 100)...)
	w.rounds(30, 60)
	w.finish(build)
	w.done(70, w.first)
	w.rounds(90, 120)
	w.backlog(t, "archive", w.first, "--project", "example", "--new-group", "--group", "done")
	w.want("the Assignment is done", map[string]string{w.first: "measured 100"})
	w.codex("build", append(codexSession(15, work, 100), codexTotal(65, 250))...)
	w.rounds(150, 300)
	w.want("a line written after the item was archived, less than five minutes after the latest reading", map[string]string{w.first: "measured 100"})
	w.rounds(330, 330)
	w.want("a line written after the item was archived", map[string]string{w.first: "measured 250"})
	w.codex("build", append(codexSession(15, work, 100), codexTotal(65, 250), codexTurn(400, "task_started"), codexTotal(410, 400))...)
	w.rounds(360, 630)
	w.want("the session works again", map[string]string{w.first: "partial"})
	w.codex("build", append(codexSession(15, work, 100), codexTotal(65, 250), codexTurn(400, "task_started"), codexTotal(410, 400), codexTurn(420, "task_complete"))...)
	w.rounds(660, 930)
	w.want("its turn has ended", map[string]string{w.first: "measured 400"})
}

func TestBacklogMeasurementsGiveNoTotalWithoutEvidenceForTheWholeSum(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(w *tokenWorld, work string) []string
		want    string
	}{
		"no Assignment start": {func(w *tokenWorld, work string) []string { return nil }, "unknown"},
		"a session that reports zero": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexSession(15, work, 0)...)
			return []string{w.start(15, "codex:build")}
		}, "measured 0"},
		"tokens used before the Epic named the item": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexStart(2, work), codexTurn(3, "task_started"), codexTotal(5, 900), codexTotal(20, 1000), codexTurn(21, "task_complete"))
			return []string{w.start(15, "codex:build")}
		}, "unknown"},
		"a session started outside the working copy": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexSession(15, w.repo, 500)...)
			return []string{w.start(15, "codex:build")}
		}, "unknown"},
		"a start whose session was never recorded": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexSession(15, work, 500)...)
			lost := w.assign()
			w.logStart(20, lost)
			return []string{w.start(15, "codex:build"), lost}
		}, "partial"},
		"a start whose session has no file": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexSession(15, work, 500)...)
			return []string{w.start(15, "codex:build"), w.start(20, "codex:nofile")}
		}, "partial"},
		"a session that replaced the first one of its Assignment": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexSession(15, work, 500)...)
			w.codex("second", codexSession(40, work, 30)...)
			id := w.start(15, "codex:build")
			w.rounds(30, 30)
			w.recordStarted(40, id, "codex:second")
			return []string{id}
		}, "measured 530"},
		"two starts of one Assignment before a round saw the first": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexSession(15, work, 500)...)
			w.codex("second", codexSession(20, work, 30)...)
			id := w.start(15, "codex:build")
			w.logStart(20, id)
			w.recordStarted(20, id, "codex:second")
			return []string{id}
		}, "unknown"},
		"a turn that never ended": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexStart(15, work), codexTurn(16, "task_started"), codexTotal(20, 500))
			return []string{w.start(15, "codex:build")}
		}, "partial"},
		"a claude reviewer and its subagent beside the builder": {func(w *tokenWorld, work string) []string {
			w.codex("build", codexSession(15, work, 500)...)
			file := filepath.Join(w.sessions.Claude, "projects", "-work", "review.jsonl")
			w.write(file, claudeAnswer(30, work, "msg_a", "tool_use", 10, 100, 1000, 5), claudeAnswer(31, work, "msg_a", "tool_use", 10, 100, 1000, 5), claudeAnswer(50, work, "msg_b", "end_turn", 0, 0, 0, 1))
			w.write(filepath.Join(strings.TrimSuffix(file, ".jsonl"), "subagents", "agent-1.jsonl"), claudeAnswer(40, work, "msg_sub", "tool_use", 4, 0, 400, 6))
			return []string{w.start(15, "codex:build"), w.start(25, "claude:review")}
		}, "measured 2026"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTokenWorld(t)
			work := w.epic("work", 10, w.first)
			started := c.arrange(w, work)
			w.rounds(60, 90)
			w.finish(started...)
			w.done(100, w.first)
			w.rounds(120, 480)
			w.want("after the Assignments are done", map[string]string{w.first: c.want})
		})
	}
}

func TestBacklogMeasurementsGiveASessionOfAnEpicWithSeveralItemsToNoItem(t *testing.T) {
	w := newTokenWorld(t)
	const third = "20261101-00000003"
	w.open(third)
	both, own := w.epic("both", 10, w.first, w.second), w.epic("own", 10, w.first)
	w.codex("shared", codexSession(15, both, 777)...)
	w.codex("build", codexSession(15, own, 500)...)
	w.finish(w.start(15, "codex:shared"), w.start(15, "codex:build"))
	w.rounds(30, 60)
	w.want("one Epic names two items", map[string]string{w.first: "partial", w.second: "unknown", third: "null"})
}

func TestBacklogMeasurementsOfWorkFromBeforeTheMeasurementsBeganAreNeverAFullSum(t *testing.T) {
	w := newTokenWorldBeforeTheFirstRound(t)
	work := w.epic("work", 10, w.first)
	early := w.start(15, "codex:early")
	w.codex("early", codexSession(15, work, 900)...)
	w.rounds(30, 30)
	late := w.start(40, "codex:build")
	w.codex("build", codexSession(40, work, 500)...)
	w.finish(early, late)
	w.rounds(60, 120)
	w.want("the Epic named the item before the first round", map[string]string{w.first: "partial"})
}

func TestBacklogMeasurementsCountTokensInARoundWhoseAgentsCannotBeRead(t *testing.T) {
	w := newTokenWorld(t)
	work := w.epic("work", 10, w.first)
	w.codex("build", codexSession(15, work, 500)...)
	w.finish(w.start(15, "codex:build"))
	w.live = func(int) ([]agentregister.Agent, error) { return nil, errors.New("Herdr unavailable") }
	if err := w.round(30); err == nil {
		t.Fatal("the round with a failed source gave no error")
	}
	w.want("the round failed for the agents", map[string]string{w.first: "measured 500"})
}

func TestBacklogMeasurementsGiveNoTotalWhileAStartedSessionHasNoFile(t *testing.T) {
	w := newTokenWorld(t)
	work := w.epic("work", 10, w.first)
	w.codex("build", codexSession(15, work, 500)...)
	w.codex("short", codexSession(40, work, 77)...)
	w.finish(w.start(15, "codex:build"), w.start(40, "codex:short"))
	w.rounds(60, 60)
	w.want("two sessions with files", map[string]string{w.first: "measured 577"})
	later := w.start(100, "codex:later")
	w.rounds(120, 450)
	w.want("a third session is started and has no file yet", map[string]string{w.first: "partial"})
	w.codex("later", codexSession(100, work, 33)...)
	w.finish(later)
	w.rounds(480, 780)
	w.want("its file is there", map[string]string{w.first: "measured 610"})
}

func TestBacklogMeasurementsCountAStartConfirmedByTheAgentsOwnHello(t *testing.T) {
	w := newTokenWorld(t)
	work := w.epic("work", 10, w.first)
	w.codex("build", codexSession(15, work, 500)...)
	w.codex("short", codexSession(40, work, 33)...)
	w.finish(w.start(15, "codex:build"), w.start(40, "codex:short"))
	submitted := w.assign()
	w.logStart(70, submitted)
	w.rounds(90, 90)
	w.want("a start was sent and no session is recorded yet", map[string]string{w.first: "partial"})
	w.recordStarted(75, submitted, "codex:after")
	w.codex("after", codexSession(75, work, 77)...)
	w.finish(submitted)
	w.rounds(120, 120)
	w.want("the agent's hello recorded its session", map[string]string{w.first: "measured 610"})
}

func TestBacklogMeasurementsGiveNoTotalWhenASessionPlyStartedInTheWorkingCopyHasNoAssignment(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(w *tokenWorld, work string) []string
		want    string
	}{
		"one session of one Assignment": {func(w *tokenWorld, work string) []string {
			return []string{w.start(20, "codex:second")}
		}, "measured 77"},
		"the first session of the Assignment was replaced before a round, and its start is not in the log": {func(w *tokenWorld, work string) []string {
			id := w.assign()
			w.recordStarted(15, id, "codex:first")
			w.logStart(20, id)
			w.recordStarted(20, id, "codex:second")
			return []string{id}
		}, "unknown"},
		"the start of the second Assignment is not in the log": {func(w *tokenWorld, work string) []string {
			id := w.assign()
			w.recordStarted(20, id, "codex:second")
			return []string{w.start(15, "codex:first"), id}
		}, "unknown"},
		"a session started for a Task": {func(w *tokenWorld, work string) []string {
			w.bind(15, "codex:first", "TASK-1")
			return []string{w.start(20, "codex:second")}
		}, "unknown"},
		"a session Ply started for no Assignment in another folder": {func(w *tokenWorld, work string) []string {
			w.bind(15, "codex:first", "")
			w.codex("first", codexSession(15, w.repo, 500)...)
			return []string{w.start(20, "codex:second")}
		}, "measured 77"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTokenWorld(t)
			work := w.epic("work", 10, w.first)
			w.codex("first", codexSession(15, work, 500)...)
			w.codex("second", codexSession(25, work, 77)...)
			started := c.arrange(w, work)
			w.rounds(60, 60)
			w.finish(started...)
			w.done(100, w.first)
			w.rounds(120, 480)
			w.want("after the Assignments are done", map[string]string{w.first: c.want, w.second: "null"})
		})
	}
}

func TestBacklogMeasurementsGiveNoTotalWhileAStartBindingCannotBeRead(t *testing.T) {
	for name, c := range map[string]struct {
		dir  func(w *tokenWorld, work string) string
		want string
	}{
		"of a session in the working copy": {func(w *tokenWorld, work string) string { return work }, "unknown"},
		"of a session in another folder":   {func(w *tokenWorld, work string) string { return w.repo }, "measured 77"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTokenWorld(t)
			earlier := w.epic("earlier", 10, w.second)
			w.codex("earlier", codexSession(15, earlier, 300)...)
			w.finish(w.start(15, "codex:earlier"))
			w.rounds(30, 30)
			w.done(40, w.second)
			work := w.epic("work", 50, w.first)
			w.codex("build", codexSession(55, work, 77)...)
			w.finish(w.start(55, "codex:build"))
			w.rounds(60, 60)
			w.want("every binding is read", map[string]string{w.first: "measured 77", w.second: "measured 300"})

			hidden := w.bind(70, "codex:hidden", "")
			w.codex("hidden", codexSession(70, c.dir(w, work), 40)...)
			if err := os.Chmod(hidden, 0); err != nil {
				t.Fatal(err)
			}
			w.rounds(90, 90)
			w.want("a binding cannot be read", map[string]string{w.first: "partial", w.second: "measured 300"})
			later := int(workmeasure.BindingsOverlap/time.Second) + 100
			w.bind(later, "codex:elsewhere", "")
			w.codex("elsewhere", codexSession(later, w.repo, 900)...)
			w.rounds(later+20, later+50)
			w.want("a later binding is read", map[string]string{w.first: "partial", w.second: "measured 300"})

			changed, err := os.Stat(hidden)
			if err != nil || !changed.ModTime().Equal(historyTime(70)) {
				t.Fatalf("fixture: the binding was written at %v, %v", changed.ModTime(), err)
			}
			if err := os.Chmod(hidden, 0o600); err != nil {
				t.Fatal(err)
			}
			w.rounds(later+80, later+80)
			w.want("the binding can be read again", map[string]string{w.first: c.want, w.second: "measured 300"})
		})
	}
}

func TestBacklogMeasurementsGiveNoTotalWhileTheStartBindingsCannotBeListed(t *testing.T) {
	w := newTokenWorld(t)
	earlier := w.epic("earlier", 10, w.second)
	w.codex("earlier", codexSession(15, earlier, 300)...)
	w.finish(w.start(15, "codex:earlier"))
	w.rounds(30, 30)
	w.done(40, w.second)
	work := w.epic("work", 50, w.first)
	w.codex("build", codexSession(55, work, 77)...)
	w.finish(w.start(55, "codex:build"))
	w.rounds(60, 60)
	w.want("the bindings are listed", map[string]string{w.first: "measured 77", w.second: "measured 300"})
	bindings := filepath.Dir(w.bind(70, "codex:hidden", ""))
	w.codex("hidden", codexSession(70, work, 40)...)
	if err := os.Chmod(bindings, 0); err != nil {
		t.Fatal(err)
	}
	err := w.round(90)
	if chmodErr := os.Chmod(bindings, 0o700); err == nil || chmodErr != nil {
		t.Fatalf("a round that could not list the bindings: %v, %v", err, chmodErr)
	}
	w.want("the bindings cannot be listed", map[string]string{w.first: "partial", w.second: "measured 300"})
	w.rounds(120, 120)
	w.want("the bindings can be listed again", map[string]string{w.first: "unknown", w.second: "measured 300"})
}

func TestBacklogMeasurementsKeepTokenTypesAlongsideTheExistingTotal(t *testing.T) {
	w := newTokenWorld(t)
	work := w.epic("work", 10, w.first)
	w.start(15, "claude:claude-types")
	w.start(16, "codex:codex-types")
	w.write(filepath.Join(w.sessions.Claude, "projects", "copy", "claude-types.jsonl"),
		claudeAnswer(20, work, "one", "end_turn", 1, 2, 3, 4))
	w.codex("codex-types", codexStart(16, work),
		fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":60,"cached_input_tokens":20,"cache_write_input_tokens":10,"output_tokens":40,"total_tokens":100}}}}`+"\n", stamp(21)),
		codexTurn(22, "task_complete"))
	w.rounds(30, 60)
	got := w.read()[w.first].Tokens
	if got == nil || got.Status != "measured" || got.Total == nil || *got.Total != 110 ||
		got.Input == nil || *got.Input != 31 || got.CacheWrite == nil || *got.CacheWrite != 12 ||
		got.CacheRead == nil || *got.CacheRead != 23 || got.Output == nil || *got.Output != 44 || got.CostUSD != nil {
		t.Fatalf("tokens = %+v, want total 110 with input 31, cache write 12, cache read 23, output 44 and unknown price", got)
	}
}
