package agentmessage

import (
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentinput"
)

// queueCodex types once and presses Tab only after the message is visible in
// the composer. Tab can queue or submit the message as Codex finishes a turn.
func (d Delivery) queueCodex(pane, mark, line string) (string, string) {
	if err := d.Herdr.SendText(pane, line); err != nil {
		return OutcomeUnknown, ReasonPromptFailed
	}
	if reason := d.waitForCodexScreen(pane, fieldSettle, func(screen string, field agentinput.Reading) string {
		plain := style.ReplaceAllString(screen, "")
		if agentinput.CodexSubmitted(screen, mark) || codexQueueContains(plain, line) {
			return ReasonAlreadyOnScreen
		}
		if field == agentinput.Typed && codexFieldContains(plain, line) {
			return ""
		}
		return ReasonInputMessageNotObserved
	}); reason != "" {
		return OutcomeUnknown, reason
	}
	if err := d.Herdr.SendKey(pane, "tab"); err != nil {
		return OutcomeUnknown, ReasonTabFailed
	}
	if reason := d.waitForCodexScreen(pane, queueSettle, func(screen string, field agentinput.Reading) string {
		plain := style.ReplaceAllString(screen, "")
		if field == agentinput.Typed {
			if codexFieldContains(plain, line) {
				return ReasonInputStillHasMessage
			}
			return ReasonInputHasText
		}
		if codexQueueContains(plain, line) || agentinput.CodexSubmitted(screen, mark) {
			return ""
		}
		return ReasonNotInQueue
	}); reason != "" {
		return OutcomeUnknown, reason
	}
	return OutcomeDelivered, ""
}

// waitForCodexScreen returns the last reason when the display does not reach
// the expected state. A failed or unreadable read never confirms an action.
func (d Delivery) waitForCodexScreen(pane string, settle time.Duration, check func(string, agentinput.Reading) string) string {
	deadline := d.Now().Add(settle)
	for {
		reason := ReasonInputUnreadable
		if screen, err := d.Herdr.PaneText(pane, fieldLines, true); err == nil {
			switch field := agentinput.Codex(screen); field {
			case agentinput.Empty, agentinput.Suggestion, agentinput.Typed:
				reason = check(screen, field)
			}
		}
		if reason == "" || reason == ReasonAlreadyOnScreen || !d.Now().Before(deadline) {
			return reason
		}
		d.Sleep(fieldPoll)
	}
}

func codexFieldContains(screen, line string) bool {
	rows := strings.Split(screen, "\n")
	for i := len(rows) - 1; i >= 0; i-- {
		if text, ok := strings.CutPrefix(rows[i], "› "); ok {
			return matchesCodexLine(text, rows[i+1:], line)
		}
	}
	return false
}

func codexQueueContains(screen, line string) bool {
	rows := strings.Split(screen, "\n")
	inQueue := false
	for i, row := range rows {
		switch {
		case strings.TrimSpace(row) == "• Queued follow-up inputs":
			inQueue = true
		case inQueue && strings.HasPrefix(row, "  ↳ "):
			if matchesCodexLine(strings.TrimPrefix(row, "  ↳ "), rows[i+1:], line) {
				return true
			}
		case !strings.HasPrefix(row, "    "), strings.TrimSpace(row) == codexQueueEnd:
			inQueue = false
		}
	}
	return codexQueueTailContains(rows, line)
}

const codexQueueEnd = "⇧← edit last queued message"

// A long queue starts above the rows read; its last rows end at codexQueueEnd.
func codexQueueTailContains(rows []string, line string) bool {
	end := len(rows) - 1
	for end >= 0 && strings.TrimSpace(rows[end]) != codexQueueEnd {
		end--
	}
	for i := end - 1; i >= 0; i-- {
		text, item := strings.CutPrefix(rows[i], "  ↳ ")
		switch {
		case item && matchesCodexLine(text, rows[i+1:end], line):
			return true
		case !item && !strings.HasPrefix(rows[i], "    "):
			return false
		}
	}
	return false
}

// A logical input can wrap across terminal rows, with indentation and padding.
func matchesCodexLine(first string, next []string, want string) bool {
	part := strings.TrimRight(first, " \r")
	for _, row := range next {
		rest, ok := strings.CutPrefix(want, part)
		if !ok || rest == "" {
			return ok
		}
		if !strings.HasPrefix(row, "  ") {
			return false
		}
		want, part = strings.TrimPrefix(rest, " "), strings.TrimSpace(row)
		if part == "" {
			return false
		}
	}
	return part == want
}
