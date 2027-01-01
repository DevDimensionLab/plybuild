package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type backlogQueueOutput struct {
	Kind    string                `json:"kind"`
	Project string                `json:"project"`
	Items   []backlog.QueueEntry  `json:"items"`
	InWork  []backlog.QueueInWork `json:"in_work"`
	Invalid []backlog.InvalidFile `json:"invalid"`
}

func decodeBacklogQueue(t *testing.T, raw string) backlogQueueOutput {
	t.Helper()
	var queue backlogQueueOutput
	if err := json.Unmarshal([]byte(raw), &queue); err != nil || queue.Kind != backlog.QueueKind || queue.Items == nil || queue.InWork == nil || queue.Invalid == nil {
		t.Fatalf("queue JSON %q: %v", raw, err)
	}
	return queue
}

func requireBacklogClass(t *testing.T, err error, class string) {
	t.Helper()
	if failure, ok := errors.AsType[*backlog.Error](err); !ok || failure.Class != class {
		t.Fatalf("error = %v, want class %s", err, class)
	}
}

func TestBacklogQueueListsTheOwnersOrderWithEachAgentsNextItem(t *testing.T) {
	f := newBacklogFixture(t, "ply")
	add := func(title, agent string) string {
		return decodeBacklogItem(t, f.success(t, "details", "add", "--project", "ply", "--no-repo", "--agent", agent, "--title", title, "--format", "json")).ID
	}
	s1, s2, s3 := add("s1", backlogTestAgent), add("s2", backlogTestAgent), add("s3", "other")
	queue := func() []backlog.QueueEntry {
		t.Helper()
		out := decodeBacklogQueue(t, f.success(t, "", "queue", "list", "--project", "ply", "--format", "json"))
		if out.Project != "ply" || len(out.Invalid) != 0 {
			t.Fatalf("queue = %+v", out)
		}
		return out.Items
	}
	if got := queue(); len(got) != 0 {
		t.Fatalf("queue before any add = %+v", got)
	}
	for _, id := range []string{s2, s3, s1} {
		if item := decodeBacklogItem(t, f.success(t, "", "queue", "add", id, "--project", "ply", "--format", "json")); item.ID != id || item.QueueRank == "" {
			t.Fatalf("queue add = %+v", item)
		}
	}
	f.success(t, "", "queue", "move", s1, "--before", s2, "--project", "ply")
	want := []backlog.QueueEntry{{ID: s1, Agent: backlogTestAgent, Next: true, Startable: true}, {ID: s2, Agent: backlogTestAgent}, {ID: s3, Agent: "other", Next: true, Startable: true}}
	if got := queue(); !slices.Equal(got, want) {
		t.Fatalf("queue = %+v, want %+v", got, want)
	}
	if text := f.success(t, "", "queue", "list", "--project", "ply"); text != "1. "+s1+" "+backlogTestAgent+" next\n2. "+s2+" "+backlogTestAgent+"\n3. "+s3+" other next\n" {
		t.Fatalf("queue text = %q", text)
	}

	f.questions = func() (map[string]bool, error) { return map[string]bool{s1: true}, nil }
	f.inWork = func() (map[string]bool, error) { return map[string]bool{s3: true}, nil }
	want = []backlog.QueueEntry{{ID: s1, Agent: backlogTestAgent}, {ID: s2, Agent: backlogTestAgent, Next: true, Startable: true}}
	if got := queue(); !slices.Equal(got, want) {
		t.Fatalf("queue with a question and an Epic = %+v, want %+v", got, want)
	}
	if out := decodeBacklogQueue(t, f.success(t, "", "queue", "list", "--project", "ply", "--format", "json")); !slices.Equal(out.InWork, []backlog.QueueInWork{{ID: s3, Agent: "other"}}) {
		t.Fatalf("in work = %+v", out.InWork)
	}
	f.questions = nil
	f.inWork = func() (map[string]bool, error) { return map[string]bool{s2: true}, nil }
	s4 := add("s4", backlogTestAgent)
	f.success(t, "", "queue", "add", s4, "--project", "ply")
	if text := f.success(t, "", "queue", "list", "--project", "ply"); text != "1. "+s1+" "+backlogTestAgent+" next\n2. "+s3+" other next\n3. "+s4+" "+backlogTestAgent+" startable\nin work: "+s2+" "+backlogTestAgent+"\n" {
		t.Fatalf("queue text with one in work = %q", text)
	}
	f.success(t, "", "queue", "remove", s4, "--project", "ply")
	f.inWork = func() (map[string]bool, error) { return nil, errors.New("unreadable") }
	_, err := f.run("", "queue", "list", "--project", "ply", "--format", "json")
	requireBacklogClass(t, err, backlog.ClassIOError)
	f.questions, f.inWork = nil, nil

	f.success(t, "", "queue", "move", s1, "--after", s3, "--project", "ply")
	f.success(t, "", "queue", "remove", s2, "--project", "ply")
	want = []backlog.QueueEntry{{ID: s3, Agent: "other", Next: true, Startable: true}, {ID: s1, Agent: backlogTestAgent, Next: true, Startable: true}}
	if got := queue(); !slices.Equal(got, want) {
		t.Fatalf("queue after move and remove = %+v, want %+v", got, want)
	}

	_, err = f.run("", "queue", "move", s2, "--before", s1, "--project", "ply")
	requireBacklogClass(t, err, backlog.ClassQueueConflict)
	_, err = f.run("", "queue", "move", s1, "--before", s2, "--project", "ply")
	requireBacklogClass(t, err, backlog.ClassQueueConflict)
	f.success(t, "", "status", s2, "--value", "done", "--project", "ply")
	_, err = f.run("", "queue", "add", s2, "--project", "ply")
	requireBacklogClass(t, err, backlog.ClassQueueConflict)
	for _, args := range [][]string{
		{"queue", "move", s1}, {"queue", "move", s1, "--before", s3, "--after", s3}, {"queue", "move", s1, "--before", s1},
		{"queue", "add"}, {"queue", "remove"}, {"queue", "take", s1},
	} {
		if _, err := f.run("", append(args, "--project", "ply")...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	if got := queue(); !slices.Equal(got, want) {
		t.Fatalf("queue after refused edits = %+v, want %+v", got, want)
	}

	f.success(t, "", "status", s3, "--value", "done", "--project", "ply")
	f.success(t, "", "status", s3, "--value", "open", "--project", "ply")
	want = []backlog.QueueEntry{{ID: s1, Agent: backlogTestAgent, Next: true, Startable: true}}
	if got := queue(); !slices.Equal(got, want) {
		t.Fatalf("queue after close and reopen = %+v, want %+v", got, want)
	}
}

func TestWakeBacklogGivesTheAgentsNextItemInTheQueue(t *testing.T) {
	root, _ := messageWorld(t)
	s1, s2, s3 := addBacklogItem(t, "b-plan", backlog.StatusOpen), addBacklogItem(t, "b-plan", backlog.StatusOpen), addBacklogItem(t, "b-second", backlog.StatusOpen)
	t.Chdir(root)
	d := agentMessageDependencies{register: agentRegisterDependencies{workspace: workspace.SystemDependenciesAt(root)}}
	a, b := agentregister.Record{Project: "b", Name: "b-plan"}, agentregister.Record{Project: "b", Name: "b-second"}
	queue := func(args ...string) {
		t.Helper()
		if _, err := runProjectBacklog(t, "", append(append([]string{"queue"}, args...), "--project", "b")...); err != nil {
			t.Fatalf("queue %v: %v", args, err)
		}
	}
	wake := func(owner agentregister.Record, skip string, want ...string) {
		t.Helper()
		if got, items, err := d.wakeBacklog(owner); err != nil || got != skip || !slices.Equal(items, want) {
			t.Fatalf("wakeBacklog(%s) = %q, %q, %v; want %q, %q", owner.Name, got, items, err, skip, want)
		}
	}
	wake(a, loop.NoBacklogItem)
	queue("add", s2)
	queue("add", s3)
	queue("add", s1)
	queue("move", s1, "--before", s2)
	wake(a, "", s1)
	wake(b, "", s3)
	queue("move", s2, "--before", s1)
	wake(a, "", s2)
	queue("remove", s3)
	wake(b, loop.NoBacklogItem)
	if _, err := runProjectBacklog(t, "", "wait", s2, "--on", s3, "--project", "b"); err != nil {
		t.Fatal(err)
	}
	wake(a, "", s1)
	if _, err := runProjectBacklog(t, "", "wait", s1, "--on", s3, "--project", "b"); err != nil {
		t.Fatal(err)
	}
	wake(a, loop.BacklogWaitingOnOwner)
}

type queueWorld struct {
	inWorkWorld
	store      backlog.Store
	dir        string
	s1, s2, s3 string
}

func newQueueWorld(t *testing.T) queueWorld {
	t.Helper()
	w := queueWorld{inWorkWorld: newInWorkWorld(t)}
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	w.store, w.dir = backlog.Open(dir), dir
	add := func(title, agent string) string {
		t.Helper()
		item, err := w.store.Add(title, "Work", agent)
		if err != nil {
			t.Fatal(err)
		}
		return item.ID
	}
	w.s1, w.s2, w.s3 = add("s1", "plan-a"), add("s2", "plan-a"), add("s3", "plan-b")
	return w
}

func (w queueWorld) queue(t *testing.T) []backlog.QueueEntry {
	t.Helper()
	out, stderr := w.backlog(t, "queue", "list", "--project", "example", "--format", "json")
	if stderr != "" {
		t.Fatalf("queue list wrote to stderr: %s", stderr)
	}
	return decodeBacklogQueue(t, out).Items
}

func (w queueWorld) start(id, item, agent string, more ...string) (taskwork.EpicCreateResult, error) {
	args := []string{"epic", "create", id, "--title", "Epic " + id, "--project", "example", "--repo", "code", "--parent-ref", "refs/heads/main", "--expected-parent-oid", w.oid, "--branch", id, "--path", filepath.Join(w.root, id), "--backlog-item", item, "--format", "json"}
	if agent != "" {
		args = append(args, "--from-queue", agent)
	}
	c := newWorkspaceCommand(w.d)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(append(args, more...))
	err := c.Execute()
	var result taskwork.EpicCreateResult
	_ = json.Unmarshal(out.Bytes(), &result)
	return result, err
}

func requireQueueConflict(t *testing.T, err error, mentions string) {
	t.Helper()
	failure, ok := errors.AsType[*workspace.WorkItemError](err)
	if !ok || failure.Class != workspace.ErrorWorkBacklogQueueConflict || !strings.Contains(failure.Detail, mentions) {
		t.Fatalf("error = %v, want %s naming %s", err, workspace.ErrorWorkBacklogQueueConflict, mentions)
	}
}

func TestOnlyOneEpicStartsAnItemFromTheQueue(t *testing.T) {
	w := newQueueWorld(t)
	w.backlog(t, "queue", "add", w.s1, "--project", "example")
	w.backlog(t, "queue", "add", w.s2, "--project", "example")
	epics := []string{"first", "second"}
	errs := make([]error, len(epics))
	var starts sync.WaitGroup
	for i, epic := range epics {
		starts.Go(func() { _, errs[i] = w.start(epic, w.s1, "plan-a") })
	}
	starts.Wait()
	winner, loser := 0, 1
	if errs[winner] != nil {
		winner, loser = 1, 0
	}
	if errs[winner] != nil {
		t.Fatalf("no Epic was created: %v", errs)
	}
	requireQueueConflict(t, errs[loser], "Epic "+epics[winner])
	want := []backlog.QueueEntry{{ID: w.s2, Agent: "plan-a", Next: true, Startable: true}}
	if got := w.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue while s1 is in work = %+v, want %+v", got, want)
	}

	if result, err := w.start(epics[winner], w.s1, "plan-a"); err != nil || result.Outcome != "already_created" {
		t.Fatalf("repeated start = %s, %v", result.Outcome, err)
	}
	if result, err := w.start("direct", w.s3, ""); err != nil || result.Outcome != "created" {
		t.Fatalf("direct start = %s, %v", result.Outcome, err)
	}

	w.workspace(t, "epic", "discard", epics[winner], "--repo", "code", "--expected-oid", w.oid, "--actor", "test", "--apply")
	want = []backlog.QueueEntry{{ID: w.s1, Agent: "plan-a", Next: true, Startable: true}, {ID: w.s2, Agent: "plan-a"}}
	if got := w.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue after the discard = %+v, want %+v", got, want)
	}
	w.backlog(t, "status", w.s1, "--value", "done", "--project", "example")
	want = []backlog.QueueEntry{{ID: w.s2, Agent: "plan-a", Next: true, Startable: true}}
	if got := w.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue after s1 is done = %+v, want %+v", got, want)
	}
}

func TestAStartFromTheQueueFollowsTheQueueAsItIsNow(t *testing.T) {
	w := newQueueWorld(t)
	w.backlog(t, "queue", "add", w.s1, "--project", "example")
	w.backlog(t, "queue", "add", w.s2, "--project", "example")

	_, err := w.start("early", w.s2, "plan-a")
	requireQueueConflict(t, err, w.s1)
	_, err = w.start("outside", w.s3, "plan-b")
	requireQueueConflict(t, err, "plan-b")
	if _, err := w.start("two", w.s1, "plan-a", "--backlog-item", w.s2); err == nil {
		t.Fatal("accepted two items from the queue")
	}

	if _, err := w.start("failed", w.s1, "plan-a", "--expected-parent-oid", strings.Repeat("1", len(w.oid))); err == nil {
		t.Fatal("created an Epic from a parent that does not exist")
	}
	want := []backlog.QueueEntry{{ID: w.s1, Agent: "plan-a", Next: true, Startable: true}, {ID: w.s2, Agent: "plan-a"}}
	if got := w.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue after a failed start = %+v, want %+v", got, want)
	}

	w.backlog(t, "queue", "move", w.s2, "--before", w.s1, "--project", "example")
	_, err = w.start("moved", w.s1, "plan-a")
	requireQueueConflict(t, err, w.s2)

	w.backlog(t, "queue", "remove", w.s2, "--project", "example")
	_, err = w.start("removed", w.s2, "plan-a")
	requireQueueConflict(t, err, w.s1)

	if _, err := w.store.SetAgent(w.s1, "plan-b"); err != nil {
		t.Fatal(err)
	}
	_, err = w.start("reassigned", w.s1, "plan-a")
	requireQueueConflict(t, err, "plan-a")
	if result, err := w.start("taken", w.s1, "plan-b"); err != nil || result.Outcome != "created" {
		t.Fatalf("start by the item's agent = %s, %v", result.Outcome, err)
	}
	if got := w.queue(t); len(got) != 0 {
		t.Fatalf("queue while s1 is in work = %+v", got)
	}
}

func TestAnAgentWithOneItemInWorkStartsAnyFreeItemButNoThird(t *testing.T) {
	w := newQueueWorld(t)
	s4, err := w.store.Add("s4", "Work", "plan-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{w.s1, w.s2, w.s3, s4.ID} {
		w.backlog(t, "queue", "add", id, "--project", "example")
	}
	if result, err := w.start("first", w.s1, "plan-a"); err != nil || result.Outcome != "created" {
		t.Fatalf("start of the next item = %s, %v", result.Outcome, err)
	}
	want := []backlog.QueueEntry{{ID: w.s2, Agent: "plan-a", Next: true, Startable: true}, {ID: w.s3, Agent: "plan-b", Next: true, Startable: true}, {ID: s4.ID, Agent: "plan-a", Startable: true}}
	if got := w.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue with one item in work = %+v, want %+v", got, want)
	}
	if result, err := w.start("skipping", s4.ID, "plan-a"); err != nil || result.Outcome != "created" {
		t.Fatalf("start of a later item with one in work = %s, %v", result.Outcome, err)
	}
	_, err = w.start("third", w.s2, "plan-a")
	requireQueueConflict(t, err, "the most it can have")
	want = []backlog.QueueEntry{{ID: w.s2, Agent: "plan-a"}, {ID: w.s3, Agent: "plan-b", Next: true, Startable: true}}
	if got := w.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue with two items in work = %+v, want %+v", got, want)
	}
}

func TestAQueueEditAndAStartAtTheSameTimeGiveOneOrder(t *testing.T) {
	w := newQueueWorld(t)
	w.backlog(t, "queue", "add", w.s1, "--project", "example")
	w.backlog(t, "queue", "add", w.s2, "--project", "example")
	var both sync.WaitGroup
	var startErr, moveErr error
	both.Go(func() { _, startErr = w.start("work", w.s1, "plan-a") })
	both.Go(func() { _, moveErr = w.store.QueueMove(w.s2, w.s1, false) })
	both.Wait()
	if moveErr != nil {
		t.Fatal(moveErr)
	}
	want := []backlog.QueueEntry{{ID: w.s2, Agent: "plan-a", Next: true, Startable: true}}
	if startErr != nil {
		requireQueueConflict(t, startErr, w.s2)
		want = append(want, backlog.QueueEntry{ID: w.s1, Agent: "plan-a"})
	}
	if got := w.queue(t); !slices.Equal(got, want) {
		t.Fatalf("queue = %+v, want %+v (start: %v)", got, want, startErr)
	}
}

func rewriteItemFile(t *testing.T, dir, id string, fields map[string]any) {
	t.Helper()
	path := filepath.Join(dir, id+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatal(err)
	}
	for field, value := range fields {
		item[field] = value
	}
	if raw, err = json.Marshal(item); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAFaultyClosedItemOfAnotherAgentDoesNotStopTheWakeOrTheStart(t *testing.T) {
	for name, rank := range map[string]any{"text": "abc", "number": 1} {
		t.Run(name, func(t *testing.T) {
			w := newQueueWorld(t)
			w.backlog(t, "queue", "add", w.s1, "--project", "example")
			rewriteItemFile(t, w.dir, w.s3, map[string]any{"status": "done", "queue_rank": rank})
			out, _ := w.backlog(t, "queue", "list", "--project", "example", "--format", "json")
			queue := decodeBacklogQueue(t, out)
			if !slices.Equal(queue.Items, []backlog.QueueEntry{{ID: w.s1, Agent: "plan-a", Next: true, Startable: true}}) || len(queue.Invalid) != 1 || queue.Invalid[0].File != w.s3+".json" {
				t.Fatalf("queue = %+v", queue)
			}
			if result, err := w.start("work", w.s1, "plan-a"); err != nil || result.Outcome != "created" {
				t.Fatalf("start of the healthy first item = %s, %v", result.Outcome, err)
			}
		})
	}
}

func TestAnUnreadableQueuedItemStopsOnlyTheAgentWhoseOrderItMakesUncertain(t *testing.T) {
	w := newQueueWorld(t)
	other, err := w.store.Add("s4", "Work", "plan-b")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{w.s1, w.s3, other.ID} {
		w.backlog(t, "queue", "add", id, "--project", "example")
	}
	rewriteItemFile(t, w.dir, w.s3, map[string]any{"queue_rank": "abc"})
	out, _ := w.backlog(t, "queue", "list", "--project", "example", "--format", "json")
	queue := decodeBacklogQueue(t, out)
	want := []backlog.QueueEntry{{ID: w.s1, Agent: "plan-a", Next: true, Startable: true}, {ID: other.ID, Agent: "plan-b"}}
	if !slices.Equal(queue.Items, want) || len(queue.Invalid) != 1 || queue.Invalid[0].File != w.s3+".json" {
		t.Fatalf("queue = %+v, want items %+v", queue, want)
	}
	_, err = w.start("uncertain", other.ID, "plan-b")
	if failure, ok := errors.AsType[*workspace.WorkItemError](err); !ok || failure.Class != workspace.ErrorWorkIO || !strings.Contains(failure.Detail, w.s3+".json") {
		t.Fatalf("start behind an unreadable queued item = %v", err)
	}
	if result, err := w.start("work", w.s1, "plan-a"); err != nil || result.Outcome != "created" {
		t.Fatalf("start by the other agent = %s, %v", result.Outcome, err)
	}
}

func TestWakeBacklogPassesAFaultyClosedItemAndStopsOnAnUncertainOrder(t *testing.T) {
	root, _ := messageWorld(t)
	s1, s3, s4 := addQueuedBacklogItem(t, "b-plan"), addQueuedBacklogItem(t, "b-second"), addQueuedBacklogItem(t, "b-second")
	t.Chdir(root)
	dir := filepath.Join(root, "b", "data", "backlog")
	d := agentMessageDependencies{register: agentRegisterDependencies{workspace: workspace.SystemDependenciesAt(root)}}
	a, b := agentregister.Record{Project: "b", Name: "b-plan"}, agentregister.Record{Project: "b", Name: "b-second"}
	for _, rank := range []any{"abc", 1} {
		rewriteItemFile(t, dir, s3, map[string]any{"status": "done", "queue_rank": rank})
		for owner, want := range map[agentregister.Record]string{a: s1, b: s4} {
			if skip, items, err := d.wakeBacklog(owner); err != nil || skip != "" || !slices.Equal(items, []string{want}) {
				t.Fatalf("wakeBacklog(%s) with a closed item of rank %v = %q, %q, %v", owner.Name, rank, skip, items, err)
			}
		}
	}
	rewriteItemFile(t, dir, s3, map[string]any{"queue_rank": "abc"})
	rewriteItemFile(t, dir, s3, map[string]any{"status": "open"})
	if skip, items, err := d.wakeBacklog(a); err != nil || skip != "" || !slices.Equal(items, []string{s1}) {
		t.Fatalf("wakeBacklog(b-plan) with an unreadable item of another agent = %q, %q, %v", skip, items, err)
	}
	if _, _, err := d.wakeBacklog(b); err == nil || !strings.Contains(err.Error(), s3+".json") {
		t.Fatalf("wakeBacklog(b-second) with its own unreadable queued item: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, s3+".json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.wakeBacklog(a); err == nil || !strings.Contains(err.Error(), s3+".json") {
		t.Fatalf("wakeBacklog(b-plan) with a file nobody can read: %v", err)
	}
}

func TestATakeoverOfOneItemKeepsADirectStartForSeveralItems(t *testing.T) {
	w := newQueueWorld(t)
	w.backlog(t, "queue", "add", w.s1, "--project", "example")
	lock := filepath.Join(w.repo, ".git", "refs", "heads", "old.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if result, err := w.start("old", w.s1, "", "--backlog-item", w.s2); err == nil || result.Outcome != "pending" || result.Effects.Worktree != "no_effect" {
		t.Fatalf("direct start for two items behind a locked ref = %+v, %v", result, err)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := w.store.SetAgent(w.s1, "plan-b"); err != nil {
		t.Fatal(err)
	}
	shown := w.workspace(t, "epic", "show", "old", "--format", "json")
	if !strings.Contains(shown, w.s1) || !strings.Contains(shown, w.s2) || !strings.Contains(shown, "cannot lock ref") {
		t.Fatalf("epic show old before the takeover attempt:\n%s", shown)
	}

	if result, err := w.start("new", w.s1, "plan-b"); err != nil || result.Outcome != "created" {
		t.Fatalf("queue start of one of the two items = %s, %v", result.Outcome, err)
	}
	if after := w.workspace(t, "epic", "show", "old", "--format", "json"); after != shown {
		t.Fatalf("epic show old after the queue start:\n%s\nbefore:\n%s", after, shown)
	}
	if got := w.inWork(t); !slices.Equal(got, []string{w.s1}) {
		t.Fatalf("in work after the queue start = %v", got)
	}

	if result, err := w.start("old", w.s1, "", "--backlog-item", w.s2); err != nil || result.Outcome != "created" {
		t.Fatalf("the direct start resumed = %s, %v", result.Outcome, err)
	}
	if got, want := w.inWork(t), []string{w.s1, w.s2}; !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("in work after the resumed direct start = %v, want %v", got, want)
	}
}
