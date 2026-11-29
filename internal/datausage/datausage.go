// Package datausage counts the regular files and symlinks below a directory
// by a category its caller derives from each file's path segments. Symlinks
// are measured with lstat and never followed; directories are not counted.
package datausage

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Count is the size and number of files of one category.
type Count struct {
	Bytes int64
	Files int
}

// ErrUnreadable is returned when a file or directory cannot be read; its
// message carries no path.
var ErrUnreadable = errors.New("a data file or directory cannot be read")

// Walk adds every file below root to counts under category(segments), where
// segments is its path relative to root. A missing root counts nothing.
func Walk(root string, category func(segments []string) string, counts map[string]*Count) error {
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return ErrUnreadable
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return ErrUnreadable
		}
		relative, _ := filepath.Rel(root, path)
		name := category(strings.Split(filepath.ToSlash(relative), "/"))
		count := counts[name]
		if count == nil {
			count = &Count{}
			counts[name] = count
		}
		count.Bytes += info.Size()
		count.Files++
		return nil
	})
}
