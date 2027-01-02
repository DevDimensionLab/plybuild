package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/storechange"
	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type change struct {
	Path          string
	Mode          os.FileMode
	Before, After []byte
}

func load(path string) (change, error) {
	c := change{Path: path}
	root, err := privatestore.OpenPhysicalDir(filepath.Dir(path))
	if err != nil {
		return c, err
	}
	defer root.Close()
	name := filepath.Base(path)
	st, err := root.Lstat(name)
	if err != nil {
		return c, err
	}
	if !st.Mode().IsRegular() {
		return c, fmt.Errorf("%s must be a regular file", path)
	}
	f, err := root.Open(name)
	if err != nil {
		return c, err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return c, err
	}
	if !os.SameFile(st, opened) {
		return c, fmt.Errorf("%s changed while opening", path)
	}
	c.Mode = st.Mode().Perm()
	c.Before, err = io.ReadAll(f)
	return c, err
}

func (m *migration) lockStores() (func(), error) {
	var locks []*filelock.Lock
	unlock := func() {
		for i := len(locks) - 1; i >= 0; i-- {
			locks[i].Release()
		}
	}
	acquire := func(path string) error {
		if err := mkdirPhysical(filepath.Dir(path)); err != nil {
			return err
		}
		l, err := filelock.Acquire(path, filelock.Options{Nonblocking: true})
		if err != nil {
			return err
		}
		locks = append(locks, l)
		return nil
	}
	err := func() error {
		for _, name := range []string{"projects.lock", "work-ids.lock"} {
			if err := acquire(filepath.Join(m.root, workspace.MarkerDirectory, name)); err != nil {
				return err
			}
		}
		works, err := workspace.DefinedWork(m.root)
		if err != nil {
			return err
		}
		for _, w := range works {
			if err := acquire(w.Lock()); err != nil {
				return err
			}
			if err := acquire(filepath.Join(w.HumanInput(), "store.lock")); err != nil {
				return err
			}
		}
		if m.old == "" {
			// Interrupted conversions can contain both registry formats.
			for _, w := range works {
				dirs, err := entries(taskjournal.JournalDir(w))
				if err != nil {
					return err
				}
				for _, dir := range dirs {
					if !dir.IsDir() {
						continue
					}
					if err := acquire(filepath.Join(taskjournal.JournalDir(w), dir.Name(), "append.lock")); err != nil {
						return err
					}
				}
			}
			return nil
		}
		var inventory struct {
			Tasks []struct {
				ID      string `json:"task_id"`
				Project string `json:"project_id"`
			}
		}
		if err := m.readCLI(m.old, &inventory, "workspace", "task", "list", "--all"); err != nil {
			return err
		}
		for _, w := range works {
			for _, t := range inventory.Tasks {
				if t.Project == string(w.Project) {
					if err := acquire(filepath.Join(taskjournal.JournalDir(w), t.ID, "append.lock")); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}()
	if err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

func mkdirPhysical(path string) error {
	if _, err := physical(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := mkdirPhysical(filepath.Dir(path)); err != nil {
		return err
	}
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	_, err := physical(path)
	return err
}

func durableFile(path string, b []byte, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

func (c change) replace(from, to []byte) error {
	return c.replaceWith(from, to, os.Rename)
}

func (c change) replaceWith(from, to []byte, rename func(string, string) error) error {
	current, err := load(c.Path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current.Before, from) || c.Mode != current.Mode {
		return fmt.Errorf("refusing to overwrite changed file %s", c.Path)
	}
	dir := filepath.Dir(c.Path)
	f, err := os.CreateTemp(dir, ".publish-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(to); err == nil {
		err = f.Chmod(c.Mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = rename(name, c.Path); err != nil {
		return err
	}
	return workspace.PlatformSyncDirectory(dir)
}

type saved struct {
	Path, File, BeforeSHA256, AfterSHA256 string
	Mode                                  os.FileMode
}

func (m *migration) backup(parent string) (string, error) {
	dir, err := os.MkdirTemp(parent, "workspace-paths-")
	if err != nil {
		return "", err
	}
	manifest := []saved{}
	for i, c := range m.files {
		name := fmt.Sprintf("%08d.original", i)
		if err := durableFile(filepath.Join(dir, name), c.Before, 0600); err != nil {
			return dir, err
		}
		reopened, err := load(filepath.Join(dir, name))
		if err != nil {
			return dir, err
		}
		if !bytes.Equal(c.Before, reopened.Before) {
			return dir, fmt.Errorf("backup verification failed: %s", name)
		}
		manifest = append(manifest, saved{c.Path, name, hash(c.Before), hash(c.After), c.Mode})
	}
	b, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return dir, err
	}
	if err := durableFile(filepath.Join(dir, "manifest.json"), b, 0600); err != nil {
		return dir, err
	}
	binary, err := load(m.candidate)
	if err != nil {
		return dir, err
	}
	program, err := os.Executable()
	if err != nil {
		return dir, err
	}
	recipe := fmt.Sprintf("Gjenoppretting av workspace %s\n\nStans skriving. Kjør %q --restore %q. Programmet kontrollerer originalfilene og målfilene mot manifest.json, legger tilbake markøren først og oppgir alle filer som gjenstår. Avklar eventuelle senere endringer før ny kjøring.\n\nNår alle data er gjenopprettet, bruk ply-install fra den verifiserte leveransepakken med --rollback --destination %q --sha256 sha256:%s. Bekreft format 11 med ply version --format json før skriverne slippes til.\n", m.root, program, dir, m.candidate, hash(binary.Before))
	if err := durableFile(filepath.Join(dir, "GJENOPPRETTING.txt"), []byte(recipe), 0600); err != nil {
		return dir, err
	}
	if err := workspace.PlatformSyncDirectory(dir); err != nil {
		return dir, err
	}
	return dir, workspace.PlatformSyncDirectory(parent)
}

func markHumanInputStores(works []workspace.ProjectWork, directories map[string]bool) error {
	var failures []error
	for _, work := range works {
		store := work.HumanInput()
		if directories[filepath.Join(store, "questions")] || directories[filepath.Join(store, "answers")] {
			if err := storechange.Mark(store); err != nil {
				failures = append(failures, fmt.Errorf("mark human input for %s: %w", work.Project, err))
			}
		}
	}
	return errors.Join(failures...)
}

func (m *migration) apply(parent string) error {
	works, err := workspace.DefinedWork(m.root)
	if err != nil {
		return err
	}
	dir, err := m.backup(parent)
	if err != nil {
		return err
	}
	fmt.Println("verified backup", dir)
	rollback := func(cause error) error {
		files, err := readBackupManifest(dir)
		if err == nil {
			err = restoreFiles(m.root, dir, files)
		}
		if err != nil {
			return errors.Join(cause, fmt.Errorf("incomplete recovery from %s: %w", dir, err))
		}
		return fmt.Errorf("restored original data after failed conversion: %w", cause)
	}
	directories := map[string]bool{}
	for _, c := range m.files {
		if err := c.replace(c.Before, c.After); err != nil {
			return rollback(err)
		}
		directories[filepath.Dir(c.Path)] = true
	}
	if err := markHumanInputStores(works, directories); err != nil {
		return rollback(err)
	}
	for _, c := range m.files {
		disk, err := load(c.Path)
		if err != nil {
			return rollback(err)
		}
		if disk.Mode != c.Mode || !bytes.Equal(disk.Before, c.After) {
			return rollback(fmt.Errorf("readback differs: %s", c.Path))
		}
	}
	ids, err := m.afterIDs()
	if err != nil {
		return rollback(err)
	}
	sort.Strings(ids)
	for _, id := range ids {
		fmt.Println("after", id)
	}
	if !slices.Equal(ids, m.ids) {
		return rollback(errors.New("ID lists differ"))
	}
	return nil
}
