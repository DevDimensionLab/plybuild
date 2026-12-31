package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/plybuild/ply-testkit/testenv"
)

const suiteMarker = "PLY_TESTUTIL_SUITE"

// Isolate runs the tests of one test binary inside a fresh directory with
// ply-testkit's testenv.IsolateMain: HOME, the XDG directories, TMPDIR and
// GOTMPDIR point into it and Git discovery stops at its parent. Isolate adds
// Ply's provider directories (CLAUDE_CONFIG_DIR, CODEX_HOME) inside it and
// sets PLY_WORKSPACE_CEILING to it, so workspace discovery stays inside too.
// No test, and no command a test starts, can then reach a real workspace,
// store or home, wherever the suite runs.
// The Go environment file, build cache and module cache stay the caller's.
// The directory is removed afterwards. Every test package calls it from
// TestMain: func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }.
//
// A new suite also drops the caller's agent session: every PLY_AGENT_*
// variable and the other session variables Ply reads (sessionVariables), so a
// test gives the same result in an agent's pane and in a plain terminal.
//
// A test binary that an isolated test starts again, such as a helper process,
// keeps the directory and environment its parent gave it.
func Isolate(m *testing.M) int {
	_, helper := os.LookupEnv(suiteMarker)
	return testenv.IsolateMain(func() int {
		if !helper {
			if err := os.Setenv(suiteMarker, "1"); err != nil {
				fmt.Fprintf(os.Stderr, "testutil.Isolate: %v\n", err)
				return 1
			}
			for _, entry := range os.Environ() {
				name, _, _ := strings.Cut(entry, "=")
				if strings.HasPrefix(name, "PLY_AGENT_") || slices.Contains(sessionVariables, name) {
					if err := os.Unsetenv(name); err != nil {
						fmt.Fprintf(os.Stderr, "testutil.Isolate: %v\n", err)
						return 1
					}
				}
			}
		}
		root := os.Getenv("TMPDIR")
		for name, dir := range map[string]string{
			"CLAUDE_CONFIG_DIR": "providers/claude",
			"CODEX_HOME":        "providers/codex",
		} {
			if within(os.Getenv(name), root) {
				continue
			}
			path := filepath.Join(root, filepath.FromSlash(dir))
			if err := os.MkdirAll(path, 0o700); err != nil {
				fmt.Fprintf(os.Stderr, "testutil.Isolate: %v\n", err)
				return 1
			}
			if err := os.Setenv(name, path); err != nil {
				fmt.Fprintf(os.Stderr, "testutil.Isolate: %v\n", err)
				return 1
			}
		}
		if !within(os.Getenv("PLY_MACHINE_QUEUE_DIR"), root) {
			if err := os.Setenv("PLY_MACHINE_QUEUE_DIR", filepath.Join(root, "machine-queue")); err != nil {
				fmt.Fprintf(os.Stderr, "testutil.Isolate: %v\n", err)
				return 1
			}
		}
		if !within(os.Getenv("PLY_WORKSPACE_CEILING"), root) {
			if err := os.Setenv("PLY_WORKSPACE_CEILING", root); err != nil {
				fmt.Fprintf(os.Stderr, "testutil.Isolate: %v\n", err)
				return 1
			}
		}
		return m.Run()
	})
}

// sessionVariables are the variables besides PLY_AGENT_* that describe the
// agent session, loop run or Herdr pane a suite is started from.
var sessionVariables = []string{
	"PLY_ACTOR", "PLY_CALLER", "PLY_LOOP_RUN_ID", "PLY_LOOP_RESULT", "PLY_SLACK_WEBHOOK_URL",
	"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID",
	"HERDR_ENV", "HERDR_PANE_ID", "HERDR_SOCKET_PATH", "HERDR_WORKSPACE_ID",
}

// within reports whether path is root or lies below it. A value a parent test
// gave a helper process lies within; a caller's real directory does not.
func within(path, root string) bool {
	return path != "" && (path == root || strings.HasPrefix(path, root+string(filepath.Separator)))
}
