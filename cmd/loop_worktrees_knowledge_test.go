package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/loop"
)

func knowledgeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func writeKnowledgeFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestKnowledgeChangesAreThePostsUnderTheKnowledgePathBetweenBaseAndHead(t *testing.T) {
	dir := t.TempDir()
	knowledgeGit(t, dir, "init", "-q", "-b", "main")
	writeKnowledgeFile(t, dir, "knowledge/go/k-changed.md", "a")
	writeKnowledgeFile(t, dir, "knowledge/go/k-removed.md", "a")
	writeKnowledgeFile(t, dir, "knowledge/README.md", "a")
	writeKnowledgeFile(t, dir, "other/k-outside.md", "a")
	knowledgeGit(t, dir, "add", ".")
	knowledgeGit(t, dir, "commit", "-q", "-m", "base")
	base := knowledgeGit(t, dir, "rev-parse", "HEAD")
	writeKnowledgeFile(t, dir, "knowledge/go/k-changed.md", "b")
	writeKnowledgeFile(t, dir, "knowledge/tooling/k-new.md", "b")
	writeKnowledgeFile(t, dir, "knowledge/README.md", "b")
	writeKnowledgeFile(t, dir, "other/k-outside.md", "b")
	if err := os.Remove(filepath.Join(dir, "knowledge", "go", "k-removed.md")); err != nil {
		t.Fatal(err)
	}
	knowledgeGit(t, dir, "add", "-A")
	knowledgeGit(t, dir, "commit", "-q", "-m", "head")
	head := knowledgeGit(t, dir, "rev-parse", "HEAD")

	got, err := knowledgeChanges("a", loop.RunWorktree{Repo: "plane", Path: dir, BaseOID: base, HeadOID: &head}, "knowledge")
	if err != nil {
		t.Fatal(err)
	}
	want := []loop.Material{
		{Effect: loop.Changed, Kind: loop.KnowledgeMaterial, Project: "a", Repo: "plane", ID: "k-changed", Path: "knowledge/go/k-changed.md", Commit: head},
		{Effect: loop.Removed, Kind: loop.KnowledgeMaterial, Project: "a", Repo: "plane", ID: "k-removed", Path: "knowledge/go/k-removed.md", Commit: head},
		{Effect: loop.Created, Kind: loop.KnowledgeMaterial, Project: "a", Repo: "plane", ID: "k-new", Path: "knowledge/tooling/k-new.md", Commit: head},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("changes %+v, want %+v", got, want)
	}
	if none, err := knowledgeChanges("a", loop.RunWorktree{Repo: "plane", Path: dir, BaseOID: head, HeadOID: &head}, "knowledge"); err != nil || len(none) != 0 {
		t.Fatalf("no change gave %+v, %v", none, err)
	}
	if _, err := knowledgeChanges("a", loop.RunWorktree{Repo: "plane", Path: filepath.Join(dir, "absent"), BaseOID: base, HeadOID: &head}, "knowledge"); err == nil {
		t.Fatal("a missing worktree gave no error")
	}
}
