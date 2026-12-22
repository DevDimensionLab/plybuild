package workflownotification

import (
	"strings"
	"time"
)

const workspaceCleanActivity = "plyloop-workspace-clean"

// WorkspaceCleanAlert identifies a disk or build-area threshold in a
// workspace. Each condition can be sent once per local calendar day.
type WorkspaceCleanAlert struct {
	Condition, Title, Summary, NextAction string
}

func SendWorkspaceCleanAlert(d Dependencies, routePath string, alert WorkspaceCleanAlert) (string, error) {
	root, err := d.Getwd()
	if err != nil {
		return "", localError(err)
	}
	if !validPath(root) || alert.Condition == "" {
		return "", invalid()
	}
	zone, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		return "", localError(err)
	}
	now := d.Now()
	d.Now = func() time.Time { return now }
	req := Request{
		Source: Source{Activity: workspaceCleanActivity, Run: strings.TrimPrefix(Digest([]byte(root+"\x00"+alert.Condition)), "sha256:")},
		Event:  &Event{ID: now.In(zone).Format(time.DateOnly)},
		Public: Public{TaskTitle: alert.Title, Summary: alert.Summary, NextAction: alert.NextAction},
	}
	return sendNativeAlert(d, routePath, req)
}

func validNativeAlertID(r Request) bool {
	switch r.Source.Activity {
	case quotaAlertActivity:
		return quotaAlertID(r.Source.Run, r.Event.ID)
	case workspaceCleanActivity:
		_, err := time.Parse(time.DateOnly, r.Event.ID)
		return err == nil && digestPattern.MatchString("sha256:"+r.Source.Run)
	default:
		return false
	}
}
