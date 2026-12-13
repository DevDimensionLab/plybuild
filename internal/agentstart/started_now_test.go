package agentstart

import "testing"

func TestStartedNowNeedsAnAgentAndProgressInThisCall(t *testing.T) {
	failed := &StartFailure{Stage: StageAgentStart}
	for _, c := range []struct {
		name   string
		before *Receipt
		after  Receipt
		want   bool
	}{
		{"new start with prompt", nil, Receipt{Reached: ReachedPromptSubmitted}, true},
		{"new start stopped after the agent", nil, Receipt{Reached: ReachedSessionBound, Failure: failed}, true},
		{"new start without an agent", nil, Receipt{Reached: ReachedTabCreated, Failure: failed}, false},
		{"nothing reserved", nil, Receipt{}, false},
		{"repeat of a finished start", &Receipt{Reached: ReachedPromptSubmitted}, Receipt{Reached: ReachedPromptSubmitted}, false},
		{"resume sends the prompt", &Receipt{Reached: ReachedSessionBound, Failure: failed}, Receipt{Reached: ReachedPromptSubmitted}, true},
		{"resume starts the agent", &Receipt{Reached: ReachedTabCreated, Failure: failed}, Receipt{Reached: ReachedAgentStarted, Failure: failed}, true},
		{"a call that only read another call's start", nil, Receipt{Reached: ReachedPromptSubmitted, Read: true}, false},
		{"a resume that only read a finished start", &Receipt{Reached: ReachedSessionBound, Failure: failed}, Receipt{Reached: ReachedPromptSubmitted, Read: true}, false},
		{"resume without progress", &Receipt{Reached: ReachedAgentStarted, Failure: failed}, Receipt{Reached: ReachedAgentStarted, Failure: failed}, false},
	} {
		if got := StartedNow(c.before, c.after); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
