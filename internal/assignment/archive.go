package assignment

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/storechange"
)

const archiveDir = "archive"

func (s Store) archiveDirectory() (string, error) {
	path := filepath.Join(s.dir, archiveDir)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", ioError("inspect assignments archive", err)
	}
	if !info.IsDir() {
		return "", invalid("archive is not a directory")
	}
	return path, nil
}

func (s Store) archiveCompleted(id string) error {
	dir := filepath.Join(s.dir, archiveDir)
	if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return ioError("create assignments archive", err)
	}
	if _, err := s.archiveDirectory(); err != nil {
		return err
	}
	source, dest := s.path(id), filepath.Join(dir, id+fileSuffix)
	if _, err := os.Lstat(dest); errors.Is(err, fs.ErrNotExist) {
		if err := os.Rename(source, dest); err != nil {
			return ioError("archive "+id, err)
		}
		if err := storechange.Mark(s.dir); err != nil {
			return ioError("mark archived "+id, err)
		}
	} else if err != nil {
		return ioError("inspect archived "+id, err)
	} else if _, err := os.Lstat(source); !errors.Is(err, fs.ErrNotExist) {
		return invalid(id + " exists in both assignment directories")
	}
	for _, path := range []string{dir, s.dir} {
		if err := s.syncDir(path); err != nil {
			return ioError("sync assignments archive", err)
		}
	}
	return nil
}
