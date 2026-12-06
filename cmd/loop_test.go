package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func executeLoop(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newLoopCommand(workspace.SystemDependencies())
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
	out, err = runDataUsage(t, root, "usage", "--project", "a", "--format", "json")
	var usage usageReport
	if err != nil || json.Unmarshal([]byte(out), &usage) != nil ||
		len(usage.Items) != 1 || usage.Items[0].Category != "loop" {
		t.Fatalf("data usage: %v, %s", err, out)
	}
}

// Only plyloop passes --heartbeat; a plain list reads the last one and writes nothing.
func TestLoopJobListRecordsHeartbeatOnlyWhenAsked(t *testing.T) {
	newAssignmentWorkspace(t)
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	file := filepath.Join(state, "ply", "loop-heartbeat.json")

	var list struct {
		Heartbeat *struct {
			At  time.Time `json:"at"`
			PID *int      `json:"pid"`
		} `json:"heartbeat"`
	}
	out, err := executeLoop(t, "", "job", "list")
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat != nil || !strings.Contains(out, `"heartbeat":null`) {
		t.Fatalf("plain list before any heartbeat: %v, %s", err, out)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("plain list wrote the heartbeat: %v", err)
	}

	before := time.Now().UTC().Truncate(time.Second)
	out, err = executeLoop(t, "", "job", "list", "--heartbeat")
	if err != nil || json.Unmarshal([]byte(out), &list) != nil || list.Heartbeat == nil {
		t.Fatalf("heartbeat list: %v, %s", err, out)
	}
	if list.Heartbeat.At.Before(before) || list.Heartbeat.PID == nil || *list.Heartbeat.PID != os.Getppid() {
		t.Fatalf("heartbeat %+v, want at >= %s and the caller's pid %d", list.Heartbeat, before, os.Getppid())
	}
	recorded := *list.Heartbeat

	out, err = executeLoop(t, "", "job", "list")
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

// The Epic ID is taken when it is registered in any state, or its branch or
// path exists. An archived Epic is never reused.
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
