// Package loop stores project jobs and executes one requested run at a time per job.
package loop

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const (
	WakeJob     = "wake"
	PlyJob      = "ply"
	JobKind     = "PlyLoopJob@1"
	JobListKind = "PlyLoopJobList@1"
	jobInvalid  = "job_invalid"
	jobNotFound = "job_not_found"
)

type Job struct {
	Kind           string     `json:"kind"`
	SchemaVersion  int        `json:"schema_version"`
	Project        string     `json:"project"`
	ID             string     `json:"id"`
	Title          string     `json:"title,omitempty"`
	Enabled        bool       `json:"enabled"`
	Schedule       string     `json:"schedule"`
	Type           string     `json:"type,omitempty"`
	Args           []string   `json:"args,omitempty"`
	Owner          string     `json:"owner,omitempty"`
	Provider       string     `json:"provider,omitempty"`
	Model          *string    `json:"model,omitempty"`
	ProviderArgs   []string   `json:"provider_args,omitzero"`
	CWD            string     `json:"cwd,omitempty"`
	Repo           string     `json:"repo,omitempty"`
	BaseRef        string     `json:"base_ref,omitempty"`
	WorktreeParent string     `json:"worktree_parent,omitempty"`
	PromptFile     string     `json:"prompt_file,omitempty"`
	MaxDuration    string     `json:"max_duration,omitempty"`
	RequestedRunAt *time.Time `json:"requested_run_at"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

type JobDetails struct {
	Job
	Wake *WakeState `json:"wake,omitempty"`
}

type JobView struct {
	JobDetails
	Running bool   `json:"running"`
	LastRun *Run   `json:"last_run"`
	Error   *Error `json:"error,omitempty"`
}

type Error struct {
	Code        string `json:"code"`
	Description string `json:"description"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Description }

func fail(code, description string) *Error {
	return &Error{Code: code, Description: description}
}

// InvalidJob is the job_invalid error for a rule checked outside loop.
func InvalidJob(description string) error { return fail(jobInvalid, description) }

var errWakeContent = fail(jobInvalid, "Ply supplies the wake message. Submit job JSON without title or text. To fix a stored job, use ply loop job update")

func DecodeJob(input io.Reader) (Job, error) {
	var doc struct {
		Job
		Enabled *bool           `json:"enabled"`
		Args    json.RawMessage `json:"args"`
		Text    json.RawMessage `json:"text"`
		// show includes computed state; a job replacement never writes it.
		Wake *WakeState `json:"wake"`
	}
	// Keep the original bytes: the JSON decoder replaces invalid UTF-8 and
	// maps both absent fields and explicit nulls to Go zero values.
	var raw bytes.Buffer
	if err := decodeOne(io.TeeReader(input, &raw), &doc); err != nil {
		return Job{}, fail(jobInvalid, err.Error())
	}
	if doc.Enabled == nil {
		return Job{}, fail(jobInvalid, "enabled must be a boolean")
	}
	doc.Job.Enabled = *doc.Enabled
	if doc.Text != nil {
		if doc.Type == WakeJob {
			return Job{}, errWakeContent
		}
		return Job{}, fail(jobInvalid, "text is not a job field")
	}
	if doc.Args != nil {
		if doc.Type != PlyJob {
			return Job{}, fail(jobInvalid, "args requires a ply job")
		}
		var args []*string // JSON null is not an argv string.
		if err := json.Unmarshal(doc.Args, &args); err != nil {
			return Job{}, fail(jobInvalid, "args must be a list of strings")
		}
		for _, arg := range args {
			if arg == nil {
				return Job{}, fail(jobInvalid, "args must be a list of strings")
			}
			doc.Job.Args = append(doc.Job.Args, *arg)
		}
	}
	if doc.Type == WakeJob || doc.Type == PlyJob {
		if !utf8.Valid(raw.Bytes()) {
			return Job{}, fail(jobInvalid, doc.Type+" job must contain valid UTF-8")
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw.Bytes(), &fields); err != nil {
			return Job{}, fail(jobInvalid, err.Error())
		}
		for name := range fields {
			switch strings.ToLower(name) {
			case "provider", "model", "provider_args", "cwd", "prompt_file", "repo", "base_ref", "worktree_parent":
				return Job{}, fail(jobInvalid, name+" is not used by a "+doc.Type+" job")
			case "title":
				if doc.Type == WakeJob {
					return Job{}, errWakeContent
				}
			case "max_duration":
				if doc.Type == WakeJob {
					return Job{}, fail(jobInvalid, "max_duration is not used by a wake job")
				}
			}
		}
	}
	return doc.Job, nil
}

func decodeOne(input io.Reader, value any) error {
	d := json.NewDecoder(input)
	d.DisallowUnknownFields()
	if err := d.Decode(value); err != nil {
		return err
	}
	if err := d.Decode(new(json.RawMessage)); err != io.EOF {
		return errors.New("expected one JSON document")
	}
	return nil
}

var jobIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

func ValidateJobID(id string) error {
	if !jobIDPattern.MatchString(id) {
		return fail(jobInvalid, "id must match ^[a-z0-9][a-z0-9-]{0,39}$")
	}
	return nil
}

func validateJob(job Job) error {
	if err := ValidateJobID(job.ID); err != nil {
		return err
	}
	switch {
	case job.Kind != "" && job.Kind != JobKind, job.SchemaVersion != 0 && job.SchemaVersion != 1:
		return fail(jobInvalid, "expected PlyLoopJob@1 with schema_version 1")
	case job.Type != WakeJob && strings.TrimSpace(job.Title) == "":
		return fail(jobInvalid, "title is required")
	case !validSchedule(job.Schedule):
		return fail(jobInvalid, "schedule must have five numeric cron fields")
	case job.Type != PlyJob && job.Args != nil:
		return fail(jobInvalid, "args requires a ply job")
	case job.Type == WakeJob:
		switch {
		case job.Title != "":
			return errWakeContent
		case job.MaxDuration != "":
			return fail(jobInvalid, "max_duration is not used by a wake job")
		case strings.TrimSpace(job.Owner) == "":
			return fail(jobInvalid, "wake job requires an owner")
		case job.hasModelFields():
			return fail(jobInvalid, "wake job cannot have provider, prompt or worktree fields")
		}
		return nil
	case job.Type == PlyJob:
		switch {
		case len(job.Args) == 0:
			return fail(jobInvalid, "ply job requires a nonempty args list")
		case strings.TrimSpace(job.Args[0]) == "" || strings.HasPrefix(job.Args[0], "-"):
			return fail(jobInvalid, "args must start with a command name")
		case job.Args[0] == "loop":
			return fail(jobInvalid, "ply job cannot run loop")
		case job.hasModelFields():
			return fail(jobInvalid, "ply job cannot have provider, prompt or worktree fields")
		}
	case job.Type != "":
		return fail(jobInvalid, "unknown job type")
	case job.Provider != "claude" && job.Provider != "codex":
		return fail(jobInvalid, "provider must be claude or codex")
	}
	duration, err := time.ParseDuration(job.MaxDuration)
	if err != nil || duration < time.Minute || duration > 12*time.Hour {
		return fail(jobInvalid, "max_duration must be a Go duration between 1m and 12h")
	}
	if job.Type == PlyJob {
		return nil
	}
	if job.worktree() {
		return validateWorktreeJob(job)
	}
	switch {
	case !filepath.IsAbs(job.CWD):
		return fail(jobInvalid, "cwd must be an absolute directory")
	case !validPromptPath(job.PromptFile):
		return fail(jobInvalid, "prompt_file must be relative to cwd with no .. segments")
	}
	dir, err := os.Stat(job.CWD)
	if err != nil || !dir.IsDir() {
		return fail(jobInvalid, "cwd must be an existing directory")
	}
	if _, err := resolvePrompt(job.CWD, job.PromptFile); errors.Is(err, errPromptOutsideCWD) {
		return fail(jobInvalid, "prompt_file must stay inside cwd")
	}
	return nil
}

func (j Job) hasModelFields() bool {
	return j.Provider != "" || j.Model != nil || j.ProviderArgs != nil || j.CWD != "" || j.PromptFile != "" || j.worktree()
}

// worktree reports whether the job runs in its own Epic worktree.
func (j Job) worktree() bool { return j.Repo != "" || j.BaseRef != "" || j.WorktreeParent != "" }

// validateWorktreeJob checks the fields of a job with a worktree. cmd checks
// that repo is registered and base_ref exists in it.
func validateWorktreeJob(job Job) error {
	switch {
	case job.Repo == "" || job.BaseRef == "" || job.WorktreeParent == "":
		return fail(jobInvalid, "repo, base_ref and worktree_parent are set together")
	case job.CWD != "":
		return fail(jobInvalid, "cwd must be empty when the job has repo, base_ref and worktree_parent")
	case !strings.HasPrefix(job.BaseRef, "refs/heads/") || len(job.BaseRef) == len("refs/heads/"):
		return fail(jobInvalid, "base_ref must be a full local branch ref (refs/heads/…)")
	case !filepath.IsAbs(job.WorktreeParent):
		return fail(jobInvalid, "worktree_parent must be an absolute directory")
	case !validPromptPath(job.PromptFile):
		return fail(jobInvalid, "prompt_file must be relative to the worktree with no .. segments")
	}
	if epic := job.ID + "-20260101"; len(epic) > 63 || !workspace.IdentifierPattern.MatchString(epic) {
		return fail(jobInvalid, "id-YYYYMMDD must be a valid Epic ID ("+workspace.IdentifierRule+")")
	}
	dir, err := os.Stat(job.WorktreeParent)
	if err != nil || !dir.IsDir() {
		return fail(jobInvalid, "worktree_parent must be an existing directory")
	}
	return nil
}

func validPromptPath(path string) bool {
	if !filepath.IsLocal(path) || filepath.Clean(path) == "." {
		return false
	}
	for part := range strings.SplitSeq(filepath.ToSlash(path), "/") {
		if part == ".." {
			return false
		}
	}
	return true
}

func validSchedule(schedule string) bool {
	bounds := [...][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	fields := strings.Fields(schedule)
	if len(fields) != len(bounds) {
		return false
	}
	for i, field := range fields {
		minimum, maximum := bounds[i][0], bounds[i][1]
		for element := range strings.SplitSeq(field, ",") {
			if !validCronElement(element, minimum, maximum) {
				return false
			}
		}
	}
	return true
}

func validCronElement(text string, minimum, maximum int) bool {
	base, step, stepped := strings.Cut(text, "/")
	if stepped {
		if _, ok := cronNumber(step, 1, maximum-minimum+1); !ok {
			return false
		}
	}
	if base == "*" {
		return true
	}
	left, right, isRange := strings.Cut(base, "-")
	start, ok := cronNumber(left, minimum, maximum)
	if !ok || !isRange {
		return ok
	}
	_, ok = cronNumber(right, start, maximum)
	return ok
}

func cronNumber(text string, minimum, maximum int) (int, bool) {
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(text)
	return n, err == nil && n >= minimum && n <= maximum
}

func IsJobNotFound(err error) bool {
	var failure *Error
	return errors.As(err, &failure) && failure.Code == jobNotFound
}
