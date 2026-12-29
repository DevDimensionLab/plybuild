package loop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

const ResultKind = "PlyLoopResult@1"

type Result struct {
	Kind          string     `json:"kind"`
	SchemaVersion int        `json:"schema_version"`
	BacklogItems  []string   `json:"backlog_items"`
	Since         *time.Time `json:"since"`
	Counts        Counts     `json:"counts,omitzero"`
}

// Counts preserves the order reported by the job.
type Counts []Count

type Count struct {
	Label  string `json:"label"`
	Value  int    `json:"value"`
	Effect Effect `json:"effect,omitempty"`
}

// Effect says what a count did: created, changed, removed or read.
type Effect string

const (
	Created Effect = "created"
	Changed Effect = "changed"
	Removed Effect = "removed"
	Read    Effect = "read"
)

// Effects are the valid values of Count.Effect.
var Effects = []Effect{Created, Changed, Removed, Read}

// decodeCounts reads the counts of a job's receipt strictly: at most 32
// entries, each with exactly a one-line label, a nonnegative integer value
// and an effect that is left out or one of Effects. A stored run is read without these checks.
func decodeCounts(data []byte) (Counts, error) {
	var entries []struct {
		Label  string          `json:"label"`
		Value  *int            `json:"value"`
		Effect json.RawMessage `json:"effect"`
	}
	if err := decodeOne(bytes.NewReader(data), &entries); err != nil {
		return nil, err
	}
	if entries == nil || len(entries) > 32 {
		return nil, errors.New("counts must be a list of at most 32 entries")
	}
	counts := make(Counts, 0, len(entries))
	for _, entry := range entries {
		if entry.Label == "" || utf8.RuneCountInString(entry.Label) > 100 ||
			strings.ContainsAny(entry.Label, "\r\n\v\f\u0085\u2028\u2029") {
			return nil, errors.New("count label must be one line of 1 to 100 characters")
		}
		if entry.Value == nil || *entry.Value < 0 {
			return nil, errors.New("count value must be a nonnegative integer")
		}
		count := Count{Label: entry.Label, Value: *entry.Value}
		// An effect is left out or one of Effects; null is neither.
		if entry.Effect != nil {
			if json.Unmarshal(entry.Effect, &count.Effect) != nil || !slices.Contains(Effects, count.Effect) {
				return nil, errors.New("count effect must be left out or be created, changed, removed or read")
			}
		}
		counts = append(counts, count)
	}
	return counts, nil
}

// FailureNotifier reports the delivery outcome, or nil when a notice is pending.
type FailureNotifier func(Job, Run) *Delivery

func (s Store) WithFailureNotifier(notify FailureNotifier) Store {
	s.notifyFailure = notify
	return s
}

func (s Store) WithAgentRetirement(retire func(string) error) Store {
	s.retireAgents = retire
	return s
}

func (s Store) Run(ctx context.Context, id, trigger string) (run Run, err error) {
	if trigger != "schedule" && trigger != "manual" {
		return Run{}, errors.New("trigger must be schedule or manual")
	}
	if _, err := s.Show(id); err != nil {
		return Run{}, err
	}
	lease, err := s.runLock(id)
	if err != nil {
		return Run{}, err
	}
	defer release(lease, &err)
	history, err := s.readRuns(id)
	if err != nil {
		return Run{}, err
	}
	if err := s.interruptRuns(history); err != nil {
		return Run{}, err
	}
	started := time.Now()
	run = Run{
		Kind: RunKind, SchemaVersion: 1, ID: strings.ToLower(rand.Text()), Project: s.project,
		Job: id, Status: Running, StartedAt: started.UTC(), Trigger: trigger, PID: os.Getpid(),
	}
	job, prompt, err := s.startRun(&run, history, started)
	if err != nil {
		return Run{}, err
	}
	if run.Status == Skipped {
		run.Material = []Material{}
		return run, run.Error
	}
	var status Status
	switch job.Type {
	case WakeJob:
		status = s.runWake(&run, job, history)
	case PlyJob:
		s.runPly(ctx, &run, job)
		status = finalStatus(run.Error)
	default:
		if err := s.runModel(ctx, &run, job, prompt, history, started); err != nil {
			return Run{}, err
		}
		status = finalStatus(run.Error)
	}
	if job.Type != WakeJob && s.retireAgents != nil {
		if err := s.retireAgents(run.ID); err != nil && run.Error != nil {
			run.Error.Description += "; could not retire agent: " + err.Error()
		}
	}
	run.finish(status, time.Now(), time.Since(started))
	if status == Failed && job.Type != WakeJob && job.Owner != "" && s.notifyFailure != nil {
		run.Delivery = s.notifyFailure(job, run)
	}
	if err := s.writeRun(run); err != nil {
		return Run{}, err
	}
	s.withMaterial(&run)
	if job.Owner != "" && run.Worktree != nil {
		epic, wakeErr := s.pendingReview([]Run{run})
		if wakeErr == nil && epic != nil {
			wakeErr = s.RequestWake(job.Owner)
		}
		if wakeErr != nil && s.wakeWarning != nil {
			s.wakeWarning(job, wakeErr)
		}
	}
	if run.Error != nil {
		return run, run.Error
	}
	return run, nil
}

func (s Store) runModel(ctx context.Context, run *Run, job Job, prompt *os.File, history []Run, started time.Time) error {
	var err error
	epic := ""
	if job.worktree() {
		if prompt, err = s.prepareWorktree(run, &job, started); err != nil {
			return err
		}
		epic = run.Worktree.Epic
	}
	if run.Error == nil {
		defer func() { _ = prompt.Close() }()              // The file was opened for reading.
		duration, _ := time.ParseDuration(job.MaxDuration) // validated when the job was added or updated
		deadline, cancel := context.WithTimeout(ctx, duration)
		defer cancel()

		output, exitCode, failure := s.callAgent(deadline, job, prompt, run, lastOK(history), epic)
		run.LastMessage, run.ExitCode, run.Error = shortMessage(output), exitCode, failure
		if run.Error == nil {
			run.Result, run.Error = s.receipt(output)
		}
		if run.Result != nil {
			summary, _ := splitReceipt(output)
			run.LastMessage = shortMessage(summary)
		}
		if run.Worktree != nil {
			s.checkWorktree(run, job)
		}
	}
	return nil
}

// startRun serializes the job snapshot and request clear against job updates
// and new requests. It commits the running record before launching a provider,
// or the skipped record of a job whose previous Epic awaits review. The prompt
// of a job with a worktree is opened after its Epic is created.
func (s Store) startRun(run *Run, history []Run, started time.Time) (job Job, prompt *os.File, err error) {
	lock, err := s.lock(".jobs", false)
	if err != nil {
		return Job{}, nil, err
	}
	defer func() {
		release(lock, &err)
		if err != nil && prompt != nil {
			_ = prompt.Close()
		}
	}()
	job, err = s.Show(run.Job)
	if err != nil {
		return job, nil, err
	}
	if !job.Enabled {
		return job, nil, fail("job_disabled", job.ID)
	}
	if job.worktree() {
		if s.worktrees == nil {
			return job, nil, errors.New("a job with a worktree needs the Epic adapter")
		}
		epic, err := s.pendingReview(history)
		if err != nil {
			return job, nil, err
		}
		if epic != nil {
			run.Error = fail("pending_review", "Epic "+epic.Epic+" awaits epic integrate --apply or epic discard --apply")
			run.finish(Skipped, time.Now(), time.Since(started))
		}
	} else if job.Type != WakeJob && job.Type != PlyJob {
		prompt, err = openPrompt(job)
		if err != nil {
			return job, nil, fail("prompt_unreadable", "cannot read a regular prompt file inside cwd")
		}
	}
	run.Wake = wakeState(job, history)
	if err = s.writeRun(*run); err != nil {
		return job, prompt, err
	}
	if job.RequestedRunAt != nil {
		job.RequestedRunAt = nil
		job.UpdatedAt = time.Now().UTC()
		err = s.writeJob(job)
	}
	return job, prompt, err
}

var errPromptOutsideCWD = errors.New("prompt path leaves cwd")

func resolvePrompt(cwd, prompt string) (string, error) {
	if !validPromptPath(prompt) {
		return "", errPromptOutsideCWD
	}
	base, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", err
	}
	path, err := filepath.EvalSymlinks(filepath.Join(base, prompt))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(base, path)
	if err != nil || !filepath.IsLocal(relative) {
		return "", errPromptOutsideCWD
	}
	return relative, nil
}

func openPrompt(job Job) (*os.File, error) {
	path, err := resolvePrompt(job.CWD, job.PromptFile)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(job.CWD)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }() // The directory handle has no buffered writes.
	info, err := root.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fs.ErrInvalid
	}
	return root.Open(path)
}

func lastOK(runs []Run) string {
	for _, run := range runs {
		if run.Status == OK && run.EndedAt != nil {
			return run.EndedAt.Format(time.RFC3339Nano)
		}
	}
	return ""
}

func finalStatus(failure *Error) Status {
	if failure == nil {
		return OK
	}
	switch failure.Code {
	case string(Timeout):
		return Timeout
	case string(AgentMissing):
		return AgentMissing
	case string(Interrupted):
		return Interrupted
	case "pending_review":
		return Skipped
	default:
		return Failed
	}
}

const messageLimit = 2000

func shortMessage(message string) string { return truncateRunes(message, messageLimit) }

func truncateRunes(message string, remaining int) string {
	for i := range message {
		if remaining == 0 {
			return message[:i]
		}
		remaining--
	}
	return message
}

// splitReceipt gives the last nonempty line of message and the text before
// it, without the whitespace between them.
func splitReceipt(message string) (summary, last string) {
	body := strings.TrimRightFunc(message, unicode.IsSpace)
	i := strings.LastIndexByte(body, '\n')
	return strings.TrimRightFunc(body[:i+1], unicode.IsSpace), strings.TrimSpace(body[i+1:])
}

func (s Store) receipt(message string) (*Result, *Error) {
	_, last := splitReceipt(message)
	var doc struct {
		Result
		Since  json.RawMessage `json:"since"`
		Counts json.RawMessage `json:"counts"`
	}
	err := decodeOne(strings.NewReader(last), &doc)
	if err == nil && doc.Counts != nil {
		doc.Result.Counts, err = decodeCounts(doc.Counts)
	}
	if err != nil || doc.Kind != ResultKind || doc.SchemaVersion != 1 || doc.BacklogItems == nil ||
		json.Unmarshal(doc.Since, &doc.Result.Since) != nil {
		return nil, fail("result_invalid", "the last nonempty line must be a PlyLoopResult@1 receipt")
	}
	if len(doc.BacklogItems) != 0 {
		path, err := s.area.Backlog()
		if err != nil {
			return nil, fail("result_invalid", "cannot resolve the project backlog")
		}
		store := backlog.Open(path)
		for _, id := range doc.BacklogItems {
			if _, err := store.Read(id); err != nil {
				return nil, fail("result_invalid", "a receipt backlog item could not be read in the project backlog")
			}
		}
	}
	return &doc.Result, nil
}

func (s Store) codexOutput(runID string) string {
	return filepath.Join(s.root, "tmp", runID+".txt")
}
