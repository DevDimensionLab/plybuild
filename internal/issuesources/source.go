package issuesources

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"time"
	"unicode/utf8"
)

const (
	sourceKind    = "PlyIssueSource@1"
	schemaVersion = 1
	statusOK      = "ok"
	statusError   = "error"

	codeInvalid     = "source_invalid"
	codeMissing     = "source_missing"
	codeTimeout     = "timeout"
	codeRateLimited = "rate_limited"
	codeFailed      = "failed"
)

var (
	errInvalidDocument = errors.New("invalid PlyIssueSource@1 document")
	errorCode          = regexp.MustCompile(`^[a-z][a-z_]{0,39}$`)
)

type Issue struct {
	Source         string        `json:"source"`
	Key            string        `json:"key"`
	Title          string        `json:"title"`
	URL            string        `json:"url"`
	Project        *string       `json:"project"`
	Type           *string       `json:"type"`
	Status         string        `json:"status"`
	StatusCategory string        `json:"status_category"`
	Priority       *string       `json:"priority"`
	CreatedAt      *string       `json:"created_at"`
	UpdatedAt      string        `json:"updated_at"`
	DueDate        *string       `json:"due_date"`
	PullRequests   []PullRequest `json:"pull_requests"`
}

type PullRequest struct {
	URL   string  `json:"url"`
	Title *string `json:"title"`
}

type SourceError struct {
	Code        string  `json:"code"`
	Description string  `json:"description"`
	RetryAfter  *string `json:"retry_after"`
}

type sourceDocument struct {
	Status    string
	Truncated bool
	Issues    []Issue
	Error     *SourceError
}

func decodeSource(data []byte) (sourceDocument, error) {
	var doc sourceDocument
	var kind string
	var version int
	var truncated *bool
	var errorData json.RawMessage
	if !utf8.Valid(data) {
		return sourceDocument{}, errInvalidDocument
	}
	fields, err := decodeFields(data, map[string]any{
		"kind": &kind, "schema_version": &version, "status": &doc.Status,
		"truncated": &truncated, "issues": &doc.Issues, "error": &errorData,
	})
	if err != nil || kind != sourceKind || version != schemaVersion {
		return sourceDocument{}, errInvalidDocument
	}
	if _, present := fields["truncated"]; present {
		if truncated == nil {
			return sourceDocument{}, errInvalidDocument
		}
		doc.Truncated = *truncated
	}
	if _, present := fields["issues"]; present && !validIssueList(doc.Issues) {
		return sourceDocument{}, errInvalidDocument
	}
	if errorData != nil {
		sourceError, err := decodeSourceError(errorData)
		if err != nil {
			return sourceDocument{}, err
		}
		doc.Error = &sourceError
	}
	switch {
	case doc.Status == statusOK && doc.Issues != nil:
		return doc, nil
	case doc.Status == statusError && doc.Error != nil:
		return doc, nil
	default:
		return sourceDocument{}, errInvalidDocument
	}
}

func validIssueList(issues []Issue) bool {
	if issues == nil || len(issues) > 200 {
		return false
	}
	seen := make(map[string]bool, len(issues))
	for _, issue := range issues {
		if seen[issue.Key] {
			return false
		}
		seen[issue.Key] = true
	}
	return true
}

func (issue *Issue) UnmarshalJSON(data []byte) error {
	_, err := decodeFields(data, map[string]any{
		"key": &issue.Key, "title": &issue.Title, "url": &issue.URL, "project": &issue.Project,
		"type": &issue.Type, "status": &issue.Status, "status_category": &issue.StatusCategory,
		"priority": &issue.Priority, "created_at": &issue.CreatedAt, "updated_at": &issue.UpdatedAt,
		"due_date": &issue.DueDate, "pull_requests": &issue.PullRequests,
	})
	if err != nil || issue.Key == "" || issue.Title == "" || issue.Status == "" || !httpsURL(issue.URL) {
		return errInvalidDocument
	}
	switch issue.StatusCategory {
	case "todo", "in_progress", "done":
	default:
		return errInvalidDocument
	}
	if _, err := time.Parse(time.RFC3339, issue.UpdatedAt); err != nil ||
		!validOptionalTime(issue.CreatedAt, time.RFC3339) || !validOptionalTime(issue.DueDate, time.DateOnly) {
		return errInvalidDocument
	}
	if issue.PullRequests == nil {
		issue.PullRequests = []PullRequest{}
	}
	return nil
}

func (pr *PullRequest) UnmarshalJSON(data []byte) error {
	_, err := decodeFields(data, map[string]any{"url": &pr.URL, "title": &pr.Title})
	if err != nil || !httpsURL(pr.URL) {
		return errInvalidDocument
	}
	return nil
}

func decodeSourceError(data []byte) (SourceError, error) {
	var result SourceError
	var description *string
	_, err := decodeFields(data, map[string]any{
		"code": &result.Code, "description": &description, "retry_after": &result.RetryAfter,
	})
	if err != nil || !errorCode.MatchString(result.Code) || description == nil ||
		!validOptionalTime(result.RetryAfter, time.RFC3339) {
		return SourceError{}, errInvalidDocument
	}
	result.Description = *description
	for offset, count := 0, 0; offset < len(result.Description); count++ {
		if count == 500 {
			result.Description = result.Description[:offset]
			break
		}
		_, width := utf8.DecodeRuneInString(result.Description[offset:])
		offset += width
	}
	return result, nil
}

// Match JSON names exactly and decode only fields in the source contract.
func decodeFields(data []byte, known map[string]any) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errInvalidDocument
	}
	for name, destination := range known {
		if value, exists := fields[name]; exists {
			if err := json.Unmarshal(value, destination); err != nil {
				return nil, errInvalidDocument
			}
		}
	}
	return fields, nil
}

func httpsURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Scheme == "https" && parsed.Hostname() != ""
}

func validOptionalTime(value *string, layout string) bool {
	if value == nil {
		return true
	}
	_, err := time.Parse(layout, *value)
	return err == nil
}
