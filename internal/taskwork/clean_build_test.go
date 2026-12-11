package taskwork

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// restoreWritable lets the test's temporary directory be removed when a clean
// left read-only directories behind.
func restoreWritable(t *testing.T, root string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if entry != nil && entry.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
}

func writeBuildFile(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), mode); err != nil {
		t.Fatal(err)
	}
}

func requireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != want {
		t.Fatalf("%s: mode %v, want %v (%v)", path, info, want, err)
	}
}

func requireEmptyBuild(t *testing.T, worktree string) {
	t.Helper()
	if entries, err := os.ReadDir(filepath.Join(worktree, ".build")); err != nil || len(entries) != 0 {
		t.Fatalf(".build after clean: %v %v", entries, err)
	}
}

func TestCleanBuildEmptiesOnlyTheBuildDirectory(t *testing.T) {
	worktree := t.TempDir()
	outside := filepath.Join(t.TempDir(), "keep.txt")
	build := filepath.Join(worktree, ".build")
	for _, path := range []string{outside, filepath.Join(worktree, "src.go"), filepath.Join(build, "a.out"), filepath.Join(build, "cache", "x")} {
		writeBuildFile(t, path, 0o644)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(build, "link")); err != nil {
		t.Fatal(err)
	}
	if n, err := CleanBuild(worktree); err != nil || n != 3 {
		t.Fatalf("clean %d %v", n, err)
	}
	requireEmptyBuild(t, worktree)
	for _, kept := range []string{outside, filepath.Join(worktree, "src.go")} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s removed", kept)
		}
	}
	if n, err := CleanBuild(t.TempDir()); err != nil || n != 0 {
		t.Fatalf("no .build: %d %v", n, err)
	}
	linked := t.TempDir()
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(linked, ".build")); err != nil {
		t.Fatal(err)
	}
	if _, err := CleanBuild(linked); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("symlinked .build: %v", err)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("symlink target removed")
	}
}

// Go unpacks modules into read-only directories with read-only files.
func TestCleanBuildRemovesReadOnlyModuleCacheDirectories(t *testing.T) {
	worktree := t.TempDir()
	restoreWritable(t, worktree)
	module := filepath.Join(worktree, ".build", "cache", "module")
	writeBuildFile(t, filepath.Join(module, "sub", "terminal.go"), 0o444)
	writeBuildFile(t, filepath.Join(worktree, ".build", "a.out"), 0o644)
	for _, dir := range []string{filepath.Join(module, "sub"), module} {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := CleanBuild(worktree); err != nil || n != 2 {
		t.Fatalf("clean %d %v", n, err)
	}
	requireEmptyBuild(t, worktree)
}

func TestCleanBuildRemovesDirectoryWithoutAnyPermission(t *testing.T) {
	worktree := t.TempDir()
	restoreWritable(t, worktree)
	locked := filepath.Join(worktree, ".build", "locked")
	writeBuildFile(t, filepath.Join(locked, "inner", "x"), 0o644)
	for _, dir := range []string{filepath.Join(locked, "inner"), locked} {
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := CleanBuild(worktree); err != nil || n != 1 {
		t.Fatalf("clean %d %v", n, err)
	}
	requireEmptyBuild(t, worktree)
}

// A link is removed as a link, also one inside a read-only directory: its
// target outside .build keeps its content and its mode.
func TestCleanBuildNeverFollowsSymbolicLinks(t *testing.T) {
	worktree := t.TempDir()
	restoreWritable(t, worktree)
	outside := filepath.Join(t.TempDir(), "shared")
	restoreWritable(t, outside)
	writeBuildFile(t, filepath.Join(outside, "pkg", "kept.go"), 0o444)
	for _, dir := range []string{filepath.Join(outside, "pkg"), outside} {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	build := filepath.Join(worktree, ".build")
	readOnly := filepath.Join(build, "cache")
	writeBuildFile(t, filepath.Join(readOnly, "x"), 0o444)
	for _, link := range []string{filepath.Join(build, "link"), filepath.Join(readOnly, "link")} {
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(readOnly, 0o555); err != nil {
		t.Fatal(err)
	}
	if n, err := CleanBuild(worktree); err != nil || n != 2 {
		t.Fatalf("clean %d %v", n, err)
	}
	requireEmptyBuild(t, worktree)
	requireMode(t, outside, 0o555)
	requireMode(t, filepath.Join(outside, "pkg"), 0o555)
	requireMode(t, filepath.Join(outside, "pkg", "kept.go"), 0o444)
}

// Only directories inside an entry get the owner's bits: a file that cannot
// be removed keeps its mode, .build itself keeps its mode, and the error
// names the entry.
func TestCleanBuildReportsThePathItCannotRemove(t *testing.T) {
	worktree := t.TempDir()
	build := filepath.Join(worktree, ".build")
	restoreWritable(t, worktree)
	writeBuildFile(t, filepath.Join(build, "kept"), 0o444)
	if err := os.Chmod(build, 0o555); err != nil {
		t.Fatal(err)
	}
	n, err := CleanBuild(worktree)
	if err == nil || n != 0 || !strings.Contains(err.Error(), "remove "+filepath.Join(build, "kept")+": ") {
		t.Fatalf("clean %d %v", n, err)
	}
	requireMode(t, build, 0o555)
	requireMode(t, filepath.Join(build, "kept"), 0o444)
}

// Before a worktree is removed, only the directories of its .build change:
// they get the owner's bits so that Git can delete them. Nothing is deleted,
// files keep their mode and links are not followed.
func TestMakeBuildWritableChangesOnlyDirectoriesAndDeletesNothing(t *testing.T) {
	worktree := t.TempDir()
	restoreWritable(t, worktree)
	outside := filepath.Join(t.TempDir(), "shared")
	restoreWritable(t, outside)
	writeBuildFile(t, filepath.Join(outside, "kept.go"), 0o444)
	build := filepath.Join(worktree, ".build")
	module := filepath.Join(build, "cache", "module")
	writeBuildFile(t, filepath.Join(module, "sub", "terminal.go"), 0o444)
	writeBuildFile(t, filepath.Join(build, ".gitkeep"), 0o644)
	if err := os.Symlink(outside, filepath.Join(module, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(module, "sub"), 0); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{module, build, outside} {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
	}
	if err := makeBuildWritable(worktree); err != nil {
		t.Fatal(err)
	}
	requireMode(t, build, 0o755)
	requireMode(t, filepath.Join(build, "cache"), 0o755)
	requireMode(t, module, 0o755)
	requireMode(t, filepath.Join(module, "sub"), 0o700)
	requireMode(t, filepath.Join(module, "sub", "terminal.go"), 0o444)
	requireMode(t, filepath.Join(build, ".gitkeep"), 0o644)
	requireMode(t, outside, 0o555)
	requireMode(t, filepath.Join(outside, "kept.go"), 0o444)
	if target, err := os.Readlink(filepath.Join(module, "link")); err != nil || target != outside {
		t.Fatalf("link %q %v", target, err)
	}
}

func TestMakeBuildWritableRefusesASymlinkedBuildAndAcceptsNone(t *testing.T) {
	if err := makeBuildWritable(t.TempDir()); err != nil {
		t.Fatalf("no .build: %v", err)
	}
	outside := t.TempDir()
	restoreWritable(t, outside)
	if err := os.Chmod(outside, 0o555); err != nil {
		t.Fatal(err)
	}
	linked := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(linked, ".build")); err != nil {
		t.Fatal(err)
	}
	if err := makeBuildWritable(linked); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("symlinked .build: %v", err)
	}
	requireMode(t, outside, 0o555)
}

// readOnlyBuildTree gives worktree an ignored .build with the read-only
// module directories Go leaves in a module cache.
func readOnlyBuildTree(t *testing.T, worktree string) {
	t.Helper()
	restoreWritable(t, worktree)
	info := filepath.Join(runLocalGit(t, worktree, "rev-parse", "--path-format=absolute", "--git-common-dir"), "info")
	if err := os.MkdirAll(info, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info, "exclude"), []byte(".build/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	module := filepath.Join(worktree, ".build", "qa", "gomodcache", "module@v1.0.0")
	writeBuildFile(t, filepath.Join(module, "terminal.go"), 0o444)
	if err := os.Chmod(module, 0o555); err != nil {
		t.Fatal(err)
	}
}
