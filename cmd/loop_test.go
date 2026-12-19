package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func executeLoop(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	return executeLoopWith(t, systemAgentMessageDependencies(), stdin, args...)
}

func executeLoopWith(t *testing.T, messages agentMessageDependencies, stdin string, args ...string) (string, error) {
	t.Helper()
	command := newLoopCommand(messages)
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

const wakeJobInput = `{"id":"wake","type":"wake","owner":"b-plan","title":"Wake up","text":"Check the backlog","enabled":true,"schedule":"0 * * * *"}`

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
		{"taken", "skipped", "assignment_taken"},
		{"taken by name", "skipped", "assignment_taken"},
		{"question", "skipped", "question_waiting"}, {"pending message", "skipped", "message_pending"},
		{"input occupied", "failed", "input_has_text"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			root, h := messageWorld(t)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			actor := "claude:" + messageRecipientID
			reg := agentRegisterDependencies{workspace: workspace.SystemDependencies(), herdr: h, now: time.Now}
			msg := agentMessageDependencies{register: reg, herdr: h, now: time.Now, sleep: time.Sleep}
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
			case "taken", "taken by name":
				a, err := store.Add("Task", "Work", []string{"b-app"}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if tc.scenario == "taken by name" {
					actor = "b-plan"
				}
				if _, err = store.Take(a.ID, 0, actor); err != nil {
					t.Fatal(err)
				}
			case "question":
				askAgentQuestion(t, root, "b", "claude", messageRecipientID)
			case "pending message":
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
			history, err := executeLoopWith(t, msg, "", "runs", "--job", "wake", "--project", "a")
			if err != nil || !strings.Contains(history, strings.TrimSpace(out)) {
				t.Fatalf("history = %s, %v", history, err)
			}
			list, err := store.List()
			if err != nil {
				t.Fatal(err)
			}
			if tc.status == "skipped" {
				n := 0
				if tc.scenario == "pending message" || tc.scenario == "taken" || tc.scenario == "taken by name" {
					n = 1
				}
				if run.Delivery != nil || len(h.sent) != 0 || len(list.Items) != n {
					t.Fatalf("skipped run sent a message: %s, %+v", out, list.Items)
				}
				return
			}
			if run.Delivery == nil || len(list.Items) != 1 {
				t.Fatalf("delivery = %s, assignments %+v", out, list.Items)
			}
			a, err := store.Read(run.Delivery.AssignmentID)
			if err != nil || a.From != "loop:wake" || a.To != "b-plan" || a.Title != "Wake up" || a.Text != "Check the backlog" || !slices.Equal(a.Refs, []string{"loop:a/wake", "loop-run:" + run.ID}) {
				t.Fatalf("message = %+v, %v", a, err)
			}
			attempts, err := agentmessage.Log(dir, a.ID)
			if err != nil || len(attempts) != 1 || run.Delivery.Outcome != attempts[0].Outcome || run.Delivery.Reason != tc.code {
				t.Fatalf("attempts = %+v, %s, %v", attempts, out, err)
			}
			if tc.status == "ok" && (len(h.sent) != 1 || run.Delivery.Outcome != "delivered") || tc.status == "failed" && (len(h.sent) != 0 || run.Delivery.Outcome != "not_delivered") {
				t.Fatalf("sent %v, %s", h.sent, out)
			}
		})
	}
}

func TestLoopWakeStatus(t *testing.T) {
	for _, tc := range []struct {
		state   string
		elapsed time.Duration
		want    string
	}{
		{"needs_answer", 0, "needs_answer"},
		{"waiting_background", 0, "waiting_background"},
		{"done", 30*time.Minute - time.Second, "owner_recently_active"},
		{"needs_answer", 30 * time.Minute, ""},
	} {
		t.Run(tc.state+"/"+tc.elapsed.String(), func(t *testing.T) {
			root, h := messageWorld(t)
			h.agents[0].Status = "done"
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			ws := workspace.SystemDependencies()
			messages := agentMessageDependencies{register: agentRegisterDependencies{workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep}
			if _, err := executeLoopWith(t, messages, wakeJobInput, "job", "add", "--project", "a"); err != nil {
				t.Fatal(err)
			}
			project, err := resolveAssignmentProject(ws, "a")
			if err != nil {
				t.Fatal(err)
			}
			store, err := loop.Open("a", project.Data())
			if err != nil {
				t.Fatal(err)
			}
			store = store.WithWake(messages.wake(io.Discard))
			synctest.Test(t, func(t *testing.T) {
				if _, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", "claude:"+messageRecipientID, "--pane", "w1:p2", "--state", tc.state, "--for", "1m"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(tc.elapsed)
				run, err := store.Run(t.Context(), "wake", "schedule")
				if tc.want == "" {
					if err != nil || run.Status != loop.OK || len(h.sent) != 1 {
						t.Fatalf("expired post at 30 minutes: %+v, %v", run, err)
					}
				} else if err == nil || run.Status != loop.Skipped || run.Error.Code != tc.want || len(h.sent) != 0 {
					t.Fatalf("run = %+v, %v, want skipped %s", run, err, tc.want)
				}
			})
		})
	}
}

func TestLoopWakeMessageContent(t *testing.T) {
	newAssignmentWorkspace(t)
	for _, tc := range []struct{ field, value string }{
		{"title", "two\nlines"}, {"title", "a\tb"}, {"title", strings.Repeat("a", 201)},
		{"text", strings.Repeat("ø", 32769)},
	} {
		t.Run(tc.field, func(t *testing.T) {
			var job map[string]any
			if err := json.Unmarshal([]byte(wakeJobInput), &job); err != nil {
				t.Fatal(err)
			}
			job[tc.field] = tc.value
			body, err := json.Marshal(job)
			if err != nil {
				t.Fatal(err)
			}
			out, err := executeLoop(t, string(body), "job", "add", "--project", "a")
			if err == nil || !strings.Contains(out, `"code":"job_invalid"`) {
				t.Fatalf("invalid %s: %s, %v", tc.field, out, err)
			}
		})
	}
}

func TestWakeEscalationAndFlags(t *testing.T) {
	for _, scenario := range []string{"delivered", "not delivered", "unknown", "offline"} {
		t.Run(scenario, func(t *testing.T) {
			root, h := messageWorld(t)
			t.Setenv("CLAUDE_CODE_SESSION_ID", "")
			ws := workspace.SystemDependencies()
			d := agentMessageDependencies{register: agentRegisterDependencies{workspace: ws, herdr: h, now: time.Now}, herdr: h, now: time.Now, sleep: time.Sleep}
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
				busy := func() {
					t.Helper()
					if _, err := runAgentStatus(t, root, "set", "--project", "b", "--actor", "claude:"+messageRecipientID, "--pane", "w1:p2", "--state", "waiting_background", "--for", "4h"); err != nil {
						t.Fatal(err)
					}
				}
				busy()
				run := func(status loop.Status, code string) loop.Run {
					t.Helper()
					r, err := store.Run(t.Context(), "wake", "schedule")
					if r.Status != status || (err == nil) != (status == loop.OK) || code != "" && (r.Error == nil || r.Error.Code != code) {
						t.Fatalf("run = %+v, %v, want %s %s", r, err, status, code)
					}
					return r
				}
				check := func(r loop.Run, n int, first, last *time.Time, reasons ...string) {
					t.Helper()
					body, err := json.Marshal(r)
					if err != nil {
						t.Fatal(err)
					}
					var receipt struct{ Wake json.RawMessage }
					if err := json.Unmarshal(body, &receipt); err != nil {
						t.Fatal(err)
					}
					var state struct {
						Skips int        `json:"consecutive_skips"`
						First *time.Time `json:"first_skipped_at"`
						Last  *time.Time `json:"last_escalated_at"`
						Flags []string   `json:"flag_reasons"`
					}
					if err := json.Unmarshal(receipt.Wake, &state); err != nil || state.Skips != n || !reflect.DeepEqual(state.First, first) || !reflect.DeepEqual(state.Last, last) || state.Flags == nil || !slices.Equal(state.Flags, reasons) {
						t.Fatalf("wake = %s, want count %d first %v last %v reasons %v", receipt.Wake, n, first, last, reasons)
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
				first := time.Now().UTC()
				check(run(loop.Skipped, "waiting_background"), 1, &first, nil)
				time.Sleep(time.Hour - time.Second)
				check(run(loop.Skipped, "waiting_background"), 2, &first, nil)
				time.Sleep(time.Second)
				escalated := time.Now().UTC()
				wantMessages := 1
				switch scenario {
				case "offline":
					wantMessages = 0
					h.agents = nil
					check(run(loop.Skipped, "owner_not_running"), 3, &first, nil, "skipped_for_hour")
				case "not delivered", "unknown":
					code := "input_has_text"
					if scenario == "unknown" {
						h.agents[0].Status = "working"
						code = "not_in_queue"
					} else {
						h.screen = messageFieldTyped
					}
					failed := run(loop.Failed, code)
					h.agents[0].Status = "idle"
					h.screen = messageFieldEmpty
					check(failed, 0, nil, &escalated, "delivery_failed")
					time.Sleep(time.Second)
					again := time.Now().UTC()
					check(run(loop.Skipped, "waiting_background"), 1, &again, &escalated, "delivery_failed")
					time.Sleep(time.Hour)
					check(run(loop.Skipped, "message_pending"), 2, &again, &escalated, "skipped_for_hour", "delivery_failed")
					held, err := mail.Take(failed.Delivery.AssignmentID, 0, "b-plan")
					if err != nil {
						t.Fatal(err)
					}
					if _, err = mail.Done(failed.Delivery.AssignmentID, held.Holder.Claim); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Second)
					next := time.Now().UTC()
					check(run(loop.OK, ""), 0, nil, &next)
					wantMessages = 2
				case "delivered":
					ok := run(loop.OK, "")
					check(ok, 0, nil, &escalated)
					busy()
					time.Sleep(time.Second)
					again := time.Now().UTC()
					check(run(loop.Skipped, "waiting_background"), 1, &again, &escalated)
					time.Sleep(time.Hour)
					check(run(loop.Skipped, "message_pending"), 2, &again, &escalated, "skipped_for_hour", "message_not_taken")
					if _, err := mail.Take(ok.Delivery.AssignmentID, 0, "b-plan"); err != nil {
						t.Fatal(err)
					}
					time.Sleep(time.Second)
					check(run(loop.Skipped, "message_pending"), 3, &again, &escalated, "skipped_for_hour")
				}
				list, err := mail.List()
				if err != nil || len(list.Items) != wantMessages {
					t.Fatalf("assignments = %+v, %v", list, err)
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
