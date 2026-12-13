package foldertrust

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestTrustPathAcrossGitLayouts(t *testing.T) {
	f := setup(t)
	base := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=test@example.invalid", "-c", "user.name=Test", "-c", "protocol.file.allow=always"}, args...)...)
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s %v", args, b, err)
		}
	}
	main, wt, link := filepath.Join(base, "main"), filepath.Join(base, "wt"), filepath.Join(base, "link")
	git(base, "init", "-q", main)
	git(main, "commit", "-q", "--allow-empty", "-m", "initial")
	git(main, "worktree", "add", "--detach", wt)
	if err := os.Symlink(wt, link); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(main, "nested")
	if err := os.Mkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	git(main, "submodule", "add", "-q", main, "module")
	bare, bareWT := filepath.Join(base, "bare.git"), filepath.Join(base, "bare-wt")
	git(base, "clone", "--bare", main, bare)
	git(bare, "worktree", "add", "--detach", bareWT)
	for _, tc := range []struct{ cwd, want string }{{main, main}, {sub, main}, {wt, main}, {link, main}, {filepath.Join(main, "module"), filepath.Join(main, "module")}, {bareWT, bareWT}, {f.cwd, f.cwd}} {
		got, err := trustPath(t.Context(), tc.cwd)
		if err != nil || got != tc.want {
			t.Errorf("path(%s) = %s, %v; want %s", tc.cwd, got, err, tc.want)
		}
	}
}

func TestTrustPathStopsAtGitDiscoveryCeiling(t *testing.T) {
	repo := t.TempDir()
	if b, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", b, err)
	}
	ceiling := filepath.Join(repo, "isolated")
	cwd := filepath.Join(ceiling, "working")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", ceiling)
	got, err := trustPath(t.Context(), cwd)
	if err != nil || got != cwd {
		t.Fatalf("got %s, %v; want %s", got, err, cwd)
	}
}
