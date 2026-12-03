package issuesources

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/devdimensionlab/plybuild/pkg/config"
)

type List struct {
	Kind          string       `json:"kind"`
	SchemaVersion int          `json:"schema_version"`
	Status        string       `json:"status"`
	ObservedAt    string       `json:"observed_at"`
	Sources       []Source     `json:"sources"`
	Issues        []Issue      `json:"issues"`
	Error         *SourceError `json:"error,omitempty"`
}

type Source struct {
	Name       string       `json:"name"`
	Status     string       `json:"status"`
	Truncated  *bool        `json:"truncated,omitempty"`
	DurationMS int64        `json:"duration_ms"`
	Error      *SourceError `json:"error,omitempty"`
}

const configInvalidDescription = "Check issue_sources in the active profile's local-config.yaml."

func ReadList(ctx context.Context) List {
	sources, err := activeIssueSources()
	if err != nil {
		result := newList(0, time.Now())
		result.Status = statusError
		result.Error = &SourceError{Code: "config_invalid", Description: configInvalidDescription}
		return result
	}
	run := issueRun{now: time.Now, timeout: 30 * time.Second}
	if len(sources) > 0 {
		run.statePath, run.stateErr = rateLimitPath()
	}
	return listIssues(ctx, sources, run)
}

func activeIssueSources() ([]config.IssueSourceConfig, error) {
	profile, err := config.GetActiveProfilePath()
	if err == nil {
		sources, err := config.OpenLocalConfig(profile).ReadIssueSources()
		if !errors.Is(err, os.ErrNotExist) {
			return sources, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return nil, nil
}

type issueRun struct {
	now       func() time.Time
	timeout   time.Duration
	statePath string
	stateErr  error
}

func newList(count int, now time.Time) List {
	return List{
		Kind: "PlyIssueList@1", SchemaVersion: schemaVersion, Status: statusOK,
		ObservedAt: now.UTC().Format(time.RFC3339Nano),
		Sources:    make([]Source, count),
		Issues:     []Issue{},
	}
}

func listIssues(ctx context.Context, sources []config.IssueSourceConfig, run issueRun) List {
	result := newList(len(sources), run.now())
	issues := make([][]Issue, len(sources))
	var group sync.WaitGroup
	for index, source := range sources {
		group.Go(func() {
			result.Sources[index], issues[index] = run.readSource(ctx, source)
		})
	}
	group.Wait()
	if len(sources) != 0 {
		result.Status = statusError
	}
	for index, row := range result.Sources {
		if row.Status == statusOK {
			result.Status = statusOK
		}
		result.Issues = append(result.Issues, issues[index]...)
	}
	return result
}

func (run issueRun) readSource(ctx context.Context, source config.IssueSourceConfig) (Source, []Issue) {
	row := Source{Name: source.Name, Status: statusError}
	previous, err := run.rateLimit(source.Name)
	if err != nil {
		row.Error = rateLimitStateError()
		return row, nil
	}
	if previous.After(run.now()) {
		until := previous.Format(time.RFC3339Nano)
		row.Error = &SourceError{Code: codeRateLimited, Description: "The source is rate limited.", RetryAfter: &until}
		return row, nil
	}

	started := run.now()
	deadline, cancel := context.WithTimeout(ctx, run.timeout)
	defer cancel()
	doc, failure := callSource(deadline, source.Command)
	row.DurationMS = run.now().Sub(started).Milliseconds()
	if failure != nil {
		row.Error = failure
		return row, nil
	}
	if doc.Status == statusError {
		row.Error = doc.Error
		if doc.Error.Code == codeRateLimited && doc.Error.RetryAfter != nil {
			until, _ := time.Parse(time.RFC3339, *doc.Error.RetryAfter)
			if until.After(run.now()) && run.rememberRateLimit(source.Name, until) != nil {
				row.Error = rateLimitStateError()
			}
		}
		return row, nil
	}
	if !previous.IsZero() && run.clearRateLimit(source.Name, previous) != nil {
		row.Error = rateLimitStateError()
		return row, nil
	}
	row.Status, row.Truncated = statusOK, &doc.Truncated
	for i := range doc.Issues {
		doc.Issues[i].Source = source.Name
	}
	return row, doc.Issues
}

func rateLimitPath() (string, error) {
	root := os.Getenv("XDG_STATE_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(root, "ply", "issue-sources-rate-limit.json"), nil
}
