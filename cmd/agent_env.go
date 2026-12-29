package cmd

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/filesystem"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

func absoluteExecutable(getwd func() (string, error), name string) (string, error) {
	lookup := name
	if dir, _ := filepath.Split(name); dir != "" && !filepath.IsAbs(name) {
		var err error
		lookup, err = filesystem.FromWorkingDirectory(getwd, name)
		if err != nil {
			return "", err
		}
	}
	path, err := exec.LookPath(lookup)
	if err != nil {
		if e, ok := err.(*exec.Error); ok {
			return "", &exec.Error{Name: name, Err: e.Err}
		}
		return "", err
	}
	return filesystem.Abs(getwd, path)
}

// agentBuildEnv returns the environment that moves the write locations of an
// agent starting in cwd to .build/, and bind, which the caller gives the Herdr
// terminal the agent got. Call it only when the agent really starts: it
// creates the directories and removes the temp dirs of agents that are done.
//
// Two parts are set independently, each only where Git ignores .build/:
//   - in cwd: GOCACHE;
//   - in the workspace root: TMPDIR, GOTMPDIR and CLAUDE_CODE_TMPDIR, a
//     directory of the agent's own under <root>/.build/tmp. It is short, so
//     that a Unix socket fits below it, and named from key, so that the same
//     start gets the same one. An empty key gives a random name. Claude Code's
//     temp is not in cwd: a Claude session that writes after its worktree was
//     removed would create the worktree dir again.
//
// A part that is left out gives one warning on stderr and never stops the
// start. The order is fixed and no value depends on what exists on disk: the
// environment is part of the start input a resume is compared with.
func agentBuildEnv(cwd, workspaceRoot, key, agent string, stderr io.Writer) ([]string, func(terminal string)) {
	return agentWriteLocations(cwd, workspaceRoot, key, agent, "", os.Getenv("HERDR_SOCKET_PATH"), stderr)
}

// agentBuildEnvHere is agentBuildEnv of an agent that replaces this process
// in its Herdr pane: the agents that ran in the pane's terminal before are
// done, and the terminal is bound before the agent starts.
func agentBuildEnvHere(cwd, workspaceRoot, key, agent string, stderr io.Writer) []string {
	env, _ := agentWriteLocations(cwd, workspaceRoot, key, agent, os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_SOCKET_PATH"), stderr)
	return env
}

func agentWriteLocations(cwd, workspaceRoot, key, agent, herePane, socket string, stderr io.Writer) ([]string, func(string)) {
	var env []string
	ceiling := ""
	bind := func(string) {}
	temp := &agentTemp{id: agentTempID(key), agent: agent, socket: socket, stderr: stderr}
	if workspaceRoot == "" {
		temp.warn("the agent's temp files are not moved: the start has no workspace root")
	} else if terminal, err := temp.prepare(workspaceRoot, herePane); err != nil {
		temp.warn("the agent's temp files are not moved to .build/tmp/ in the workspace root %s: %v", workspaceRoot, err)
	} else {
		own := temp.dir(temp.id)
		env, ceiling, bind = append(env, "TMPDIR="+own, "GOTMPDIR="+own, "CLAUDE_CODE_TMPDIR="+own), temp.root, temp.bind
		bind(terminal)
	}
	if cache, err := agentCwdCache(cwd); err != nil {
		temp.warn("the agent's Go build cache is not moved to .build/ in %s: %v", cwd, err)
	} else {
		env = append(env, "GOCACHE="+cache)
	}
	if ceiling == "" {
		return env, bind
	}
	// The ceiling keeps Git started in a temp dir from finding the repo above
	// it; a ceiling on the agent's own dir would not. The caller's own value
	// is not carried over: a new tab does not inherit the caller's
	// environment, and the start input must not depend on who starts.
	return append(env, "GIT_CEILING_DIRECTORIES="+ceiling), bind
}

// ignoredBuildDir returns the physical path of dir when Git ignores .build/
// there. Ply writes no ignore rule itself.
func ignoredBuildDir(dir string) (string, error) {
	// The launch plan has already resolved the worktree and workspace paths.
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("expected an absolute directory: %s", dir)
	}
	physical, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if err = exec.Command("git", "-C", physical, "check-ignore", "-q", ".build/").Run(); err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			return "", fmt.Errorf("cannot run git: %w", err)
		}
		return "", errors.New("Git does not ignore .build/ there; the line .build/ in .gitignore enables it")
	}
	return physical, nil
}

// agentCwdCache creates and returns <cwd>/.build/go-build.
func agentCwdCache(cwd string) (string, error) {
	physical, err := ignoredBuildDir(cwd)
	if err != nil {
		return "", err
	}
	cache := filepath.Join(physical, ".build", "go-build")
	if err = os.MkdirAll(cache, 0o700); err != nil {
		return "", err
	}
	return cache, nil
}

// agentTempID names the temp dir of a start: the same key gives the same
// name, and a start without key gets a random one.
func agentTempID(key string) string {
	sum := sha256.Sum256([]byte(key))
	id := sum[:4]
	if key == "" {
		_, _ = rand.Read(id)
	}
	return hex.EncodeToString(id)
}

var agentTempIDPattern = regexp.MustCompile(`^[0-9a-f]{8}$`)

// agentTempMarker is the file <id>.json next to the temp dir <id>. It names
// the Herdr terminal the agent of the dir runs in; when Herdr no longer lists
// the terminal, the agent is done and the dir can go. A dir without marker
// belongs to a start in progress or to an agent outside Herdr and is kept.
// Agent names the agent for ply data usage: its name, Task or label; markers
// written before it existed have none.
type agentTempMarker struct {
	Terminal    string `json:"terminal"`
	HerdrSocket string `json:"herdr_socket"`
	Agent       string `json:"agent,omitempty"`
}

// readAgentTempMarker reads the marker at path; one that is no regular file
// or names no terminal is unreadable. Something else at path, such as a FIFO,
// is never opened in a way that waits.
func readAgentTempMarker(path string) (agentTempMarker, error) {
	var marker agentTempMarker
	raw, err := readRegularFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &marker)
	}
	if err == nil && marker.Terminal == "" {
		err = errors.New("no terminal")
	}
	return marker, err
}

func readRegularFile(path string) ([]byte, error) {
	notRegular := errors.New("not a regular file")
	if info, err := os.Lstat(path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, notRegular
	}
	// What is at path may change after the lstat: open without waiting.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }() // The file was opened for reading.
	if info, err := file.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, notRegular
	}
	return io.ReadAll(file)
}

// agentTemp is the temp dir id of one start under root, <workspace
// root>/.build/tmp, started by a process on the Herdr socket.
type agentTemp struct {
	root, id, agent, socket string
	stderr                  io.Writer
}

func agentTempRoot(workspaceRoot string) string { return filepath.Join(workspaceRoot, ".build", "tmp") }

func (t *agentTemp) dir(id string) string    { return filepath.Join(t.root, id) }
func (t *agentTemp) marker(id string) string { return filepath.Join(t.root, id+".json") }

func (t *agentTemp) warn(format string, args ...any) {
	fmt.Fprintf(t.stderr, "Warning: "+format+"\n", args...)
}

// prepare sets root to <workspace root>/.build/tmp, removes the temp dirs of
// done agents there and makes the own dir this start's, under one lock: a
// start and a cleanup with the same id never interleave. The own dir is left
// without marker, so no other cleanup removes it before bind. A failed
// cleanup only warns. With herePane, the pane this process runs in, prepare
// returns its terminal when Herdr lists it.
func (t *agentTemp) prepare(workspaceRoot, herePane string) (terminal string, err error) {
	physical, err := ignoredBuildDir(workspaceRoot)
	if err != nil {
		return "", err
	}
	t.root = agentTempRoot(physical)
	if err = os.MkdirAll(t.root, 0o700); err != nil {
		return "", err
	}
	lockPath := filepath.Join(t.root, ".lock")
	lock, lockErr := filelock.Acquire(lockPath, filelock.Options{Nonblocking: true})
	if errors.Is(lockErr, filelock.ErrBusy) {
		fmt.Fprintf(t.stderr, "Waiting for %s: another agent start holds it while it prepares temp dirs\n", lockPath)
		lock, lockErr = filelock.Acquire(lockPath, filelock.Options{})
	}
	if lockErr != nil {
		t.warn("temp dirs of done agents are not removed from %s: %v", t.root, lockErr)
	} else {
		defer func() {
			if releaseErr := lock.Release(); releaseErr != nil {
				t.warn("%v", releaseErr)
			}
		}()
		terminal = t.removeDone(herePane)
	}
	if err = os.MkdirAll(t.dir(t.id), 0o700); err != nil {
		return "", err
	}
	if err = os.Remove(t.marker(t.id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return terminal, nil
}

// removeDone removes each temp dir whose marker names a terminal that this
// process' Herdr no longer lists, and then the marker. The terminal of
// herePane counts as gone: this start takes it over. Everything else is kept.
func (t *agentTemp) removeDone(herePane string) (hereTerminal string) {
	if t.socket == "" {
		return ""
	}
	panes, err := agentwork.HerdrRuntime{Executable: "herdr", Socket: t.socket}.Panes()
	if err != nil {
		t.warn("temp dirs of done agents are not removed from %s: Herdr did not list its panes (%v)", t.root, err)
		return ""
	}
	live := map[string]bool{}
	for _, pane := range panes {
		if herePane != "" && pane.ID == herePane {
			hereTerminal = pane.Terminal
		} else {
			live[pane.Terminal] = true
		}
	}
	t.removeMarked(func(marker agentTempMarker) bool { return !live[marker.Terminal] })
	return hereTerminal
}

func (t *agentTemp) removeMarked(matches func(agentTempMarker) bool) {
	entries, err := os.ReadDir(t.root)
	if err != nil {
		t.warn("temp dirs of done agents are not removed from %s: %v", t.root, err)
		return
	}
	removed, began := 0, time.Time{}
	for _, entry := range entries {
		id, isMarker := strings.CutSuffix(entry.Name(), ".json")
		if !isMarker || !agentTempIDPattern.MatchString(id) {
			continue
		}
		marker, err := readAgentTempMarker(t.marker(id))
		if err != nil {
			t.warn("cannot read %s, so the temp dir %s is kept: %v", t.marker(id), id, err)
			continue
		}
		if marker.HerdrSocket != t.socket || !matches(marker) {
			continue
		}
		if began.IsZero() {
			began = time.Now()
		}
		if t.removeDoneDir(id) {
			removed++
		}
	}
	t.reportRemoved(removed, began)
}

func (d agentRegisterDependencies) removeClosedAgentTemp(stderr io.Writer, terminal string) {
	if terminal == "" {
		return
	}
	root, err := d.workspaceRoot()
	if err != nil {
		fmt.Fprintf(stderr, "Warning: could not locate the closed agent's temp directory: %v\n", err)
		return
	}
	temp := agentTemp{root: agentTempRoot(root), socket: os.Getenv("HERDR_SOCKET_PATH"), stderr: stderr}
	lock, err := filelock.AcquireExisting(filepath.Join(temp.root, ".lock"))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		temp.warn("could not lock the agent temp directories: %v", err)
		return
	}
	defer func() {
		if err := lock.Release(); err != nil {
			temp.warn("%v", err)
		}
	}()
	if temp.socket == "" {
		herdr, ok := d.herdr.(interface{ ServerSocket() (string, error) })
		if !ok {
			return
		}
		temp.socket, err = herdr.ServerSocket()
		if err != nil {
			temp.warn("could not resolve the Herdr socket for the closed agent's temp directory: %v", err)
			return
		}
	}
	panes, err := d.herdr.Panes()
	if err != nil {
		temp.warn("could not check whether the closed agent's terminal is still in use: %v", err)
		return
	}
	for _, pane := range panes {
		if pane.Terminal == terminal {
			return
		}
	}
	temp.removeMarked(func(marker agentTempMarker) bool { return marker.Terminal == terminal })
}

// removeDoneDir says on stderr that it removes the temp dir id of a done
// agent, removes it and its marker, and reports whether both are gone.
func (t *agentTemp) removeDoneDir(id string) bool {
	fmt.Fprintf(t.stderr, "Removing the temp dir of a done agent: %s\n", t.dir(id))
	err := removeAgentTempDir(t.dir(id))
	if err == nil {
		err = os.Remove(t.marker(id))
	}
	if err != nil {
		t.warn("cannot remove the temp dir of a done agent: %v", err)
		return false
	}
	return true
}

// reportRemoved says how many temp dirs were removed since began, when any.
func (t *agentTemp) reportRemoved(removed int, began time.Time) {
	if removed == 0 {
		return
	}
	dirs := "dirs"
	if removed == 1 {
		dirs = "dir"
	}
	fmt.Fprintf(t.stderr, "Removed %d temp %s of done agents in %.1fs\n", removed, dirs, time.Since(began).Seconds())
}

func removeAgentTempDir(dir string) error {
	err := os.RemoveAll(dir)
	if !errors.Is(err, os.ErrPermission) {
		return err
	}
	info, statErr := os.Lstat(dir)
	if statErr != nil || !info.IsDir() {
		return err
	}

	// Go module caches contain read-only directories. WalkDir skips symlinks,
	// and the rooted chmod keeps changes inside this agent's directory.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }() // The directory handle has no buffered writes.
	if err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil || info.Mode()&0o200 != 0 {
			return err
		}
		return root.Chmod(name, info.Mode()|0o200)
	}); err != nil {
		return err
	}
	return os.RemoveAll(dir)
}

// bind records the Herdr terminal the agent of the own dir runs in.
func (t *agentTemp) bind(terminal string) {
	if terminal == "" || t.socket == "" {
		return
	}
	raw, err := json.Marshal(agentTempMarker{Terminal: terminal, HerdrSocket: t.socket, Agent: t.agent})
	if err == nil {
		err = atomicfile.Replace(t.marker(t.id), raw, 0o600)
	}
	if err != nil {
		t.warn("the temp dir %s is not removed when the agent is done: %v", t.dir(t.id), err)
	}
}
