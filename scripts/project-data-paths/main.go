package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type change struct {
	Path         string
	File         string
	BeforeSHA256 string
	AfterSHA256  string
	Mode         fs.FileMode
	before       []byte
	after        []byte
}

func main() {
	wrapper := flag.String("wrapper", "", "physical wrapper directory of the Project")
	apply := flag.Bool("apply", false, "write the conversion after the backup")
	backupParent := flag.String("backup-parent", "", "existing directory for the backup")
	restore := flag.String("restore", "", "restore the files from this backup directory")
	flag.Parse()
	var err error
	switch {
	case *restore != "":
		err = restoreBackup(*restore)
	case *wrapper == "" || !filepath.IsAbs(*wrapper) || filepath.Clean(*wrapper) != *wrapper:
		err = errors.New("--wrapper must be an absolute clean directory")
	default:
		err = run(*wrapper, *apply, *backupParent)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(wrapper string, apply bool, backupParent string) error {
	unlock, err := lockStores(wrapper)
	if err != nil {
		return err
	}
	defer unlock()
	changes, err := plan(wrapper)
	if err != nil {
		return err
	}
	fmt.Printf("%d files to convert\n", len(changes))
	if !apply || len(changes) == 0 {
		return nil
	}
	if backupParent == "" {
		return errors.New("--apply needs --backup-parent")
	}
	backup, err := writeBackup(backupParent, changes)
	if err != nil {
		return err
	}
	fmt.Println("backup", backup)
	for _, c := range changes {
		if err := atomicfile.Replace(c.Path, c.after, c.Mode.Perm()); err != nil {
			return fmt.Errorf("write %s (restore with --restore %s): %w", c.Path, backup, err)
		}
	}
	fmt.Printf("converted %d files\n", len(changes))
	return nil
}

func lockStores(wrapper string) (func(), error) {
	var held []*filelock.Lock
	unlock := func() {
		for _, lock := range held {
			lock.Release()
		}
	}
	for _, path := range []string{filepath.Join(wrapper, "data", "loop", "locks", ".jobs.lock"), filepath.Join(wrapper, "data", "backlog-measurements", "write.lock")} {
		if _, err := os.Stat(filepath.Dir(filepath.Dir(path))); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			unlock()
			return nil, err
		}
		lock, err := filelock.Acquire(path, filelock.Options{Nonblocking: true})
		if err != nil {
			unlock()
			return nil, fmt.Errorf("ply is writing %s; run again when it is done: %w", filepath.Dir(path), err)
		}
		held = append(held, lock)
	}
	return unlock, nil
}

func plan(wrapper string) ([]change, error) {
	data := filepath.Join(wrapper, "data")
	var changes []change
	jobs, err := filepath.Glob(filepath.Join(data, "loop", "jobs", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range jobs {
		c, err := convert(path, fieldsOf(wrapper, "cwd", "worktree_parent"))
		if err != nil {
			return nil, err
		}
		changes = append(changes, c...)
	}
	tokens := filepath.Join(data, "backlog-measurements", "tokens")
	c, err := convert(filepath.Join(tokens, "copies.json"), copiesOf(wrapper))
	if err != nil {
		return nil, err
	}
	changes = append(changes, c...)
	sessions, err := filepath.Glob(filepath.Join(tokens, "sessions", "*.json"))
	if err != nil {
		return nil, err
	}
	for _, path := range sessions {
		c, err := convert(path, fieldsOf(wrapper, "copy"))
		if err != nil {
			return nil, err
		}
		changes = append(changes, c...)
	}
	return changes, nil
}

func storeFields(wrapper string, record map[string]json.RawMessage, fields ...string) error {
	for _, field := range fields {
		raw, ok := record[field]
		if !ok {
			continue
		}
		var path string
		if err := json.Unmarshal(raw, &path); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		stored, err := json.Marshal(workspace.StorePath(wrapper, path))
		if err != nil {
			return err
		}
		record[field] = stored
	}
	return nil
}

func fieldsOf(wrapper string, fields ...string) func([]byte) (any, error) {
	return func(raw []byte) (any, error) {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(raw, &record); err != nil {
			return nil, err
		}
		return record, storeFields(wrapper, record, fields...)
	}
}

func copiesOf(wrapper string) func([]byte) (any, error) {
	return func(raw []byte) (any, error) {
		var copies map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &copies); err != nil {
			return nil, err
		}
		converted := map[string]map[string]json.RawMessage{}
		for key, copy := range copies {
			if err := storeFields(wrapper, copy, "path"); err != nil {
				return nil, err
			}
			stored := workspace.StorePath(wrapper, key)
			if _, taken := converted[stored]; taken {
				return nil, fmt.Errorf("two working copies store as %s", stored)
			}
			converted[stored] = copy
		}
		return converted, nil
	}
}

func convert(path string, transform func([]byte) (any, error)) ([]change, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	value, err := transform(before)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	after, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	after = append(after, '\n')
	if equalJSON(before, after) {
		return nil, nil
	}
	return []change{{Path: path, Mode: info.Mode(), BeforeSHA256: digest(before), AfterSHA256: digest(after), before: before, after: after}}, nil
}

func equalJSON(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ja, _ := json.Marshal(x)
	jb, _ := json.Marshal(y)
	return string(ja) == string(jb)
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeBackup(parent string, changes []change) (string, error) {
	dir, err := os.MkdirTemp(parent, "project-data-paths-")
	if err != nil {
		return "", err
	}
	for i := range changes {
		changes[i].File = fmt.Sprintf("%08d.original", i)
		if err := os.WriteFile(filepath.Join(dir, changes[i].File), changes[i].before, 0o600); err != nil {
			return "", err
		}
	}
	manifest, err := json.Marshal(changes)
	if err != nil {
		return "", err
	}
	return dir, os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0o600)
}

func restoreBackup(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	var changes []change
	if err := json.Unmarshal(raw, &changes); err != nil {
		return err
	}
	var changed []string
	var converted []change
	for _, c := range changes {
		current, err := os.ReadFile(c.Path)
		switch {
		case err == nil && digest(current) == c.AfterSHA256:
			converted = append(converted, c)
		case err == nil && digest(current) == c.BeforeSHA256:
		default:
			changed = append(changed, c.Path)
		}
	}
	if len(changed) != 0 {
		return fmt.Errorf("changed since the conversion, nothing restored: %s", strings.Join(changed, ", "))
	}
	for _, c := range converted {
		original, err := os.ReadFile(filepath.Join(dir, c.File))
		if err != nil {
			return err
		}
		if digest(original) != c.BeforeSHA256 {
			return fmt.Errorf("backup of %s does not match its digest", c.Path)
		}
		if err := atomicfile.Replace(c.Path, original, c.Mode.Perm()); err != nil {
			return err
		}
	}
	fmt.Printf("restored %d files\n", len(converted))
	return nil
}
