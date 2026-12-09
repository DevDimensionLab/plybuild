package quota

import (
	"fmt"
	"math"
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
		// The candidate model's capacity is compared; an unknown provider is not.
		bestCapacity := -1.0
		for _, candidate := range candidates {
			for _, p := range a.Providers {
				if p.Source != candidate.Provider || p.Unknown != "" {
					continue
				}
				if c := a.modelCapacity(p.Source, candidate.Model); c != nil && *c > bestCapacity {
					selected, bestCapacity = candidate, *c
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
	if clause := a.modelReason(selected.Provider, work, selected.Model, reviewSkip(work, selected.Provider, author, authorModel)); clause != "" {
		reason += "; " + clause
	}
	for _, p := range a.Providers {
		if p.Source == selected.Provider && p.Unknown != "" && !strings.Contains(reason, "quota unknown") {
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
		if m, ok := a.bestModel(source, work, reviewSkip(work, source, author, authorModel)); ok {
			choices = append(choices, candidate{source, m})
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

// ChooseModel ranks the eligible policy models of one provider as Choose
// does, for a provider that is pinned. The reason says why an earlier policy
// model was passed over or the model limits the provider; it can be empty.
func ChooseModel(a Assessment, source Source, work string) (ModelChoice, string, bool) {
	m, ok := a.bestModel(source, work, "")
	if !ok {
		return m, "", false
	}
	return m, a.modelReason(source, work, m.Model, ""), true
}

// reviewSkip is the author's own model, which never reviews its own work.
func reviewSkip(work string, source, author Source, authorModel string) string {
	if work == "review" && source == author {
		return authorModel
	}
	return ""
}

// rank is a model's capacity. A model without a number has no report and an
// unknown provider, so like the provider it ranks above any reported model.
func (a Assessment) rank(source Source, model string) float64 {
	if c := a.modelCapacity(source, model); c != nil {
		return *c
	}
	return math.Inf(1)
}

// eligible tells whether a policy model can be chosen: it is not the review
// author's own model and is not refused.
func (a Assessment) eligible(source Source, model, skip string) bool {
	code, _ := a.refusal(source, model)
	return model != skip && code == ""
}

// bestModel is the eligible policy model of source for work with the highest
// capacity; the policy order decides ties.
func (a Assessment) bestModel(source Source, work, skip string) (ModelChoice, bool) {
	var best ModelChoice
	found := false
	for _, m := range a.policy.Providers[source][work] {
		if !a.eligible(source, m.Model, skip) {
			continue
		}
		if !found || a.rank(source, m.Model) > a.rank(source, best.Model) {
			best, found = m, true
		}
	}
	return best, found
}

// modelReason names each eligible policy model before the selected one, all
// with less capacity, and where the selected model's number comes from a
// report: below its known provider, or as the only part known.
func (a Assessment) modelReason(source Source, work, selected, skip string) string {
	var clauses []string
	chosen := a.modelCapacity(source, selected)
	for _, m := range a.policy.Providers[source][work] {
		if m.Model == selected {
			break
		}
		c := a.modelCapacity(source, m.Model)
		if !a.eligible(source, m.Model, skip) || c == nil {
			continue
		}
		less := fmt.Sprintf("%.1f", *c)
		switch {
		case chosen == nil:
			clauses = append(clauses, fmt.Sprintf("%s reports %s per day; %s capacity unknown", m.Model, less, selected))
		case less == fmt.Sprintf("%.1f", *chosen):
			// Rounded alike, the numbers would not show the difference.
			clauses = append(clauses, fmt.Sprintf("%s has less quota per day than %s", m.Model, selected))
		default:
			clauses = append(clauses, fmt.Sprintf("%s has less quota per day (%s) than %s (%.1f)", m.Model, less, selected, *chosen))
		}
	}
	for _, p := range a.Providers {
		switch {
		case p.Source != source || chosen == nil:
		case p.Unknown != "":
			clauses = append(clauses, fmt.Sprintf("%s capacity is its reported %.1f per day", selected, *chosen))
		case *chosen < p.CapacityPerDay:
			clauses = append(clauses, "limited by "+selected+" report")
		}
	}
	return strings.Join(clauses, "; ")
}
