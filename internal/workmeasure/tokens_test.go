package workmeasure

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

const (
	workRoot    = "/work"
	workingCopy = workRoot + "/copy"
)

type startLog struct {
	days     map[string][]Start
	started  map[string]StartedSession
	bound    []StartBinding
	unlisted error
}

func (l *startLog) Starts(day string, afterLine int) ([]Start, int, error) {
	lines := l.days[day]
	return lines[min(afterLine, len(lines)):], len(lines), nil
}

func (l *startLog) Started(assignment string) (StartedSession, error) {
	return l.started[assignment], nil
}

func (l *startLog) Since(after time.Time, also []string) ([]StartBinding, error) {
	var bound []StartBinding
	for _, binding := range l.bound {
		if !binding.At.Before(after) || slices.Contains(also, binding.Start) {
			bound = append(bound, binding)
		}
	}
	return bound, l.unlisted
}

type tokenWorld struct {
	t        *testing.T
	dir      string
	sessions Sessions
	log      *startLog
	root     string
	copies   []WorkingCopy
}

func newTokenWorld(t *testing.T) *tokenWorld {
	w := &tokenWorld{t: t, dir: filepath.Join(t.TempDir(), "measurements"), sessions: Sessions{Claude: t.TempDir(), Codex: t.TempDir()},
		log: &startLog{days: map[string][]Start{}, started: map[string]StartedSession{}}}
	w.root = workRoot
	w.rounds(-30, -30)
	w.copies = []WorkingCopy{{Path: workingCopy, Items: []string{itemX}, NamedSince: at(-10)}}
	return w
}

func (w *tokenWorld) rounds(from, to int) {
	w.t.Helper()
	for seconds := from; seconds <= to; seconds += 30 {
		if err := Open(w.dir).RecordTokens(TokenObservation{At: at(seconds), Root: w.root, Copies: w.copies}, w.log, w.log, w.sessions); err != nil {
			w.t.Fatalf("round at %d: %v", seconds, err)
		}
	}
}

func (w *tokenWorld) start(seconds int, assignment, actor string) {
	day := at(seconds).UTC().Format(time.DateOnly)
	w.log.days[day] = append(w.log.days[day], Start{ID: fmt.Sprintf("start-%d-%s", seconds, assignment), At: at(seconds).UTC(), Assignment: assignment})
	if actor != "" {
		started := w.log.started[assignment]
		started.Actor = actor
		w.log.started[assignment] = started
		w.bind(seconds, actor)
	}
}

func (w *tokenWorld) bind(seconds int, actor string) *StartBinding {
	w.log.bound = append(w.log.bound, StartBinding{Start: fmt.Sprintf("START-%d", len(w.log.bound)), Actor: actor, At: at(seconds)})
	return &w.log.bound[len(w.log.bound)-1]
}

func (w *tokenWorld) settle(assignments ...string) {
	for _, assignment := range assignments {
		started := w.log.started[assignment]
		started.Settled = true
		w.log.started[assignment] = started
	}
}

func (w *tokenWorld) codex(session string, lines ...string) {
	w.t.Helper()
	writeSession(w.t, codexFile(w.sessions.Codex, session), lines...)
}

func codexSession(start int, cwd string, total int) []string {
	return []string{codexStart(start, cwd), codexTurn(start+1, "task_started"), codexTotal(start+2, total), codexTurn(start+3, "task_complete")}
}

func (w *tokenWorld) read() TokenReading {
	w.t.Helper()
	reading, err := Open(w.dir).ReadTokens()
	if err != nil {
		w.t.Fatal(err)
	}
	return reading
}

func (w *tokenWorld) session(item, actor string) string {
	w.t.Helper()
	for _, session := range w.read().Items[item].Sessions {
		if session.Actor != actor {
			continue
		}
		state := "none"
		if session.Tokens != nil {
			state = fmt.Sprint(*session.Tokens)
		}
		if session.AtRest {
			state += " at rest"
		}
		if session.UsageError != "" {
			state += " " + string(session.UsageError)
		}
		return state
	}
	return "no session"
}

func (w *tokenWorld) tokens(item string) string {
	w.t.Helper()
	reading := w.read()
	return tokensJSON(ReportItem{Tokens: newTokens(changes(-20, backlog.PhaseNew, 0, backlog.PhaseInWork), reading.Items[item], reading)})
}

func (w *tokenWorld) want(when, got, want string) {
	w.t.Helper()
	if got != want {
		w.t.Fatalf("%s: %s, want %s", when, got, want)
	}
}

func TestEachStartInTheLogBecomesOneSessionAcrossRoundsAndDays(t *testing.T) {
	w := newTokenWorld(t)
	w.start(-60, "ASSIGNMENT-0", "codex:before")
	w.codex("before", codexSession(-60, workingCopy, 9000)...)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 500)...)
	w.rounds(0, 30)
	w.rounds(0, 30)
	w.start(3540, "ASSIGNMENT-2", "codex:evening")
	w.codex("evening", codexSession(3540, workingCopy, 70)...)
	w.start(3660, "ASSIGNMENT-3", "codex:nextday")
	w.codex("nextday", codexSession(3660, workingCopy, 7)...)
	if at(3540).UTC().Day() == at(3660).UTC().Day() {
		t.Fatal("fixture: the two starts are on the same UTC day")
	}
	w.rounds(7200, 7230)
	w.settle("ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-3")
	w.rounds(7260, 7260)
	if got := w.read().Items[itemX].Sessions; len(got) != 3 {
		t.Fatalf("sessions: %+v", got)
	}
	w.want("three starts after the measurements began", w.tokens(itemX), `{"status":"measured","total":577}`)
}

func TestAtMostTwentyRestingSessionsAreCheckedEachRound(t *testing.T) {
	w := newTokenWorld(t)
	const count = 45
	for i := range count {
		assignment, session := fmt.Sprintf("ASSIGNMENT-%d", i), fmt.Sprintf("s%02d", i)
		w.start(5, assignment, "codex:"+session)
		w.codex(session, codexSession(5, workingCopy, 10)...)
		w.settle(assignment)
	}
	w.rounds(0, 0)
	w.want("every session read once", w.tokens(itemX), fmt.Sprintf(`{"status":"measured","total":%d}`, count*10))
	for i := range count {
		w.codex(fmt.Sprintf("s%02d", i), append(codexSession(5, workingCopy, 10), codexTotal(9, 11))...)
	}
	for round, want := range []int{count*10 + 20, count*10 + 40, count*10 + 45} {
		w.rounds(600+30*round, 600+30*round)
		w.want(fmt.Sprintf("round %d after every file changed", round+1), w.tokens(itemX), fmt.Sprintf(`{"status":"measured","total":%d}`, want))
	}
}

func TestAReadingAtRestStandsWhenTheFilesAreLaterGone(t *testing.T) {
	w := newTokenWorld(t)
	main := claudeFile(w.sessions.Claude, "review")
	sub := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-1.jsonl")
	writeSession(t, main, claudeMessage(5, workingCopy, "msg_a", 10, 100, 1000, 5), claudeTurnEnd(9, workingCopy, "msg_b"))
	writeSession(t, sub, claudeMessage(6, workingCopy, "msg_sub", 4, 0, 400, 6))
	w.start(5, "ASSIGNMENT-1", "claude:review")
	w.rounds(0, 0)
	w.want("live", w.session(itemX, "claude:review"), "1526 at rest")
	if err := os.Rename(sub, sub+".expired"); err != nil {
		t.Fatal(err)
	}
	w.settle("ASSIGNMENT-1")
	w.rounds(30, 660)
	w.want("a subagent file expired", w.session(itemX, "claude:review"), "1526 at rest")
	if err := os.Rename(main, main+".expired"); err != nil {
		t.Fatal(err)
	}
	w.rounds(690, 1320)
	w.want("every file expired", w.tokens(itemX), `{"status":"measured","total":1526}`)
}

func TestAReadingNeverReplacesAnEarlierOneWithFewerFilesOrALowerTotalWhileTheTurnIsOpen(t *testing.T) {
	w := newTokenWorld(t)
	main := claudeFile(w.sessions.Claude, "review")
	sub := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-1.jsonl")
	writeSession(t, main, claudeMessage(5, workingCopy, "msg_a", 10, 100, 1000, 5))
	writeSession(t, sub, claudeMessage(6, workingCopy, "msg_sub", 4, 0, 400, 6))
	w.start(5, "ASSIGNMENT-1", "claude:review")
	w.start(5, "ASSIGNMENT-2", "codex:build")
	w.codex("build", codexStart(5, workingCopy), codexTurn(6, "task_started"), codexTotal(7, 500))
	w.rounds(0, 0)
	w.want("first round", w.session(itemX, "claude:review"), "1525")
	if err := os.Rename(sub, sub+".gone"); err != nil {
		t.Fatal(err)
	}
	w.codex("build", codexStart(5, workingCopy), codexTurn(6, "task_started"), codexTotal(7, 400))
	w.rounds(30, 330)
	w.want("a subagent file is gone", w.session(itemX, "claude:review"), "1525 session_file_missing")
	w.want("the file holds a lower total", w.session(itemX, "codex:build"), "500 unknown_format")
	w.want("the item", w.tokens(itemX), `{"status":"unknown","total":null}`)
}

func TestAStartIsBoundToAWorkingCopyThatIsGoneAndForgottenAfterSevenDays(t *testing.T) {
	w := newTokenWorld(t)
	w.rounds(0, 0)
	w.copies = nil
	w.start(60, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(60, workingCopy, 500)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(90, 90)
	w.want("the round after the Epic ended", w.tokens(itemX), `{"status":"measured","total":500}`)
	week := int((WorkingCopyKept + time.Hour) / time.Second)
	w.start(week, "ASSIGNMENT-2", "codex:late")
	w.codex("late", codexSession(week, workingCopy, 70)...)
	w.settle("ASSIGNMENT-2")
	w.rounds(week+30, week+60)
	w.want("a start more than seven days after the Epic ended", w.tokens(itemX), `{"status":"measured","total":500}`)
}

func TestALogLineThatCannotBeReadLeavesNoItemInWorkWithAFullSum(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 500)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(0, 0)
	w.want("before", w.tokens(itemX), `{"status":"measured","total":500}`)
	day := at(30).UTC().Format(time.DateOnly)
	w.log.days[day] = append(w.log.days[day], Start{})
	w.rounds(60, 90)
	w.want("after an unreadable line", w.tokens(itemX), `{"status":"partial","total":null}`)
}

func TestTheItemHoldsAReadingBeforeTheSessionIsWritten(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 300)...)
	sessions := filepath.Join(w.dir, tokenSessions)
	if err := os.Chmod(sessions, 0o500); err != nil {
		t.Fatal(err)
	}
	err := Open(w.dir).RecordTokens(TokenObservation{At: at(0), Root: w.root, Copies: w.copies}, w.log, w.log, w.sessions)
	if chmodErr := os.Chmod(sessions, 0o700); err == nil || chmodErr != nil {
		t.Fatalf("a round that could not write the session: %v, %v", err, chmodErr)
	}
	w.want("the session could not be written", w.session(itemX, "codex:build"), "300 at rest")
	w.settle("ASSIGNMENT-1")
	w.rounds(30, 60)
	w.want("the next rounds", w.tokens(itemX), `{"status":"measured","total":300}`)
	if got := w.read().Items[itemX].Sessions; len(got) != 1 {
		t.Fatalf("the start was taken twice: %+v", got)
	}
}

func TestASessionOfSeveralItemsIsSharedInEveryItemFile(t *testing.T) {
	w := newTokenWorld(t)
	w.copies = []WorkingCopy{{Path: workingCopy, Items: []string{itemX}, NamedSince: at(-10)}}
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 500)...)
	w.rounds(0, 0)
	w.want("one item", w.session(itemX, "codex:build"), "500 at rest")
	w.copies = []WorkingCopy{{Path: workingCopy, Items: []string{itemX, itemY}, NamedSince: at(20)}}
	w.rounds(30, 30)
	for _, item := range []string{itemX, itemY} {
		w.want("the Epic names a second item", w.session(item, "codex:build"), "none")
		if got := w.read().Items[item].Sessions[0].Items; !reflect.DeepEqual(got, []string{itemX, itemY}) {
			t.Fatalf("%s: %v", item, got)
		}
	}
	interrupted := filepath.Join(w.dir, tokenItems, itemX+".json")
	if err := os.WriteFile(interrupted, []byte(`{"sessions":[{"actor":"codex:build","items":["`+itemX+`"],"tokens":500,"at_rest":true}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w.want("a write that reached only the other item's file", w.tokens(itemX), `{"status":"unknown","total":null}`)
}

func TestTheTokenStoreHoldsNoLineOfASession(t *testing.T) {
	w := newTokenWorld(t)
	writeSession(t, claudeFile(w.sessions.Claude, "review"), claudeMessage(5, workingCopy, "msg_a", 1, 1, 1, 1), claudeTurnEnd(9, workingCopy, "msg_b"))
	w.start(5, "ASSIGNMENT-1", "claude:review")
	w.rounds(0, 0)
	all := ""
	err := filepath.WalkDir(w.dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		all += string(raw)
		if filepath.Base(filepath.Dir(path)) == "items" && strings.Contains(string(raw), w.sessions.Claude) {
			t.Errorf("%s holds a session path: %s", filepath.Base(path), raw)
		}
		return err
	})
	if err != nil || strings.Contains(all, "private words") || strings.Contains(all, "msg_a") || !strings.Contains(all, `"tokens":5`) {
		t.Fatalf("the store: %s, %v", all, err)
	}
}

func TestAStartWithoutAKnownSessionLeavesNoFullSumForTheItemsInWorkAtThatTime(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 500)...)
	w.settle("ASSIGNMENT-1")
	w.start(20, "ASSIGNMENT-2", "")
	w.rounds(0, 30)
	w.want("a start that has no session yet", w.tokens(itemX), `{"status":"partial","total":null}`)
	reading := w.read()
	doneBefore := tokensJSON(ReportItem{Tokens: newTokens(changes(-20, backlog.PhaseNew, 0, backlog.PhaseInWork, 10, backlog.PhaseDone), reading.Items[itemX], reading)})
	w.want("an item that was done before that start", doneBefore, `{"status":"measured","total":500}`)
	w.log.started["ASSIGNMENT-2"] = StartedSession{Actor: "codex:late"}
	w.codex("late", codexSession(20, workingCopy, 70)...)
	w.settle("ASSIGNMENT-2")
	w.rounds(60, 60)
	w.want("the session is recorded", w.tokens(itemX), `{"status":"measured","total":570}`)
	w.start(100, "ASSIGNMENT-3", "")
	w.settle("ASSIGNMENT-3")
	w.rounds(120, 600)
	w.want("an Assignment that ended without a recorded session", w.tokens(itemX), `{"status":"partial","total":null}`)
}

func TestASessionWhoseAssignmentIsNeverDoneIsFollowedEachRoundForOneDayOnly(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 500)...)
	followed := func() int {
		t.Helper()
		entries, err := os.ReadDir(filepath.Join(w.dir, tokenOpen))
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	w.rounds(0, 0)
	day := int(FollowedUnchanged / time.Second)
	w.rounds(day, day)
	if followed() != 1 {
		t.Fatal("the session is no longer followed within a day")
	}
	w.rounds(day+30, day+30)
	if followed() != 0 {
		t.Fatal("the session is still followed after a day without a change")
	}
	w.want("after a day", w.tokens(itemX), `{"status":"measured","total":500}`)
	w.codex("build", append(codexSession(5, workingCopy, 500), codexTotal(day+40, 800))...)
	w.rounds(day+60, day+60)
	w.want("written to after it was no longer followed", w.tokens(itemX), `{"status":"measured","total":800}`)
}

func TestASessionThatReplacesTheFirstAfterItIsNoLongerFollowedCountsWhenItsStartIsInTheLog(t *testing.T) {
	for name, c := range map[string]struct {
		restart func(w *tokenWorld, seconds int)
		want    string
	}{
		"in the log":     {func(w *tokenWorld, seconds int) { w.start(seconds, "ASSIGNMENT-1", "codex:second") }, `{"status":"measured","total":577}`},
		"not in the log": {func(w *tokenWorld, seconds int) { w.bind(seconds, "codex:second") }, `{"status":"unknown","total":null}`},
	} {
		t.Run(name, func(t *testing.T) {
			w := newTokenWorld(t)
			w.start(5, "ASSIGNMENT-1", "codex:first")
			w.codex("first", codexSession(5, workingCopy, 500)...)
			day := int(FollowedUnchanged / time.Second)
			w.rounds(0, 0)
			w.rounds(day+30, day+60)
			c.restart(w, day+70)
			w.codex("second", codexSession(day+70, workingCopy, 77)...)
			w.settle("ASSIGNMENT-1")
			w.rounds(day+90, day+120)
			w.want("the Assignment has a new session a day later", w.tokens(itemX), c.want)
		})
	}
}

func TestAStartWhoseWorkingCopyIsForgottenBeforeItsFileAppearsLeavesNoFullSum(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 500)...)
	w.start(6, "ASSIGNMENT-2", "codex:nofile")
	w.settle("ASSIGNMENT-1", "ASSIGNMENT-2")
	w.rounds(0, 0)
	w.want("one of two started sessions has no file", w.tokens(itemX), `{"status":"partial","total":null}`)
	w.copies = nil
	w.rounds(30, 600)
	eightDays := int((WorkingCopyKept + 24*time.Hour) / time.Second)
	w.rounds(eightDays, eightDays)
	w.codex("nofile", codexSession(6, workingCopy, 77)...)
	w.rounds(eightDays+30, eightDays+630)
	w.want("the file appears eight days after the Epic ended", w.tokens(itemX), `{"status":"partial","total":null}`)
}

func TestTwoStartsInTheLogWithOneKnownSessionLeaveNoFullSum(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "")
	w.start(20, "ASSIGNMENT-1", "codex:second")
	w.codex("second", codexSession(20, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(0, 600)
	w.want("the first session was replaced before Ply kept replaced sessions", w.tokens(itemX), `{"status":"partial","total":null}`)
}

func TestASessionStartedForASecondAssignmentTakesTheLogLineOfThatStart(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 500)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(0, 30)
	w.start(40, "ASSIGNMENT-2", "codex:build")
	w.settle("ASSIGNMENT-2")
	w.rounds(60, 600)
	w.want("one session started for two Assignments", w.tokens(itemX), `{"status":"measured","total":500}`)
}

func TestABoundSessionWithoutAnAssignmentLeavesItsItemUnknownUntilAnAssignmentShowsIt(t *testing.T) {
	w := newTokenWorld(t)
	w.bind(-60, "codex:before")
	w.codex("before", codexSession(-60, workingCopy, 9000)...)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(0, 0)
	w.want("a session bound before the measurements began", w.tokens(itemX), `{"status":"measured","total":77}`)
	w.bind(10, "codex:task")
	w.rounds(30, 30)
	w.want("a bound session has no file yet", w.tokens(itemX), `{"status":"partial","total":null}`)
	w.codex("task", codexSession(10, workingCopy, 40)...)
	w.rounds(60, 900)
	w.want("a bound session without an Assignment started in the working copy", w.tokens(itemX), `{"status":"unknown","total":null}`)
	w.start(910, "ASSIGNMENT-2", "codex:task")
	w.settle("ASSIGNMENT-2")
	w.rounds(930, 930)
	w.want("an Assignment shows the session as its started agent", w.tokens(itemX), `{"status":"measured","total":117}`)
}

func TestABoundSessionInAnotherFolderIsReadOnce(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.bind(10, "codex:elsewhere")
	w.codex("elsewhere", codexSession(10, "/work/other", 900)...)
	w.rounds(0, 30)
	w.want("a bound session in another folder", w.tokens(itemX), `{"status":"measured","total":77}`)
	if err := os.Remove(codexFile(w.sessions.Codex, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	w.rounds(60, 900)
	w.want("its file is gone", w.tokens(itemX), `{"status":"measured","total":77}`)
	if entries, err := os.ReadDir(filepath.Join(w.dir, tokenSessions)); err != nil || len(entries) != 1 {
		t.Fatalf("the store keeps %d sessions, %v", len(entries), err)
	}
}

func TestABindingOlderThanTheNewestOneReadIsStillFound(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.codex("task", codexSession(8, workingCopy, 40)...)
	late := *w.bind(8, "codex:task")
	w.log.bound = w.log.bound[:len(w.log.bound)-1]
	w.bind(50, "codex:elsewhere")
	w.codex("elsewhere", codexSession(50, "/work/other", 900)...)
	w.rounds(0, 60)
	w.want("the newest binding is read", w.tokens(itemX), `{"status":"measured","total":77}`)
	late.Start = "START-LATE"
	w.log.bound = append(w.log.bound, late)
	w.rounds(90, 90)
	w.want("a binding written earlier is listed only now", w.tokens(itemX), `{"status":"unknown","total":null}`)
}

func TestABoundSessionWhoseRecordWasNotWrittenIsStillResolved(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(0, 0)
	w.bind(10, "codex:elsewhere")
	sessions := filepath.Join(w.dir, tokenSessions)
	if err := os.Chmod(sessions, 0o500); err != nil {
		t.Fatal(err)
	}
	err := Open(w.dir).RecordTokens(TokenObservation{At: at(30), Root: w.root, Copies: w.copies}, w.log, w.log, w.sessions)
	if chmodErr := os.Chmod(sessions, 0o700); err == nil || chmodErr != nil {
		t.Fatalf("a round that could not write the session: %v, %v", err, chmodErr)
	}
	w.want("the bound session is not resolved", w.tokens(itemX), `{"status":"partial","total":null}`)
	w.codex("elsewhere", codexSession(10, "/work/other", 900)...)
	w.rounds(60, 60)
	w.want("its file shows another folder", w.tokens(itemX), `{"status":"measured","total":77}`)
}

func TestABoundSessionWithoutAnAssignmentAlsoCoversTheItemItsWorkingCopyNamesLater(t *testing.T) {
	w := newTokenWorld(t)
	w.bind(5, "codex:task")
	w.codex("task", codexSession(5, workingCopy, 40)...)
	w.rounds(0, 30)
	w.copies = []WorkingCopy{{Path: workingCopy, Items: []string{itemY}, NamedSince: at(100)}}
	w.start(105, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(105, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(120, 150)
	w.want("the working copy names another item", w.tokens(itemY), `{"status":"unknown","total":null}`)
}

func TestABoundSessionWithoutAnAssignmentKeepsItsWorkingCopyWhenTheRootMoves(t *testing.T) {
	w := newTokenWorld(t)
	w.bind(5, "codex:task")
	w.codex("task", codexSession(5, workingCopy, 40)...)
	w.rounds(0, 30)
	w.root = "/moved"
	w.copies = []WorkingCopy{{Path: "/moved/copy", Items: []string{itemY}, NamedSince: at(100)}}
	w.rounds(120, 150)
	w.want("the working copy names another item after the move", w.session(itemY, "codex:task"), "none no_assignment")
}

func TestASessionInASubfolderOfAWrapperThatIsItselfTheWorkingCopyBelongsToIt(t *testing.T) {
	w := newTokenWorld(t)
	w.copies = []WorkingCopy{{Path: workRoot, Items: []string{itemX}, NamedSince: at(-10)}}
	w.bind(5, "codex:task")
	w.codex("task", codexSession(5, workRoot+"/src", 40)...)
	w.rounds(0, 30)
	w.want("a session in a subfolder of the wrapper", w.session(itemX, "codex:task"), "none no_assignment")
}

func TestABoundSessionWithoutAnAssignmentIsNeverCountedAfterItsWorkingCopyIsGone(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.bind(6, "codex:task")
	w.codex("task", codexSession(6, workingCopy, 40)...)
	w.rounds(0, 30)
	w.copies = nil
	w.rounds(60, 90)
	w.codex("task", append(codexSession(6, workingCopy, 40), codexTurn(100, "task_started"), codexTotal(101, 90), codexTurn(102, "task_complete"))...)
	w.rounds(120, 900)
	w.want("the working copy is gone and the session used more", w.tokens(itemX), `{"status":"unknown","total":null}`)
}

func TestNoItemInWorkHasAFullSumWhileTheBindingsCannotBeListed(t *testing.T) {
	w := newTokenWorld(t)
	w.start(5, "ASSIGNMENT-1", "codex:build")
	w.codex("build", codexSession(5, workingCopy, 77)...)
	w.settle("ASSIGNMENT-1")
	w.rounds(0, 0)
	w.log.unlisted = errors.New("permission denied")
	if err := Open(w.dir).RecordTokens(TokenObservation{At: at(30), Root: w.root, Copies: w.copies}, w.log, w.log, w.sessions); err == nil {
		t.Fatal("a round that could not list the bindings gave no error")
	}
	reading := w.read()
	for name, c := range map[string]struct {
		phases []backlog.PhaseChange
		want   string
	}{
		"in work since before":          {changes(-20, backlog.PhaseNew, 0, backlog.PhaseInWork), `{"status":"partial","total":null}`},
		"done before":                   {changes(-20, backlog.PhaseNew, 0, backlog.PhaseInWork, 4, backlog.PhaseDone), `{"status":"measured","total":77}`},
		"in work again after":           {changes(-20, backlog.PhaseNew, 0, backlog.PhaseInWork, 4, backlog.PhaseDone, 20, backlog.PhaseInWork, 25, backlog.PhaseDone), `{"status":"partial","total":null}`},
		"in work since an unknown time": {changes(-20, backlog.PhaseNew, nil, backlog.PhaseInWork), `{"status":"partial","total":null}`},
	} {
		if got := tokensJSON(ReportItem{Tokens: newTokens(c.phases, reading.Items[itemX], reading)}); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	w.log.unlisted = nil
	w.rounds(60, 60)
	w.want("the bindings are listed again", w.tokens(itemX), `{"status":"measured","total":77}`)
}
