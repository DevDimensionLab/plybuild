package workspace

import (
	"errors"

	"github.com/devdimensionlab/plybuild/internal/projectdata"
)

type ProjectOutcome struct {
	Project   ProjectID `json:"project"`
	Outcome   string    `json:"outcome"`
	ErrorCode string    `json:"error_code"`
	Error     string    `json:"error"`
}

func NewProjectOutcome(project ProjectID, code string, err error) ProjectOutcome {
	if err == nil {
		return ProjectOutcome{Project: project, Outcome: "ok"}
	}
	if code == "" {
		code = projectReadErrorCode(err)
	}
	return ProjectOutcome{Project: project, Outcome: "error", ErrorCode: code, Error: err.Error()}
}

func projectReadErrorCode(err error) string {
	if typed, ok := errors.AsType[*WorkItemError](err); ok {
		return string(typed.Class)
	}
	if typed, ok := errors.AsType[*ProjectError](err); ok {
		return string(typed.Class)
	}
	if typed, ok := errors.AsType[*projectdata.Error](err); ok {
		return string(typed.Class)
	}
	return "project_read_failed"
}
