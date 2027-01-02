package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func readBackupManifest(dir string) ([]saved, error) {
	c, err := load(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return nil, err
	}
	var files []saved
	if err := json.Unmarshal(c.Before, &files); err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, errors.New("empty backup manifest")
	}
	return files, nil
}

func restoreBackup(dir string) error {
	dir, err := physical(dir)
	if err != nil {
		return err
	}
	files, err := readBackupManifest(dir)
	if err != nil {
		return err
	}
	marker := files[len(files)-1].Path
	root := filepath.Dir(filepath.Dir(marker))
	if !filepath.IsAbs(root) || workspace.MarkerPath(root) != marker {
		return errors.New("backup manifest does not end with the workspace marker")
	}
	m := migration{root: root}
	unlock, err := m.lockStores()
	if err != nil {
		return err
	}
	defer unlock()
	return restoreFiles(root, dir, files)
}

func restoreFiles(root, dir string, files []saved) error {
	works, err := workspace.DefinedWork(root)
	if err != nil {
		return err
	}
	marker := workspace.MarkerPath(root)
	last := len(files) - 1
	if files[last].Path != marker {
		return errors.New("backup marker does not match workspace")
	}
	var failures []error
	directories := map[string]bool{}
	restore := func(i int) {
		entry := files[i]
		if (entry.Path == marker && i != last) || (entry.Path != marker && !isDataTarget(works, entry.Path)) {
			failures = append(failures, fmt.Errorf("%s: unexpected backup target", entry.Path))
			return
		}
		directories[filepath.Dir(entry.Path)] = true
		if err := entry.restore(dir, i); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", entry.Path, err))
		}
	}
	restore(last)
	for i := 0; i < last; i++ {
		restore(i)
	}
	markErr := markHumanInputStores(works, directories)
	if len(failures) > 0 {
		return errors.Join(fmt.Errorf("files not restored:\n%w", errors.Join(failures...)), markErr)
	}
	return markErr
}

func isDataTarget(works []workspace.ProjectWork, path string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	parent := filepath.Dir(path)
	for _, w := range works {
		if path == w.Registry() || (parent == w.Archive() && filepath.Ext(path) == ".yaml") {
			return true
		}
		if filepath.Ext(path) != ".json" {
			continue
		}
		if parent == filepath.Join(w.HumanInput(), "questions") || parent == filepath.Join(w.HumanInput(), "answers") || filepath.Dir(parent) == taskjournal.JournalDir(w) {
			return true
		}
	}
	return false
}

func (s saved) restore(dir string, index int) error {
	if s.File != fmt.Sprintf("%08d.original", index) || s.Mode != s.Mode.Perm() {
		return errors.New("invalid backup filename or mode")
	}
	original, err := load(filepath.Join(dir, s.File))
	if err != nil {
		return err
	}
	if hash(original.Before) != s.BeforeSHA256 {
		return errors.New("original file differs from backup digest")
	}
	verify := func(c change) bool { return c.Mode == s.Mode && hash(c.Before) == s.BeforeSHA256 }
	current, err := load(s.Path)
	if err != nil {
		return err
	}
	if verify(current) {
		return nil
	}
	if current.Mode != s.Mode || hash(current.Before) != s.AfterSHA256 {
		return errors.New("current file differs from recorded contents or mode")
	}
	if err := current.replace(current.Before, original.Before); err != nil {
		return err
	}
	current, err = load(s.Path)
	if err != nil {
		return err
	}
	if !verify(current) {
		return errors.New("restored file differs from original")
	}
	return nil
}
