package cmd

import (
	"errors"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// classApprovalNotAccepted is the refusal of an order whose question is not
// answered with the option the order names.
const classApprovalNotAccepted = "approval_not_accepted"

// Statuses of the question an order rests on. The list is open: a reader must
// accept values it does not know.
const (
	approvalAccepted    = "accepted"
	approvalExpired     = "expired"
	approvalOtherOption = "other_option"
	approvalWaiting     = "waiting"
	approvalWithdrawn   = "withdrawn"
	approvalNotFound    = "not_found"
	approvalUnreadable  = "unreadable"
)

type shownApproval struct {
	QuestionID       string  `json:"question_id"`
	OptionID         string  `json:"option_id"`
	Status           string  `json:"status"`
	AnsweredOptionID *string `json:"answered_option_id"`
	AnsweredAt       *string `json:"answered_at"`
	Comment          *string `json:"comment"`
}

// parseApproval reads --approval <hiq_id>=<option-id>.
func parseApproval(value string) (*assignment.Approval, error) {
	question, option, found := strings.Cut(value, "=")
	if !found || !humaninput.ValidQuestionID(question) || !humaninput.ValidOptionID(option) {
		return nil, assignmentInvalidArguments("--approval must be <hiq_id>=<option-id>: a question ID and the option that is the yes")
	}
	return &assignment.Approval{QuestionID: question, OptionID: option}, nil
}

// readApproval reads the question of a back from the workspace containing the
// current directory, or the one d is rooted at.
func readApproval(d workspace.Dependencies, a assignment.Approval, now func() time.Time) shownApproval {
	shown := shownApproval{QuestionID: a.QuestionID, OptionID: a.OptionID, Status: approvalUnreadable}
	ws, err := workspace.ObserveContaining(d)
	if err != nil {
		return shown
	}
	q, err := humaninput.Show(humaninput.Dependencies{Workspace: taskwork.Dependencies{Dependencies: d}}, ws.Root, a.QuestionID)
	var failure *humaninput.Error
	switch {
	case errors.As(err, &failure) && failure.Code == humaninput.CodeNotFound:
		shown.Status = approvalNotFound
	case err != nil:
	case q.State == humaninput.StateWithdrawn:
		shown.Status = approvalWithdrawn
	case q.Answer == nil:
		shown.Status = approvalWaiting
	default:
		shown.AnsweredOptionID, shown.AnsweredAt, shown.Comment = q.Answer.OptionID, &q.Answer.RecordedAtUTC, q.Answer.Text
		shown.Status = approvalOtherOption
		if q.Answer.OptionID != nil && *q.Answer.OptionID == a.OptionID {
			shown.Status = approvalExpired
			if q.Answer.WithinApprovalWindow(now()) {
				shown.Status = approvalAccepted
			}
		}
	}
	return shown
}

// requireAccepted refuses an order unless its question is answered with the
// option it names. No approval is no order.
func requireAccepted(d workspace.Dependencies, a *assignment.Approval, now func() time.Time) error {
	if a == nil {
		return nil
	}
	shown := readApproval(d, *a, now)
	detail := "question " + a.QuestionID + " "
	switch shown.Status {
	case approvalAccepted:
		a.AnsweredAt, a.Comment = *shown.AnsweredAt, shown.Comment
		return nil
	case approvalExpired:
		detail += "was answered more than 48 hours ago; request a new approval"
	case approvalOtherOption:
		answered := "text"
		if shown.AnsweredOptionID != nil {
			answered = *shown.AnsweredOptionID
		}
		detail += "is answered with " + answered + ", not " + a.OptionID
	case approvalWaiting:
		detail += "waits for an answer"
	case approvalWithdrawn:
		detail += "is withdrawn"
	case approvalNotFound:
		detail += "does not exist in this workspace"
	default:
		detail += "cannot be read"
	}
	return &assignment.Error{Class: classApprovalNotAccepted, Detail: detail}
}

// approvalText is one approval as "<question> <option> <status> [<answered_at>]".
func approvalText(a shownApproval) string {
	text := a.QuestionID + " " + a.OptionID + " " + a.Status
	if a.AnsweredAt != nil {
		text += " " + *a.AnsweredAt
	}
	return text
}
