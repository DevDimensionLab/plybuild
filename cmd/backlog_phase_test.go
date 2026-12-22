package cmd

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const backlogPhases = "done, waiting_on_owner, in_work, new, ready, owner_choice, unknown_cause, other_owner, close"
const backlogPhaseErrorValues = "done, waiting_on_owner, in_work, waiting_on_item, new, ready, owner_choice, unknown_cause, other_owner, close"

func TestBacklogListAndShowGiveThePhaseAndListFiltersByIt(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	flags := []string{"--project", "ply", "--format", "json"}
	ids := map[string]string{}
	add := func(title, outcome string) string {
		t.Helper()
		item := decodeBacklogItem(t, f.success(t, "details", append([]string{"add", "--no-repo", "--agent", backlogTestAgent, "--title", title}, flags...)...))
		if outcome != "" {
			f.success(t, "", "assess", item.ID, "--project", "ply", "--outcome", outcome, "--why", "w", "--agent", backlogTestAgent)
		}
		ids[title] = item.ID
		return item.ID
	}
	add("unassessed", "")
	for _, outcome := range []string{"ready", "owner_choice", "unknown_cause", "other_owner", "close"} {
		add(outcome, outcome)
	}
	asked, askedUnassessed, closed := add("asked", "ready"), add("asked unassessed", ""), add("closed", "ready")
	atWork, askedAtWork := add("at work", "ready"), add("asked at work", "")
	f.success(t, "", "status", "--project", "ply", "--value", "done", closed)
	f.questions = func() (map[string]bool, error) {
		return map[string]bool{asked: true, askedUnassessed: true, closed: true, askedAtWork: true, "20261104-ffffffff": true}, nil
	}
	f.inWork = func() (map[string]bool, error) {
		return map[string]bool{atWork: true, askedAtWork: true, closed: true, "20261104-ffffffff": true}, nil
	}
	want := map[string]string{"unassessed": "new", "ready": "ready", "owner_choice": "owner_choice", "unknown_cause": "unknown_cause", "other_owner": "other_owner", "close": "close",
		"asked": "waiting_on_owner", "asked unassessed": "waiting_on_owner", "closed": "done", "at work": "in_work", "asked at work": "waiting_on_owner"}

	phases := func(args ...string) map[string]string {
		t.Helper()
		got := map[string]string{}
		for _, item := range decodeBacklogList(t, f.success(t, "", append(append([]string{"list"}, args...), flags...)...)).Items {
			got[item.Title] = string(item.Phase)
		}
		return got
	}
	if got := phases(); !reflect.DeepEqual(got, want) {
		t.Fatalf("phases = %v, want %v", got, want)
	}
	text := f.success(t, "", "list", "--project", "ply")
	for title, phase := range want {
		id := ids[title]
		if !strings.Contains(text, "  "+title+"  agent: "+backlogTestAgent+"  phase: "+phase+"\n") {
			t.Errorf("list text lacks the phase %s of %s:\n%s", phase, title, text)
		}
		shown := decodeBacklogItemOutput(t, f.success(t, "", append([]string{"show", id}, flags...)...))
		if shown.Phase != phase {
			t.Errorf("show %s gives phase %q, want %q", title, shown.Phase, phase)
		}
		if shownText := f.success(t, "", "show", "--project", "ply", id); !strings.Contains(shownText, "\nagent: "+backlogTestAgent+"\nphase: "+phase+"\n") {
			t.Errorf("show text of %s lacks phase %s:\n%s", title, phase, shownText)
		}
	}
	for _, phase := range strings.Split(backlogPhases, ", ") {
		wantFiltered := map[string]string{}
		for title, itemPhase := range want {
			if itemPhase == phase {
				wantFiltered[title] = phase
			}
		}
		if got := phases("--phase", phase); len(wantFiltered) == 0 || !reflect.DeepEqual(got, wantFiltered) {
			t.Errorf("list --phase %s = %v, want %v", phase, got, wantFiltered)
		}
	}
	// The phase filter combines with the other filters; automation is still derived from the outcome alone.
	if got := phases("--phase", "waiting_on_owner", "--automation", "yes"); !reflect.DeepEqual(got, map[string]string{"asked": "waiting_on_owner"}) {
		t.Errorf("list --phase waiting_on_owner --automation yes = %v", got)
	}
	if got := phases("--phase", "done", "--status", "open"); len(got) != 0 {
		t.Errorf("list --phase done --status open = %v", got)
	}
	if out := f.success(t, "", "list", "--project", "ply", "--phase", "close"); !strings.HasPrefix(out, ids["close"]+"  ") || strings.Count(out, "\n") != 1 {
		t.Errorf("list text --phase close = %q", out)
	}
	for _, phase := range []string{"", "waiting", "Ready", "in_progress", "open"} {
		_, err := f.run("", "list", "--project", "ply", "--phase", phase)
		if err == nil || err.Error() != backlog.ClassInvalidArguments+": --phase must be one of "+backlogPhaseErrorValues {
			t.Errorf("list --phase %q: %v", phase, err)
		}
	}
}

func TestBacklogItemIsNewAgainAfterANoteBySomeoneElse(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	stored := func(id, title, notes string) {
		t.Helper()
		writeBacklogItem(t, filepath.Join(f.roots["ply"], "data", "backlog"), id, `{"id":"`+id+`","title":"`+title+`","text":"details","created_at":"2026-11-01T10:00:00Z","status":"open","notes":[`+notes+`],`+
			`"assessments":[{"at":"2026-11-01T11:00:00Z","outcome":"owner_choice","why":"w","agent":"ply-planner","job":"backlog-assess"}]}`)
	}
	note := func(at, author string) string {
		if author != "" {
			author = `,"author":"` + author + `"`
		}
		return `{"at":"` + at + `","text":"n"` + author + `}`
	}
	const before, same, after = "2026-11-01T10:59:59Z", "2026-11-01T11:00:00Z", "2026-11-01T11:00:01Z"
	want := map[string]string{}
	for i, test := range []struct{ title, notes, phase string }{
		{"no notes", "", "owner_choice"},
		{"earlier note by another", note(before, "other"), "owner_choice"},
		{"same second note by another", note(same, "other"), "owner_choice"},
		{"later note by the agent", note(after, "ply-planner"), "owner_choice"},
		{"later note by the job", note(after, "loop:backlog-assess"), "owner_choice"},
		{"later note by another", note(before, "ply-planner") + "," + note(after, "other"), "new"},
		{"later note by another loop job", note(after, "loop:backlog-prioritize"), "owner_choice"},
		{"later note without author", note(after, ""), "new"},
	} {
		stored("20261101-0000000"+string(rune('0'+i)), test.title, test.notes)
		want[test.title] = test.phase
	}
	list := decodeBacklogList(t, f.success(t, "", "list", "--project", "ply", "--format", "json"))
	got := map[string]string{}
	for _, item := range list.Items {
		got[item.Title] = string(item.Phase)
		shown := decodeBacklogItemOutput(t, f.success(t, "", "show", "--project", "ply", "--format", "json", item.ID))
		if shown.Phase != string(item.Phase) {
			t.Errorf("show %s gives phase %q, list %q", item.Title, shown.Phase, item.Phase)
		}
		// The list gives what a reader needs to compute the phase at an earlier time.
		var times []backlog.NoteTime
		for _, n := range shown.Notes {
			times = append(times, backlog.NoteTime{At: n.At, Author: n.Author})
		}
		if !reflect.DeepEqual(item.NoteTimes, times) || !reflect.DeepEqual(item.Assessments, shown.Assessments) || len(item.Assessments) != 1 {
			t.Errorf("list item %s = %+v, want the note times and assessments of %+v", item.Title, item, shown)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("phases = %v, want %v", got, want)
	}
	raw := f.success(t, "", "list", "--project", "ply", "--format", "json", "--phase", "new")
	if !strings.Contains(raw, "\"note_times\": [\n        {\n          \"at\": \"2026-11-01T11:00:01Z\"\n        }\n      ]") || strings.Contains(raw, `"text"`) || strings.Count(raw, `"phase": "new"`) != 2 {
		t.Fatalf("list --phase new = %s", raw)
	}
}

func TestBacklogStatusChangesAreShownListedAndKeptByArchive(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	flags := []string{"--project", "ply", "--format", "json"}
	item := decodeBacklogItem(t, f.success(t, "details", append([]string{"add", "--no-repo", "--agent", backlogTestAgent, "--title", "T"}, flags...)...))
	if item.StatusChanges != nil || strings.Contains(f.success(t, "", append([]string{"list"}, flags...)...), "status_changes") {
		t.Fatalf("a new item has status changes: %+v", item)
	}
	var want []backlog.StatusChange
	for _, step := range []struct {
		status  backlog.Status
		changes int
	}{{backlog.StatusDone, 1}, {backlog.StatusDone, 1}, {backlog.StatusOpen, 2}, {backlog.StatusDone, 3}} {
		set := decodeBacklogItem(t, f.success(t, "", append([]string{"status", item.ID, "--value", string(step.status)}, flags...)...))
		if len(set.StatusChanges) != step.changes || !slices.Equal(set.StatusChanges[:len(want)], want) {
			t.Fatalf("status %s = %+v after %+v", step.status, set.StatusChanges, want)
		}
		if last := set.StatusChanges[step.changes-1]; last.Value != step.status || last.At == "" {
			t.Fatalf("status %s recorded %+v", step.status, last)
		}
		want = set.StatusChanges
	}
	noted := decodeBacklogItem(t, f.success(t, "note", append([]string{"note", item.ID}, flags...)...))
	shown := decodeBacklogItem(t, f.success(t, "", append([]string{"show", item.ID}, flags...)...))
	list := decodeBacklogList(t, f.success(t, "", append([]string{"list"}, flags...)...))
	if !reflect.DeepEqual(noted.StatusChanges, want) || !reflect.DeepEqual(shown.StatusChanges, want) || len(list.Items) != 1 || !reflect.DeepEqual(list.Items[0].StatusChanges, want) {
		t.Fatalf("status changes: note %+v, show %+v, list %+v", noted.StatusChanges, shown.StatusChanges, list.Items)
	}
	f.success(t, "", "archive", "--project", "ply", "--group", "test", "--new-group", item.ID)
	archived := decodeBacklogItemOutput(t, f.success(t, "", append([]string{"show", item.ID}, flags...)...))
	if !reflect.DeepEqual(archived.StatusChanges, want) || archived.Phase != "done" {
		t.Fatalf("archived item = %+v", archived)
	}
}

// runProjectBacklog runs ply backlog as installed, against the workspace containing the current directory.
func runProjectBacklog(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newBacklogCommand(workspace.SystemDependencies())
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

func TestBacklogPhaseWaitsOnOwnerWhileAQuestionOfTheProjectNamesTheItem(t *testing.T) {
	root, _ := messageWorld(t)
	asked, other := addBacklogItem(t, "b-plan", backlog.StatusOpen), addBacklogItem(t, "b-plan", backlog.StatusOpen)
	question := askAgentQuestion(t, root, "b", "claude", "asker", asked)
	t.Chdir(root)
	waiting := func() []string {
		t.Helper()
		out, err := runProjectBacklog(t, "", "list", "--project", "b", "--format", "json", "--phase", "waiting_on_owner")
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, item := range decodeBacklogList(t, out).Items {
			ids = append(ids, item.ID)
		}
		return ids
	}
	phase := func(id string) string {
		t.Helper()
		out, err := runProjectBacklog(t, "", "show", "--project", "b", "--format", "json", id)
		if err != nil {
			t.Fatal(err)
		}
		return decodeBacklogItemOutput(t, out).Phase
	}
	if got := waiting(); !slices.Equal(got, []string{asked}) || phase(asked) != "waiting_on_owner" || phase(other) != "new" {
		t.Fatalf("waiting = %v, phases %s and %s", got, phase(asked), phase(other))
	}
	if _, err := humaninput.Withdraw(humaninput.SystemDependencies(), root, question.QuestionID, "Not needed."); err != nil {
		t.Fatal(err)
	}
	if got := waiting(); len(got) != 0 || phase(asked) != "new" {
		t.Fatalf("after the question was withdrawn: waiting = %v, phase %s", got, phase(asked))
	}
}

func TestBacklogListAndShowFailWhenTheQuestionsCannotBeRead(t *testing.T) {
	t.Run("project inventory", func(t *testing.T) {
		root, _ := messageWorld(t)
		id := addBacklogItem(t, "b-plan", backlog.StatusOpen)
		breakAgentQuestionInventory(t, root, "b")
		t.Chdir(root)
		for _, args := range [][]string{{"list", "--project", "b"}, {"show", "--project", "b", id}} {
			out, err := runProjectBacklog(t, "", args...)
			if out != "" || err == nil || err.Error() != backlog.ClassIOError+": could not read the questions of project b" {
				t.Errorf("%v = %q, %v", args, out, err)
			}
		}
		// A command that changes the item does not compute the phase and still works.
		if out, err := runProjectBacklog(t, "note", "note", "--project", "b", id); err != nil || !strings.Contains(out, "\nNote 1 ") {
			t.Errorf("note = %q, %v", out, err)
		}
	})
	t.Run("reader fails", func(t *testing.T) {
		f := newBacklogFixture(t, "ply")
		item := decodeBacklogItem(t, f.success(t, "details", "add", "--no-repo", "--agent", backlogTestAgent, "--title", "T", "--project", "ply", "--format", "json"))
		f.questions = func() (map[string]bool, error) { return nil, errors.New("/secret/path is broken") }
		for _, args := range [][]string{{"list", "--project", "ply"}, {"show", "--project", "ply", item.ID}} {
			out, err := f.run("", args...)
			if out != "" || err == nil || err.Error() != backlog.ClassIOError+": could not read the questions of project ply" {
				t.Errorf("%v = %q, %v", args, out, err)
			}
		}
	})
}
