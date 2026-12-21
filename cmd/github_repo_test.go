package cmd

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
)

// executeGitHubRepo runs ply github repo with args, its gh calls going to runner.
func executeGitHubRepo(t *testing.T, runner process.Runner, args ...string) (string, string, error) {
	t.Helper()
	original, _, _ := RootCmd.Find([]string{"github"})
	replacement := newGitHubCommand(systemGitHubActionsEnv(runner, fixedStateDirectory(t.TempDir())))
	RootCmd.RemoveCommand(original)
	RootCmd.AddCommand(replacement)
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	RootCmd.SetOut(stdout)
	RootCmd.SetErr(stderr)
	RootCmd.SetArgs(append([]string{"github", "repo"}, args...))
	defer func() {
		RootCmd.RemoveCommand(replacement)
		RootCmd.AddCommand(original)
		RootCmd.SetOut(nil)
		RootCmd.SetErr(nil)
		RootCmd.SetArgs(nil)
		_ = RootCmd.PersistentFlags().Set("json", "false")
	}()
	err := ExecuteE()
	return stdout.String(), stderr.String(), err
}

// fakeGitHub answers gh reads for Org/svc with visibility, or NOT_FOUND when it is empty.
type fakeGitHub struct {
	visibility     string
	calls, creates int
}

func (f *fakeGitHub) Run(c process.Command) error {
	f.calls++
	if c.Args[0] == "repo" {
		f.creates++
		f.visibility = "PRIVATE"
		return nil
	}
	if f.visibility == "" {
		fmt.Fprint(c.Stdout, `{"data":{"repository":null},"errors":[{"type":"NOT_FOUND","path":["repository"]}]}`)
		return exec.Command("/bin/sh", "-c", "exit 1").Run()
	}
	fmt.Fprintf(c.Stdout, `{"data":{"repository":{"nameWithOwner":"Org/svc","visibility":%q,"isEmpty":true,"sshUrl":"git@github.com:Org/svc.git"}}}`, f.visibility)
	return nil
}

func TestGitHubRepoEnsureReportsOutcomes(t *testing.T) {
	gh := &fakeGitHub{}
	for _, test := range []struct {
		visibility, stdout, stderr string
		exit, creates              int
	}{
		{"", "git@github.com:Org/svc.git\n", "Created private GitHub repository org/svc.\n", 0, 1},
		{"PRIVATE", "git@github.com:Org/svc.git\n", "GitHub repository org/svc is already private and empty.\n", 0, 1},
		{"PUBLIC", "", "Error: conflict: GitHub repository org/svc is PUBLIC\n", 1, 1},
	} {
		gh.visibility = test.visibility
		stdout, stderr, err := executeGitHubRepo(t, gh, "ensure", "org/svc")

		if ExitCode(err) != test.exit || stdout != test.stdout || stderr != test.stderr || gh.creates != test.creates {
			t.Fatalf("github repo ensure stdout %q, stderr %q, exit %d, creates %d", stdout, stderr, ExitCode(err), gh.creates)
		}
	}
}

func TestGitHubRepoEnsureRejectsInvalidUsageWithoutCalls(t *testing.T) {
	for _, args := range [][]string{
		{"ensure"},
		{"ensure", "a/b", "c/d"},
		{"ensure", "ab"},
		{"ensure", "a/b/c"},
		{"ensure", "--json", "a/b"},
		{"ensure", "a/b", "--json"},
	} {
		gh := &fakeGitHub{}
		_, stderr, err := executeGitHubRepo(t, gh, args...)

		if ExitCode(err) != 1 || gh.calls != 0 {
			t.Fatalf("%v: error %v, %d gh calls", args, err, gh.calls)
		}
		if strings.Contains(strings.Join(args, " "), "--json") && !strings.Contains(stderr, "Error: invalid: JSON output is not supported") {
			t.Fatalf("%v: stderr %q", args, stderr)
		}
	}
	t.Cleanup(func() { _ = RootCmd.PersistentFlags().Set("force", "false") })
	gh := &fakeGitHub{visibility: "PUBLIC"}
	_, stderr, err := executeGitHubRepo(t, gh, "ensure", "--force", "Org/svc")
	if ExitCode(err) != 1 || gh.calls != 1 || gh.creates != 0 || !strings.HasPrefix(stderr, "Error: conflict: ") {
		t.Fatalf("--force: error %v, stderr %q, %d calls, %d creates", err, stderr, gh.calls, gh.creates)
	}
}

func TestRepoHasNoGitHubCommand(t *testing.T) {
	if c, _, err := RootCmd.Find([]string{"repo", "github", "ensure"}); err == nil && c.Name() != "repo" {
		t.Fatalf("ply repo github ensure still exists: %s", c.CommandPath())
	}
}
