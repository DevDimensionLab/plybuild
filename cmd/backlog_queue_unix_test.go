//go:build !windows

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"golang.org/x/sys/unix"
)

func backlogLockIsFree(t *testing.T, dir string) bool {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return false
	}
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
	return true
}

func TestAQueueReadingThatOverlapsAStartAndACloseGivesAnOrderThatExisted(t *testing.T) {
	w := newQueueWorld(t)
	w.backlog(t, "queue", "add", w.s1, "--project", "example")
	w.backlog(t, "queue", "add", w.s2, "--project", "example")
	resolve := backlogDirectory(func(id workspace.ProjectID) (workspace.ProjectResult, error) {
		return workspace.ShowProject(w.d.Dependencies, id)
	}, w.readers)
	var overlap sync.Once
	command := newBacklogCommandWithDirectory(w.d.Files, func(project string) (backlogPaths, error) {
		paths, err := resolve(project)
		epics := paths.inWork
		paths.inWork = func() (map[string]bool, error) {
			inWork, err := epics()
			overlap.Do(func() {
				if !backlogLockIsFree(t, w.dir) {
					return
				}
				if result, err := w.start("work", w.s1, "plan-a"); err != nil {
					t.Errorf("start during the reading = %s, %v", result.Outcome, err)
				}
				if _, err := w.store.SetStatus(w.s2, backlog.StatusDone); err != nil {
					t.Error(err)
				}
			})
			return inWork, err
		}
		return paths, err
	})
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"queue", "list", "--project", "example", "--format", "json"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	read := decodeBacklogQueue(t, stdout.String()).Items
	existed := [][]backlog.QueueEntry{
		{{ID: w.s1, Agent: "plan-a", Next: true, Startable: true}, {ID: w.s2, Agent: "plan-a"}},
		{{ID: w.s2, Agent: "plan-a", Next: true, Startable: true}},
		{},
	}
	if !slices.ContainsFunc(existed, func(state []backlog.QueueEntry) bool { return slices.Equal(state, read) }) {
		t.Fatalf("the reading gave %+v, which the queue never was", read)
	}
}
