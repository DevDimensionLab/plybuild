package taskwork

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// CleanBuild removes the entries of worktree/.build and returns how many.
// Go leaves the directories of an unpacked module read-only, so an entry that
// cannot be removed for lack of permission gets the owner's permission bits on
// each real directory inside it, never on files, and is removed again. Every
// operation goes through the opened .build directory, so no name is resolved
// outside it.
func CleanBuild(worktree string) (int, error) {
	root, err := openBuild(worktree)
	if err != nil || root == nil {
		return 0, err
	}
	defer func() { _ = root.Close() }() // The directory handle has no buffered writes.
	entries, err := readRootDirectory(root, ".")
	if err != nil {
		return 0, err
	}
	for i, entry := range entries {
		if err = RemoveBuildEntry(root, entry.Name()); err != nil {
			return i, fmt.Errorf("remove %s: %w", filepath.Join(root.Name(), entry.Name()), err)
		}
	}
	return len(entries), nil
}

// openBuild opens worktree/.build as a root, or returns nil when the worktree
// has none. It refuses a .build that is not a real directory, and one that
// was replaced between that check and the open.
func openBuild(worktree string) (*os.Root, error) {
	dir := filepath.Join(worktree, ".build")
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err == nil && !os.SameFile(info, opened) {
		err = fmt.Errorf("%s was replaced while it was opened", dir)
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

func readRootDirectory(root *os.Root, name string) ([]fs.DirEntry, error) {
	dir, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }() // The directory handle has no buffered writes.
	return dir.ReadDir(-1)
}

// RemoveBuildEntry removes a rooted entry, retrying after giving the owner
// access to its real directories if deletion fails for lack of permission.
func RemoveBuildEntry(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if err = makeDirectoriesWritable(root, name); err != nil {
		return err
	}
	return root.RemoveAll(name)
}

// makeDirectoriesWritable gives name, when it is a real directory in root,
// and each real directory inside it the owner's permission bits. Files and
// symbolic links are left as they are.
func makeDirectoriesWritable(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil || !info.IsDir() {
		return err
	}
	if mode := info.Mode().Perm(); mode&0o700 != 0o700 {
		if err = root.Chmod(name, mode|0o700); err != nil {
			return err
		}
	}
	entries, err := readRootDirectory(root, name)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if err = makeDirectoriesWritable(root, filepath.Join(name, entry.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

// makeBuildWritable gives .build of a worktree that Git is about to remove,
// and each real directory in it, the owner's permission bits. Git drops its
// record of a worktree even when it cannot delete a read-only directory in
// it, and the directory would stay behind. Nothing is deleted here: Git
// removes the content, tracked or not.
func makeBuildWritable(worktree string) error {
	root, err := openBuild(worktree)
	if err == nil && root != nil {
		defer func() { _ = root.Close() }() // The directory handle has no buffered writes.
		err = makeDirectoriesWritable(root, ".")
	}
	if err != nil {
		return workspace.WorkError(workspace.ErrorWorkIO, fmt.Sprintf("cannot make .build writable before removing worktree %s: %v", worktree, err), err)
	}
	return nil
}
