// Package engagement gives the engagements of a Project: which live agent
// works on which backlog item, since when and by what source.
package engagement

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

type Source string

const (
	SourceAssignment  Source = "assignment"
	SourceWorkingCopy Source = "working_copy"
)

// Engagement is one live agent's work on Item since Start; a zero Start is
// unknown.
type Engagement struct {
	Agent, Actor, Role, Item string
	Start                    time.Time
	Source                   Source
}

type Folders interface {
	Epic(dir string) (taskwork.ActiveEpic, bool)
}

// Facts are what List reads: the agents of Project as Merge gives them, its
// open Assignments, nil when they cannot be read, the working copies of its
// active Epics and Tasks, the IDs of the open items of its backlog, and the
// owner of each wake job by its ref loop:<project>/<job>.
type Facts struct {
	WakeJobs    map[string]string
	Project     string
	Agents      []agentregister.Agent
	Assignments []assignment.ViewItem
	Folders     Folders
	Items       map[string]bool
}

// List gives the engagements of the live agents, those Herdr knows that have
// not reported done, on the open items, by item, actor and source. An agent
// works on an item when it holds a taken Assignment that is not a message and
// whose refs name the item as <id> or <project>:<id>, since it was taken,
// also when it is a message with a ref to a wake job the agent owns, and
// when it stands in the working copy of an active Epic or Task that names the
// item, since it registered.
func List(f Facts) []Engagement {
	live := map[string]agentregister.Agent{}
	engagements := []Engagement{}
	for _, agent := range f.Agents {
		if slices.Contains(agent.Deviations, agentregister.DeviationGone) || agent.Status != nil && agent.Status.State == agentstatus.StateDone {
			continue
		}
		live[agent.Actor] = agent
		epic, _ := f.Folders.Epic(Dir(agent))
		registered, _ := time.Parse(time.RFC3339Nano, agent.RegisteredAt)
		for _, item := range epic.BacklogItems {
			if f.Items[item] {
				engagements = append(engagements, engagementOf(agent, item, registered, SourceWorkingCopy))
			}
		}
	}
	for _, held := range f.Assignments {
		agent, ok := live[held.Actor]
		if !ok || held.State != assignment.StateTaken || (held.To != "" || held.From != "") && !ownWake(held, agent, f.WakeJobs) {
			continue
		}
		taken, _ := time.Parse(time.RFC3339Nano, held.TakenAt)
		var items []string
		for _, ref := range held.Refs {
			item := strings.TrimPrefix(ref, f.Project+":")
			if f.Items[item] && !slices.Contains(items, item) {
				items = append(items, item)
			}
		}
		for _, item := range items {
			engagements = append(engagements, engagementOf(agent, item, taken, SourceAssignment))
		}
	}
	slices.SortFunc(engagements, func(a, b Engagement) int {
		return cmp.Or(cmp.Compare(a.Item, b.Item), cmp.Compare(a.Actor, b.Actor), cmp.Compare(a.Source, b.Source), a.Start.Compare(b.Start))
	})
	return engagements
}

func ownWake(held assignment.ViewItem, agent agentregister.Agent, owners map[string]string) bool {
	return slices.ContainsFunc(held.Refs, func(ref string) bool {
		owner, found := owners[ref]
		return found && owner == agent.Name
	})
}

// Dir is where agent stands: where Herdr sees it, or where it registered
// when Herdr shows no directory.
func Dir(agent agentregister.Agent) string {
	return cmp.Or(agent.Observed.ForegroundCwd, agent.Cwd)
}

func engagementOf(agent agentregister.Agent, item string, start time.Time, source Source) Engagement {
	return Engagement{Agent: agent.Name, Actor: agent.Actor, Role: agent.Role, Item: item, Start: start, Source: source}
}
