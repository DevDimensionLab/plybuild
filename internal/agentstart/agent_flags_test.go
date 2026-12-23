package agentstart

import (
	"slices"
	"testing"
)

func TestAgentFlagsForModelAndEffort(t *testing.T) {
	model, effort := "m", "high"
	turnEnd := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"ply agent-status turn-end --provider claude","timeout":10}]}]}}`
	for _, c := range []struct {
		provider      string
		model, effort *string
		want          []string
	}{
		{ProviderClaude, &model, &effort, []string{"--model", "m", "--effort", "high", "--settings", turnEnd}},
		{ProviderClaude, nil, &effort, []string{"--effort", "high", "--settings", turnEnd}},
		{ProviderClaude, nil, nil, []string{"--settings", turnEnd}},
		{ProviderCodex, &model, &effort, []string{"--model", "m", "--no-daemon", "-c", `model_reasoning_effort="high"`}},
		{ProviderCodex, nil, nil, []string{"--no-daemon"}},
		{ProviderCodex, nil, &effort, []string{"--no-daemon", "-c", `model_reasoning_effort="high"`}},
	} {
		if got := AgentFlags(c.provider, c.model, c.effort); !slices.Equal(got, c.want) {
			t.Errorf("%s %v %v: %q", c.provider, c.model, c.effort, got)
		}
	}
}
