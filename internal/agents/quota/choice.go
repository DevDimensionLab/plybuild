package quota

import (
	"fmt"
	"math"
	"strings"
)

// AgentChoiceKind is the kind of a choice; version 2 has level for work.
const AgentChoiceKind = "PlyAgentChoice@2"

type AgentChoice struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Provider      Source `json:"provider,omitempty"`
	Model         string `json:"model,omitempty"`
	Effort        string `json:"effort,omitempty"`
	Reason        string `json:"reason"`
	Level         string `json:"level"`
	Code          string `json:"code,omitempty"`
	Assessment
}

// Choose selects only assessed models of the level. An author makes it a
// review: it first seeks another provider, then a different model of the
// author's provider, at the level and then at each higher level in turn. A
// skewed provider can review another provider's work.
func Choose(a Assessment, level string, author Source, authorModel string) (AgentChoice, error) {
	c := AgentChoice{Kind: AgentChoiceKind, SchemaVersion: 2, Level: level, Assessment: a}
	review := author != "" || authorModel != ""
	if review && (author == "" || authorModel == "") {
		return c, fmt.Errorf("review requires author-provider and author-model")
	}
	candidates, used := a.candidates(level, author, authorModel), level
	if review {
		// A review without a reviewer at its level takes the next higher level.
		for _, higher := range higherLevels(level) {
			if len(candidates) > 0 {
				break
			}
			candidates, used = a.candidates(higher, author, authorModel), higher
		}
	}
	if len(candidates) == 0 {
		c.Code = "no_provider"
		if review {
			c.Code = "no_reviewer"
		}
		c.Reason = "no eligible model for " + level
		if review {
			c.Reason += " review"
		}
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
	if review {
		which := "review by another provider"
		if selected.Provider == author {
			which = "review fallback to another model of the author provider"
		}
		if used != level {
			which += fmt.Sprintf(" at level %s, none at %s", used, level)
		}
		reason = which + "; " + reason
	}
	if clause := a.modelReason(selected.Provider, used, selected.Model, author, authorModel); clause != "" {
		reason += "; " + clause
	}
	for _, p := range a.Providers {
		if p.Source == selected.Provider && p.Unknown != "" && !strings.Contains(reason, "quota unknown") {
			reason += "; quota unknown"
		}
	}
	for _, p := range a.Providers {
		if p.Source == selected.Provider && p.Code == CodeSkewed {
			reason += "; " + CodeSkewed + " for development, allowed for review"
		}
	}
	c.Provider, c.Model, c.Effort = selected.Provider, selected.Model, selected.Effort
	c.Reason = strings.Join(strings.Fields(reason), " ")
	return c, nil
}

// higherLevels are the levels above level in Levels; none for a level the
// policy has outside them.
func higherLevels(level string) []string {
	for i, l := range Levels {
		if l == level {
			return Levels[i+1:]
		}
	}
	return nil
}

type candidate struct {
	Provider Source
	ModelChoice
}

func (a Assessment) candidates(level string, author Source, authorModel string) []candidate {
	var choices []candidate
	for _, source := range a.policy.ProviderOrder {
		if m, ok := a.bestModel(source, level, author, authorModel); ok {
			choices = append(choices, candidate{source, m})
		}
	}
	if author == "" {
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
func ChooseModel(a Assessment, source Source, level string, review bool) (ModelChoice, string, bool) {
	if review {
		a = a.forReview(source)
	}
	m, ok := a.bestModel(source, level, "", "")
	if !ok {
		return m, "", false
	}
	return m, a.modelReason(source, level, m.Model, "", ""), true
}

// rank is a model's capacity. A model without a number has no report and an
// unknown provider, so like the provider it ranks above any reported model.
func (a Assessment) rank(source Source, model string) float64 {
	if c := a.modelCapacity(source, model); c != nil {
		return *c
	}
	return math.Inf(1)
}

// eligible tells whether a policy model can be chosen. An author makes it a
// review: the author's own model never reviews its own work, and skew, which
// saves quota for reviews, does not refuse another provider's reviewer.
func (a Assessment) eligible(source Source, model string, author Source, authorModel string) bool {
	if author != "" && source == author && baseModel(model) == baseModel(authorModel) {
		return false
	}
	if author != "" && source != author {
		a = a.forReview(source)
	}
	code, _ := a.refusal(source, model)
	return code == ""
}

// baseModel is model without a final bracket suffix, so the author model
// claude-opus-5-5[1m] is claude-opus-5-5. No other alias is resolved.
func baseModel(model string) string {
	if i := strings.LastIndex(model, "["); i > 0 && strings.HasSuffix(model, "]") {
		return model[:i]
	}
	return model
}

// bestModel is the eligible policy model of source for level with the
// highest capacity; the policy order decides ties. A conserving provider
// gives its last eligible model, the cheapest in the level's order.
func (a Assessment) bestModel(source Source, level string, author Source, authorModel string) (ModelChoice, bool) {
	models := a.policy.Providers[source][level]
	if a.conserving(source) != "" {
		for i := len(models) - 1; i >= 0; i-- {
			if a.eligible(source, models[i].Model, author, authorModel) {
				return models[i], true
			}
		}
		return ModelChoice{}, false
	}
	var best ModelChoice
	found := false
	for _, m := range models {
		if !a.eligible(source, m.Model, author, authorModel) {
			continue
		}
		if !found || a.rank(source, m.Model) > a.rank(source, best.Model) {
			best, found = m, true
		}
	}
	return best, found
}

// modelReason names each eligible policy model before the selected one, all
// with less capacity, or that the provider is conserving, and where the
// selected model's number comes from a report: below its known provider, or
// as the only part known.
func (a Assessment) modelReason(source Source, level, selected string, author Source, authorModel string) string {
	var clauses []string
	chosen := a.modelCapacity(source, selected)
	models := a.policy.Providers[source][level]
	if conserving := a.conserving(source); conserving != "" {
		clauses, models = append(clauses, "conserving: "+conserving), nil
	}
	for _, m := range models {
		if m.Model == selected {
			break
		}
		c := a.modelCapacity(source, m.Model)
		if !a.eligible(source, m.Model, author, authorModel) || c == nil {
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
