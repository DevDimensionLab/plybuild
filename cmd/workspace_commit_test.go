package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspaceCommit(t *testing.T) {
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") && key != "GIT_CEILING_DIRECTORIES" {
			t.Setenv(key, "")
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	d, root := viewFixture(t)
	remote := t.TempDir()
	loopGit(t, remote, "init", "--bare", "-b", "ops")
	loopGit(t, root, "init", "-b", "ops")
	loopGit(t, root, "config", "user.name", "Test")
	loopGit(t, root, "config", "user.email", "test@example.invalid")
	loopGit(t, root, "add", "--", "ply-workspace.json")
	loopGit(t, root, "commit", "-m", "initial")
	loopGit(t, root, "remote", "add", "origin", remote)
	loopGit(t, root, "push", "-u", "origin", "ops")
	write := func(t *testing.T, name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(t, "other", "already staged")
	loopGit(t, root, "add", "--", "other")
	type result struct {
		Commit *string `json:"commit"`
		Pushed bool    `json:"pushed"`
		Branch string  `json:"branch"`
	}
	run := func(t *testing.T) (result, error) {
		t.Helper()
		out, err := runWorkspaceView(t, d, "commit", "--push", "--format", "json")
		var got result
		if jsonErr := json.Unmarshal([]byte(out), &got); jsonErr != nil || got.Branch != "ops" {
			t.Fatalf("result %q: %v, %v", out, err, jsonErr)
		}
		return got, err
	}
	t.Run("no changes", func(t *testing.T) {
		got, err := run(t)
		if err != nil || got.Commit != nil || got.Pushed {
			t.Fatalf("unchanged: %+v, %v", got, err)
		}
	})
	t.Run("commit and push only workspace files", func(t *testing.T) {
		if err := os.Mkdir(filepath.Join(root, "agent-data"), 0700); err != nil {
			t.Fatal(err)
		}
		write(t, "agent-data/agent", "state")
		write(t, "ply-workspace.json", "{\n \"format_version\":1,\"projects\":[]\n}")
		got, err := run(t)
		if err != nil || got.Commit == nil || *got.Commit != loopGit(t, remote, "rev-parse", "refs/heads/ops") || !got.Pushed {
			t.Fatalf("commit/push: %+v, %v", got, err)
		}
		if msg := loopGit(t, root, "log", "-1", "--format=%s"); msg != "Record workspace changes from Ply" {
			t.Fatal(msg)
		}
		if paths := loopGit(t, root, "diff", "--name-only", "HEAD^", "HEAD"); paths != "agent-data/agent\nply-workspace.json" {
			t.Fatal(paths)
		}
		if paths := loopGit(t, root, "diff", "--cached", "--name-only"); paths != "other" {
			t.Fatal(paths)
		}
	})
	t.Run("receipt in a loop run", func(t *testing.T) {
		result := loopResultFile(t)
		write(t, "agent-data/agent", "changed state")
		write(t, "ply-workspace.json", "{\n \"format_version\":1,\"projects\":[ ]\n}")
		out, err := runWorkspaceView(t, d, "commit", "--push")
		if err != nil || out != "branch ops, commit "+loopGit(t, root, "rev-parse", "HEAD")+", pushed true\n" {
			t.Fatalf("commit in a loop run %q, %v", out, err)
		}
		want := `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Filer sjekket inn","value":2,"effect":"created"}]}` + "\n"
		if got := readLoopResult(t, result); got != want {
			t.Fatalf("receipt %q", got)
		}
	})
	t.Run("remote advanced", func(t *testing.T) {
		peer := t.TempDir()
		loopGit(t, peer, "clone", remote, ".")
		loopGit(t, peer, "-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-m", "remote change")
		loopGit(t, peer, "push", "origin", "ops")
		loopGit(t, root, "fetch", "origin") // fixture knows it is behind
		got, err := run(t)
		if err != nil || got.Commit != nil || got.Pushed {
			t.Fatalf("clean behind: %+v, %v", got, err)
		}
		write(t, "ply-workspace.json", "{}")
		got, err = run(t)
		if err == nil || got.Commit == nil || *got.Commit != loopGit(t, root, "rev-parse", "HEAD") || got.Pushed || loopGit(t, remote, "rev-parse", "ops") != loopGit(t, peer, "rev-parse", "HEAD") {
			t.Fatalf("rejected push: %+v, %v", got, err)
		}
	})
}
