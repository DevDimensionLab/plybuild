package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// ignoreBuildDir makes dir a Git repo of its own whose .gitignore holds the
// line .build/. Directories below dir are ignored through it as well.
func ignoreBuildDir(t *testing.T, dir string) {
	t.Helper()
	gitInit(t, dir)
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func gitInit(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
}

// testHerdrSocket is the Herdr socket of a test process; nothing opens it.
const testHerdrSocket = "/herdr/test.sock"

// fakePaneHerdr is a herdr on PATH that answers only pane list.
type fakePaneHerdr struct{ dir string }

// paneHerdr puts a fake herdr first on PATH, makes testHerdrSocket this
// process' Herdr socket and lets pane list answer with no panes.
func paneHerdr(t *testing.T) fakePaneHerdr {
	t.Helper()
	h := fakePaneHerdr{dir: t.TempDir()}
	script := "#!/bin/sh\necho \"$*\" >> " + h.dir + "/calls\n[ \"$1 $2\" = \"pane list\" ] || exit 1\n" +
		"if [ -f " + h.dir + "/hold ]; then : > " + h.dir + "/entered; while [ -f " + h.dir + "/hold ]; do sleep 0.01; done; fi\n" +
		"cat " + h.dir + "/panes\n"
	if err := os.WriteFile(filepath.Join(h.dir, "herdr"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", h.dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HERDR_SOCKET_PATH", testHerdrSocket)
	t.Setenv("HERDR_PANE_ID", "")
	h.panes(t)
	return h
}

// panes sets the answer of pane list; each pane is "pane_id=terminal_id".
func (h fakePaneHerdr) panes(t *testing.T, panes ...string) {
	t.Helper()
	list := []map[string]string{}
	for _, pane := range panes {
		id, terminal, _ := strings.Cut(pane, "=")
		list = append(list, map[string]string{"pane_id": id, "terminal_id": terminal})
	}
	raw, err := json.Marshal(map[string]any{"result": map[string]any{"panes": list}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(h.dir, "panes"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// offline makes pane list fail.
func (h fakePaneHerdr) offline(t *testing.T) {
	t.Helper()
	if err := os.Remove(filepath.Join(h.dir, "panes")); err != nil {
		t.Fatal(err)
	}
}

// calls is every command line the fake herdr got.
func (h fakePaneHerdr) calls() string {
	raw, _ := os.ReadFile(filepath.Join(h.dir, "calls"))
	return string(raw)
}

func agentTempIDOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:8]
}

// wantAgentBuildEnv is the write-location environment of an agent in the
// physical directory cwd, started with key in the workspace of the physical
// root. An empty root or cwd leaves out the part that is set from it.
func wantAgentBuildEnv(root, cwd, key string) []string {
	var env, ceiling []string
	if root != "" {
		tmp := filepath.Join(root, ".build", "tmp", agentTempIDOf(key))
		env = append(env, "TMPDIR="+tmp, "GOTMPDIR="+tmp, "CLAUDE_CODE_TMPDIR="+tmp)
		ceiling = append(ceiling, filepath.Join(root, ".build", "tmp"))
	}
	if cwd != "" {
		env = append(env, "GOCACHE="+filepath.Join(cwd, ".build", "go-build"))
	}
	if ceiling == nil {
		return env
	}
	return append(env, "GIT_CEILING_DIRECTORIES="+strings.Join(ceiling, string(os.PathListSeparator)))
}

func physicalTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// agentTempFixture is a workspace root that ignores .build/, with the working
// directory a/app in it, and a fake Herdr without panes. It returns the root,
// the working directory and <root>/.build/tmp.
func agentTempFixture(t *testing.T) (root, cwd, tmp string, herdr fakePaneHerdr) {
	t.Helper()
	root = physicalTempDir(t)
	ignoreBuildDir(t, root)
	cwd = filepath.Join(root, "a", "app")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	return root, cwd, filepath.Join(root, ".build", "tmp"), paneHerdr(t)
}

// leaveAgentTemp writes the temp dir id with one file in it, and its marker
// when raw is not empty.
func leaveAgentTemp(t *testing.T, tmp, id, raw string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(tmp, id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, id, "left"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if raw != "" {
		if err := os.WriteFile(filepath.Join(tmp, id+".json"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func agentTempMarkerJSON(terminal, socket, agent string) string {
	raw, _ := json.Marshal(agentTempMarker{Terminal: terminal, HerdrSocket: socket, Agent: agent})
	return string(raw)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Claude Code's temp goes with TMPDIR to the agent's own dir under the
// workspace root: a Claude session that writes after its worktree was removed
// (integrate) must not create the worktree dir again.
func TestAgentBuildEnvPutsTempUnderTheWorkspaceRootAndTheBuildCacheInCwd(t *testing.T) {
	root, cwd, tmp, _ := agentTempFixture(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	// The caller's own ceiling is not carried over: a new tab does not inherit
	// the caller's environment, and the start input must not depend on the caller.
	t.Setenv("GIT_CEILING_DIRECTORIES", physicalTempDir(t))
	var stderr bytes.Buffer
	got, _ := agentBuildEnv(filepath.Join(link, "a", "app"), link, "agent-start:planner", "", &stderr)
	own := filepath.Join(tmp, agentTempIDOf("agent-start:planner"))
	want := []string{"TMPDIR=" + own, "GOTMPDIR=" + own, "CLAUDE_CODE_TMPDIR=" + own, "GOCACHE=" + filepath.Join(cwd, ".build", "go-build"),
		"GIT_CEILING_DIRECTORIES=" + tmp}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(want, wantAgentBuildEnv(root, cwd, "agent-start:planner")) || stderr.Len() != 0 {
		t.Fatalf("env %q, stderr %q; want %q", got, stderr.String(), want)
	}
	for _, dir := range []string{own, filepath.Join(cwd, ".build", "go-build")} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("%s: %v", dir, err)
		}
	}
	if exists(filepath.Join(cwd, ".build", "tmp")) {
		t.Fatalf("temp dir created in the working directory %s", cwd)
	}
	// Git started in the temp dir of the agent does not find the repo above.
	work := filepath.Join(own, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	toplevel := exec.Command("git", "-C", work, "rev-parse", "--show-toplevel")
	if out, err := toplevel.Output(); err != nil || strings.TrimSpace(string(out)) != root {
		t.Fatalf("without the environment: %q %v", out, err)
	}
	toplevel = exec.Command("git", "-C", work, "rev-parse", "--show-toplevel")
	toplevel.Env = append(os.Environ(), got...)
	if out, err := toplevel.Output(); err == nil {
		t.Fatalf("git in %s found %q", work, out)
	}
}

func TestAgentBuildEnvInTheWorkspaceRootNamesOneCeiling(t *testing.T) {
	root, _, tmp, _ := agentTempFixture(t)
	var stderr bytes.Buffer
	got, _ := agentBuildEnv(root, root, "agent-start:planner", "", &stderr)
	if want := wantAgentBuildEnv(root, root, "agent-start:planner"); !reflect.DeepEqual(got, want) || got[len(got)-1] != "GIT_CEILING_DIRECTORIES="+tmp || stderr.Len() != 0 {
		t.Fatalf("env %q, stderr %q; want %q", got, stderr.String(), want)
	}
}

func TestAgentTempDirIsNamedFromTheStartKeyAndRandomWithoutOne(t *testing.T) {
	root, cwd, tmp, _ := agentTempFixture(t)
	env := func(key string) []string {
		t.Helper()
		var stderr bytes.Buffer
		got, _ := agentBuildEnv(cwd, root, key, "", &stderr)
		if stderr.Len() != 0 || len(got) != 5 {
			t.Fatalf("key %q: env %q, stderr %q", key, got, stderr.String())
		}
		return got
	}
	first := env("agent-start:planner")
	if first[0] != "TMPDIR="+filepath.Join(tmp, agentTempIDOf("agent-start:planner")) {
		t.Fatalf("temp dir %q", first[0])
	}
	if other := env("task-1"); other[0] == first[0] || other[0] != "TMPDIR="+filepath.Join(tmp, agentTempIDOf("task-1")) {
		t.Fatalf("another key: %q", other[0])
	}
	// A resume gets the same environment, also after the dir was removed.
	own := strings.TrimPrefix(first[0], "TMPDIR=")
	if err := os.RemoveAll(own); err != nil {
		t.Fatal(err)
	}
	if again := env("agent-start:planner"); !reflect.DeepEqual(again, first) || !exists(own) {
		t.Fatalf("same key again: %q; want %q", again, first)
	}
	random := regexp.MustCompile("^TMPDIR=" + regexp.QuoteMeta(tmp+string(os.PathSeparator)) + "[0-9a-f]{8}$")
	one, two := env(""), env("")
	if !random.MatchString(one[0]) || !random.MatchString(two[0]) || one[0] == two[0] {
		t.Fatalf("without a key: %q and %q", one[0], two[0])
	}
}

func TestAgentBuildEnvSetsEachPartOnlyWhereGitIgnoresTheBuildDir(t *testing.T) {
	const key = "agent-start:planner"
	for name, tc := range map[string]struct {
		// arrange returns the workspace root and the working directory.
		arrange func(t *testing.T) (root, cwd string)
		// wantRoot and wantCwd say which part is set.
		wantRoot, wantCwd bool
	}{
		"root does not ignore the build dir": {func(t *testing.T) (string, string) {
			root := physicalTempDir(t)
			gitInit(t, root)
			cwd := physicalTempDir(t)
			ignoreBuildDir(t, cwd)
			return root, cwd
		}, false, true},
		"root is not a Git repo": {func(t *testing.T) (string, string) {
			cwd := physicalTempDir(t)
			ignoreBuildDir(t, cwd)
			return physicalTempDir(t), cwd
		}, false, true},
		"no root": {func(t *testing.T) (string, string) {
			cwd := physicalTempDir(t)
			ignoreBuildDir(t, cwd)
			return "", cwd
		}, false, true},
		"root temp cannot be created": {func(t *testing.T) (string, string) {
			root := physicalTempDir(t)
			ignoreBuildDir(t, root)
			if err := os.WriteFile(filepath.Join(root, ".build"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			cwd := physicalTempDir(t)
			ignoreBuildDir(t, cwd)
			return root, cwd
		}, false, true},
		"cwd does not ignore the build dir": {func(t *testing.T) (string, string) {
			root := physicalTempDir(t)
			ignoreBuildDir(t, root)
			cwd := physicalTempDir(t)
			gitInit(t, cwd)
			return root, cwd
		}, true, false},
		"cwd is not a Git repo": {func(t *testing.T) (string, string) {
			root := physicalTempDir(t)
			ignoreBuildDir(t, root)
			return root, physicalTempDir(t)
		}, true, false},
		"cwd dirs cannot be created": {func(t *testing.T) (string, string) {
			root := physicalTempDir(t)
			ignoreBuildDir(t, root)
			cwd := physicalTempDir(t)
			ignoreBuildDir(t, cwd)
			if err := os.WriteFile(filepath.Join(cwd, ".build"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return root, cwd
		}, true, false},
		"neither": {func(t *testing.T) (string, string) {
			return physicalTempDir(t), physicalTempDir(t)
		}, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			paneHerdr(t)
			root, cwd := tc.arrange(t)
			var stderr bytes.Buffer
			got, bind := agentBuildEnv(cwd, root, key, "", &stderr)
			bind("term-1")
			wantRoot, wantCwd, skipped := "", "", []string{}
			if tc.wantRoot {
				wantRoot = root
			} else {
				skipped = append(skipped, root)
			}
			if tc.wantCwd {
				wantCwd = cwd
			} else {
				skipped = append(skipped, cwd)
			}
			if want := wantAgentBuildEnv(wantRoot, wantCwd, key); !reflect.DeepEqual(got, want) {
				t.Fatalf("env %q; want %q; stderr %q", got, want, stderr.String())
			}
			warnings := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
			if stderr.Len() == 0 {
				warnings = nil
			}
			if len(warnings) != len(skipped) {
				t.Fatalf("warnings %q; want one for each of %q", warnings, skipped)
			}
			for i, dir := range skipped {
				if !strings.HasPrefix(warnings[i], "Warning: ") || (dir != "" && !strings.Contains(warnings[i], dir)) {
					t.Fatalf("warning %q; want one about %q", warnings[i], dir)
				}
				if !strings.Contains(name, "cannot be created") && name != "no root" {
					if !strings.Contains(warnings[i], "the line .build/ in .gitignore") {
						t.Fatalf("warning %q", warnings[i])
					}
					if dir != "" && exists(filepath.Join(dir, ".build")) {
						t.Fatalf(".build was created in %s", dir)
					}
				}
			}
			if marker := filepath.Join(root, ".build", "tmp", agentTempIDOf(key)+".json"); root != "" && exists(marker) != tc.wantRoot {
				t.Fatalf("marker exists: %v", !tc.wantRoot)
			}
		})
	}
}

func TestAgentBuildEnvRemovesReadOnlyTempOfDoneAgent(t *testing.T) {
	root, cwd, tmp, herdr := agentTempFixture(t)
	herdr.panes(t, "w1:p1=term-1", "w1:p2=term-2")
	leaveAgentTemp(t, tmp, "0000aaaa", agentTempMarkerJSON("term-gone", testHerdrSocket, ""))
	leaveAgentTemp(t, tmp, "0000bbbb", agentTempMarkerJSON("term-2", testHerdrSocket, ""))
	done := filepath.Join(tmp, "0000aaaa")
	module := filepath.Join(done, "mod", "example@v1.0.0")
	if err := os.MkdirAll(module, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(module, "go.mod"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(module, "outside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(module, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(module, 0o700) })

	var stderr bytes.Buffer
	agentBuildEnv(cwd, root, "agent-start:planner", "", &stderr)
	// The owner sees what the start spends its time on (owner 2026-12-23).
	if lines := strings.Split(strings.TrimSpace(stderr.String()), "\n"); len(lines) != 2 ||
		lines[0] != "Removing the temp dir of a done agent: "+done ||
		!strings.HasPrefix(lines[1], "Removed 1 temp dir of done agents in ") {
		t.Fatalf("stderr %q", stderr.String())
	}
	if exists(filepath.Join(tmp, "0000aaaa")) || exists(filepath.Join(tmp, "0000aaaa.json")) {
		t.Fatal("the dir or marker of the done agent is left")
	}
	if !exists(filepath.Join(tmp, "0000bbbb", "left")) || !exists(filepath.Join(tmp, "0000bbbb.json")) {
		t.Fatal("the dir or marker of the running agent was removed")
	}
	outsideInfo, err := os.Stat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if got := outsideInfo.Mode().Perm(); got != 0o500 {
		t.Errorf("symlink target mode = %#o, want 0500", got)
	}
	if herdr.calls() != "pane list\n" {
		t.Fatalf("Herdr calls %q; want one pane list", herdr.calls())
	}
}

func TestAgentBuildEnvKeepsATempDirItCannotTellIsDone(t *testing.T) {
	for name, tc := range map[string]struct {
		marker  string
		arrange func(t *testing.T, herdr fakePaneHerdr)
		warns   string
	}{
		"Herdr does not answer":   {agentTempMarkerJSON("term-gone", testHerdrSocket, ""), func(t *testing.T, herdr fakePaneHerdr) { herdr.offline(t) }, "Herdr"},
		"another Herdr socket":    {agentTempMarkerJSON("term-gone", "/herdr/other.sock", ""), nil, ""},
		"unreadable marker":       {"{", nil, "0000aaaa.json"},
		"marker without terminal": {agentTempMarkerJSON("", testHerdrSocket, ""), nil, "0000aaaa.json"},
		"dir without marker":      {"", nil, ""},
		"outside Herdr": {agentTempMarkerJSON("term-gone", testHerdrSocket, ""), func(t *testing.T, _ fakePaneHerdr) {
			t.Setenv("HERDR_SOCKET_PATH", "")
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			root, cwd, tmp, herdr := agentTempFixture(t)
			leaveAgentTemp(t, tmp, "0000aaaa", tc.marker)
			if tc.arrange != nil {
				tc.arrange(t, herdr)
			}
			var stderr bytes.Buffer
			got, _ := agentBuildEnv(cwd, root, "agent-start:planner", "", &stderr)
			// A failed cleanup never changes the start.
			if want := wantAgentBuildEnv(root, cwd, "agent-start:planner"); !reflect.DeepEqual(got, want) {
				t.Fatalf("env %q; want %q", got, want)
			}
			if !exists(filepath.Join(tmp, "0000aaaa", "left")) || exists(filepath.Join(tmp, "0000aaaa.json")) != (tc.marker != "") {
				t.Fatal("the dir or its marker was removed")
			}
			warning := stderr.String()
			if tc.warns == "" && warning != "" || tc.warns != "" && (!strings.HasPrefix(warning, "Warning: ") || strings.Count(warning, "\n") != 1 || !strings.Contains(warning, tc.warns)) {
				t.Fatalf("stderr %q; want a warning about %q", warning, tc.warns)
			}
			if name == "outside Herdr" && herdr.calls() != "" {
				t.Fatalf("Herdr calls %q", herdr.calls())
			}
		})
	}
}

func TestAgentBuildEnvIgnoresFilesThatAreNoMarkers(t *testing.T) {
	root, cwd, tmp, _ := agentTempFixture(t)
	if err := os.MkdirAll(filepath.Join(tmp, "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"other.json", "..json", "0000AAAA.json"} {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(agentTempMarkerJSON("term-gone", testHerdrSocket, "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stderr bytes.Buffer
	if _, _ = agentBuildEnv(cwd, root, "agent-start:planner", "", &stderr); stderr.Len() != 0 {
		t.Fatalf("stderr %q", stderr.String())
	}
	for _, name := range []string{"other", "other.json", "..json", "0000AAAA.json"} {
		if !exists(filepath.Join(tmp, name)) {
			t.Fatalf("%s was removed", name)
		}
	}
}

func TestAgentBuildEnvBindsTheTempDirToTheTerminal(t *testing.T) {
	root, cwd, tmp, herdr := agentTempFixture(t)
	herdr.panes(t, "w1:p1=term-1")
	id := agentTempIDOf("agent-start:planner")
	// The marker of an earlier start with the same key is not this start's:
	// the dir is kept and stays unknown until the terminal is bound.
	leaveAgentTemp(t, tmp, id, agentTempMarkerJSON("term-1", testHerdrSocket, ""))
	var stderr bytes.Buffer
	_, bind := agentBuildEnv(cwd, root, "agent-start:planner", "planner", &stderr)
	if !exists(filepath.Join(tmp, id, "left")) || exists(filepath.Join(tmp, id+".json")) {
		t.Fatal("want the dir kept and the old marker removed")
	}
	bind("")
	if exists(filepath.Join(tmp, id+".json")) {
		t.Fatal("a marker without terminal was written")
	}
	bind("term-9")
	raw, err := os.ReadFile(filepath.Join(tmp, id+".json"))
	var marker map[string]string
	if err == nil {
		err = json.Unmarshal(raw, &marker)
	}
	if want := map[string]string{"terminal": "term-9", "herdr_socket": testHerdrSocket, "agent": "planner"}; err != nil || !reflect.DeepEqual(marker, want) || stderr.Len() != 0 {
		t.Fatalf("marker %s %v, stderr %q; want %v", raw, err, stderr.String(), want)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil || len(entries) != 3 {
		t.Fatalf("%v %v; want the lock, the dir and the marker", entries, err)
	}

	t.Setenv("HERDR_SOCKET_PATH", "")
	_, bind = agentBuildEnv(cwd, root, "outside", "", &stderr)
	bind("term-9")
	if exists(filepath.Join(tmp, agentTempIDOf("outside")+".json")) || stderr.Len() != 0 {
		t.Fatalf("a marker was written outside Herdr; stderr %q", stderr.String())
	}
}

func TestAgentBuildEnvHereTakesOverTheMarkersOfItsTerminal(t *testing.T) {
	root, cwd, tmp, herdr := agentTempFixture(t)
	herdr.panes(t, "w1:p1=term-1", "w1:p2=term-2")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	id := agentTempIDOf("agent-start:planner")
	leaveAgentTemp(t, tmp, id, agentTempMarkerJSON("term-1", testHerdrSocket, ""))
	leaveAgentTemp(t, tmp, "0000aaaa", agentTempMarkerJSON("term-1", testHerdrSocket, ""))
	leaveAgentTemp(t, tmp, "0000bbbb", agentTempMarkerJSON("term-2", testHerdrSocket, ""))
	var stderr bytes.Buffer
	got := agentBuildEnvHere(cwd, root, "agent-start:planner", "planner", &stderr)
	if want := wantAgentBuildEnv(root, cwd, "agent-start:planner"); !reflect.DeepEqual(got, want) || strings.Contains(stderr.String(), "Warning") ||
		!strings.Contains(stderr.String(), "Removed 2 temp dirs of done agents in ") {
		t.Fatalf("env %q, stderr %q; want %q", got, stderr.String(), want)
	}
	// The agents that ran in this terminal are done; its own dir starts empty.
	if exists(filepath.Join(tmp, "0000aaaa")) || exists(filepath.Join(tmp, "0000aaaa.json")) || exists(filepath.Join(tmp, id, "left")) || !exists(filepath.Join(tmp, id)) {
		t.Fatal("the temp dirs of the terminal's earlier agents are left")
	}
	if !exists(filepath.Join(tmp, "0000bbbb", "left")) || !exists(filepath.Join(tmp, "0000bbbb.json")) {
		t.Fatal("the dir of another terminal was removed")
	}
	if raw, err := os.ReadFile(filepath.Join(tmp, id+".json")); err != nil || string(raw) != agentTempMarkerJSON("term-1", testHerdrSocket, "planner") {
		t.Fatalf("own marker %s %v", raw, err)
	}

	// A pane Herdr does not list gives no marker.
	t.Setenv("HERDR_PANE_ID", "w1:p7")
	stderr.Reset()
	agentBuildEnvHere(cwd, root, "agent-start:other", "", &stderr)
	if exists(filepath.Join(tmp, agentTempIDOf("agent-start:other")+".json")) || !exists(filepath.Join(tmp, id+".json")) || stderr.Len() != 0 {
		t.Fatalf("markers after a start in an unlisted pane; stderr %q", stderr.String())
	}
}

// A cleanup and a start with the same id never interleave: the pane read, the
// removal and the creation of the own dir happen under one lock, and a dir
// without marker is nobody's to remove.
func TestAgentBuildEnvCleansUpAndCreatesUnderOneLock(t *testing.T) {
	root, cwd, tmp, herdr := agentTempFixture(t)
	id := agentTempIDOf("agent-start:planner")
	leaveAgentTemp(t, tmp, id, agentTempMarkerJSON("term-gone", testHerdrSocket, ""))
	hold := filepath.Join(herdr.dir, "hold")
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan string)
	go func() {
		var stderr bytes.Buffer
		agentBuildEnv(cwd, root, "agent-start:planner", "", &stderr)
		done <- stderr.String()
	}()
	deadline := time.Now().Add(30 * time.Second)
	for !exists(filepath.Join(herdr.dir, "entered")) {
		if time.Now().After(deadline) {
			t.Fatal("the start never read the panes")
		}
		time.Sleep(time.Millisecond)
	}
	_, err := filelock.Acquire(filepath.Join(tmp, ".lock"), filelock.Options{Nonblocking: true})
	if !errors.Is(err, filelock.ErrBusy) {
		t.Fatalf("lock while the start reads the panes: %v; want busy", err)
	}
	if !exists(filepath.Join(tmp, id, "left")) {
		t.Fatal("the dir was removed before the panes were read")
	}
	if err = os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(<-done), "\n"); len(lines) != 2 || lines[0] != "Removing the temp dir of a done agent: "+filepath.Join(tmp, id) ||
		!strings.HasPrefix(lines[1], "Removed 1 temp dir of done agents in ") {
		stderr := strings.Join(lines, "\n")
		t.Fatalf("stderr %q", stderr)
	}
	if exists(filepath.Join(tmp, id, "left")) || !exists(filepath.Join(tmp, id)) || exists(filepath.Join(tmp, id+".json")) {
		t.Fatal("want the own dir empty and without marker")
	}
	// A cleanup that runs before the terminal is bound keeps the dir.
	var stderr bytes.Buffer
	agentBuildEnv(cwd, root, "agent-start:other", "", &stderr)
	if !exists(filepath.Join(tmp, id)) || stderr.Len() != 0 {
		t.Fatalf("the dir of a start in progress was removed; stderr %q", stderr.String())
	}
}

func TestAgentBuildEnvSaysWhenItWaitsForTheTempLock(t *testing.T) {
	root, cwd, tmp, _ := agentTempFixture(t)
	if err := os.MkdirAll(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(filepath.Join(tmp, ".lock"), filelock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = lock.Release()
		}
	})
	stderr := &lockedBuffer{}
	done := make(chan struct{})
	go func() {
		agentBuildEnv(cwd, root, "agent-start:planner", "", stderr)
		close(done)
	}()
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(stderr.String(), "Waiting for "+filepath.Join(tmp, ".lock")+": another agent start holds it while it prepares temp dirs") {
		if time.Now().After(deadline) {
			t.Fatalf("no waiting line: %q", stderr.String())
		}
		time.Sleep(time.Millisecond)
	}
	released = true
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	<-done
}

// A workspace root of 32 bytes, as on the owner's machine, gives a temp dir of
// 52 bytes, which leaves 51 for what a tool adds below it: macOS limits a
// socket path to 103 bytes. t.TempDir adds the test name, up to ten digits
// and /001, so this test's own name is part of what fits. The test cannot
// create that directory, so it binds a socket at a path of the same byte
// length in its own area: the limit is on the length.
func TestAgentTempSocketFits(t *testing.T) {
	realTemp := filepath.Join("/"+strings.Repeat("r", 31), ".build", "tmp", "0123abcd")
	own := os.Getenv("GOTMPDIR")
	// What t.TempDir adds below GOTMPDIR, as an agent's Go test would get it.
	added, ok := strings.CutPrefix(t.TempDir(), own)
	if own == "" || !ok {
		t.Fatalf("t.TempDir %q is not below GOTMPDIR %q", t.TempDir(), own)
	}
	length := len(realTemp) + len(added) + len("/agent.sock")
	name := length - len(own) - 1
	if name < 1 {
		t.Skipf("the temp dir of this test run (%d bytes) is too long to hold a path of %d bytes", len(own), length)
	}
	path := filepath.Join(own, strings.Repeat("s", name))
	if len(path) != length {
		t.Fatalf("path of %d bytes; want %d", len(path), length)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("socket path of %d bytes: %v", length, err)
	}
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
}

// lockedBuffer is a buffer one goroutine writes while another reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
