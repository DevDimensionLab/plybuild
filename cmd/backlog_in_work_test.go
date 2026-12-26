package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// inWorkWorld is a workspace with Project example, its repository code with
// one commit on main, and two open backlog items in the Project.
type inWorkWorld struct {
	d             taskwork.Dependencies
	root, repo    string
	oid           string
	first, second string
	// readers give ply backlog pipeline its reviewers and jobs; by default none.
	readers pipelineReaders
}

func newInWorkWorld(t *testing.T) inWorkWorld {
	t.Helper()
	d, root := viewFixture(t)
	w := inWorkWorld{d: d, root: root, repo: filepath.Join(root, "repo"), readers: pipelineReaders{
		reviewers: func(workspace.ProjectRecord) ([]agentregister.Agent, error) { return nil, nil },
		jobs:      func() (machine.Queue, error) { return machine.Queue{}, nil },
	}}
	if err := os.Mkdir(w.repo, 0o700); err != nil {
		t.Fatal(err)
	}
	// Git gets no GIT_* variable of the caller, so it works in the fixture
	// only, with a fixed identity and time.
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	const date = "2026-12-01T12:00:00Z"
	env = append(env, "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid", "GIT_AUTHOR_DATE="+date,
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_COMMITTER_DATE="+date)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", w.repo, "-c", "commit.gpgSign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("commit", "-q", "--allow-empty", "-m", "Fixture")
	w.oid = git("rev-parse", "HEAD")
	w.workspace(t, "project", "add", "example", "--name", "Example", "--wrapper", root, "--repo", "code="+w.repo, "--category", "code=library")
	t.Chdir(root)
	w.first = w.addItem(t, "first")
	w.second = w.addItem(t, "second")
	return w
}

func (w inWorkWorld) workspace(t *testing.T, args ...string) string {
	t.Helper()
	out, err := runWorkspaceView(t, w.d, args...)
	if err != nil {
		t.Fatalf("workspace %v: %v\n%s", args, err, out)
	}
	return out
}

func (w inWorkWorld) addItem(t *testing.T, title string) string {
	t.Helper()
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	item, err := backlog.Open(dir).Add(title, "Work", "plan")
	if err != nil {
		t.Fatal(err)
	}
	return item.ID
}

func (w inWorkWorld) createEpic(id string, items ...string) (string, error) {
	args := []string{"epic", "create", id, "--title", "Epic " + id, "--project", "example", "--repo", "code", "--parent-ref", "refs/heads/main", "--expected-parent-oid", w.oid, "--branch", id, "--path", filepath.Join(w.root, id)}
	for _, item := range items {
		args = append(args, "--backlog-item", item)
	}
	c := newWorkspaceCommand(w.d)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

// backlog runs ply backlog in the workspace and gives stdout and stderr.
func (w inWorkWorld) backlog(t *testing.T, args ...string) (string, string) {
	t.Helper()
	command := newBacklogCommandReading(workspace.SystemDependencies(), w.readers)
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout, stderr bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&stderr)
	command.SetArgs(args)
	if err := command.Execute(); err != nil {
		t.Fatalf("backlog %v: %v", args, err)
	}
	return stdout.String(), stderr.String()
}

func (w inWorkWorld) inWork(t *testing.T) []string {
	t.Helper()
	out, stderr := w.backlog(t, "list", "--project", "example", "--format", "json", "--phase", "in_work")
	if stderr != "" {
		t.Fatalf("list wrote to stderr: %s", stderr)
	}
	ids := []string{}
	for _, item := range decodeBacklogList(t, out).Items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestBacklogItemIsInWorkWhileAnActiveEpicNamesIt(t *testing.T) {
	w := newInWorkWorld(t)
	if got := w.inWork(t); len(got) != 0 {
		t.Fatalf("in_work before any Epic = %v", got)
	}
	if out, err := w.createEpic("work", w.first); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	if got := w.inWork(t); !slices.Equal(got, []string{w.first}) {
		t.Fatalf("in_work after epic create = %v, want %s", got, w.first)
	}
	shown, _ := w.backlog(t, "show", "--project", "example", "--format", "json", w.first)
	if phase := decodeBacklogItemOutput(t, shown).Phase; phase != "in_work" {
		t.Fatalf("show phase = %s", phase)
	}
	if out := w.workspace(t, "epic", "show", "work"); !strings.Contains(out, "\nBacklog items: "+w.first+"\n") {
		t.Fatalf("epic show text lacks the backlog item:\n%s", out)
	}
	if out := w.workspace(t, "epic", "show", "work", "--format", "json"); !strings.Contains(out, `"backlog_items":["`+w.first+`"]`) {
		t.Fatalf("epic show JSON lacks the backlog item:\n%s", out)
	}
	if out := w.workspace(t, "epic", "list"); !strings.Contains(out, "; backlog items: "+w.first+")\n") {
		t.Fatalf("epic list text lacks the backlog item:\n%s", out)
	}
	if out := w.workspace(t, "epic", "list", "--format", "json"); !strings.Contains(out, `"backlog_items":["`+w.first+`"]`) {
		t.Fatalf("epic list JSON lacks the backlog item:\n%s", out)
	}

	w.workspace(t, "epic", "backlog-items", "work", "--set", w.second, "--set", w.first)
	if got, want := w.inWork(t), []string{w.first, w.second}; !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		t.Fatalf("in_work after --set = %v", got)
	}
	w.workspace(t, "epic", "backlog-items", "work", "--clear")
	if got := w.inWork(t); len(got) != 0 {
		t.Fatalf("in_work after --clear = %v", got)
	}
	w.workspace(t, "epic", "backlog-items", "work", "--set", w.second)

	// Discarding archives the Epic, and the item falls back to its own phase.
	w.workspace(t, "epic", "discard", "work", "--repo", "code", "--expected-oid", w.oid, "--actor", "test", "--apply")
	if got := w.inWork(t); len(got) != 0 {
		t.Fatalf("in_work after epic discard = %v", got)
	}
	shown, _ = w.backlog(t, "show", "--project", "example", "--format", "json", w.second)
	if phase := decodeBacklogItemOutput(t, shown).Phase; phase != "new" {
		t.Fatalf("show phase after discard = %s", phase)
	}
}

func TestEpicRefusesABacklogItemOutsideItsProjectBacklog(t *testing.T) {
	w := newInWorkWorld(t)
	const unknown = "20261104-ffffffff"
	out, err := w.createEpic("work", w.first, unknown)
	if err == nil || !strings.Contains(err.Error(), "backlog item "+unknown+" is not in the backlog of project example") {
		t.Fatalf("epic create with an unknown item = %v\n%s", err, out)
	}
	if _, statErr := os.Stat(filepath.Join(w.root, "work")); !os.IsNotExist(statErr) {
		t.Fatalf("refused create made a worktree: %v", statErr)
	}
	if out, err := w.createEpic("work", w.first); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	for _, args := range [][]string{
		{"epic", "backlog-items", "work", "--set", unknown},
		{"epic", "backlog-items", "work", "--set", "not-an-id"},
		{"epic", "backlog-items", "work", "--set", w.first, "--set", w.first},
		{"epic", "backlog-items", "work"},
		{"epic", "backlog-items", "work", "--set", w.first, "--clear"},
	} {
		if out, err := runWorkspaceView(t, w.d, args...); err == nil {
			t.Errorf("%v was accepted:\n%s", args, out)
		}
	}
	if got := w.inWork(t); !slices.Equal(got, []string{w.first}) {
		t.Fatalf("a refused change changed in_work: %v", got)
	}
}

func TestBacklogListWarnsAndGivesTheRestWhenTheEpicsCannotBeRead(t *testing.T) {
	w := newInWorkWorld(t)
	if out, err := w.createEpic("work", w.first); err != nil {
		t.Fatalf("epic create: %v\n%s", err, out)
	}
	project, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Work()
	if err != nil {
		t.Fatal(err)
	}
	registry := workspace.ProjectWork{Workspace: w.root, Project: "example", Dir: dir}.Registry()
	if err := os.WriteFile(registry, []byte("not: [a registry"), 0o600); err != nil {
		t.Fatal(err)
	}
	const warning = "warning: the Epics of project example could not be read; no item is shown in phase in_work\n"
	out, stderr := w.backlog(t, "list", "--project", "example", "--format", "json")
	phases := map[string]string{}
	for _, item := range decodeBacklogList(t, out).Items {
		phases[item.ID] = string(item.Phase)
	}
	if stderr != warning || len(phases) != 2 || phases[w.first] != "new" || phases[w.second] != "new" {
		t.Fatalf("list = %v, stderr %q", phases, stderr)
	}
	shown, stderr := w.backlog(t, "show", "--project", "example", "--format", "json", w.first)
	if stderr != warning || decodeBacklogItemOutput(t, shown).Phase != "new" {
		t.Fatalf("show = %s, stderr %q", shown, stderr)
	}
}
