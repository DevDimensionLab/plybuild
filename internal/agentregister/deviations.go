package agentregister

import (
	"sort"

	"github.com/devdimensionlab/plybuild/internal/agentstatus"
)

// Deviations. The list is open: a reader must accept values it does not know.
const (
	// DeviationCwdOutsideRepo: the agent runs outside every path the workspace
	// registry resolves.
	DeviationCwdOutsideRepo = "cwd_outside_repo"
	// DeviationUnregistered: Herdr has a Claude or Codex agent without a post.
	DeviationUnregistered = "unregistered"
	// DeviationGone: Herdr answered and does not know the registered session.
	DeviationGone = "gone"
	// DeviationDuplicateName: two live sessions are registered with the name.
	DeviationDuplicateName = "duplicate_name"
	// DeviationDuplicatePlanner: two live sessions are registered as planner
	// in the same project and repo, so neither has the planner conversation.
	DeviationDuplicatePlanner   = "duplicate_planner"
	DeviationModelNotAdvised    = "model_not_advised"
	DeviationProviderNotAdvised = "provider_not_advised"
)

// LiveAgent is one agent Herdr sees. Session is empty when Herdr has not
// bound one. ContextUsedPercent is nil when its pane was not read or showed
// no context use.
type LiveAgent struct {
	Provider, Session, State, Pane, Tab, ForegroundCwd string
	ContextUsedPercent                                 *int
}

// Herdr is one reading of Herdr. Tabs holds the label of each tab by tab ID;
// a label is display only and never identifies an agent.
// Error names a failed read; Agents is then unknown when it is nil, and Tabs
// may be incomplete.
type Herdr struct {
	Agents []LiveAgent
	Tabs   map[string]string
	Error  string
}

// Observed is what Herdr shows of an agent; fields Herdr did not give are
// left out. Error is set when a Herdr read failed.
type Observed struct {
	Pane          string `json:"pane,omitempty"`
	TabID         string `json:"tab_id,omitempty"`
	TabLabel      string `json:"tab_label,omitempty"`
	ForegroundCwd string `json:"foreground_cwd,omitempty"`
	State         string `json:"state,omitempty"`
	// ContextUsedPercent is how much of its context the agent uses, read
	// from its pane when the agents are listed.
	ContextUsedPercent *int   `json:"context_used_percent,omitempty"`
	Error              string `json:"error,omitempty"`
}

// Status is the agent's own status post and the Project that holds it.
type Status struct {
	Project string `json:"project"`
	agentstatus.Item
}

// Agent is one agent: its post, what Herdr shows, its status post and its
// deviations. An agent Herdr sees without a post has only Actor and Provider
// of the post, and an empty Actor when Herdr has bound no session.
type Agent struct {
	Advice map[string]string `json:"advice,omitempty"`
	Record
	// ConversationID is the agent's conversation (see Merge), left out for an
	// agent without a session and for a planner post while Herdr is unknown.
	ConversationID string   `json:"conversation_id,omitempty"`
	Observed       Observed `json:"observed"`
	Status         *Status  `json:"status"`
	Deviations     []string `json:"deviations"`
}

// Merge joins the posts with one reading of Herdr and the status posts by
// actor, and computes each agent's deviations and conversation: the single
// live planner post of a (project, repo) has the conversation of that pair,
// every other agent with a session the conversation of its actor. While Herdr
// is unknown no planner post has a conversation, since liveness is unknown. inRepo says whether a
// directory lies under a path the workspace registry resolves; nil means that
// is not known, and no directory is then judged. Agents with a
// name come first, by name and actor; the rest follow by actor and pane.
func Merge(records []Record, herdr Herdr, statuses map[string]Status, inRepo func(cwd string) bool) []Agent {
	answered := herdr.Agents != nil || herdr.Error == ""
	live := map[string]LiveAgent{}
	var sessionless []LiveAgent
	for _, a := range herdr.Agents {
		if a.Provider != Providers[0] && a.Provider != Providers[1] {
			continue
		}
		if a.Session == "" {
			sessionless = append(sessionless, a)
			continue
		}
		actor := a.Provider + ":" + a.Session
		if seen, found := live[actor]; !found || a.Pane < seen.Pane {
			live[actor] = a
		}
	}
	liveByName, liveByPlanner := map[string]int{}, map[string]int{}
	for _, r := range records {
		if _, found := live[r.Actor]; found {
			liveByName[r.Name]++
			if key := plannerKey(r); key != "" {
				liveByPlanner[key]++
			}
		}
	}
	observe := func(a LiveAgent) Observed {
		return Observed{Pane: a.Pane, TabID: a.Tab, TabLabel: herdr.Tabs[a.Tab], ForegroundCwd: a.ForegroundCwd, State: a.State, ContextUsedPercent: a.ContextUsedPercent, Error: herdr.Error}
	}
	agents := []Agent{}
	add := func(r Record, observed Observed, deviations ...string) {
		cwd := observed.ForegroundCwd
		if cwd == "" {
			cwd = r.Cwd
		}
		if inRepo != nil && cwd != "" && !inRepo(cwd) {
			deviations = append([]string{DeviationCwdOutsideRepo}, deviations...)
		}
		if deviations == nil {
			deviations = []string{}
		}
		agent := Agent{Record: r, Observed: observed, Deviations: deviations}
		if r.Actor != "" && (answered || plannerKey(r) == "") {
			agent.ConversationID = actorConversationID(r.Actor)
		}
		if status, found := statuses[r.Actor]; found && r.Actor != "" {
			agent.Status = &status
		}
		agents = append(agents, agent)
	}
	registered := map[string]bool{}
	for _, r := range records {
		registered[r.Actor] = true
		a, found := live[r.Actor]
		switch {
		case !answered:
			add(r, Observed{Error: herdr.Error})
		case !found:
			add(r, Observed{Error: herdr.Error}, DeviationGone)
		default:
			var deviations []string
			if liveByName[r.Name] > 1 {
				deviations = append(deviations, DeviationDuplicateName)
			}
			key := plannerKey(r)
			if key != "" && liveByPlanner[key] > 1 {
				deviations = append(deviations, DeviationDuplicatePlanner)
			}
			add(r, observe(a), deviations...)
			if key != "" && liveByPlanner[key] == 1 {
				agents[len(agents)-1].ConversationID = plannerConversationID(r.Project, r.Repo)
			}
		}
	}
	for actor, a := range live {
		if !registered[actor] {
			add(Record{Actor: actor, Provider: a.Provider}, observe(a), DeviationUnregistered)
		}
	}
	for _, a := range sessionless {
		add(Record{Provider: a.Provider}, observe(a), DeviationUnregistered)
	}
	sort.SliceStable(agents, func(i, j int) bool {
		a, b := agents[i], agents[j]
		switch {
		case (a.Name == "") != (b.Name == ""):
			return a.Name != ""
		case a.Name != b.Name:
			return a.Name < b.Name
		case a.Actor != b.Actor:
			return a.Actor < b.Actor
		}
		return a.Observed.Pane < b.Observed.Pane
	})
	return agents
}
