package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

// workspaceGitJSON is the JSON of ply workspace git, with the fields that
// may be null as pointers.
type workspaceGitJSON struct {
	Kind          string  `json:"kind"`
	SchemaVersion int     `json:"schema_version"`
	Root          string  `json:"root"`
	Name          string  `json:"name"`
	OriginURL     *string `json:"origin_url"`
	Branch        *string `json:"branch"`
	Changes       int     `json:"changes"`
	Ahead         *int    `json:"ahead"`
	Behind        *int    `json:"behind"`
	LastCommitAt  *string `json:"last_commit_at"`
	ReadAt        string  `json:"read_at"`
}

// gitWorkspace is a workspace of only its definitions, ply-workspace.json
// without .ply, whose root is a Git repository on branch ops with one commit
// of ply-workspace.json, .gitignore (ignoring ignored/) and gone at a fixed
// time, and no Git settings of the caller.
func gitWorkspace(t *testing.T) (taskwork.Dependencies, string) {
	t.Helper()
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
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_DATE", "2026-12-01T10:00:00+01:00")
	d, root := viewFixture(t)
	if err := os.RemoveAll(filepath.Join(root, ".ply")); err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, root, ".gitignore", "ignored/\n")
	writeWorkspaceFile(t, root, "gone", "x")
	loopGit(t, root, "init", "-b", "ops")
	loopGit(t, root, "add", "--", ".gitignore", "gone", "ply-workspace.json")
	loopGit(t, root, "commit", "-m", "initial")
	return d, root
}

func writeWorkspaceFile(t *testing.T, root, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// workspaceGit runs ply workspace git --format json and checks the fields
// every answer has.
func workspaceGit(t *testing.T, d taskwork.Dependencies, root string) workspaceGitJSON {
	t.Helper()
	out, err := runWorkspaceView(t, d, "git", "--format", "json")
	var got workspaceGitJSON
	if err != nil || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatalf("git %q: %v", out, err)
	}
	if _, err := time.Parse(time.RFC3339, got.ReadAt); err != nil || got.Kind != "PlyWorkspaceGit@1" || got.SchemaVersion != 1 || got.Root != root {
		t.Fatalf("git %s", out)
	}
	// Reading creates no workspace files.
	if _, err := os.Lstat(filepath.Join(root, ".ply")); !os.IsNotExist(err) {
		t.Fatalf("the read created .ply: %v", err)
	}
	return got
}

// Without origin the name is the directory's and there is no upstream:
// ahead and behind are null. Changes counts changed, new and deleted files
// Git does not ignore.
func TestWorkspaceGitWithoutUpstream(t *testing.T) {
	d, root := gitWorkspace(t)
	got := workspaceGit(t, d, root)
	if got.Name != filepath.Base(root) || got.OriginURL != nil || got.Branch == nil || *got.Branch != "ops" || got.Changes != 0 ||
		got.Ahead != nil || got.Behind != nil || got.LastCommitAt == nil || *got.LastCommitAt != "2026-12-01T09:00:00Z" {
		t.Fatalf("clean %+v", got)
	}
	writeWorkspaceFile(t, root, ".gitignore", "ignored/\nmore\n")
	if err := os.Remove(filepath.Join(root, "gone")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"new", "ignored"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"new/a", "new/b", "new/c", "ignored/x"} {
		writeWorkspaceFile(t, root, name, "x")
	}
	// Each new file counts, also in a new directory; ignored files do not.
	if got := workspaceGit(t, d, root); got.Changes != 5 {
		t.Fatalf("changed %+v", got)
	}
	out, err := runWorkspaceView(t, d, "git")
	if want := filepath.Base(root) + " ops: 5 changes, no upstream, last commit 2026-12-01T09:00:00Z\n"; err != nil || out != want {
		t.Fatalf("text %q, %v, want %q", out, err, want)
	}
}

// With an upstream, ahead and behind count against it as the last fetch
// knows it, and the name comes from origin.
func TestWorkspaceGitWithUpstream(t *testing.T) {
	d, root := gitWorkspace(t)
	remote := filepath.Join(t.TempDir(), "ws-repo.git")
	loopGit(t, filepath.Dir(remote), "init", "--bare", "-b", "ops", remote)
	loopGit(t, root, "remote", "add", "origin", remote)
	loopGit(t, root, "push", "-u", "origin", "ops")
	got := workspaceGit(t, d, root)
	if got.Name != "ws-repo" || got.OriginURL == nil || *got.OriginURL != remote || *got.Ahead != 0 || *got.Behind != 0 {
		t.Fatalf("pushed %+v", got)
	}
	peer := t.TempDir()
	loopGit(t, peer, "clone", remote, ".")
	loopGit(t, peer, "commit", "--allow-empty", "-m", "remote change")
	loopGit(t, peer, "push", "origin", "ops")
	loopGit(t, root, "commit", "--allow-empty", "-m", "local change")
	if got := workspaceGit(t, d, root); *got.Ahead != 1 || *got.Behind != 0 {
		t.Fatalf("before fetch %+v", got)
	}
	loopGit(t, root, "fetch", "origin")
	got = workspaceGit(t, d, root)
	if *got.Ahead != 1 || *got.Behind != 1 {
		t.Fatalf("after fetch %+v", got)
	}
	out, err := runWorkspaceView(t, d, "git")
	if want := "ws-repo ops: 0 changes, 1 ahead, 1 behind, last commit 2026-12-01T09:00:00Z\n"; err != nil || out != want {
		t.Fatalf("text %q, %v, want %q", out, err, want)
	}
}

// The command writes nothing: Git's index stays as it was, also when a
// tracked file was rewritten with the same content, which a status with
// optional locks would refresh in the index.
func TestWorkspaceGitLeavesTheIndexUnchanged(t *testing.T) {
	d, root := gitWorkspace(t)
	index := filepath.Join(root, ".git", "index")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(root, "ply-workspace.json"), later, later); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(index)
	if err != nil {
		t.Fatal(err)
	}
	if got := workspaceGit(t, d, root); got.Changes != 0 {
		t.Fatalf("touched %+v", got)
	}
	after, err := os.ReadFile(index)
	if err != nil {
		t.Fatal(err)
	}
	if now, err := os.Stat(index); err != nil || !bytes.Equal(before, after) || !now.ModTime().Equal(stat.ModTime()) {
		t.Fatalf("index changed: %v", err)
	}
	// The check above would see a status that refreshes the index.
	loopGit(t, root, "status", "--porcelain")
	if refreshed, err := os.ReadFile(index); err != nil || bytes.Equal(before, refreshed) {
		t.Fatalf("a plain status left the index as it was, so the test proves nothing: %v", err)
	}
}

// origin_url and name are the URL Git itself uses for origin, the first
// remote.origin.url when there are several.
func TestWorkspaceGitReadsTheOriginURLGitUses(t *testing.T) {
	d, root := gitWorkspace(t)
	loopGit(t, root, "remote", "add", "origin", "git@example.invalid:org/primary.git")
	loopGit(t, root, "config", "--add", "remote.origin.url", "git@example.invalid:org/mirror.git")
	got := workspaceGit(t, d, root)
	if got.Name != "primary" || got.OriginURL == nil || *got.OriginURL != "git@example.invalid:org/primary.git" {
		t.Fatalf("origin %+v %v", got, got.OriginURL)
	}
}

// In a partial clone whose objects status needs are not local, the read
// fetches nothing and says that the objects are missing.
func TestWorkspaceGitFetchesNoMissingObjects(t *testing.T) {
	d, source := gitWorkspace(t)
	loopGit(t, source, "config", "uploadpack.allowFilter", "true")
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	loopGit(t, root, "clone", "--filter=tree:0", "--no-checkout", "file://"+source, ".")
	definitions, err := os.ReadFile(filepath.Join(source, "ply-workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeWorkspaceFile(t, root, "ply-workspace.json", string(definitions))
	d.Files = viewCWD{d.Files, root}
	packs := func() int {
		entries, err := os.ReadDir(filepath.Join(root, ".git", "objects", "pack"))
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	before := packs()
	out, err := runWorkspaceView(t, d, "git", "--format", "json")
	if err == nil || !strings.Contains(err.Error(), "partial clone") || out != "" {
		t.Fatalf("git %q, %v", out, err)
	}
	if after := packs(); after != before {
		t.Fatalf("pack files %d, were %d: the read fetched", after, before)
	}
	// Another failure of git status in a partial clone is Git's own.
	if err := os.WriteFile(filepath.Join(root, ".git", "index"), []byte("DIRC"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err = runWorkspaceView(t, d, "git", "--format", "json")
	if err == nil || strings.Contains(err.Error(), "partial clone") || !strings.Contains(err.Error(), "index file smaller than expected") || out != "" {
		t.Fatalf("git with a broken index %q, %v", out, err)
	}
}
