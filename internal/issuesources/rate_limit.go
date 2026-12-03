package issuesources

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

func rateLimitStateError() *SourceError {
	return &SourceError{Code: codeFailed, Description: "Could not read or update the issue source rate limit state."}
}

func (run issueRun) rateLimit(name string) (time.Time, error) {
	if run.stateErr != nil {
		return time.Time{}, run.stateErr
	}
	state, err := readRateLimits(run.statePath)
	return state[name], err
}

func readRateLimits(path string) (map[string]time.Time, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return make(map[string]time.Time), nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("issue source rate limit state is not a regular file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var state map[string]time.Time
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if state == nil {
		return nil, errors.New("issue source rate limit state must be an object")
	}
	return state, nil
}

func (run issueRun) rememberRateLimit(name string, until time.Time) error {
	return run.updateRateLimits(func(state map[string]time.Time) bool {
		if !until.After(state[name]) {
			return false
		}
		state[name] = until
		return true
	})
}

func (run issueRun) clearRateLimit(name string, observed time.Time) error {
	return run.updateRateLimits(func(state map[string]time.Time) bool {
		// A concurrent call may have stored a newer limit while this source ran.
		if !state[name].Equal(observed) {
			return false
		}
		delete(state, name)
		return true
	})
}

func (run issueRun) updateRateLimits(update func(map[string]time.Time) bool) (err error) {
	path := run.statePath
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(path+".lock", filelock.Options{})
	if err != nil {
		return err
	}
	defer func() {
		if releaseErr := lock.Release(); releaseErr != nil {
			err = errors.Join(err, releaseErr)
		}
	}()
	state, err := readRateLimits(path)
	if err != nil || !update(state) {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return atomicfile.Replace(path, append(data, '\n'), 0o600)
}
