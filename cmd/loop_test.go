package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func executeLoop(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	return executeLoopWith(t, systemAgentMessageDependencies(), stdin, args...)
}

func executeLoopWith(t *testing.T, messages agentMessageDependencies, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newLoopCommand(messages, systemStateDirectory, os.Executable)
	command.SilenceUsage, command.SilenceErrors = true, true
	var out bytes.Buffer
	command.SetArgs(append(args, "--format", "json"))
	command.SetIn(strings.NewReader(stdin))
	command.SetOut(&out)
	err := command.Execute()
	return out.String(), err
}

func TestLoopCommandsAndProjectDataUsage(t *testing.T) {
	root := newAssignmentWorkspace(t)
	command, _, err := RootCmd.Find([]string{"loop", "job", "request-run"})
	if err != nil || command.CommandPath() != "ply loop job request-run" {
		t.Fatalf("ply loop job request-run is not registered: %v", err)
	}
	cwd := filepath.Join(root, "a", "app")
	if err := os.WriteFile(filepath.Join(cwd, "prompt.md"), []byte("Create a receipt"), 0o600); err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]any{
		"id": "sweep", "title": "Sweep", "enabled": true, "schedule": "0 3 * * *",
		"provider": "claude", "cwd": cwd, "prompt_file": "prompt.md", "max_duration": "1m",
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := executeLoop(t, string(input), "job", "add", "--project", "a")
	if err != nil || !strings.Contains(out, "PlyLoopJob@1") {
		t.Fatalf("add: %v, %s", err, out)
	}
	out, err = executeLoop(t, "", "job", "list")
	if err != nil || !strings.Contains(out, "PlyLoopJobList@1") || !strings.Contains(out, `"project":"a"`) {
		t.Fatalf("list: %v, %s", err, out)
	}
	out, err = runDataUsage(t, root, t.TempDir(), "usage", "--project", "a", "--format", "json")
	var usage usageReport
	if err != nil || json.Unmarshal([]byte(out), &usage) != nil ||
		len(usage.Items) != 1 || usage.Items[0].Category != "loop" {
		t.Fatalf("data usage: %v, %s", err, out)
	}
}

// Only plyloop passes --heartbeat; a plain list reads the last one and writes nothing.
func TestLoopJobListRecordsHeartbeatOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	state := t.TempDir()
	file := filepath.Join(state, "ply", "loop-heartbeat.json")

	run := func(args ...string) (string, error) {
		command := newLoopJobListCommand(workspace.SystemDependenciesAt(root), fixedStateDirectory(state))
		command.SilenceUsage, command.SilenceErrors = true, true
		var out bytes.Buffer
		command.SetArgs(append(args, "--format", "json"))
		command.SetOut(&out)
		err := command.Execute()
		return out.String(), err
	}
	var list struct {
		Heartbeat *struct {
			At       time.Time `json:"at"`
			PID      *int      `json:"pid"`
			TimeZone *string   `json:"time_zone"`
		} `json:"heartbeat"`
	}
	out, err := run()
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat != nil || !strings.Contains(out, `"heartbeat":null`) {
		t.Fatalf("plain list before any heartbeat: %v, %s", err, out)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("plain list wrote the heartbeat: %v", err)
	}

	before := time.Now().UTC().Truncate(time.Second)
	out, err = run("--heartbeat")
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat == nil {
		t.Fatalf("heartbeat list: %v, %s", err, out)
	}
	if list.Heartbeat.At.Before(before) || list.Heartbeat.PID == nil || *list.Heartbeat.PID != os.Getppid() {
		t.Fatalf("heartbeat %+v, want at >= %s and the caller's pid %d", list.Heartbeat, before, os.Getppid())
	}
	if list.Heartbeat.TimeZone == nil || *list.Heartbeat.TimeZone == "" || *list.Heartbeat.TimeZone != loop.LocalZoneName() {
		t.Fatalf("heartbeat time zone %v, want %q", list.Heartbeat.TimeZone, loop.LocalZoneName())
	}
	recorded := *list.Heartbeat

	out, err = run()
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat == nil ||
		!list.Heartbeat.At.Equal(recorded.At) || *list.Heartbeat.PID != *recorded.PID {
		t.Fatalf("plain list after heartbeat: %v, %s", err, out)
	}
}

func TestLoopRunsJSONPreservesCounts(t *testing.T) {
	root := newAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a", "app")
	if err := os.WriteFile(filepath.Join(cwd, "prompt.md"), []byte("Create a receipt"), 0o600); err != nil {
		t.Fatal(err)
	}
	agent := "#!/bin/sh\nprintf '%s\\n' \"$PLY_TEST_AGENT_REPLY\"\n"
	if err := os.WriteFile(filepath.Join(cwd, "claude"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", cwd)
	input, err := json.Marshal(map[string]any{
		"id": "sweep", "title": "Sweep", "enabled": true, "schedule": "0 3 * * *",
		"provider": "claude", "cwd": cwd, "prompt_file": "prompt.md", "max_duration": "1m",
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := executeLoop(t, string(input), "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add = %s, %v", out, err)
	}
	const counts = `[{"label":"Closed","value":3},{"label":"Open","value":0}]`
	t.Setenv("PLY_TEST_AGENT_REPLY", `{"result":"{\"kind\":\"PlyLoopResult@1\",\"schema_version\":1,\"backlog_items\":[],\"since\":null}"}`)
	if out, err := executeLoop(t, "", "run", "sweep", "--trigger", "manual", "--project", "a"); err != nil {
		t.Fatalf("run without counts = %s, %v", out, err)
	}
	reply, err := json.Marshal(map[string]string{
		"result": `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":` + counts + "}",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLY_TEST_AGENT_REPLY", string(reply))
	if out, err := executeLoop(t, "", "run", "sweep", "--trigger", "manual", "--project", "a"); err != nil {
		t.Fatalf("run with counts = %s, %v", out, err)
	}
	out, err := executeLoop(t, "", "runs", "--job", "sweep", "--project", "a")
	var history struct {
		Runs []struct {
			Result map[string]json.RawMessage
		}
	}
	if err != nil || json.Unmarshal([]byte(out), &history) != nil || len(history.Runs) != 2 {
		t.Fatalf("runs = %s, %v", out, err)
	}
	first, second := history.Runs[0].Result["counts"], history.Runs[1].Result["counts"]
	if first == nil {
		first, second = second, first
	}
	if string(first) != counts || second != nil {
		t.Fatalf("runs = %s", out)
	}
}

// loopWorktreeAgent is a fake claude. PLY_TEST_AGENT_MODE says what it does in
// its worktree before it answers with a receipt.
const loopWorktreeAgent = `#!/bin/sh
cat >/dev/null
printf '%s %s\n' "$PLY_LOOP_EPIC" "$PWD" >"$PLY_TEST_AGENT_SEEN"
case "$PLY_TEST_AGENT_MODE" in
commit) echo work >work.txt && git add work.txt && git commit -q -m work || exit 1 ;;
base) git update-ref refs/heads/main "$(git commit-tree 'HEAD^{tree}' -p HEAD -m moved)" || exit 1 ;;
untracked) echo stray >stray.txt ;;
reset) git reset -q --hard "$(git commit-tree 'HEAD^{tree}' -m orphan)" || exit 1 ;;
esac
printf '%s\n' '{"result":"{\"kind\":\"PlyLoopResult@1\",\"schema_version\":1,\"backlog_items\":[],\"since\":null}"}'
`

type loopWorktreeFixture struct {
	root, repo, parent, base, seen string
}

// newLoopWorktreeFixture has repo a-app with a committed prompt, checked out
// on another branch than main with changed and untracked files.
func newLoopWorktreeFixture(t *testing.T) loopWorktreeFixture {
	t.Helper()
	root := newAssignmentWorkspace(t)
	f := loopWorktreeFixture{root: root, repo: filepath.Join(root, "a", "app"), parent: filepath.Join(root, "a", "loop"), seen: filepath.Join(t.TempDir(), "seen")}
	for _, kv := range [][2]string{{"GIT_AUTHOR_NAME", "t"}, {"GIT_AUTHOR_EMAIL", "t@example.invalid"}, {"GIT_COMMITTER_NAME", "t"}, {"GIT_COMMITTER_EMAIL", "t@example.invalid"}, {"PLY_TEST_AGENT_SEEN", f.seen}} {
		t.Setenv(kv[0], kv[1])
	}
	if err := os.MkdirAll(filepath.Join(f.repo, "loop"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.parent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repo, "loop", "sweep.md"), []byte("Sweep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"a/lib", "b/app"} { // the workspace reads every registered repo
		loopGit(t, filepath.Join(root, other), "init", "-q", "-b", "main")
		loopGit(t, filepath.Join(root, other), "commit", "-q", "--allow-empty", "-m", "other")
	}
	loopGit(t, f.repo, "init", "-q", "-b", "main")
	loopGit(t, f.repo, "add", ".")
	loopGit(t, f.repo, "commit", "-q", "-m", "prompt")
	f.base = loopGit(t, f.repo, "rev-parse", "HEAD")
	loopGit(t, f.repo, "checkout", "-q", "-b", "elsewhere")
	if err := os.WriteFile(filepath.Join(f.repo, "loop", "sweep.md"), []byte("Changed, not committed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repo, "untracked.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(loopWorktreeAgent), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+filepath.Dir(gitPath)+string(os.PathListSeparator)+"/bin")
	return f
}

func loopGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func (f loopWorktreeFixture) job(t *testing.T, edit func(map[string]any)) string {
	t.Helper()
	job := map[string]any{
		"id": "sweep", "title": "Sweep", "enabled": true, "schedule": "0 3 * * *", "provider": "claude",
		"repo": "a-app", "base_ref": "refs/heads/main", "worktree_parent": f.parent,
		"prompt_file": "loop/sweep.md", "max_duration": "1m",
	}
	if edit != nil {
		edit(job)
	}
	input, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	return string(input)
}

type loopRunJSON struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Code string `json:"code"`
	} `json:"error"`
	Worktree *struct {
		Epic, Repo, Branch, Path string
		BaseRef                  string  `json:"base_ref"`
		BaseOID                  string  `json:"base_oid"`
		HeadOID                  *string `json:"head_oid"`
		Discarded                bool
	} `json:"worktree"`
}

func (f loopWorktreeFixture) run(t *testing.T, mode, code string) loopRunJSON {
	t.Helper()
	t.Setenv("PLY_TEST_AGENT_MODE", mode)
	out, err := executeLoop(t, "", "run", "sweep", "--trigger", "schedule", "--project", "a")
	var run loopRunJSON
	if json.Unmarshal([]byte(out), &run) != nil || (code == "") != (err == nil) || code != "" && (run.Error == nil || run.Error.Code != code) {
		t.Fatalf("%s run: %v, %s", mode, err, out)
	}
	return run
}

func executeEpic(t *testing.T, args ...string) string {
	t.Helper()
	command := newWorkspaceEpicCommand(taskwork.SystemDependencies())
	command.SilenceUsage, command.SilenceErrors = true, true
	var out bytes.Buffer
	command.SetArgs(append(args, "--format", "json"))
	command.SetOut(&out)
	command.SetErr(&bytes.Buffer{})
	if err := command.Execute(); err != nil {
		t.Fatalf("epic %v: %v, %s", args, err, out.String())
	}
	return out.String()
}

func TestLoopWorktreeJobValidatesRepoAndBaseRef(t *testing.T) {
	f := newLoopWorktreeFixture(t)
	for name, edit := range map[string]func(map[string]any){
		"unknown repo":     func(j map[string]any) { j["repo"] = "a-nope" },
		"missing base_ref": func(j map[string]any) { j["base_ref"] = "refs/heads/missing" },
		"with cwd":         func(j map[string]any) { j["cwd"] = f.repo },
		"without parent":   func(j map[string]any) { delete(j, "worktree_parent") },
	} {
		out, err := executeLoop(t, f.job(t, edit), "job", "add", "--project", "a")
		if err == nil || !strings.Contains(out, `"code":"job_invalid"`) {
			t.Errorf("%s: %v, %s", name, err, out)
		}
	}
	if out, err := executeLoop(t, f.job(t, nil), "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add = %s, %v", out, err)
	}
}

// One job through commit, skip, discard, a run without commit, integrate and
// each check after the agent. The main checkout stays dirty on another branch.
func TestLoopWorktreeJobRunsOnItsOwnBranch(t *testing.T) {
	f := newLoopWorktreeFixture(t)
	if out, err := executeLoop(t, f.job(t, nil), "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add = %s, %v", out, err)
	}
	mainRef := func() string { return loopGit(t, f.repo, "rev-parse", "refs/heads/main") }

	first := f.run(t, "commit", "")
	w := first.Worktree
	if first.Status != "ok" || w == nil || !strings.HasPrefix(w.Epic, "sweep-") || w.Branch != w.Epic || w.Repo != "a-app" ||
		w.BaseOID != f.base || w.HeadOID == nil || *w.HeadOID == f.base || w.Discarded || mainRef() != f.base {
		t.Fatalf("commit run = %+v, main %s", w, mainRef())
	}
	if seen, err := os.ReadFile(f.seen); err != nil || string(seen) != w.Epic+" "+w.Path+"\n" {
		t.Fatalf("agent saw %q, %v", seen, err)
	}
	if got := loopGit(t, f.repo, "rev-parse", "refs/heads/"+w.Branch); got != *w.HeadOID {
		t.Fatalf("Epic branch at %s, want %s", got, *w.HeadOID)
	}

	f.run(t, "none", "pending_review")
	discard := executeEpic(t, "discard", w.Epic, "--repo", "a-app", "--expected-oid", *w.HeadOID, "--apply")
	if !strings.Contains(discard, `"lifecycle": "archived"`) {
		t.Fatalf("discard = %s", discard)
	}

	empty := f.run(t, "none", "")
	if empty.Worktree.Epic == w.Epic || !empty.Worktree.Discarded || *empty.Worktree.HeadOID != f.base {
		t.Fatalf("run without commit = %+v", empty.Worktree)
	}
	if _, err := os.Stat(empty.Worktree.Path); !os.IsNotExist(err) {
		t.Fatal("discarded worktree remains")
	}

	work := f.run(t, "commit", "")
	executeEpic(t, "integrate", work.Worktree.Epic, "--repo", "a-app", "--target-ref", "refs/heads/main",
		"--expected-target-oid", f.base, "--expected-epic-oid", *work.Worktree.HeadOID, "--apply")
	if mainRef() != *work.Worktree.HeadOID {
		t.Fatal("integrate did not move main")
	}
	f.run(t, "none", "")

	for _, tc := range []struct{ mode, code string }{{"base", "base_changed"}, {"untracked", "worktree_dirty"}, {"reset", "head_not_on_base"}} {
		run := f.run(t, tc.mode, tc.code)
		if run.Status != "failed" || run.Worktree.Discarded || run.Worktree.HeadOID == nil {
			t.Fatalf("%s run = %+v", tc.mode, run)
		}
		f.run(t, "none", "pending_review")
		if tc.mode == "untracked" {
			if err := os.Remove(filepath.Join(run.Worktree.Path, "stray.txt")); err != nil {
				t.Fatal(err)
			}
		}
		executeEpic(t, "discard", run.Worktree.Epic, "--repo", "a-app", "--expected-oid", *run.Worktree.HeadOID, "--apply")
	}

	out, err := executeLoop(t, "", "runs", "--job", "sweep", "--project", "a", "--limit", "200")
	var history struct{ Runs []loopRunJSON }
	if err != nil || json.Unmarshal([]byte(out), &history) != nil || len(history.Runs) != 11 {
		t.Fatalf("runs = %v, %s", err, out)
	}
	oldest := history.Runs[len(history.Runs)-1]
	if oldest.ID != first.ID || oldest.Worktree == nil || *oldest.Worktree.HeadOID != *w.HeadOID {
		t.Fatalf("runs lost the first worktree: %+v", oldest)
	}
	for _, run := range history.Runs {
		if (run.Status == "skipped") != (run.Worktree == nil) {
			t.Fatalf("run %+v", run)
		}
	}
	if status := loopGit(t, f.repo, "status", "--porcelain"); !strings.Contains(status, "loop/sweep.md") || !strings.Contains(status, "untracked.txt") {
		t.Fatalf("main checkout changed: %q", status)
	}
}

// The Epic ID is taken when it is registered in any state, a delivery names
// it, or its branch or path exists. An archived Epic is never reused.
func TestLoopWorktreeEpicIDSkipsTakenIDs(t *testing.T) {
	f := newLoopWorktreeFixture(t)
	w := loopWorktrees{d: taskwork.SystemDependencies(), project: "a"}
	request := loop.WorktreeRequest{Project: "a", Repo: "a-app", BaseRef: "refs/heads/main", Parent: f.parent, Prefix: "sweep-20260101", Title: "Sweep", Actor: "ply-loop/sweep"}
	create := func(want string) loop.RunWorktree {
		t.Helper()
		created, err := w.Create(request)
		if err != nil || created.Epic != want || created.Branch != want || created.BaseOID != f.base {
			t.Fatalf("create = %+v, %v, want %s", created, err, want)
		}
		return created
	}
	first := create("sweep-20260101")
	create("sweep-20260101-2")
	if err := w.Discard(first, "ply-loop/sweep"); err != nil {
		t.Fatal(err)
	}
	if pending, err := w.Pending(first.Epic); err != nil || pending {
		t.Fatalf("discarded Epic pending = %v, %v", pending, err)
	}
	create("sweep-20260101-3")
	loopGit(t, f.repo, "branch", "sweep-20260101-4", "main")
	if err := os.Mkdir(filepath.Join(f.parent, "sweep-20260101-5"), 0o755); err != nil {
		t.Fatal(err)
	}
	create("sweep-20260101-6")
	writeDeliveryRecordName(t, f.root, "a", "sweep-20260101-7.a-app")
	create("sweep-20260101-8")
	if pending, err := w.Pending("sweep-20260101-unknown"); err != nil || pending {
		t.Fatalf("unknown Epic pending = %v, %v", pending, err)
	}
}

// Discard archives the Epic before any Git effect. When the Git effect then
// fails, the Epic stays pending while its worktree or branch remains.
func TestLoopWorktreeEpicStaysPendingAfterAFailedDiscard(t *testing.T) {
	f := newLoopWorktreeFixture(t)
	w := loopWorktrees{d: taskwork.SystemDependencies(), project: "a"}
	created, err := w.Create(loop.WorktreeRequest{Project: "a", Repo: "a-app", BaseRef: "refs/heads/main", Parent: f.parent, Prefix: "sweep-20260101", Title: "Sweep", Actor: "ply-loop/sweep"})
	if err != nil {
		t.Fatal(err)
	}
	loopGit(t, f.repo, "worktree", "lock", created.Path)
	if err = w.Discard(created, "ply-loop/sweep"); err == nil {
		t.Fatal("discard of a locked worktree succeeded")
	}
	if pending, err := w.Pending(created.Epic); err != nil || !pending {
		t.Fatalf("Epic with worktree and branch after a failed discard pending = %v, %v", pending, err)
	}
	loopGit(t, f.repo, "worktree", "unlock", created.Path)
	loopGit(t, f.repo, "worktree", "remove", created.Path)
	if pending, err := w.Pending(created.Epic); err != nil || !pending {
		t.Fatalf("Epic with only its branch pending = %v, %v", pending, err)
	}
	if err = w.Discard(created, "ply-loop/sweep"); err != nil {
		t.Fatal(err)
	}
	if pending, err := w.Pending(created.Epic); err != nil || pending {
		t.Fatalf("discarded Epic pending = %v, %v", pending, err)
	}
}

const wakeJobInput = `{"id":"wake","type":"wake","owner":"b-plan","enabled":true,"schedule":"0 * * * *"}`

// wakeWorld is messageWorld where the owner b-plan has one open backlog item in Project b.
func wakeWorld(t *testing.T) (string, *fakeMessageHerdr) {
	t.Helper()
	root, h := messageWorld(t)
	addQueuedBacklogItem(t, "b-plan")
	return root, h
}

func addBacklogItem(t *testing.T, agent string, status backlog.Status) string {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	store := backlog.Open(dir)
	item, err := store.Add("Item for "+agent, "Work", agent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.SetStatus(item.ID, status); err != nil {
		t.Fatal(err)
	}
	return item.ID
}

func addQueuedBacklogItem(t *testing.T, agent string) string {
	t.Helper()
	id := addBacklogItem(t, agent, backlog.StatusOpen)
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := backlog.Open(dir).QueueAdd(id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestWakeJobRejectsMessageFieldsOnAddAndUpdate(t *testing.T) {
	newAssignmentWorkspace(t)
	for _, command := range []string{"add", "update"} {
		args := []string{"job", command, "--project", "a"}
		if command == "update" {
			args = append(args, "wake")
		}
		for _, field := range []string{`"text":"custom"`, `"text":""`, `"text":null`, `"title":"custom"`, `"title":""`, `"title":null`} {
			input := strings.TrimSuffix(wakeJobInput, "}") + "," + field + "}"
			out, err := executeLoop(t, input, args...)
			if err == nil || !strings.Contains(out, `"code":"job_invalid"`) || !strings.Contains(out, "without title or text") {
				t.Errorf("%s with %s = %s, %v", command, field, out, err)
			}
		}
		if command == "add" {
			if out, err := executeLoop(t, wakeJobInput, args...); err != nil {
				t.Fatalf("add standard wake job: %s, %v", out, err)
			}
		}
	}
}

func TestLegacyWakeJobReportsErrorAndCanBeUpdated(t *testing.T) {
	root, h := wakeWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	now := func() time.Time { return registerNow }
	reg := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: h, now: now}
	msg := agentMessageDependencies{register: reg, herdr: h, now: now, machine: idleMachine}
	run := func(input string, args ...string) (string, error) {
		return executeLoopWith(t, msg, input, append(args, "--project", "a")...)
	}
	dir := filepath.Join(root, "a", "data", "loop", "jobs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	const legacy = `{"kind":"PlyLoopJob@1","schema_version":1,"project":"a","id":"legacy","type":"wake","owner":"b-plan","title":"Old title","text":"Old text","enabled":true,"schedule":"0 * * * *","created_at":"2026-12-22T10:00:00Z","requested_run_at":"2026-12-22T10:15:00Z"}`
	path := filepath.Join(dir, "legacy.json")
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	const repair = "without title or text"
	for _, args := range [][]string{{"job", "show", "legacy"}, {"job", "request-run", "legacy"}, {"run", "legacy", "--trigger", "schedule"}} {
		out, err := run("", args...)
		if err == nil || !strings.Contains(out, `"code":"job_invalid"`) || !strings.Contains(out, "job update") || !strings.Contains(out, repair) {
			t.Errorf("%v = %s, %v", args, out, err)
		}
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != legacy {
		t.Fatalf("legacy job changed: %s, %v", got, err)
	}
	if out, err := run(wakeJobInput, "job", "add"); err != nil {
		t.Fatalf("add another job: %s, %v", out, err)
	}
	out, err := run("", "job", "list", "--heartbeat")
	var list struct {
		Jobs []struct {
			ID    string      `json:"id"`
			Error *loop.Error `json:"error"`
		} `json:"jobs"`
	}
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || len(list.Jobs) != 2 ||
		list.Jobs[0].ID != "legacy" || list.Jobs[0].Error == nil || !strings.Contains(list.Jobs[0].Error.Description, repair) ||
		list.Jobs[1].ID != "wake" || list.Jobs[1].Error != nil {
		t.Errorf("list with legacy and standard wake jobs = %s, %v", out, err)
	}
	if out, err := run("", "run", "wake", "--trigger", "schedule"); err != nil || len(h.sent) != 1 {
		t.Fatalf("valid wake job alongside legacy job: %s, %v, sent %v", out, err, h.sent)
	}
	replacement := strings.Replace(wakeJobInput, `"id":"wake"`, `"id":"legacy"`, 1)
	if out, err := run(replacement, "job", "update", "legacy"); err != nil {
		t.Fatalf("update old job: %s, %v", out, err)
	}
	out, err = run("", "job", "show", "legacy")
	if err != nil || strings.Contains(out, `"title"`) || strings.Contains(out, `"text"`) ||
		!strings.Contains(out, `"created_at":"2026-12-22T10:00:00Z"`) ||
		!strings.Contains(out, `"requested_run_at":"2026-12-22T10:15:00Z"`) {
		t.Fatalf("updated job = %s, %v", out, err)
	}
}

func TestLoopJobOwner(t *testing.T) {
	messageWorld(t)
	check := func(input, want string, args ...string) string {
		t.Helper()
		out, err := executeLoopWith(t, systemAgentMessageDependencies(), input, append(args, "--project", "a")...)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("%v: %s, %v (want %q)", args, out, err, want)
		}
		return out
	}
	const denied = "job_owner_mismatch"
	check(wakeJobInput, denied, "job", "add")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "unknown")
	check(wakeJobInput, "run ply agent hello first", "job", "add")
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	check(wakeJobInput, "", "job", "add")
	check(wakeJobInput, "", "job", "update", "wake")
	foreign := strings.Replace(wakeJobInput, "b-plan", "a-plan", 1)
	check(foreign, denied, "job", "update", "wake")
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageSenderID)
	check(foreign, denied, "job", "update", "wake")
	check("", denied, "job", "remove", "wake")
	if out := check("", "", "job", "show", "wake"); !strings.Contains(out, `"kind":"PlyLoopJob@1"`) {
		t.Fatal(out)
	}
	check(strings.Replace(foreign, `"id":"wake"`, `"id":"mine"`, 1), "", "job", "add")
	out := check("", "", "job", "list", "--owner", "b-plan")
	var list loopJobList
	if err := json.Unmarshal([]byte(out), &list); err != nil || list.Kind != "PlyLoopJobList@1" || len(list.Jobs) != 1 || list.Jobs[0].ID != "wake" || list.Jobs[0].Kind != "PlyLoopJob@1" {
		t.Fatal(out)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	check("", "", "job", "remove", "wake")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	check(wakeJobInput, "", "job", "add")
	check(foreign, "", "job", "update", "wake")
	check("", "", "job", "remove", "wake")
}

func TestLoopWakeRun(t *testing.T) {
	for _, tc := range []struct{ scenario, status, code string }{
		{"no status", "ok", ""},
		{"no session", "skipped", "owner_not_running"}, {"two sessions", "skipped", "owner_ambiguous"},
		{"working", "skipped", "owner_not_idle"},
		{"taken", "ok", ""},
		{"question", "ok", ""}, {"pending message", "skipped", "message_pending"},
		{"input occupied", "failed", "input_has_text"},
		{"no backlog item", "skipped", "no_backlog_item"},
		{"item for another agent", "skipped", "no_backlog_item"},
		{"done item", "skipped", "no_backlog_item"},
		{"pending message without item", "skipped", "message_pending"},
		{"items wait on owner", "skipped", "backlog_waiting_on_owner"},
		{"item in active epic", "skipped", "no_backlog_item"},
		{"items wait on owner and are in active epic", "skipped", "backlog_waiting_on_owner"},
		{"next item while one is in active epic", "ok", ""},
		{"next item while two are in active epic", "skipped", "backlog_in_work"},
		{"item outside the queue", "skipped", "no_backlog_item"},
		{"assessed items", "ok", ""},
		{"new item", "ok", ""},
		{"ready item", "ok", ""},
		{"new note by another agent", "ok", ""},
		{"one item waits", "ok", ""},
		{"item in active epic waits on owner", "ok", ""},
		{"answered question", "ok", ""},
		{"withdrawn question", "ok", ""},
		{"several items", "ok", ""},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			root, h := messageWorld(t)
			// want[0] is the owner's next item in the queue.
			var want []string
			switch tc.scenario {
			case "item for another agent":
				addQueuedBacklogItem(t, "a-plan")
			case "done item":
				addBacklogItem(t, "b-plan", backlog.StatusDone)
			case "no backlog item", "pending message without item":
			case "item outside the queue":
				addBacklogItem(t, "b-plan", backlog.StatusOpen)
			case "items wait on owner":
				askAgentQuestion(t, root, "b", "claude", "asker", addQueuedBacklogItem(t, "b-plan"), addQueuedBacklogItem(t, "b-plan"))
			case "item in active epic", "items wait on owner and are in active epic", "next item while one is in active epic":
				startLoopEpic(t, root, addQueuedBacklogItem(t, "b-plan"))
				switch tc.scenario {
				case "items wait on owner and are in active epic":
					askAgentQuestion(t, root, "b", "claude", "asker", addQueuedBacklogItem(t, "b-plan"))
				case "next item while one is in active epic":
					want = append(want, addQueuedBacklogItem(t, "b-plan"))
				}
			case "next item while two are in active epic":
				startLoopEpic(t, root, addQueuedBacklogItem(t, "b-plan"), addQueuedBacklogItem(t, "b-plan"))
				addQueuedBacklogItem(t, "b-plan")
			case "one item waits":
				want = append(want, addQueuedBacklogItem(t, "b-plan"))
				askAgentQuestion(t, root, "b", "claude", "asker", addQueuedBacklogItem(t, "b-plan"))
			case "item in active epic waits on owner":
				inWork := addQueuedBacklogItem(t, "b-plan")
				startLoopEpic(t, root, inWork)
				askAgentQuestion(t, root, "b", "claude", "asker", inWork)
				want = append(want, addQueuedBacklogItem(t, "b-plan"))
			case "assessed items", "ready item", "new note by another agent":
				synctest.Test(t, func(t *testing.T) {
					store := backlog.Open(filepath.Join(root, "b", "data", "backlog"))
					outcomes := []backlog.Outcome{backlog.OutcomeOwnerChoice, backlog.OutcomeUnknownCause, backlog.OutcomeOtherOwner}
					switch tc.scenario {
					case "ready item":
						outcomes = []backlog.Outcome{backlog.OutcomeReady}
					case "new note by another agent":
						outcomes = []backlog.Outcome{backlog.OutcomeOwnerChoice}
					}
					for _, outcome := range outcomes {
						id := addQueuedBacklogItem(t, "b-plan")
						want = append(want, id)
						if _, err := store.Assess(id, backlog.Assessment{Outcome: outcome, Why: "Assessment", Agent: "b-plan"}); err != nil {
							t.Fatal(err)
						}
						if tc.scenario == "new note by another agent" {
							// Assessments and notes are timestamped to the second.
							<-time.After(time.Second)
							if _, err := store.AddNoteAs(id, "New information", "a-plan"); err != nil {
								t.Fatal(err)
							}
						}
					}
				})
			case "answered question":
				want = append(want, addQueuedBacklogItem(t, "b-plan"))
				q := askAgentQuestion(t, root, "b", "claude", "asker", want[0])
				p, err := humaninput.PreviewAnswer(humaninput.SystemDependencies(), root, q.QuestionID, "request-wake-1", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: ptrTo("CSV")})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = humaninput.Apply(humaninput.SystemDependencies(), root, p.Request); err != nil {
					t.Fatal(err)
				}
			case "withdrawn question":
				want = append(want, addQueuedBacklogItem(t, "b-plan"))
				q := askAgentQuestion(t, root, "b", "claude", "asker", want[0])
				if _, err := humaninput.Withdraw(humaninput.SystemDependencies(), root, q.QuestionID, "Not needed."); err != nil {
					t.Fatal(err)
				}
			case "several items":
				want = append(want, addQueuedBacklogItem(t, "b-plan"))
				addQueuedBacklogItem(t, "a-plan")
				addBacklogItem(t, "b-plan", backlog.StatusDone)
				askAgentQuestion(t, root, "b", "claude", "asker", addQueuedBacklogItem(t, "b-plan"))
				want = append(want, addQueuedBacklogItem(t, "b-plan"))
			default:
				want = append(want, addQueuedBacklogItem(t, "b-plan"))
			}
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			actor := "claude:" + messageRecipientID
			reg := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: h, now: time.Now}
			msg := agentMessageDependencies{register: reg, herdr: h, now: time.Now, sleep: time.Sleep, machine: idleMachine}
			if _, err := executeLoopWith(t, msg, wakeJobInput, "job", "add", "--project", "a"); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "b", "data", "assignments")
			store := assignment.Open(dir)
			switch tc.scenario {
			case "no session":
				h.agents = nil
			case "two sessions":
				registerPost(t, agentregister.Record{Actor: "claude:another", Name: "b-plan", Project: "b", Repo: "b-app"})
				h.agents = append(h.agents, herdrAgent("claude", "another", "w1:p3", "w1:t3", root))
			case "working":
				h.agents[0].Status = "working"
			case "taken":
				a, err := store.Add("Task", "Work", []string{"b-app"}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = store.Take(a.ID, 0, actor); err != nil {
					t.Fatal(err)
				}
			case "question":
				askAgentQuestion(t, root, "b", "claude", messageRecipientID)
			case "pending message", "pending message without item":
				if _, err := store.AddMessage("Previous", "Work", []string{"b-app"}, nil, "b-plan", "loop:wake", "loop:a/wake"); err != nil {
					t.Fatal(err)
				}
			case "input occupied":
				h.screen = messageFieldTyped
			}
			out, err := executeLoopWith(t, msg, "", "run", "wake", "--trigger", "schedule", "--project", "a")
			var run loop.Run
			if (err == nil) != (tc.status == "ok") || json.Unmarshal([]byte(out), &run) != nil || run.Kind != "PlyLoopRun@1" || string(run.Status) != tc.status || tc.code != "" && (run.Error == nil || run.Error.Code != tc.code) {
				t.Fatalf("run = %s, %v", out, err)
			}
			if tc.scenario == "working" && run.Error.Description != "Herdr shows the job owner working" {
				t.Fatalf("description %q", run.Error.Description)
			}
			history, err := executeLoopWith(t, msg, "", "runs", "--job", "wake", "--project", "a")
			if err != nil || !strings.Contains(history, strings.TrimSpace(out)) {
				t.Fatalf("history = %s, %v", history, err)
			}
			list, err := store.ListAll(assignment.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.status == "skipped" {
				n := 0
				if strings.HasPrefix(tc.scenario, "pending message") {
					n = 1
				}
				if run.Delivery != nil || run.Result != nil || len(h.sent) != 0 || len(list.Items) != n {
					t.Fatalf("skipped run sent a message: %s, %+v", out, list.Items)
				}
				// A wake with nothing to take is not part of a skip streak.
				if tc.code == "no_backlog_item" && (run.Wake == nil || run.Wake.ConsecutiveSkips != 0 || run.Wake.FirstSkippedAt != nil || run.Error.Description != "job owner has no backlog item in the queue") {
					t.Fatalf("wake = %s", out)
				}
				if tc.code == "backlog_waiting_on_owner" && (run.Wake == nil || run.Wake.ConsecutiveSkips != 0 || run.Wake.FirstSkippedAt != nil || run.Error.Description != "every backlog item of the job owner in the queue waits on the owner or on another item") {
					t.Fatalf("wake = %s", out)
				}
				if tc.code == "backlog_in_work" && (run.Wake == nil || run.Wake.ConsecutiveSkips != 0 || run.Wake.FirstSkippedAt != nil) {
					t.Fatalf("wake = %s", out)
				}
				return
			}
			wantAssignments := 1
			if tc.scenario == "taken" {
				wantAssignments++
			}
			if run.Delivery == nil || len(list.Items) != wantAssignments {
				t.Fatalf("delivery = %s, assignments %+v", out, list.Items)
			}
			a, err := store.Read(run.Delivery.AssignmentID)
			if err != nil || a.From != "loop:wake" || a.To != "b-plan" || a.Title != "Backlogrunde: ta din neste backlogsak" || a.Text != "Ta backlogsak "+want[0]+" fra køen etter ply-backlog-review, Woken with a backlog item" || !slices.Equal(a.Refs, []string{"loop:a/wake", "loop-run:" + run.ID, want[0]}) {
				t.Fatalf("message = %+v, %v", a, err)
			}
			attempts, err := agentmessage.Log(dir, a.ID)
			if err != nil || len(attempts) != 1 || run.Delivery.Outcome != attempts[0].Outcome || run.Delivery.Reason != tc.code {
				t.Fatalf("attempts = %+v, %s, %v", attempts, out, err)
			}
			if tc.status == "ok" && (len(h.sent) != 1 || run.Delivery.Outcome != "delivered") || tc.status == "failed" && (len(h.sent) != 0 || run.Delivery.Outcome != "not_delivered") {
				t.Fatalf("sent %v, %s", h.sent, out)
			}
			if run.Result == nil || run.Result.Kind != loop.ResultKind || run.Result.SchemaVersion != 1 || run.Result.Since != nil || run.Result.Counts != nil || !slices.Equal(run.Result.BacklogItems, want[:1]) {
				t.Fatalf("result = %s, want backlog_items %q", out, want[:1])
			}
		})
	}
}

func startLoopEpic(t *testing.T, root string, items ...string) {
	t.Helper()
	for _, member := range []string{"a/app", "a/lib", "b/app"} {
		loopGit(t, filepath.Join(root, member), "init", "-q", "-b", "main")
	}
	repo := filepath.Join(root, "b", "app")
	loopGit(t, repo, "-c", "user.name=Tester", "-c", "user.email=tester@example.invalid", "commit", "-q", "--allow-empty", "-m", "Fixture")
	base := loopGit(t, repo, "rev-parse", "HEAD")
	args := []string{"create", "work", "--title", "Work", "--project", "b", "--repo", "b-app",
		"--parent-ref", "refs/heads/main", "--expected-parent-oid", base, "--branch", "work",
		"--path", filepath.Join(root, "b", "work")}
	for _, item := range items {
		args = append(args, "--backlog-item", item)
	}
	executeEpic(t, args...)
}

func TestLoopWakeIgnoresStatusPosts(t *testing.T) {
	for _, state := range []string{"needs_answer", "waiting_background", "done"} {
		t.Run(state, func(t *testing.T) {
			root, h := wakeWorld(t)
			h.agents[0].Status = "done"
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			ws := workspace.SystemDependencies()
			messages := agentMessageDependencies{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep, machine: idleMachine}
			synctest.Test(t, func(t *testing.T) {
				if _, err := executeLoopWith(t, messages, wakeJobInput, "job", "add", "--project", "a"); err != nil {
					t.Fatal(err)
				}
				if _, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", "claude:"+messageRecipientID, "--pane", "w1:p2", "--state", state, "--for", "1m"); err != nil {
					t.Fatal(err)
				}
				out, err := executeLoopWith(t, messages, "", "run", "wake", "--trigger", "schedule", "--project", "a")
				var run loop.Run
				if err != nil || json.Unmarshal([]byte(out), &run) != nil || run.Status != loop.OK || len(h.sent) != 1 {
					t.Fatalf("run = %s, %v, sent %d", out, err, len(h.sent))
				}
			})
		})
	}
}

func TestLoopWakeKeepsSkippingWorkingOwnerAfterAnHour(t *testing.T) {
	_, h := wakeWorld(t)
	h.agents[0].Status = "working"
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	ws := workspace.SystemDependencies()
	messages := agentMessageDependencies{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep, machine: idleMachine}
	synctest.Test(t, func(t *testing.T) {
		if _, err := executeLoopWith(t, messages, wakeJobInput, "job", "add", "--project", "a"); err != nil {
			t.Fatal(err)
		}
		first := time.Now().UTC()
		for i := 1; i <= 2; i++ {
			out, err := executeLoopWith(t, messages, "", "run", "wake", "--trigger", "schedule", "--project", "a")
			var run loop.Run
			if err == nil || json.Unmarshal([]byte(out), &run) != nil || run.Status != loop.Skipped || run.Error == nil || run.Error.Code != "owner_not_idle" || run.Delivery != nil || len(h.sent) != 0 {
				t.Fatalf("run %d = %s, %v, sent %d", i, out, err, len(h.sent))
			}
			if run.Wake == nil || run.Wake.ConsecutiveSkips != i || run.Wake.FirstSkippedAt == nil || !run.Wake.FirstSkippedAt.Equal(first) || len(run.Wake.FlagReasons) != 0 {
				t.Fatalf("run %d wake = %+v", i, run.Wake)
			}
			if i == 1 {
				time.Sleep(time.Hour)
			}
		}
	})
}

func TestLoopWakeRequestsItselfAgainWhileDoneOwnerEndsItsTurn(t *testing.T) {
	for _, state := range []string{"done", "working"} {
		t.Run(state, func(t *testing.T) {
			root, h := wakeWorld(t)
			h.agents[0].Status = "working"
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			ws := workspace.SystemDependencies()
			messages := agentMessageDependencies{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep, machine: idleMachine}
			synctest.Test(t, func(t *testing.T) {
				if _, err := executeLoopWith(t, messages, wakeJobInput, "job", "add", "--project", "a"); err != nil {
					t.Fatal(err)
				}
				if _, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", "claude:"+messageRecipientID, "--pane", "w1:p2", "--state", state, "--for", "4h"); err != nil {
					t.Fatal(err)
				}
				step := func(trigger string, skips int, requested bool) {
					t.Helper()
					out, err := executeLoopWith(t, messages, "", "run", "wake", "--trigger", trigger, "--project", "a")
					var run loop.Run
					if err == nil || json.Unmarshal([]byte(out), &run) != nil || run.Status != loop.Skipped || run.Error == nil || run.Error.Code != "owner_not_idle" || len(h.sent) != 0 {
						t.Fatalf("run = %s, %v, sent %d", out, err, len(h.sent))
					}
					if run.Wake == nil || run.Wake.ConsecutiveSkips != skips {
						t.Fatalf("wake = %+v, want %d consecutive skips", run.Wake, skips)
					}
					out, err = executeLoopWith(t, messages, "", "job", "show", "wake", "--project", "a")
					var job loop.Job
					if err != nil || json.Unmarshal([]byte(out), &job) != nil || (job.RequestedRunAt != nil) != requested {
						t.Fatalf("job = %s, %v, want requested %t", out, err, requested)
					}
				}
				if state == "working" {
					step("schedule", 1, false)
					return
				}
				step("manual", 1, true)
				time.Sleep(time.Minute)
				step("manual", 1, true)
				time.Sleep(14 * time.Minute)
				step("manual", 1, true)
				time.Sleep(time.Minute + time.Second)
				step("manual", 1, false)
				step("schedule", 2, false)
			})
		})
	}
}

func TestLoopWakeDeliveryFlags(t *testing.T) {
	for _, scenario := range []string{"delivered", "not delivered", "unknown"} {
		t.Run(scenario, func(t *testing.T) {
			root, h := wakeWorld(t)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			ws := workspace.SystemDependencies()
			d := agentMessageDependencies{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep, machine: idleMachine}
			project, err := resolveAssignmentProject(ws, "a")
			if err != nil {
				t.Fatal(err)
			}
			store, err := loop.Open("a", project.Data())
			if err != nil {
				t.Fatal(err)
			}
			store = store.WithWake(d.wake(io.Discard))
			mail := assignment.Open(filepath.Join(root, "b", "data", "assignments"))
			synctest.Test(t, func(t *testing.T) {
				if _, err := executeLoopWith(t, d, wakeJobInput, "job", "add", "--project", "a"); err != nil {
					t.Fatal(err)
				}
				run := func(status loop.Status, code string) loop.Run {
					t.Helper()
					r, err := store.Run(t.Context(), "wake", "schedule")
					if r.Status != status || (err == nil) != (status == loop.OK) || code != "" && (r.Error == nil || r.Error.Code != code) {
						t.Fatalf("run = %+v, %v, want %s %s", r, err, status, code)
					}
					return r
				}
				check := func(r loop.Run, n int, first *time.Time, reasons ...string) {
					t.Helper()
					body, err := json.Marshal(r)
					if err != nil {
						t.Fatal(err)
					}
					var receipt struct{ Wake json.RawMessage }
					if err := json.Unmarshal(body, &receipt); err != nil {
						t.Fatal(err)
					}
					state := r.Wake
					if state == nil || state.ConsecutiveSkips != n || !slices.Equal(state.FlagReasons, reasons) || state.FlagReasons == nil ||
						(first == nil) != (state.FirstSkippedAt == nil) || first != nil && !first.Equal(*state.FirstSkippedAt) {
						t.Fatalf("wake = %s, want count %d first %v reasons %v", receipt.Wake, n, first, reasons)
					}
					for _, args := range [][]string{{"job", "show", "wake"}, {"job", "list"}} {
						out, err := executeLoopWith(t, d, "", append(args, "--project", "a")...)
						if err != nil {
							t.Fatal(err)
						}
						var view struct {
							Wake json.RawMessage
							Jobs []struct{ Wake json.RawMessage }
						}
						if err = json.Unmarshal([]byte(out), &view); err != nil {
							t.Fatal(err)
						}
						if len(view.Jobs) > 0 {
							view.Wake = view.Jobs[0].Wake
						}
						if !bytes.Equal(view.Wake, receipt.Wake) {
							t.Fatalf("%v wake = %s, run = %s", args, view.Wake, receipt.Wake)
						}
					}
				}
				wantMessages := 1
				switch scenario {
				case "not delivered", "unknown":
					code := agentmessage.ReasonInputHasText
					if scenario == "unknown" {
						h.promptErr = errors.New("working not observed")
						code = agentmessage.ReasonWorkingNotObserved
					} else {
						h.screen = messageFieldTyped
					}
					failed := run(loop.Failed, code)
					h.promptErr = nil
					h.screen = messageFieldEmpty
					check(failed, 0, nil, "delivery_failed")
					time.Sleep(time.Second)
					first := time.Now().UTC()
					check(run(loop.Skipped, "message_pending"), 1, &first, "delivery_failed")
					held, err := mail.Take(failed.Delivery.AssignmentID, 0, "b-plan")
					if err != nil {
						t.Fatal(err)
					}
					if _, err = mail.Done(failed.Delivery.AssignmentID, held.Holder.Claim); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Second)
					check(run(loop.OK, ""), 0, nil)
					wantMessages = 2
				case "delivered":
					ok := run(loop.OK, "")
					check(ok, 0, nil)
					time.Sleep(time.Hour - time.Second)
					first := time.Now().UTC()
					check(run(loop.Skipped, "message_pending"), 1, &first)
					time.Sleep(time.Second)
					check(run(loop.Skipped, "message_pending"), 2, &first, "message_not_taken")
					if _, err := mail.Take(ok.Delivery.AssignmentID, 0, "b-plan"); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Second)
					check(run(loop.Skipped, "message_pending"), 3, &first)
				}
				list, err := mail.ListAll(assignment.Filter{})
				if err != nil || len(list.Items) != wantMessages {
					t.Fatalf("assignments = %+v, %v", list, err)
				}
			})
		})
	}
}

// machineAt is a machine status reader for wake tests.
func machineAt(load float64, pressure string) func() (machine.Status, error) {
	return func() (machine.Status, error) {
		s := machine.Status{LoadPercent: machine.Windows{M1: load}}
		if pressure != "" {
			s.MemoryPressure = &pressure
		}
		return s, nil
	}
}

func idleMachine() (machine.Status, error) { return machineAt(10, "normal")() }

func TestLoopWakeWaitsWhileMachineIsBusy(t *testing.T) {
	for _, tc := range []struct {
		scenario string
		machine  func() (machine.Status, error)
		status   loop.Status
		code     string
	}{
		{"load above 100", machineAt(100.1, "normal"), loop.Skipped, loop.MachineBusy},
		{"load at 100", machineAt(100, "normal"), loop.OK, ""},
		{"memory pressure warn", machineAt(10, "warn"), loop.Skipped, loop.MachineBusy},
		{"memory pressure critical", machineAt(10, "critical"), loop.Skipped, loop.MachineBusy},
		{"memory pressure unknown", machineAt(10, ""), loop.OK, ""},
		{"read error", func() (machine.Status, error) { return machine.Status{}, machine.ErrUnsupportedOS }, loop.OK, ""},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			_, h := wakeWorld(t)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			ws := workspace.SystemDependencies()
			d := agentMessageDependencies{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep, machine: tc.machine}
			if _, err := executeLoopWith(t, d, wakeJobInput, "job", "add", "--project", "a"); err != nil {
				t.Fatal(err)
			}
			command := newLoopCommand(d, systemStateDirectory, os.Executable)
			var out, stderr bytes.Buffer
			command.SetArgs([]string{"run", "wake", "--trigger", "schedule", "--project", "a", "--format", "json"})
			command.SetOut(&out)
			command.SetErr(&stderr)
			command.SilenceUsage, command.SilenceErrors = true, true
			err := command.Execute()
			var run loop.Run
			if (err == nil) != (tc.status == loop.OK) || json.Unmarshal(out.Bytes(), &run) != nil || run.Status != tc.status || tc.code != "" && (run.Error == nil || run.Error.Code != tc.code) {
				t.Fatalf("run = %s, %v", out.String(), err)
			}
			if tc.status == loop.Skipped {
				if run.Delivery != nil || len(h.sent) != 0 || run.Error.Description != "the machine is busy" {
					t.Fatalf("busy run sent a message: %s", out.String())
				}
				// A busy machine is nothing the owner can fix, so it ends a skip streak.
				if run.Wake == nil || run.Wake.ConsecutiveSkips != 0 || run.Wake.FirstSkippedAt != nil || len(run.Wake.FlagReasons) != 0 {
					t.Fatalf("wake = %s", out.String())
				}
				return
			}
			if len(h.sent) != 1 || run.Delivery == nil || run.Delivery.Outcome != "delivered" || slices.Contains(run.Wake.FlagReasons, loop.MachineBusyOverride) {
				t.Fatalf("run = %s, sent %d", out.String(), len(h.sent))
			}
			if warned := strings.Contains(stderr.String(), "unsupported_os"); warned != (tc.scenario == "read error") {
				t.Fatalf("stderr = %q", stderr.String())
			}
		})
	}
}

func TestLoopWakeSendsAfterAnHourOfBusyMachine(t *testing.T) {
	for _, scenario := range []string{"busy all the time", "owner worked in between"} {
		t.Run(scenario, func(t *testing.T) {
			_, h := wakeWorld(t)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			ws := workspace.SystemDependencies()
			d := agentMessageDependencies{register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep, machine: machineAt(250, "warn")}
			synctest.Test(t, func(t *testing.T) {
				if _, err := executeLoopWith(t, d, wakeJobInput, "job", "add", "--project", "a"); err != nil {
					t.Fatal(err)
				}
				run := func(status loop.Status, code string) loop.Run {
					t.Helper()
					out, err := executeLoopWith(t, d, "", "run", "wake", "--trigger", "schedule", "--project", "a")
					var r loop.Run
					if (err == nil) != (status == loop.OK) || json.Unmarshal([]byte(out), &r) != nil || r.Status != status || code != "" && (r.Error == nil || r.Error.Code != code) {
						t.Fatalf("run = %s, %v, want %s %s", out, err, status, code)
					}
					return r
				}
				run(loop.Skipped, loop.MachineBusy)
				if scenario == "owner worked in between" {
					time.Sleep(30 * time.Minute)
					h.agents[0].Status = "working"
					run(loop.Skipped, "owner_not_idle")
					h.agents[0].Status = "idle"
					time.Sleep(30 * time.Minute)
					run(loop.Skipped, loop.MachineBusy)
					time.Sleep(59 * time.Minute)
				} else {
					time.Sleep(59 * time.Minute)
				}
				run(loop.Skipped, loop.MachineBusy)
				if len(h.sent) != 0 {
					t.Fatalf("sent %d before an hour of busy machine", len(h.sent))
				}
				time.Sleep(time.Minute)
				sent := run(loop.OK, "")
				if len(h.sent) != 1 || sent.Delivery == nil || sent.Wake == nil || !slices.Equal(sent.Wake.FlagReasons, []string{loop.MachineBusyOverride}) {
					t.Fatalf("run = %+v, wake %+v, sent %d", sent, sent.Wake, len(h.sent))
				}
			})
		})
	}
}

func TestWakeJobUpdateFromShowKeepsObservedStateInHistory(t *testing.T) {
	root, _ := messageWorld(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if _, err := executeLoop(t, wakeJobInput, "job", "add", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	shown, err := executeLoop(t, "", "job", "show", "wake", "--project", "a")
	if err != nil {
		t.Fatal(err)
	}
	update := strings.Replace(shown, `"consecutive_skips":0`, `"consecutive_skips":10`, 1)
	if _, err = executeLoop(t, update, "job", "update", "wake", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(root, "a", "data", "loop", "jobs", "wake.json"))
	if err != nil || bytes.Contains(body, []byte(`"consecutive_skips"`)) {
		t.Fatalf("stored job = %s, %v", body, err)
	}
	again, err := executeLoop(t, "", "job", "show", "wake", "--project", "a")
	if err != nil || !strings.Contains(again, `"consecutive_skips":0`) {
		t.Fatalf("show = %s, %v", again, err)
	}
}

func TestFailedModelRunNotifiesOwnerOnceWhenWakeIsOn(t *testing.T) {
	root, h := messageWorld(t)
	defineWakePlanner(t, root)
	writePlannerOverrides(t, root, "b", `{"b-plan":["wake","backlog","compact"]}`)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	reg := agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: h, now: time.Now}
	msg := agentMessageDependencies{register: reg, herdr: h, now: time.Now, sleep: time.Sleep}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if err := os.WriteFile(filepath.Join(root, "prompt.md"), []byte("Test"), 0600); err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]any{"id": "check", "title": "Check", "owner": "b-plan", "enabled": true, "schedule": "0 3 * * *", "provider": "claude", "cwd": root, "prompt_file": "prompt.md", "max_duration": "1m"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executeLoopWith(t, msg, string(input), "job", "add", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	mail := assignment.Open(filepath.Join(root, "b", "data", "assignments"))
	for attempt := range 3 {
		if attempt == 1 {
			writePlannerOverrides(t, root, "b", `{"b-plan":["backlog","compact"]}`)
		}
		out, err := executeLoopWith(t, msg, "", "run", "check", "--trigger", "manual", "--project", "a")
		var run loop.Run
		if err == nil || json.Unmarshal([]byte(out), &run) != nil || run.Status != "failed" || run.Error == nil || run.Error.Code != "agent_failed" || run.Error.Description != "agent did not exit successfully" || run.ExitCode == nil || *run.ExitCode != 7 {
			t.Fatalf("run: %s, %v", out, err)
		}
		history, err := executeLoopWith(t, msg, "", "runs", "--job", "check", "--project", "a")
		if err != nil || !strings.Contains(history, strings.TrimSpace(out)) {
			t.Fatalf("failure missing from history: %s, %v", history, err)
		}
		if attempt == 1 {
			if run.Delivery == nil || run.Delivery.Outcome != "delivered" {
				t.Fatalf("delivery: %s", out)
			}
			a, err := mail.Read(run.Delivery.AssignmentID)
			if err != nil || a.Title != "Loop-jobb check feilet: agent_failed" || a.To != "b-plan" || a.From != "loop:check" || !slices.Equal(a.Refs, []string{"loop:a/check", "loop-run:" + run.ID}) || !strings.Contains(a.Text, run.Error.Code) || !strings.Contains(a.Text, run.Error.Description) || !strings.Contains(a.Text, run.ID) {
				t.Fatalf("message: %+v, %v", a, err)
			}
		} else if run.Delivery != nil {
			t.Fatalf("unexpected delivery on attempt %d: %s", attempt, out)
		}
		want := min(attempt, 1)
		list, err := mail.ListAll(assignment.Filter{})
		if err != nil || len(list.Items) != want || len(h.sent) != want {
			t.Fatalf("attempt %d: %+v, sent %v, %v", attempt, list, h.sent, err)
		}
	}
}

func TestLoopPlyCommandRunsInWorkspaceRoot(t *testing.T) {
	root := newAssignmentWorkspace(t)
	caller := filepath.Join(root, "b", "app")
	t.Chdir(caller)
	const job = `{"id":"cwd","title":"Cwd","enabled":true,"schedule":"0 3 * * *","type":"ply","args":["cwd"],"max_duration":"1m"}`
	if _, err := executeLoop(t, job, "job", "add", "--project", "a"); err != nil {
		t.Fatal(err)
	}

	probe := filepath.Join(t.TempDir(), "fake-ply")
	resultPath := filepath.Join(t.TempDir(), "cwd")
	t.Setenv("TEST_LOOP_CWD_FILE", resultPath)
	if err := os.WriteFile(probe, []byte("#!/bin/sh\npwd -P > \"$TEST_LOOP_CWD_FILE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c := newLoopCommand(systemAgentMessageDependencies(), systemStateDirectory, func() (string, error) { return probe, nil })
	c.SetArgs([]string{"run", "cwd", "--project", "a", "--trigger", "manual"})
	c.SetOut(io.Discard)
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != root {
		t.Fatalf("command directory = %q, want workspace root %q", strings.TrimSpace(string(got)), root)
	}
}

// The job that delivers waiting messages is a ply job: Ply runs its own
// binary with these args in the workspace root, where --pending covers every
// Project.
func TestLoopPlyJobRunsDeliverPending(t *testing.T) {
	root := newAssignmentWorkspace(t)
	const job = `{"id":"deliver-pending","title":"Lever ventende meldinger","enabled":true,"schedule":"*/15 * * * *","type":"ply","args":["agent","message","deliver","--pending"],"max_duration":"10m"}`
	if _, err := executeLoop(t, job, "job", "add", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(t.TempDir(), "fake-ply")
	resultPath := filepath.Join(t.TempDir(), "args")
	t.Setenv("TEST_LOOP_ARGS_FILE", resultPath)
	if err := os.WriteFile(probe, []byte("#!/bin/sh\n{ pwd -P; printf '%s\\n' \"$@\"; } > \"$TEST_LOOP_ARGS_FILE\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	c := newLoopCommand(systemAgentMessageDependencies(), systemStateDirectory, func() (string, error) { return probe, nil })
	c.SetArgs([]string{"run", "deliver-pending", "--project", "a", "--trigger", "schedule", "--format", "json"})
	var out bytes.Buffer
	c.SetOut(&out)
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	var run loop.Run
	if err := json.Unmarshal(out.Bytes(), &run); err != nil || run.Status != "ok" {
		t.Fatalf("run %s, %v", out.String(), err)
	}
	got, err := os.ReadFile(resultPath)
	if err != nil || string(got) != root+"\nagent\nmessage\ndeliver\n--pending\n" {
		t.Fatalf("command %q, %v", got, err)
	}
}

func TestLoopWakeCompaction(t *testing.T) {
	for _, tc := range []struct {
		name, context, history, outcome, skip string
		delivered                             string
		backlog, finish, still, pending, late bool
		delegate, busyTurn, neverIdle         bool
		choice, turnOff                       string
	}{
		{name: "backlog off still prepares", context: "40", choice: "backlog", outcome: "compact_prepared"},
		{name: "compact off skips finished preparation", context: "40", choice: "compact", history: "done", backlog: true},
		{name: "wake off while awaiting preparation", context: "40", turnOff: "wake", finish: true, skip: "wake_off"},
		{name: "compact off while awaiting preparation", context: "40", turnOff: "compact", finish: true, outcome: "compact_prepared"},
		{name: "prepared by wake", context: "40", backlog: true, outcome: "compact_prepared"},
		{name: "compact in the same round", context: "40", backlog: true, finish: true, outcome: "compacted"},
		{name: "compact when the turn that finished the preparation ends", context: "40", backlog: true, finish: true, busyTurn: true, outcome: "compacted"},
		{name: "compact at the deadline while the owner still works", context: "40", backlog: true, finish: true, busyTurn: true, neverIdle: true, skip: "compact_not_completed"},
		{name: "compact in the same round with a live delegate", context: "40", delegate: true, backlog: true, finish: true, outcome: "compacted"},
		{name: "low threshold after stillness", context: "20", still: true, outcome: "compact_prepared"},
		{name: "low threshold without stillness", context: "20", backlog: true},
		{name: "prior preparation pending", context: "10", history: "pending", backlog: true, skip: "compact_preparation_pending"},
		{name: "prior preparation done at low threshold", context: "20", history: "done", backlog: true, outcome: "compacted"},
		{name: "prior preparation done with unknown context", history: "done", backlog: true, outcome: "compacted"},
		{name: "self-compacted after preparation", context: "0", history: "done", backlog: true},
		{name: "compaction already logged", context: "40", history: "compacted", backlog: true},
		{name: "delivered item compacts below threshold", context: "10", delivered: "epic", backlog: true, finish: true, outcome: "compacted"},
		{name: "wake off during compaction", context: "40", backlog: true, turnOff: "wake", late: true, finish: true, outcome: "compacted", skip: "wake_off"},
		{name: "backlog off during preparation", context: "40", backlog: true, turnOff: "backlog", finish: true, outcome: "compacted", skip: "backlog_off"},
		{name: "work message done during preparation", context: "40", backlog: true, pending: true, finish: true, outcome: "compacted"},
		{name: "compacted without a queued item", context: "10", delivered: "epic", finish: true, outcome: "compacted", skip: "no_backlog_item"},
		{name: "delivered item without Epic", context: "10", delivered: "plain", backlog: true},
		{name: "delivered before the last compaction", context: "10", delivered: "before", history: "compacted", backlog: true},
		{name: "delivered after the last compaction", context: "10", delivered: "epic", history: "compacted", backlog: true, finish: true, outcome: "compacted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, h := compactWorld(t)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			if tc.choice != "" || tc.turnOff != "" {
				defineWakePlanner(t, root)
			}
			if tc.choice != "" {
				writePlannerOverrides(t, root, "b", `{"b-plan":["`+tc.choice+`"]}`)
			}
			if tc.backlog {
				addQueuedBacklogItem(t, "b-plan")
			}
			if tc.delegate {
				startDelegate(t, h, root, true)
			}
			var deliver func()
			if tc.delivered != "" {
				item := addBacklogItem(t, "b-plan", backlog.StatusOpen)
				if tc.delivered != "plain" {
					startLoopEpic(t, root, item)
				}
				deliver = func() {
					if _, err := backlog.Open(filepath.Join(root, "b", "data", "backlog")).SetStatus(item, backlog.StatusDone); err != nil {
						t.Fatal(err)
					}
					// Status changes and compaction attempts are timestamped to the second.
					time.Sleep(time.Second)
				}
			}
			store := eveningStore(t)
			synctest.Test(t, func(t *testing.T) {
				clock := time.Now
				if tc.delivered == "before" {
					deliver()
				}
				if tc.still {
					at := setEveningStatus(t, "claude:"+messageRecipientID, "w1:p2")
					time.Sleep(at.Add(30 * time.Minute).Sub(clock()))
				}
				if tc.history != "" {
					msg, err := store.AddMessage(eveningTitle, eveningText, []string{"b-app"}, nil, "b-plan", "loop:compact-evening-ply", eveningRef)
					if err != nil {
						t.Fatal(err)
					}
					if tc.history != "pending" {
						finishWakePreparation(t, store, msg.ID)
					}
					if tc.history == "compacted" {
						recordPriorEveningAttempt(t, h, clock(), agentmessage.OutcomeCompacted)
						h.sent, h.states = nil, []string{"working", "done"}
					}
					time.Sleep(time.Second)
				}
				if deliver != nil && tc.delivered != "before" {
					deliver()
				}
				var oldMessage string
				if tc.pending {
					msg, err := store.AddMessage(wakeMessageTitle, "Earlier work", []string{"b-app"}, nil, "b-plan", "loop:wake", "loop:a/wake")
					if err != nil {
						t.Fatal(err)
					}
					oldMessage = msg.ID
				}
				percent, err := strconv.Atoi(tc.context)
				if err == nil {
					recordTestClaudeContext(t, messageRecipientID, &percent, clock().Add(time.Nanosecond))
					time.Sleep(time.Nanosecond)
				} else {
					// The first relay observation arrives during /compact's
					// preflight, after the wake decision saw unknown context.
					h.onGet = func() {
						before := 40
						recordTestClaudeContext(t, messageRecipientID, &before, clock())
						h.onGet = nil
					}
				}
				h.afterCompact = func(percent int) {
					recordTestClaudeContext(t, messageRecipientID, &percent, clock())
					if tc.late {
						writePlannerOverrides(t, root, "b", `{"b-plan":["`+tc.turnOff+`"]}`)
					}
				}
				preparationDone, turnEnded := false, !tc.busyTurn
				sleep := func(delay time.Duration) {
					if preparationDone && !turnEnded && !tc.neverIdle {
						h.agents[0].Status, h.states, turnEnded = "done", h.states[1:], true
					}
					if tc.finish && !preparationDone {
						list, err := store.ListAll(assignment.Filter{View: assignment.ViewAvailable, Refs: []string{eveningRef}})
						if err != nil || len(list.Items) != 1 || len(h.sent) != 1 {
							t.Fatalf("first poll: unfinished preparations %+v, prompts %q, error %v", list.Items, h.sent, err)
						}
						finishWakePreparation(t, store, list.Items[0].ID)
						if oldMessage != "" {
							finishWakePreparation(t, store, oldMessage)
						}
						if tc.turnOff != "" && !tc.late {
							writePlannerOverrides(t, root, "b", `{"b-plan":["`+tc.turnOff+`"]}`)
						}
						preparationDone = true
						h.states = append([]string{"done", "done"}, h.states...)
						if tc.busyTurn {
							h.agents[0].Status, h.states = "working", append([]string{"working"}, h.states...)
						}
						if tc.neverIdle {
							h.onList = func() { time.Sleep(4 * time.Second) }
						}
					}
					time.Sleep(delay)
				}
				ws := workspace.SystemDependencies()
				d := agentMessageDependencies{
					register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: ws, herdr: h, now: clock},
					herdr:    h, now: clock, sleep: sleep, machine: idleMachine,
				}
				if _, err := executeLoopWith(t, d, wakeJobInput, "job", "add", "--project", "a"); err != nil {
					t.Fatal(err)
				}
				project, err := resolveAssignmentProject(ws, "a")
				if err != nil {
					t.Fatal(err)
				}
				runs, err := loop.Open("a", project.Data())
				if err != nil {
					t.Fatal(err)
				}
				start := clock()
				runs = runs.WithWake(d.wake(io.Discard))
				receipt, err := runs.Run(t.Context(), "wake", "schedule")
				history, readErr := runs.Runs("wake", 1)
				if readErr != nil || len(history) != 1 || history[0].ID != receipt.ID {
					t.Fatalf("run %s missing from history: %+v, %v", receipt.ID, history, readErr)
				}
				body, marshalErr := json.Marshal(history[0])
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				out := string(body)
				t.Log(out)
				var run struct {
					loop.Run
					Outcome string `json:"outcome"`
				}
				decodeAssignmentJSON(t, out, &run)
				if tc.skip != "" {
					wantPrompts := 0
					if tc.turnOff != "" || tc.neverIdle {
						wantPrompts = 1
					}
					if tc.outcome == "compacted" {
						wantPrompts = 2
					}
					if err == nil || run.Status != loop.Skipped || run.Outcome != tc.outcome || run.Error == nil || run.Error.Code != tc.skip || len(h.sent) != wantPrompts {
						t.Fatalf("run = %s, %v, prompts %q", out, err, h.sent)
					}
					if tc.neverIdle && run.Error.Description != "not_compacted recipient_working" {
						t.Fatalf("description %q", run.Error.Description)
					}
					return
				}
				if err != nil || run.Status != loop.OK || run.Outcome != tc.outcome || tc.outcome == "compact_prepared" && run.Result != nil {
					t.Fatalf("run = %s, %v, want ok %q", out, err, tc.outcome)
				}
				switch tc.outcome {
				case "":
					if tc.history == "done" {
						log := compactLogJSON(t, h, root, "--project", "b")
						if len(log.Attempts) != 0 || len(log.Invalid) != 0 || len(h.sent) != 1 || h.sent[0] == "/compact" || run.Delivery == nil || run.Delivery.Outcome != agentmessage.OutcomeDelivered {
							t.Fatalf("compaction log %+v, prompts %q, backlog delivery %+v", log, h.sent, run.Delivery)
						}
					}
				case "compacted":
					log := compactLogJSON(t, h, root, "--project", "b")
					last := log.Attempts[len(log.Attempts)-1]
					if last.Outcome != agentmessage.OutcomeCompacted || last.RequestedBy != "loop:wake" || last.LoopRunID != run.ID || len(h.sent) < 2 || h.sent[len(h.sent)-2] != "/compact" || tc.busyTurn && len(log.Attempts) != 1 {
						t.Fatalf("compaction log %+v, prompts %q", log, h.sent)
					}
					if run.Delivery == nil || run.Delivery.Outcome != agentmessage.OutcomeDelivered || run.Result == nil || len(run.Result.BacklogItems) != 1 {
						t.Fatalf("backlog delivery %+v, result %+v", run.Delivery, run.Result)
					}
				case "compact_prepared":
					if elapsed := clock().Sub(start); (tc.turnOff == "" && elapsed != 4*time.Minute) || len(h.sent) != 1 {
						t.Fatalf("elapsed %s, prompts %q", elapsed, h.sent)
					}
				}
				list, err := store.ListAll(assignment.Filter{View: assignment.ViewAll})
				if err != nil {
					t.Fatal(err)
				}
				var titles []string
				for _, item := range list.Items {
					titles = append(titles, item.Title)
				}
				want := []string{eveningTitle}
				if tc.history != "" && tc.outcome == "compacted" && tc.delivered != "" {
					want = append(want, eveningTitle)
				}
				if tc.outcome == "compacted" {
					want = append(want, wakeMessageTitle)
				}
				if tc.pending {
					want = append([]string{wakeMessageTitle}, want...)
				}
				if tc.outcome == "" {
					want = []string{wakeMessageTitle}
					if tc.history != "" {
						want = append([]string{eveningTitle}, want...)
					}
				}
				if !slices.Equal(titles, want) {
					t.Fatalf("message titles %q, want %q", titles, want)
				}
				if tc.outcome == "compact_prepared" && tc.turnOff == "" {
					next, err := runs.Run(t.Context(), "wake", "schedule")
					if err == nil || next.Status != loop.Skipped || next.Error == nil || next.Error.Code != "compact_preparation_pending" || len(h.sent) != 1 {
						t.Fatalf("next run = %+v, %v, prompts %q", next, err, h.sent)
					}
				}
			})
		})
	}
}

func finishWakePreparation(t *testing.T, store assignment.Store, id string) {
	t.Helper()
	taken, err := store.Take(id, 0, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Done(id, taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
}

func assertWakeRequested(t *testing.T, project string, want bool) {
	t.Helper()
	out, err := executeLoop(t, "", "job", "show", "wake", "--project", project)
	var job loop.Job
	if err != nil || json.Unmarshal([]byte(out), &job) != nil || (job.RequestedRunAt != nil) != want {
		t.Fatalf("wake request in %s: want %t, got %s, %v", project, want, out, err)
	}
}

func TestLoopWorktreeRequestsWake(t *testing.T) {
	f := newLoopWorktreeFixture(t)
	for _, project := range []string{"a", "b"} {
		if out, err := executeLoop(t, wakeJobInput, "job", "add", "--project", project); err != nil {
			t.Fatalf("add wake: %s, %v", out, err)
		}
	}
	if out, err := executeLoop(t, f.job(t, func(job map[string]any) { job["owner"] = "b-plan" }), "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add worktree job: %s, %v", out, err)
	}
	if run := f.run(t, "none", ""); run.Worktree == nil || !run.Worktree.Discarded {
		t.Fatalf("want discarded Epic: %+v", run.Worktree)
	}
	assertWakeRequested(t, "a", false)
	f.run(t, "commit", "")
	assertWakeRequested(t, "a", true)
	assertWakeRequested(t, "b", false)
}

func TestLoopWakeForPendingEpic(t *testing.T) {
	f := newLoopWorktreeFixture(t)
	registerPost(t, agentregister.Record{
		Actor: "claude:" + messageRecipientID, Name: "b-plan", Project: "a", Repo: "a-app", Cwd: f.repo,
	})
	recipient := herdrAgent("claude", messageRecipientID, "w1:p2", "w1:t2", f.root)
	recipient.Status = "idle"
	h := &fakeMessageHerdr{screen: messageFieldEmpty}
	h.agents = append(h.agents, recipient)
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "Planner"}}
	d := messageDependencies(h, workspace.SystemDependenciesAt(f.root))
	d.machine = idleMachine
	for _, project := range []string{"a", "b"} {
		if out, err := executeLoop(t, wakeJobInput, "job", "add", "--project", project); err != nil {
			t.Fatalf("add wake: %s, %v", out, err)
		}
	}
	if out, err := executeLoop(t, f.job(t, func(job map[string]any) { job["owner"] = "b-plan" }), "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add worktree job: %s, %v", out, err)
	}
	w := f.run(t, "commit", "").Worktree
	runWake := func(project, skip string) loop.Run {
		t.Helper()
		out, err := executeLoopWith(t, d, "", "run", "wake", "--trigger", "schedule", "--project", project)
		var run loop.Run
		if json.Unmarshal([]byte(out), &run) != nil || (err == nil) != (skip == "") || skip != "" && (run.Error == nil || run.Error.Code != skip) {
			t.Fatalf("wake in %s: %s, %v", project, out, err)
		}
		return run
	}
	runWake("b", loop.NoBacklogItem)
	editFolderAgentDefinitions(t, f.root, func(d *workspacedef.Definitions) {
		d.Projects[0].Agents = []workspacedef.Agent{plannerDefinition("b-plan", "a-app", true)}
	})
	writePlannerOverrides(t, f.root, "a", `{"b-plan":["wake"]}`)
	if run := runWake("a", "wake_off"); run.Delivery != nil || len(h.sent) != 0 {
		t.Fatalf("wake disabled: %+v, prompts %q", run, h.sent)
	}
	writePlannerOverrides(t, f.root, "a", `{"b-plan":["backlog"]}`)
	wake := runWake("a", "")
	if wake.Delivery == nil || wake.Delivery.Outcome != agentmessage.OutcomeDelivered || wake.Result != nil {
		t.Fatalf("delivery: %+v, result %+v", wake.Delivery, wake.Result)
	}
	store := assignment.Open(filepath.Join(f.root, "a", "data", "assignments"))
	msg, err := store.Read(wake.Delivery.AssignmentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{w.Epic, "sweep", "ply workspace epic integrate", "ply workspace epic discard", "--apply"} {
		if !strings.Contains(msg.Text, part) {
			t.Errorf("text missing %q: %s", part, msg.Text)
		}
	}
}

func TestPendingEpicWakeIncludesReviewInputs(t *testing.T) {
	f := newLoopWorktreeFixture(t)
	registerPost(t, agentregister.Record{
		Actor: "claude:" + messageRecipientID, Name: "b-plan", Project: "a", Repo: "a-app", Cwd: f.repo,
	})
	recipient := herdrAgent("claude", messageRecipientID, "w1:p2", "w1:t2", f.root)
	recipient.Status = "idle"
	h := &fakeMessageHerdr{screen: messageFieldEmpty}
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "Planner"}}
	h.agents = append(h.agents, recipient)
	d := messageDependencies(h, workspace.SystemDependenciesAt(f.root))
	d.machine = idleMachine
	if out, err := executeLoop(t, wakeJobInput, "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add wake: %s, %v", out, err)
	}
	if out, err := executeLoop(t, f.job(t, func(job map[string]any) { job["owner"] = "b-plan" }), "job", "add", "--project", "a"); err != nil {
		t.Fatalf("add worktree job: %s, %v", out, err)
	}
	w := f.run(t, "commit", "").Worktree
	out, err := executeLoopWith(t, d, "", "run", "wake", "--trigger", "schedule", "--project", "a")
	var wake loop.Run
	if err != nil || json.Unmarshal([]byte(out), &wake) != nil || wake.Delivery == nil {
		t.Fatalf("wake: %s, %v", out, err)
	}
	msg, err := assignment.Open(filepath.Join(f.root, "a", "data", "assignments")).Read(wake.Delivery.AssignmentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{w.Repo, w.BaseRef, w.BaseOID, *w.HeadOID, "forhåndsvisningen"} {
		if !strings.Contains(msg.Text, part) {
			t.Errorf("text missing %q: %s", part, msg.Text)
		}
	}
}

func TestHeadlessRunRetiresTheSessionItRegistered(t *testing.T) {
	if os.Getenv("PLY_TEST_LOOP_HELLO") == "1" {
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		agentHelloJSON(t, &fakeAgentHerdr{}, cwd, "--project", "a", "--name", "worker", "--role", "night-job")
		return
	}
	root := newAssignmentWorkspace(t)
	dir := registerSession(t, "", "runner-session")
	cwd := filepath.Join(root, "a", "app")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLY_TEST_LOOP_BINARY", exe)
	t.Setenv("PLY_TEST_LOOP_HELLO", "1")
	t.Setenv("PATH", cwd)
	const script = `#!/bin/sh
export CLAUDE_CODE_SESSION_ID=job-session
"$PLY_TEST_LOOP_BINARY" -test.run '^TestHeadlessRunRetiresTheSessionItRegistered$' >&2 || exit 1
printf '%s\n' '{"result":"{\"kind\":\"PlyLoopResult@1\",\"schema_version\":1,\"backlog_items\":[],\"since\":null}"}'
`
	if err := os.WriteFile(filepath.Join(cwd, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "prompt"), []byte("work"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = projectLoopStore(t).Add(loop.Job{ID: "sweep", Title: "Sweep", Enabled: true, Schedule: "0 3 * * *", Provider: "claude", CWD: cwd, PromptFile: "prompt", MaxDuration: "1m"})
	if err != nil {
		t.Fatal(err)
	}
	d := messageDependencies(&fakeMessageHerdr{}, workspace.SystemDependenciesAt(root))
	out, err := executeLoopWith(t, d, "", "run", "sweep", "--trigger", "manual", "--project", "a")
	if err != nil {
		t.Fatalf("run: %s, %v", out, err)
	}
	store := agentregister.Open(dir, time.Now)
	if _, found, err := store.Find("claude:job-session"); err != nil || found {
		t.Fatalf("headless session after run: found=%t, %v", found, err)
	}
}

func plannerDefinition(name, repo string, enabled bool) workspacedef.Agent {
	return workspacedef.Agent{Name: name, Repo: repo, Role: "planner", Work: "expert", Enabled: enabled, Read: []string{}}
}

func defineWakePlanner(t *testing.T, root string) {
	t.Helper()
	editFolderAgentDefinitions(t, root, func(d *workspacedef.Definitions) {
		d.Projects[1].Agents = []workspacedef.Agent{plannerDefinition("b-plan", "b-app", true)}
	})
}

func writePlannerOverrides(t *testing.T, root, project, off string) {
	t.Helper()
	dir := filepath.Join(root, project, "data", "loop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"kind":"PlyLoopPlanners@1","schema_version":1,"off":` + off + `,"future":{"keep":true}}`
	if err := os.WriteFile(filepath.Join(dir, "planners.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoopPlannerChoices(t *testing.T) {
	root := newAssignmentWorkspace(t)
	editFolderAgentDefinitions(t, root, func(d *workspacedef.Definitions) {
		d.Projects[0].Agents = []workspacedef.Agent{plannerDefinition("later", "a-lib", false), plannerDefinition("shared", "a-app", true)}
		d.Projects[1].Agents = []workspacedef.Agent{plannerDefinition("shared", "b-app", false)}
	})
	run := func(args ...string) string {
		t.Helper()
		out, err := executeLoop(t, "", append([]string{"planner"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v, %s", args, err, out)
		}
		return out
	}
	type row struct {
		Project, Name          string
		Wake, Backlog, Compact bool
	}
	want := []row{{"a", "later", true, true, true}, {"a", "shared", true, true, true}, {"b", "shared", true, true, true}}
	checkList := func(want []row, args ...string) {
		t.Helper()
		var list struct {
			Kind          string
			SchemaVersion int `json:"schema_version"`
			Planners      []row
		}
		decodeAssignmentJSON(t, run(append([]string{"list"}, args...)...), &list)
		if list.Kind != "PlyLoopPlannerList@1" || list.SchemaVersion != 1 || !slices.Equal(list.Planners, want) {
			t.Fatalf("list = %+v, want %v", list, want)
		}
	}
	checkList(want)
	checkList(want, "--project", "b", "--project", "a")
	if _, err := executeLoop(t, "", "planner", "set", "shared", "wake", "off"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("ambiguous set: %v", err)
	}
	for _, args := range [][]string{{"shared", "wake", "off", "--project", "b"}, {"later", "compact", "off"}, {"shared", "backlog", "off", "--project", "b"}} {
		run(append([]string{"set"}, args...)...)
	}
	want[0].Compact, want[2].Wake, want[2].Backlog = false, false, false
	checkList(want)
	checkList(want[2:], "--project", "b")
	var got row
	decodeAssignmentJSON(t, run("set", "shared", "wake", "on", "--project", "b"), &got)
	want[2].Wake = true
	if got != want[2] {
		t.Fatalf("set = %+v, want %+v", got, want[2])
	}
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	store, err := loop.Open("b", project.Data())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.EnsurePlannerWake("shared"); err != nil {
		t.Fatal(err)
	}
	checkList(want)
}

func TestWakePlannerChoicesUseTheOwnersProject(t *testing.T) {
	for _, choice := range []string{"wake", "backlog", "compact"} {
		t.Run(choice, func(t *testing.T) {
			root, h := compactWorld(t)
			defineWakePlanner(t, root)
			writePlannerOverrides(t, root, "b", `{"b-plan":["`+choice+`"]}`)
			addQueuedBacklogItem(t, "b-plan")
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			percent := 40
			if choice == "backlog" {
				percent = 10
			}
			recordTestClaudeContext(t, messageRecipientID, &percent, registerNow)
			d := agentMessageDependencies{
				register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: h, now: func() time.Time { return registerNow }},
				herdr:    h, now: func() time.Time { return registerNow }, machine: idleMachine,
				sleep: func(time.Duration) { t.Fatal("unexpected wait for preparation") },
			}
			if choice == "wake" {
				d.register.herdr = &fakeAgentHerdr{listErr: errors.New("Herdr should not be queried")}
			}
			if _, err := executeLoopWith(t, d, wakeJobInput, "job", "add", "--project", "a"); err != nil {
				t.Fatal(err)
			}
			if choice == "backlog" {
				project, err := resolveAssignmentProject(workspace.SystemDependencies(), "a")
				if err != nil {
					t.Fatal(err)
				}
				store, err := loop.Open("a", project.Data())
				if err != nil {
					t.Fatal(err)
				}
				if err := store.RequestWake("b-plan"); err != nil {
					t.Fatal(err)
				}
				assertWakeRequested(t, "a", true)
			}
			out, err := executeLoopWith(t, d, "", "run", "wake", "--trigger", "schedule", "--project", "a")
			var run loop.Run
			decodeAssignmentJSON(t, out, &run)
			if choice == "compact" {
				if err != nil || run.Result == nil || len(run.Result.BacklogItems) != 1 || len(h.sent) != 1 {
					t.Fatalf("want one backlog delivery, got %s, %v, %q", out, err, h.sent)
				}
			} else if run.Error == nil || run.Error.Code != choice+"_off" || run.Wake == nil || run.Wake.ConsecutiveSkips != 0 || run.Delivery != nil || len(h.sent) != 0 {
				t.Fatalf("want %s_off without delivery or skip streak, got %s, %v, %q", choice, out, err, h.sent)
			}
		})
	}
}
