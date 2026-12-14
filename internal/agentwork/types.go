// Package agentwork reads Herdr agent and tab metadata and performs Herdr operations.
package agentwork

type Identity struct {
	Provider  string `json:"provider"`
	Session   string `json:"session"`
	Workspace string `json:"workspace"`
	Tab       string `json:"tab"`
	Pane      string `json:"pane"`
	Terminal  string `json:"terminal"`
}

type Observation struct {
	Identity
	Status        string
	Ready         *bool
	LaunchPending bool
	// ForegroundCwd is the directory Herdr reports for the pane's foreground
	// process, or "" when it reports none.
	ForegroundCwd string
	// Name is the name Herdr shows for the agent (herdr agent rename), or ""
	// when it has none. It is display only, never an identity.
	Name string
}
