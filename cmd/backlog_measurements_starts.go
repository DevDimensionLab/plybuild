package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

type startedAssignments struct {
	log, assignments func() (string, error)
}

func (a startedAssignments) Starts(day string, afterLine int) ([]workmeasure.Start, int, error) {
	dir, err := a.log()
	if err != nil {
		return nil, afterLine, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, day+".jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, afterLine, err
	}
	lines := bytes.Split(raw[:bytes.LastIndexByte(raw, '\n')+1], []byte("\n"))
	lines = lines[:len(lines)-1]
	var starts []workmeasure.Start
	for i := afterLine; i < len(lines); i++ {
		if len(bytes.TrimSpace(lines[i])) == 0 {
			continue
		}
		var entry agentchoice.Entry
		at, timeErr := time.Time{}, error(nil)
		if err := json.Unmarshal(lines[i], &entry); err == nil {
			at, timeErr = time.Parse(time.RFC3339, entry.At)
		} else {
			timeErr = err
		}
		switch {
		case timeErr != nil || entry.Event == "":
			starts = append(starts, workmeasure.Start{})
		case entry.Event == agentchoice.EventAssignmentStart:
			starts = append(starts, workmeasure.Start{ID: entry.ID, At: at, Assignment: entry.Target})
		}
	}
	return starts, len(lines), nil
}

func (a startedAssignments) Started(id string) (workmeasure.StartedSession, error) {
	dir, err := a.assignments()
	if err != nil {
		return workmeasure.StartedSession{}, err
	}
	lifecycle, err := assignment.Open(dir).Lifecycle(id)
	var failure *assignment.Error
	if errors.As(err, &failure) && failure.Class == assignment.ClassNotFound {
		return workmeasure.StartedSession{Settled: true}, nil
	}
	if err != nil {
		return workmeasure.StartedSession{}, err
	}
	started := workmeasure.StartedSession{Settled: lifecycle.State == assignment.StateDone}
	if lifecycle.StartedAgent != nil {
		started.Actor = lifecycle.StartedAgent.Actor
	}
	return started, nil
}

type startBindings struct {
	register func() (agentregister.Store, error)
}

func (b startBindings) Since(after time.Time, also []string) ([]workmeasure.StartBinding, error) {
	register, err := b.register()
	if err != nil {
		return nil, err
	}
	read, err := register.StartBindingsSince(after, also)
	bindings := make([]workmeasure.StartBinding, len(read))
	for i, binding := range read {
		bindings[i] = workmeasure.StartBinding(binding)
	}
	return bindings, err
}
