package humaninput

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/storechange"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func RemoveExpired(work workspace.ProjectWork, cutoff time.Time, apply bool, keepWait func(string, backlog.Period) error) (int, error) {
	s := store{work}
	if err := privatestore.PhysicalPath(s.dir()); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var count int
	err := withLock(s, func() error {
		inv, err := openQuestionInventory(s)
		if err != nil {
			return err
		}
		defer inv.close()
		ids, err := inv.ids()
		if err != nil {
			return err
		}
		dirs, err := inv.factDirs()
		if err != nil {
			return err
		}
		present := map[string]bool{}
		var failures []error
		for _, id := range ids {
			present[id] = true
			if dirs.mayHaveState(id, StateWaiting) {
				continue
			}
			q, err := inv.view(id)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			period, err := questionWait(q)
			if err != nil {
				return err
			}
			if period.End.IsZero() || !period.End.Before(cutoff) {
				continue
			}
			if err := s.expireQuestion(inv.root, q, period, keepWait, apply); err != nil {
				failures = append(failures, err)
				continue
			}
			delete(present, id)
			count++
		}
		if apply {
			if err := removeOrphanFacts(s, present); err != nil {
				failures = append(failures, err)
			}
		}
		return errors.Join(failures...)
	})
	return count, err
}

func (s store) expireQuestion(root *os.Root, q Question, p backlog.Period, keepWait func(string, backlog.Period) error, apply bool) error {
	for _, id := range q.BacklogItems {
		if err := keepWait(id, p); err != nil {
			return err
		}
	}
	if !apply {
		return nil
	}
	return s.removeFact(root, q.QuestionID+".json")
}

func removeOrphanFacts(s store, present map[string]bool) error {
	if err := workspace.PlatformSyncDirectory(filepath.Join(s.dir(), "questions")); err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, kind := range stateKinds {
		root, entries, err := openFactDir(s, kind)
		if err != nil {
			return err
		}
		if root == nil {
			continue
		}
		err = s.removeAbsent(root, entries, present)
		_ = root.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func (s store) removeAbsent(root *os.Root, entries []os.DirEntry, present map[string]bool) error {
	removed := false
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !isQuestionFile(entry) || present[id] {
			continue
		}
		if err := s.removeFact(root, entry.Name()); err != nil {
			return err
		}
		removed = true
	}
	if removed {
		return workspace.PlatformSyncDirectory(root.Name())
	}
	return nil
}

func (s store) removeFact(root *os.Root, name string) error {
	if err := root.Remove(name); err != nil {
		return err
	}
	return storechange.Mark(s.dir())
}
