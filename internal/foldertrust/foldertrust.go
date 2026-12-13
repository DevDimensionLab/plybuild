// Package foldertrust registers the working directory for a provider launch.
package foldertrust

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/gitrepo"
)

type Result struct{ Status, Path, File string }

const (
	Present = "present"
	Written = "written"
	Failed  = "failed"
)

func Ensure(ctx context.Context, provider, cwd string, env []string, state string) (Result, error) {
	r, err := ensure(ctx, provider, cwd, env, state, nil)
	if err != nil {
		r.Status = Failed
	}
	return r, err
}

func trustPath(ctx context.Context, cwd string) (string, error) {
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	runner := process.SystemRunner().Runner
	id, err := gitrepo.IdentifyWithin(ctx, runner, dir, os.Getenv("GIT_CEILING_DIRECTORIES"))
	if errors.Is(err, gitrepo.ErrNotRepository) {
		return dir, nil
	}
	if err != nil {
		return "", err
	}
	if !id.Worktree {
		return dir, nil
	}
	root := id.Toplevel
	if filepath.Base(id.CommonDir) == ".git" {
		root = filepath.Dir(id.CommonDir)
	}
	return filepath.EvalSymlinks(root)
}

func configFile(provider, cwd string, env []string) (string, error) {
	key, file, fallback := "CLAUDE_CONFIG_DIR", ".claude.json", ""
	switch provider {
	case "codex":
		key, file, fallback = "CODEX_HOME", "config.toml", ".codex"
	case "claude":
	default:
		return "", fmt.Errorf("unknown provider %q", provider)
	}
	dir := os.Getenv(key)
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, key+"="); ok {
			dir = value
		}
	}
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, fallback)
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cwd, dir)
	}
	return filepath.Join(dir, file), nil
}

var errChanged = errors.New("configuration changed before replacement")

func ensure(ctx context.Context, provider, cwd string, env []string, state string, beforeRename func()) (r Result, err error) {
	r.File, err = configFile(provider, cwd, env)
	if err != nil {
		return r, err
	}
	target, err := filepath.EvalSymlinks(r.File)
	if err != nil {
		return r, err
	}
	r.File = target
	r.Path, err = trustPath(ctx, cwd)
	if err != nil {
		return r, err
	}
	if !utf8.ValidString(r.Path) {
		return r, errors.New("folder path is not valid UTF-8")
	}
	if err = os.MkdirAll(state, 0700); err != nil {
		return r, err
	}
	lock, err := acquireLock(ctx, filepath.Join(state, "folder-trust.lock"))
	if err != nil {
		return r, err
	}
	defer func() {
		if e := lock.Release(); e != nil {
			err = errors.Join(err, e)
		}
	}()
	update := claudeUpdate
	if provider == "codex" {
		update = codexUpdate
	}
	r.Status, err = register(target, r.Path, update, beforeRename)
	return r, err
}

// Five attempts allow a concurrent start to finish without letting a held
// lock delay launch indefinitely.
func acquireLock(ctx context.Context, path string) (*filelock.Lock, error) {
	const attempts = 5
	for attempt := 1; ; attempt++ {
		lock, err := filelock.Acquire(path, filelock.Options{Nonblocking: true})
		if !errors.Is(err, filelock.ErrBusy) || attempt == attempts {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// A concurrent edit can trigger at most three rereads of the configuration.
func register(target, path string, update func([]byte, string) ([]byte, error), beforeRename func()) (string, error) {
	for attempt := 0; attempt <= 3; attempt++ {
		data, info, err := snapshot(target)
		if err != nil {
			return "", err
		}
		next, err := update(data, path)
		if err != nil {
			return "", err
		}
		if next == nil {
			return Present, nil
		}
		err = atomicfile.ReplaceWhen(target, next, info.Mode(), func() error {
			if beforeRename != nil {
				beforeRename()
			}
			now, err := os.Lstat(target)
			if err != nil {
				return err
			}
			if !os.SameFile(now, info) || now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) || now.Mode() != info.Mode() {
				return errChanged
			}
			return nil
		})
		if errors.Is(err, errChanged) {
			continue
		}
		if err != nil {
			return "", err
		}
		data, err = os.ReadFile(target)
		if err != nil {
			return "", err
		}
		next, err = update(data, path)
		if err != nil {
			return "", err
		}
		if next != nil {
			return "", errors.New("trust entry missing after replacement")
		}
		return Written, nil
	}
	return "", errChanged
}

func snapshot(path string) ([]byte, os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, errors.New("configuration must be a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err = f.Stat()
	if err != nil {
		return nil, nil, err
	}
	data, err := io.ReadAll(f)
	return data, info, err
}
