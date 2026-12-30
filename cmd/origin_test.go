package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentlearning"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/origin"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// originWorld is project a with the defined agent planner, registered as this
// session, which holds one Assignment of a; a second one it does not hold.
func originWorld(t *testing.T) string {
	t.Helper()
	root, _, _ := planAgentFixture(t)
	registerSession(t, "origin-session", "")
	registerPost(t, agentregister.Record{Actor: "claude:origin-session", Name: "planner", Project: "a"})
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	store := assignment.Open(dir)
	for _, actor := range []string{"claude:origin-session", "codex:other"} {
		added, err := store.Add("Oppdrag", "Tekst\n", []string{"a-app"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Take(added.ID, 0, actor); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func runBacklogAdd(t *testing.T, root string) backlog.Item {
	t.Helper()
	return runBacklogAddReading(t, root, strings.NewReader("Tekst\n"))
}

func runBacklogAddReading(t *testing.T, root string, stdin io.Reader) backlog.Item {
	t.Helper()
	command := newBacklogCommand(workspace.SystemDependenciesAt(root))
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(stdin)
	command.SetArgs([]string{"add", "--project", "a", "--agent", "planner", "--no-repo", "--title", "Sak", "--format", "json"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var item backlog.Item
	decodeAssignmentJSON(t, stdout.String(), &item)
	return item
}

func runLearningAdd(t *testing.T) agentlearning.Record {
	t.Helper()
	out, err := runAgentLearning(t, "add", "planner", "--what", "w", "--evidence", "e", "--next", "n", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var record agentlearning.Record
	if err := json.Unmarshal([]byte(out), &record); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestBacklogAddAndLearningAddStoreTheSessionTheAgentAndItsAssignments(t *testing.T) {
	root := originWorld(t)
	want := &origin.Origin{Agent: "planner", Actor: "claude:origin-session", Project: "a", Assignments: []string{"ASSIGNMENT-1"}}
	if item := runBacklogAdd(t, root); !reflect.DeepEqual(item.CreatedBy, want) {
		t.Fatalf("created_by %+v", item.CreatedBy)
	}
	if record := runLearningAdd(t); !reflect.DeepEqual(record.RecordedBy, want) {
		t.Fatalf("recorded_by %+v", record.RecordedBy)
	}
}

// takingReader is stdin that takes an Assignment for actor while the text is
// read, as when the human types for a while.
type takingReader struct {
	store assignment.Store
	id    string
	text  io.Reader
	t     *testing.T
}

func (r *takingReader) Read(p []byte) (int, error) {
	if r.id != "" {
		if _, err := r.store.Take(r.id, 0, "claude:origin-session"); err != nil {
			r.t.Fatal(err)
		}
		r.id = ""
	}
	return r.text.Read(p)
}

// add reads who writes after the text on stdin, so an Assignment the session
// took while the text was read is in created_by.
func TestBacklogAddReadsTheOriginAfterTheText(t *testing.T) {
	root := originWorld(t)
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	store := assignment.Open(dir)
	added, err := store.Add("Senere", "Tekst\n", []string{"a-app"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	item := runBacklogAddReading(t, root, &takingReader{store: store, id: added.ID, text: strings.NewReader("Tekst\n"), t: t})
	if item.CreatedBy == nil || !reflect.DeepEqual(item.CreatedBy.Assignments, []string{"ASSIGNMENT-1", added.ID}) {
		t.Fatalf("created_by %+v", item.CreatedBy)
	}
}

// A post without a Project gives no Assignments, also when the working
// directory is in a Project where the session holds one.
func TestAWriteFromAPostWithoutAProjectStoresNoAssignments(t *testing.T) {
	root := originWorld(t)
	registerPost(t, agentregister.Record{Actor: "claude:origin-session", Name: "planner"})
	want := &origin.Origin{Agent: "planner", Actor: "claude:origin-session"}
	if item := runBacklogAdd(t, root); !reflect.DeepEqual(item.CreatedBy, want) {
		t.Fatalf("created_by %+v", item.CreatedBy)
	}
}

func TestAWriteFromALoopRunStoresTheJobAndTheRun(t *testing.T) {
	root := originWorld(t)
	writeLoopRun(t, "backlog-round", loop.Running, true)
	t.Setenv(loop.RunIDEnv, loopRunID)
	want := &origin.Origin{Agent: "planner", Actor: "claude:origin-session", Project: "a", LoopJob: "backlog-round", LoopRun: loopRunID, Assignments: []string{"ASSIGNMENT-1"}}
	if item := runBacklogAdd(t, root); !reflect.DeepEqual(item.CreatedBy, want) {
		t.Fatalf("created_by %+v", item.CreatedBy)
	}
}

func TestAWriteWithAnUnknownOriginIsStoredWithoutIt(t *testing.T) {
	root := originWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv(loop.RunIDEnv, loopRunID) // no such run
	if item := runBacklogAdd(t, root); item.CreatedBy != nil {
		t.Fatalf("created_by %+v", item.CreatedBy)
	}
	if record := runLearningAdd(t); record.RecordedBy != nil {
		t.Fatalf("recorded_by %+v", record.RecordedBy)
	}
}

// loopResultFile is the file Ply names in PLY_LOOP_RESULT for a ply job's
// command, as takeLoopResult takes it at start; readLoopResult reads what the
// command wrote there, "" for none.
func loopResultFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "result.json")
	t.Setenv(loop.ResultEnv, path)
	takeLoopResult()
	t.Cleanup(func() { loopResult = "" })
	return path
}

func readLoopResult(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func runOriginBacklog(t *testing.T, root, stdin string, args ...string) string {
	t.Helper()
	command := newBacklogCommand(workspace.SystemDependenciesAt(root))
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetIn(strings.NewReader(stdin))
	command.SetArgs(append(args, "--project", "a", "--format", "json"))
	if err := command.Execute(); err != nil {
		t.Fatalf("backlog %v: %v", args, err)
	}
	return stdout.String()
}

func TestBacklogAddStoresTheOwnerAloneWhenTheOwnerCreatedTheItem(t *testing.T) {
	root := originWorld(t)
	add := func(args ...string) backlog.Item {
		t.Helper()
		return decodeBacklogItem(t, runOriginBacklog(t, root, "Tekst\n", append([]string{"add", "--agent", "planner", "--no-repo", "--title", "Sak"}, args...)...))
	}
	owner := &origin.Origin{Owner: true}
	writeLoopRun(t, "backlog-round", loop.Running, true)
	t.Setenv(loop.RunIDEnv, loopRunID)
	inherited := add("--created-by-owner")
	if !reflect.DeepEqual(inherited.CreatedBy, owner) {
		t.Fatalf("owner flag in an agent session: created_by %+v", inherited.CreatedBy)
	}
	agent := add()
	if agent.CreatedBy == nil || agent.CreatedBy.Owner || agent.CreatedBy.Agent != "planner" || agent.CreatedBy.LoopJob != "backlog-round" {
		t.Fatalf("agent session: created_by %+v", agent.CreatedBy)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv(loop.RunIDEnv, "")
	terminal := add("--created-by-owner")
	if !reflect.DeepEqual(terminal.CreatedBy, owner) {
		t.Fatalf("owner flag outside a session: created_by %+v", terminal.CreatedBy)
	}
	unknown := add()
	if unknown.CreatedBy != nil {
		t.Fatalf("no session and no flag: created_by %+v", unknown.CreatedBy)
	}

	want := map[string]*origin.Origin{inherited.ID: owner, terminal.ID: owner, unknown.ID: nil, agent.ID: agent.CreatedBy}
	type created struct {
		ID        string         `json:"id"`
		CreatedBy *origin.Origin `json:"created_by"`
	}
	check := func(reading string, items []created) {
		t.Helper()
		if len(items) != len(want) {
			t.Fatalf("%s has %d items, want %d", reading, len(items), len(want))
		}
		for _, item := range items {
			if !reflect.DeepEqual(item.CreatedBy, want[item.ID]) {
				t.Fatalf("%s: created_by of %s = %+v, want %+v", reading, item.ID, item.CreatedBy, want[item.ID])
			}
		}
	}
	var read struct {
		Items []created `json:"items"`
	}
	for _, reading := range []string{"list", "export"} {
		read.Items = nil
		decodeAssignmentJSON(t, runOriginBacklog(t, root, "", reading), &read)
		check(reading, read.Items)
	}
	var shown []created
	for id := range want {
		var item created
		decodeAssignmentJSON(t, runOriginBacklog(t, root, "", "show", id), &item)
		shown = append(shown, item)
	}
	check("show", shown)
	group := []string{"--group", "done", "--new-group"}
	for id := range want {
		runOriginBacklog(t, root, "", "status", id, "--value", "done")
		runOriginBacklog(t, root, "", append([]string{"archive", id}, group...)...)
		group = group[:2]
	}
	read.Items = nil
	decodeAssignmentJSON(t, runOriginBacklog(t, root, "", "group", "done"), &read)
	check("archive group", read.Items)
	if raw := runOriginBacklog(t, root, "", "show", unknown.ID); strings.Contains(raw, "created_by") {
		t.Fatalf("archived item without origin shows one: %s", raw)
	}
}
