package assignment

import (
	"cmp"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/storechange"
)

func (s Store) RemoveDoneBefore(cutoff time.Time, apply bool, keep func(StartedAgent) bool) (int, error) {
	if _, err := os.Lstat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, lockName), s.lock)
	if err != nil {
		return 0, &Error{Class: ClassIOError, Detail: "lock assignments"}
	}
	removed, err := s.removeDoneLocked(cutoff, apply, keep)
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		return removed, ioError("release assignments lock after removing", releaseErr)
	}
	return removed, err
}

func (s Store) removeDoneLocked(cutoff time.Time, apply bool, keep func(StartedAgent) bool) (int, error) {
	last, err := s.lastNumber()
	if err != nil {
		return 0, err
	}
	ids, err := s.storedIDs(true, func(string, string) {})
	if err != nil {
		return 0, err
	}
	if len(ids) > 0 && idNumber(ids[len(ids)-1]) > last {
		return 0, invalid("the id counter " + counterName + " is behind " + ids[len(ids)-1])
	}
	stored := map[string]bool{}
	var expired []string
	for _, id := range ids {
		stored[id] = true
		l, _, err := s.readLifecycle(id)
		if err != nil {
			continue
		}
		if doneBefore(l, cutoff) && (l.StartedAgent == nil || keep == nil || !keep(*l.StartedAgent)) {
			expired = append(expired, id)
		}
	}
	if !apply {
		return len(expired), nil
	}
	dir, err := s.archiveDirectory()
	if err != nil {
		return 0, err
	}
	var failure error
	var removed int
	for _, id := range expired {
		path := s.path(id)
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) && dir != "" {
			path = filepath.Join(dir, id+fileSuffix)
		}
		if err := s.removeData(path); err != nil {
			failure = cmp.Or(failure, ioError("remove "+id, err))
			continue
		}
		delete(stored, id)
		removed++
	}
	if err := s.syncDir(s.dir); err != nil {
		return removed, cmp.Or(failure, ioError("sync assignments directory", err))
	}
	if dir != "" {
		if err := s.syncDir(dir); err != nil {
			return removed, cmp.Or(failure, ioError("sync assignments archive", err))
		}
	}
	for _, directory := range []string{lifecycleDir, DeliveryDirectory} {
		failure = cmp.Or(failure, s.removeFilesWithoutAssignment(directory, stored))
	}
	return removed, failure
}

func idNumber(id string) int {
	number, _ := strconv.Atoi(strings.TrimPrefix(id, "ASSIGNMENT-"))
	return number
}

func doneBefore(l Lifecycle, cutoff time.Time) bool {
	return l.Done != nil && timestampBefore(l.Done.At, cutoff)
}

func timestampBefore(timestamp string, cutoff time.Time) bool {
	at, err := time.Parse(timeLayout, timestamp)
	return err == nil && at.Before(cutoff)
}

func (s Store) removeFilesWithoutAssignment(directory string, stored map[string]bool) error {
	path := filepath.Join(s.dir, directory)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return ioError("inspect "+directory, err)
	}
	if !info.IsDir() {
		return invalid(directory + " is not a directory")
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return ioError("read "+directory, err)
	}
	var failure error
	for _, entry := range entries {
		name := entry.Name()
		if !filePattern.MatchString(name) || stored[strings.TrimSuffix(name, fileSuffix)] {
			continue
		}
		if err := s.removeData(filepath.Join(path, name)); err != nil {
			failure = cmp.Or(failure, ioError("remove "+directory+"/"+name, err))
		}
	}
	return failure
}

func (s Store) removeData(path string) error {
	err := s.remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return storechange.Mark(s.dir)
}
