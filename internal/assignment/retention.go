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
)

func (s Store) RemoveDoneBefore(cutoff time.Time, apply bool) (int, error) {
	if _, err := os.Lstat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, lockName), s.lock)
	if err != nil {
		return 0, &Error{Class: ClassIOError, Detail: "lock assignments"}
	}
	removed, err := s.removeDoneBeforeLocked(cutoff, apply)
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		return removed, ioError("release assignments lock after removing", releaseErr)
	}
	return removed, err
}

func (s Store) removeDoneBeforeLocked(cutoff time.Time, apply bool) (int, error) {
	last, err := s.lastNumber()
	if err != nil {
		return 0, err
	}
	ids, err := s.storedIDs(func(string, string) {})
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
		if s.doneBefore(id, cutoff) {
			expired = append(expired, id)
		}
	}
	if !apply {
		return len(expired), nil
	}
	var failure error
	removed := 0
	for _, id := range expired {
		if err := s.remove(s.path(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failure = cmp.Or(failure, ioError("remove "+id, err))
			continue
		}
		delete(stored, id)
		removed++
	}
	if err := s.syncDir(s.dir); err != nil {
		return removed, cmp.Or(failure, ioError("sync assignments directory", err))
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

func (s Store) doneBefore(id string, cutoff time.Time) bool {
	l, _, err := s.readLifecycle(id)
	if err != nil || l.Done == nil {
		return false
	}
	at, err := time.Parse(timeLayout, l.Done.At)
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
		if err := s.remove(filepath.Join(path, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failure = cmp.Or(failure, ioError("remove "+directory+"/"+name, err))
		}
	}
	return failure
}
