package loop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
)

type Store struct {
	workspaceRoot string
	notifyFailure FailureNotifier
	retireAgents  func(string) error
	executable    func() (string, error)
	project       string
	area          projectdata.Area
	root          string
	editor        string
	worktrees     Worktrees
	wake          Wake
	wakeWarning   func(Job, error)
}

func Open(project string, area projectdata.Area) (Store, error) {
	root, err := area.Loop()
	return Store{project: project, area: area, root: root}, err
}

// WithEditor restricts job edits to the named agent. A process outside an agent session may edit any job.
func (s Store) WithEditor(name string) Store {
	s.editor = name
	return s
}

func (s Store) checkOwner(job Job) error {
	if s.editor != "" && job.Owner != s.editor {
		return fail("job_owner_mismatch", "the registered agent must match the job owner")
	}
	return nil
}

func (s Store) Add(job Job) (Job, error) {
	if err := s.validateInput(job); err != nil {
		return Job{}, err
	}
	return s.changeJob(job.ID, false, func(_ Job, exists bool) (Job, error) {
		if exists {
			return Job{}, fail("job_exists", job.ID)
		}
		return s.newJob(job), nil
	})
}

func (s Store) newJob(job Job) Job {
	job.Kind, job.SchemaVersion, job.Project = JobKind, 1, s.project
	job.CreatedAt = time.Now().UTC()
	job.RequestedRunAt = nil
	return job
}

// EnsurePlannerWake checks the owner and inserts under the same lock as Add
// and Update, so a concurrent edit or second start cannot replace a schedule.
func (s Store) EnsurePlannerWake(owner string) (err error) {
	lock, err := s.lock(".jobs", false)
	if err != nil {
		return err
	}
	defer release(lock, &err)
	jobs, err := s.readJobs()
	if err != nil {
		return err
	}
	id := "backlog-round-" + owner
	id = id[:min(len(id), 40)]
	for _, job := range jobs {
		if job.Type == WakeJob && job.Owner == owner {
			return nil
		}
	}
	job := Job{ID: id, Type: WakeJob, Owner: owner, Schedule: "0 * * * *", Enabled: true}
	if err := s.validateInput(job); err != nil {
		return err
	}
	if _, err := os.Lstat(s.jobPath(id)); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return err
		}
		return fail("job_exists", id)
	}
	job = s.newJob(job)
	job.UpdatedAt = job.CreatedAt
	return s.writeJob(job)
}

func (s Store) Update(id string, job Job) (Job, error) {
	if id != job.ID {
		return Job{}, fail(jobInvalid, "input id must match the job id")
	}
	if err := s.validateInput(job); err != nil {
		return Job{}, err
	}
	return s.changeJob(id, true, func(previous Job, exists bool) (Job, error) {
		if !exists {
			return Job{}, fail(jobNotFound, id)
		}
		job.Kind, job.SchemaVersion, job.Project = JobKind, 1, s.project
		if err := s.checkOwner(previous); err != nil {
			return Job{}, err
		}
		job.CreatedAt, job.RequestedRunAt = previous.CreatedAt, previous.RequestedRunAt
		return job, nil
	})
}

func (s Store) validateInput(job Job) error {
	if job.Project != "" && job.Project != s.project {
		return fail(jobInvalid, "input project must match --project")
	}
	if err := validateJob(job); err != nil {
		return err
	}
	return s.checkOwner(job)
}

func (s Store) Show(id string) (Job, error) {
	if err := ValidateJobID(id); err != nil {
		return Job{}, err
	}
	var stored struct {
		Job
		Title json.RawMessage `json:"title"`
		Text  json.RawMessage `json:"text"`
	}
	err := readJSON(s.jobPath(id), &stored)
	if errors.Is(err, fs.ErrNotExist) {
		return Job{}, fail(jobNotFound, id)
	}
	if err != nil {
		return Job{}, err
	}
	job := stored.Job
	if job.ID != id || job.Project != s.project || job.Kind != JobKind || job.SchemaVersion != 1 {
		return Job{}, fail(jobInvalid, "stored job does not match its identity")
	}
	if job.Type == WakeJob && (stored.Title != nil || stored.Text != nil) {
		return job, errWakeContent
	}
	if stored.Title != nil {
		if err := json.Unmarshal(stored.Title, &job.Title); err != nil {
			return Job{}, fmt.Errorf("read %s.json: %w", id, err)
		}
	}
	return job, nil
}

func (s Store) Details(id string) (JobDetails, error) {
	job, err := s.Show(id)
	if err != nil || job.Type != WakeJob {
		return JobDetails{Job: job}, err
	}
	runs, err := s.jobRuns(id)
	if err != nil {
		return JobDetails{}, err
	}
	return JobDetails{Job: job, Wake: wakeState(job, runs)}, nil
}

func (s Store) RequestRun(id string) (Job, error) {
	if err := ValidateJobID(id); err != nil {
		return Job{}, err
	}
	return s.changeJob(id, false, func(job Job, exists bool) (Job, error) {
		if !exists {
			return Job{}, fail(jobNotFound, id)
		}
		now := time.Now().UTC()
		job.RequestedRunAt = &now
		return job, nil
	})
}

func (s Store) Remove(id string) (err error) {
	if _, err := s.Show(id); err != nil {
		return err
	}
	lease, err := s.runLock(id)
	if err != nil {
		return err
	}
	defer release(lease, &err)
	lock, err := s.lock(".jobs", false)
	if err != nil {
		return err
	}
	defer release(lock, &err)
	job, err := s.Show(id)
	if err != nil {
		return err
	}
	if err := s.checkOwner(job); err != nil {
		return err
	}
	if err := os.Remove(s.jobPath(id)); errors.Is(err, fs.ErrNotExist) {
		return fail(jobNotFound, id)
	} else {
		return err
	}
}

func (s Store) Jobs() ([]JobView, error) {
	jobs, err := s.readJobs()
	if err != nil {
		return nil, err
	}
	for i := range jobs {
		view := &jobs[i]
		runs, err := s.jobRuns(view.ID)
		if err != nil {
			return nil, err
		}
		view.Wake = wakeState(view.Job, runs)
		if len(runs) != 0 {
			view.LastRun = &runs[0]
			view.Running = runs[0].Status == Running
		}
	}
	return jobs, nil
}

// readJobs reads job definitions without consulting or modifying run history.
func (s Store) readJobs() ([]JobView, error) {
	entries, err := readDir(filepath.Join(s.root, "jobs"))
	if err != nil {
		return nil, err
	}
	jobs := []JobView{}
	for _, entry := range entries {
		id, jsonFile := strings.CutSuffix(entry.Name(), ".json")
		if !jsonFile || !entry.Type().IsRegular() || !jobIDPattern.MatchString(id) {
			continue
		}
		job, err := s.Show(id)
		var failure *Error
		if errors.As(err, &failure) && failure.Code == jobNotFound {
			continue // removed after ReadDir
		}
		legacyWake := errors.Is(err, errWakeContent)
		if err != nil && !legacyWake {
			return nil, err
		}
		view := JobView{JobDetails: JobDetails{Job: job}}
		if legacyWake {
			view.Error = errWakeContent
		}
		jobs = append(jobs, view)
	}
	return jobs, nil
}

func (s Store) changeJob(id string, replaceInvalidWake bool, change func(Job, bool) (Job, error)) (job Job, err error) {
	lock, err := s.lock(".jobs", false)
	if err != nil {
		return Job{}, err
	}
	defer release(lock, &err)
	previous, err := s.Show(id)
	var failure *Error
	missing := errors.As(err, &failure) && failure.Code == jobNotFound
	if err != nil && !missing && !(replaceInvalidWake && errors.Is(err, errWakeContent)) {
		return Job{}, err
	}
	job, err = change(previous, !missing)
	if err != nil {
		return Job{}, err
	}
	if job.Type == "" && job.ProviderArgs == nil {
		job.ProviderArgs = []string{}
	}
	job.UpdatedAt = time.Now().UTC()
	return job, s.writeJob(job)
}

func (s Store) writeJob(job Job) error {
	return writeJSON(s.jobPath(job.ID), job)
}

func (s Store) jobPath(id string) string { return filepath.Join(s.root, "jobs", id+".json") }

func (s Store) runLock(id string) (*filelock.Lock, error) {
	lock, err := s.lock(id, true)
	if errors.Is(err, filelock.ErrBusy) {
		return nil, fail("already_running", id)
	}
	return lock, err
}

func (s Store) lock(name string, nonblocking bool) (*filelock.Lock, error) {
	dir := filepath.Join(s.root, "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return filelock.Acquire(filepath.Join(dir, name+".lock"), filelock.Options{Nonblocking: nonblocking})
}

func release(lock *filelock.Lock, err *error) {
	if failure := lock.Release(); failure != nil {
		*err = errors.Join(*err, failure)
	}
}

func readDir(path string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

func readJSON(path string, value any) error {
	body, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, value); err != nil {
		return fmt.Errorf("read %s: %w", filepath.Base(path), err)
	}
	return nil
}

func writeJSON(path string, value any) error {
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return atomicfile.Replace(path, append(body, '\n'), 0o600)
}

// RenameOwner gives the jobs owned by owner the owner newOwner and returns how
// many changed. The id, runs and run lock of a job stay, and no editor is
// checked. A stored wake job with content owned by owner is refused before
// any job is written.
func (s Store) RenameOwner(owner, newOwner string) (changed int, err error) {
	lock, err := s.lock(".jobs", false)
	if err != nil {
		return 0, err
	}
	defer release(lock, &err)
	jobs, err := s.readJobs()
	if err != nil {
		return 0, err
	}
	fields, off, err := s.readPlanners()
	if err != nil {
		return 0, err
	}
	var owned []Job
	for _, job := range jobs {
		if job.Owner != owner {
			continue
		}
		if job.Error != nil {
			return 0, fail(job.Error.Code, job.ID+": "+job.Error.Description)
		}
		owned = append(owned, job.Job)
	}
	for _, job := range owned {
		job.Owner, job.UpdatedAt = newOwner, time.Now().UTC()
		if err := s.writeJob(job); err != nil {
			return changed, err
		}
		changed++
	}
	if options, found := off[owner]; found && owner != newOwner {
		for _, option := range options {
			if !slices.Contains(off[newOwner], option) {
				off[newOwner] = append(off[newOwner], option)
			}
		}
		delete(off, owner)
		if err := s.writePlanners(fields, off); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}
