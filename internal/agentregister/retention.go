package agentregister

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type Removed struct {
	Path  string
	Bytes int64
}

type Retirement struct {
	Dead          []Record
	Remaining     []Record
	Conversations map[string][]Record
}

func (s Store) CleanAbsent(read func() Herdr, closedActor string, match func(Record) bool, busy func(Record) (bool, error), apply bool, prepare func(Retirement) error) ([]Removed, error) {
	for _, path := range []string{filepath.Dir(s.dir), s.dir} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("%s: not a directory", path)
		}
	}
	var removed []Removed
	err := s.withLock(func() error {
		records, invalid, err := s.List()
		if err != nil {
			return err
		}
		if len(invalid) > 0 {
			return fmt.Errorf("cannot determine agent identities: %s: %s", invalid[0].File, invalid[0].Error)
		}
		if !slices.ContainsFunc(records, match) {
			return nil
		}
		herdr := read()
		if herdr.Error != "" {
			return nil
		}
		observeAbsence(records, herdr, closedActor, s.now().UTC())
		group, err := retiringPosts(records, match, busy)
		if err != nil {
			return err
		}
		if len(group.Dead) == 0 {
			return nil
		}
		if err := prepare(group); err != nil {
			return err
		}
		removed, err = s.expirePosts(group.Dead, apply)
		return err
	})
	return removed, err
}

func retiringPosts(records []Record, match func(Record) bool, busy func(Record) (bool, error)) (Retirement, error) {
	group := Retirement{Conversations: make(map[string][]Record)}
	for _, r := range records {
		retire := !r.goneSince.IsZero() && match(r)
		if retire && busy != nil {
			inUse, err := busy(r)
			if err != nil {
				return Retirement{}, err
			}
			retire = !inUse
		}
		if !retire {
			group.Remaining = append(group.Remaining, r)
			continue
		}
		group.Dead = append(group.Dead, r)
		group.Conversations[ActorConversationID(r.Actor)] = []Record{r}
		if plannerKey(r) != "" {
			id := plannerConversationID(r.Project, r.Repo)
			group.Conversations[id] = lastPlannerPosts(group.Conversations[id], r)
		}
	}
	for _, r := range group.Remaining {
		if plannerKey(r) != "" {
			delete(group.Conversations, plannerConversationID(r.Project, r.Repo))
		}
	}
	return group, nil
}

func lastPlannerPosts(last []Record, r Record) []Record {
	if len(last) == 0 {
		return []Record{r}
	}
	prior := last[0]
	order := cmp.Or(r.goneSince.Compare(prior.goneSince), strings.Compare(r.RegisteredAt, prior.RegisteredAt))
	switch {
	case order > 0:
		return []Record{r}
	case order == 0:
		return append(last, r)
	default:
		return last
	}
}

func (r Record) WorkingDirectoryGone() bool {
	info, err := os.Stat(r.Cwd)
	return errors.Is(err, os.ErrNotExist) || (err == nil && !info.IsDir())
}

func observeAbsence(records []Record, herdr Herdr, closedActor string, now time.Time) {
	bound := Bind(records, herdr.Agents)
	known := map[int]bool{}
	paneOwners := map[string]string{}
	neededForBinding := map[string]bool{}
	for _, post := range records {
		binding := bound[post.Actor]
		for _, index := range binding.Indexes {
			known[index] = true
			live := herdr.Agents[index]
			if live.Pane != "" {
				paneOwners[live.Pane] = post.RegisteredAt
			}
			shown := live.Provider + ":" + live.Session
			if binding.Stale && post.HerdrSessionAtRegister != shown {
				neededForBinding[shown] = true
			}
		}
	}
	unboundNames, unboundPanes := map[string]bool{}, map[string]bool{}
	for i, live := range herdr.Agents {
		if !known[i] {
			unboundNames[live.Name] = true
			if live.Pane != "" {
				unboundPanes[live.Pane] = true
			}
		}
	}
	for i, r := range records {
		_, live := bound[r.Actor]
		owner, occupied := paneOwners[r.RegisteredPane]
		neverObserved := r.RegisteredPane == "" && r.ResumeWorkspace == "" && r.Actor != closedActor
		if live || neededForBinding[r.Actor] || unboundNames[r.Name] || unboundPanes[r.RegisteredPane] ||
			(occupied && r.RegisteredAt >= owner) || (neverObserved && !r.WorkingDirectoryGone()) {
			records[i].goneSince = time.Time{}
		} else if r.goneSince.IsZero() {
			records[i].goneSince = now
		}
	}
}

func (s Store) expirePosts(records []Record, apply bool) ([]Removed, error) {
	var removed []Removed
	var failures error
	for _, record := range records {
		path := s.path(record.Actor)
		info, err := os.Lstat(path)
		if err != nil {
			failures = errors.Join(failures, err)
			continue
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if apply {
			if err := os.Remove(path); err != nil {
				failures = errors.Join(failures, err)
				continue
			}
		}
		removed = append(removed, Removed{Path: path, Bytes: info.Size()})
	}
	return removed, failures
}
