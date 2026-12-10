package agentstart

import (
	"slices"
	"testing"
)

func TestAgentFlagsForModelAndEffort(t *testing.T) {
	model, effort := "m", "high"
	for _, c := range []struct {
		provider      string
		model, effort *string
		want          []string
	}{
		{ProviderClaude, &model, &effort, []string{"--model", "m", "--effort", "high"}},
		{ProviderClaude, nil, &effort, []string{"--effort", "high"}},
		{ProviderClaude, nil, nil, nil},
		{ProviderCodex, &model, &effort, []string{"--model", "m", "--no-daemon", "-c", `model_reasoning_effort="high"`}},
		{ProviderCodex, nil, nil, []string{"--no-daemon"}},
		{ProviderCodex, nil, &effort, []string{"--no-daemon", "-c", `model_reasoning_effort="high"`}},
	} {
		if got := AgentFlags(c.provider, c.model, c.effort); !slices.Equal(got, c.want) {
			t.Errorf("%s %v %v: %q", c.provider, c.model, c.effort, got)
		}
	}
}
