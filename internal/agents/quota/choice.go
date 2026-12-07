package quota

import (
	"fmt"
	"strings"
)

type AgentChoice struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Provider      Source `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	Reason        string `json:"reason"`
	Work          string `json:"work"`
	Code          string `json:"code,omitempty"`
	Assessment
}

// Choose selects only assessed models. Review first seeks another provider,
// then a different model of the author's provider.
func Choose(a Assessment, work string, author Source, authorModel string) (AgentChoice, error) {
	c := AgentChoice{Kind: "PlyAgentChoice@1", SchemaVersion: 1, Work: work, Assessment: a}
	if work == "review" && (author == "" || authorModel == "") {
		return c, fmt.Errorf("review requires author-provider and author-model")
	}
	candidates := a.candidates(work, author, authorModel)
	if len(candidates) == 0 {
		c.Code = "no_provider"
		if work == "review" {
			c.Code = "no_reviewer"
		}
		c.Reason = "no eligible model for " + work
		return c, fmt.Errorf("%s: %s", c.Code, c.Reason)
	}
	selected := candidates[0]
	reason := "first provider in policy; quota unknown"
	if a.Preference != nil {
		reason = fmt.Sprintf("preferred %s has no eligible model; using another provider", a.Preference.Provider)
	}
	preferred := false
	for _, candidate := range candidates {
		if a.Preference != nil && candidate.Provider == a.Preference.Provider {
			selected, preferred = candidate, true
			reason = "owner preference for " + string(candidate.Provider)
			break
		}
	}
	if !preferred {
		bestCapacity := -1.0
		for _, candidate := range candidates {
			for _, p := range a.Providers {
				if p.Source == candidate.Provider && p.Unknown == "" && p.CapacityPerDay > bestCapacity {
					selected, bestCapacity = candidate, p.CapacityPerDay
				}
			}
		}
		if bestCapacity >= 0 {
			reason = "highest eligible quota capacity"
			if a.Preference != nil {
				reason = fmt.Sprintf("preferred %s has no eligible model; %s", a.Preference.Provider, reason)
			}
		}
	}
	if work == "review" {
		if selected.Provider != author {
			reason = "review by another provider; " + reason
		} else {
			reason = "review fallback to another model of the author provider; " + reason
		}
	}
	for _, p := range a.Providers {
		if p.Source == selected.Provider && p.Unknown != "" && !strings.Contains(reason, "unknown") {
			reason += "; quota unknown"
		}
	}
	c.Provider, c.Model, c.Effort = selected.Provider, selected.Model, selected.Effort
	c.Reason = strings.Join(strings.Fields(reason), " ")
	return c, nil
}

type candidate struct {
	Provider Source
	ModelChoice
}

func (a Assessment) candidates(work string, author Source, authorModel string) []candidate {
	var choices []candidate
	for _, source := range a.policy.ProviderOrder {
		for _, m := range a.policy.Providers[source][work] {
			if work == "review" && source == author && m.Model == authorModel {
				continue
			}
			if code, _ := a.refusal(source, m.Model); code != "" {
				continue
			}
			choices = append(choices, candidate{source, m})
			break
		}
	}
	if work != "review" {
		return choices
	}
	var others []candidate
	for _, c := range choices {
		if c.Provider != author {
			others = append(others, c)
		}
	}
	if len(others) > 0 {
		return others
	}
	return choices
}
