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
	"strings"
	"time"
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
	Label string `json:"label"`
	Value int    `json:"value"`
}

func (c *Counts) UnmarshalJSON(data []byte) error {
	var entries []struct {
		Label string `json:"label"`
		Value *int   `json:"value"`
	}
	if err := decodeOne(bytes.NewReader(data), &entries); err != nil {
		return err
	}
	if entries == nil || len(entries) > 32 {
		return errors.New("counts must be a list of at most 32 entries")
	}
	counts := make(Counts, 0, len(entries))
	for _, entry := range entries {
		if entry.Label == "" || utf8.RuneCountInString(entry.Label) > 100 ||
			strings.ContainsAny(entry.Label, "\r\n\v\f\u0085\u2028\u2029") {
			return errors.New("count label must be one line of 1 to 100 characters")
		}
		if entry.Value == nil || *entry.Value < 0 {
			return errors.New("count value must be a nonnegative integer")
		}
		counts = append(counts, Count{Label: entry.Label, Value: *entry.Value})
	}
	*c = counts
	return nil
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
	job, prompt, err := s.startRun(run)
	if err != nil {
		return Run{}, err
	}
	defer prompt.Close()
	duration, _ := time.ParseDuration(job.MaxDuration) // validated when the job was added or updated
	deadline, cancel := context.WithTimeout(ctx, duration)
	defer cancel()

	output, exitCode, failure := s.callAgent(deadline, job, prompt, run.ID, lastOK(history))
	run.LastMessage, run.ExitCode, run.Error = shortMessage(output), exitCode, failure
	if run.Error == nil {
		run.Result, run.Error = s.receipt(output)
	}
	run.finish(finalStatus(run.Error), time.Now(), time.Since(started))
	if err := s.writeRun(run); err != nil {
		return Run{}, err
	}
	if run.Error != nil {
		return run, run.Error
	}
	return run, nil
}

// startRun serializes the job snapshot and request clear against job updates
// and new requests. It commits the running record before launching a provider.
func (s Store) startRun(run Run) (job Job, prompt *os.File, err error) {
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
	prompt, err = openPrompt(job)
	if err != nil {
		return job, nil, fail("prompt_unreadable", "cannot read a regular prompt file inside cwd")
	}
	if err = s.writeRun(run); err != nil {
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
	defer root.Close()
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
	default:
		return Failed
	}
}

func shortMessage(message string) string {
	remaining := 2000
	for i := range message {
		if remaining == 0 {
			return message[:i]
		}
		remaining--
	}
	return message
}

func (s Store) receipt(message string) (*Result, *Error) {
	last := strings.TrimSpace(message)
	if i := strings.LastIndexByte(last, '\n'); i >= 0 {
		last = strings.TrimSpace(last[i+1:])
	}
	var doc struct {
		Result
		Since json.RawMessage `json:"since"`
	}
	if err := decodeOne(strings.NewReader(last), &doc); err != nil ||
		doc.Kind != ResultKind || doc.SchemaVersion != 1 || doc.BacklogItems == nil ||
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
