package loop

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

const (
	RunKind      = "PlyLoopRun@1"
	RunListKind  = "PlyLoopRunList@1"
	DefaultLimit = 20
	MaxLimit     = 200
)

type Status string

const (
	Running      Status = "running"
	OK           Status = "ok"
	Failed       Status = "failed"
	Timeout      Status = "timeout"
	AgentMissing Status = "agent_missing"
	Interrupted  Status = "interrupted"
	Skipped      Status = "skipped"
)

type runDocument struct {
	Run
	ProcessGroup int `json:"process_group,omitempty"`
}

type Run struct {
	processGroup  int
	Kind          string       `json:"kind"`
	SchemaVersion int          `json:"schema_version"`
	ID            string       `json:"id"`
	Project       string       `json:"project"`
	Job           string       `json:"job"`
	Status        Status       `json:"status"`
	Outcome       string       `json:"outcome,omitempty"`
	StartedAt     time.Time    `json:"started_at"`
	Trigger       string       `json:"trigger"`
	PID           int          `json:"pid"`
	EndedAt       *time.Time   `json:"ended_at"`
	DurationMS    *int64       `json:"duration_ms"`
	ExitCode      *int         `json:"exit_code"`
	LastMessage   string       `json:"last_message"`
	Result        *Result      `json:"result"`
	Error         *Error       `json:"error"`
	Wake          *WakeState   `json:"wake,omitempty"`
	Delivery      *Delivery    `json:"delivery,omitempty"`
	Worktree      *RunWorktree `json:"worktree"`
	Material      []Material   `json:"material,omitzero"`
	MaterialError *Error       `json:"material_error,omitempty"`
}

func (r *Run) finish(status Status, now time.Time, elapsed time.Duration) {
	ended := now.UTC()
	duration := max(0, elapsed.Milliseconds())
	r.Status, r.EndedAt, r.DurationMS = status, &ended, &duration
}

func SortRuns(runs []Run) {
	slices.SortFunc(runs, func(a, b Run) int {
		return cmp.Or(b.StartedAt.Compare(a.StartedAt), cmp.Compare(a.Project, b.Project), cmp.Compare(a.Job, b.Job), cmp.Compare(b.ID, a.ID))
	})
}

func (s Store) Runs(id string, limit int) ([]Run, error) {
	if limit < 1 || limit > MaxLimit {
		return nil, fmt.Errorf("limit must be between 1 and %d", MaxLimit)
	}
	if id != "" {
		if err := ValidateJobID(id); err != nil {
			return nil, err
		}
		runs, err := s.jobRuns(id)
		runs = runs[:min(len(runs), limit)]
		for i := range runs {
			s.withMaterial(&runs[i])
		}
		return runs, err
	}
	dirs, err := readDir(filepath.Join(s.root, "runs"))
	if err != nil {
		return nil, err
	}
	runs := []Run{}
	for _, dir := range dirs {
		if !dir.IsDir() || !jobIDPattern.MatchString(dir.Name()) {
			continue
		}
		rows, err := s.jobRuns(dir.Name())
		if err != nil {
			return nil, err
		}
		runs = append(runs, rows[:min(len(rows), limit)]...)
	}
	SortRuns(runs)
	runs = runs[:min(len(runs), limit)]
	for i := range runs {
		s.withMaterial(&runs[i])
	}
	return runs, nil
}

// jobRuns recovers abandoned records only while holding the run lock.
func (s Store) jobRuns(id string) (runs []Run, err error) {
	runs, err = s.readRuns(id)
	if err != nil || !slices.ContainsFunc(runs, func(run Run) bool { return run.Status == Running }) {
		return runs, err
	}
	lock, err := s.lock(id, true)
	if errors.Is(err, filelock.ErrBusy) {
		return runs, nil
	}
	if err != nil {
		return nil, err
	}
	defer release(lock, &err)
	// The active writer may have finished while this reader acquired the lock.
	runs, err = s.readRuns(id)
	if err != nil {
		return nil, err
	}
	return runs, s.interruptRuns(runs)
}

func (s Store) readRuns(id string) ([]Run, error) {
	dir := filepath.Join(s.root, "runs", id)
	entries, err := readDir(dir)
	if err != nil {
		return nil, err
	}
	runs := []Run{}
	for _, entry := range entries {
		runID, jsonFile := strings.CutSuffix(entry.Name(), ".json")
		if !jsonFile || !entry.Type().IsRegular() {
			continue
		}
		var stored runDocument
		err := readJSON(filepath.Join(dir, entry.Name()), &stored)
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed by a ply job's run since ReadDir
		}
		if err != nil {
			return nil, err
		}
		run := stored.Run
		run.processGroup = stored.ProcessGroup
		if run.Project != s.project || run.Job != id || run.ID != runID || run.Kind != RunKind || run.SchemaVersion != 1 {
			return nil, fmt.Errorf("stored run %s does not match its identity", runID)
		}
		runs = append(runs, run)
	}
	SortRuns(runs)
	return runs, nil
}

func (s Store) interruptRuns(runs []Run) error {
	now := time.Now()
	for i := range runs {
		run := &runs[i]
		if run.Status == Running {
			run.finish(Interrupted, now, now.Sub(run.StartedAt))
			if state := run.Wake; state != nil {
				state.record(false, run.StartedAt, slices.Contains(state.FlagReasons, messageNotTaken), slices.Contains(state.FlagReasons, deliveryFailed))
			}
			if err := s.writeRun(*run); err != nil {
				return err
			}
		}
	}
	return nil
}

// runIDPattern is the form of a run ID: rand.Text in lower case.
var runIDPattern = regexp.MustCompile(`^[a-z2-7]{26}$`)

// Running returns the run with this ID when a job of the Project has it
// running and holds the job's run lock, as Run does while the agent runs. A
// running record whose lock is free was left by a runner that died. The
// agent of a run gets the ID in PLY_LOOP_RUN_ID.
func (s Store) Running(runID string) (Run, bool, error) {
	run, found, err := s.Find(runID)
	if err != nil || !found || run.Status != Running {
		return Run{}, false, err
	}
	lock, err := s.lock(run.Job, true)
	if errors.Is(err, filelock.ErrBusy) {
		return run, true, nil
	}
	if err != nil {
		return Run{}, false, err
	}
	if failure := lock.Release(); failure != nil {
		return Run{}, false, failure
	}
	return Run{}, false, nil
}

// Find returns the run with this ID in any job of the Project, whatever its status.
func (s Store) Find(runID string) (Run, bool, error) {
	if !runIDPattern.MatchString(runID) {
		return Run{}, false, nil
	}
	dirs, err := readDir(filepath.Join(s.root, "runs"))
	if err != nil {
		return Run{}, false, err
	}
	for _, dir := range dirs {
		path := filepath.Join(s.root, "runs", dir.Name(), runID+".json")
		if !dir.IsDir() || !jobIDPattern.MatchString(dir.Name()) {
			continue
		}
		var run Run
		if err := readJSON(path, &run); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return Run{}, false, err
		}
		if run.Project == s.project && run.Job == dir.Name() && run.ID == runID && run.Kind == RunKind {
			return run, true, nil
		}
	}
	return Run{}, false, nil
}

func (s Store) writeRun(run Run) error {
	run.Material, run.MaterialError = nil, nil
	return writeJSON(filepath.Join(s.root, "runs", run.Job, run.ID+".json"), runDocument{Run: run, ProcessGroup: run.processGroup})
}

func (s Store) RemoveEndedBefore(cutoff time.Time, apply bool, pending map[string]bool) (int, error) {
	dirs, err := readDir(filepath.Join(s.root, "runs"))
	if err != nil {
		return 0, err
	}
	removed := 0
	var failures []error
	for _, dir := range dirs {
		if !dir.IsDir() || !jobIDPattern.MatchString(dir.Name()) {
			continue
		}
		runs, err := s.readRuns(dir.Name())
		if err != nil {
			failures = append(failures, err)
			continue
		}
		kept := map[string]bool{}
		if len(runs) != 0 {
			kept[runs[0].ID] = true
		}
		if i := slices.IndexFunc(runs, func(run Run) bool { return run.Status == OK && run.EndedAt != nil }); i >= 0 {
			kept[runs[i].ID] = true
		}
		if i := slices.IndexFunc(runs, func(run Run) bool { return run.Worktree != nil }); i >= 0 {
			kept[runs[i].ID] = true
		}
		for _, run := range runs {
			if run.EndedAt != nil && pending[run.ID] {
				if s.retireAgents == nil || (run.ExitCode == nil && (run.Status != Interrupted || !processGroupGone(run))) {
					continue
				}
				if err := s.retireAgents(run.ID); err != nil {
					failures = append(failures, err)
					continue
				}
			}
			if kept[run.ID] || run.EndedAt == nil || !run.EndedAt.Before(cutoff) {
				continue
			}
			if apply {
				err := os.Remove(filepath.Join(s.root, "runs", run.Job, run.ID+".json"))
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				if err != nil {
					failures = append(failures, err)
					continue
				}
				for _, dir := range []string{s.materialDir(run.Job, run.ID), s.takerDir(run.Job, run.ID)} {
					if err := os.RemoveAll(dir); err != nil {
						failures = append(failures, err)
					}
				}
			}
			removed++
		}
	}
	return removed, errors.Join(failures...)
}
