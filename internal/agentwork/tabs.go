package agentwork

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// Tab is one Herdr tab as tab list reports it.
type Tab struct {
	Workspace string `json:"workspace_id"`
	ID        string `json:"tab_id"`
	Label     string `json:"label"`
}

// Tabs reads every tab of every workspace.
func (h HerdrRuntime) Tabs() ([]Tab, error) {
	raw, e := h.call("tab", "list")
	if e != nil {
		return nil, e
	}
	var v struct {
		Tabs *[]Tab `json:"tabs"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Tabs == nil {
		return nil, fmt.Errorf("herdr_tabs_invalid")
	}
	return *v.Tabs, nil
}

// Workspace is one Herdr workspace as workspace list reports it.
type Workspace struct {
	ID    string `json:"workspace_id"`
	Label string `json:"label"`
}

// Workspaces reads every workspace.
func (h HerdrRuntime) Workspaces() ([]Workspace, error) {
	raw, e := h.call("workspace", "list")
	if e != nil {
		return nil, e
	}
	var v struct {
		Workspaces *[]Workspace `json:"workspaces"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Workspaces == nil {
		return nil, fmt.Errorf("herdr_workspaces_invalid")
	}
	return *v.Workspaces, nil
}

// DisplayAgentSource is the metadata source Ply reports as. Herdr keeps one
// value per source and shows the last one reported.
const DisplayAgentSource = "ply"

// ReportDisplayAgent sets Ply's display agent of pane to text while an agent
// of provider is in the pane. A ttl above zero ends it after that time.
func (h HerdrRuntime) ReportDisplayAgent(pane, provider, text string, ttl time.Duration) error {
	args := []string{"pane", "report-metadata", pane, "--source", DisplayAgentSource, "--agent", provider, "--display-agent", text}
	if ttl > 0 {
		args = append(args, "--ttl-ms", strconv.FormatInt(ttl.Milliseconds(), 10))
	}
	_, e := h.callBytes(args...)
	return e
}

// ClearDisplayAgent removes Ply's display agent of pane for provider.
func (h HerdrRuntime) ClearDisplayAgent(pane, provider string) error {
	_, e := h.callBytes("pane", "report-metadata", pane, "--source", DisplayAgentSource, "--agent", provider, "--clear-display-agent")
	return e
}

// CloseTab asks Herdr to close a tab. The caller verifies it with Tabs.
func (h HerdrRuntime) CloseTab(tab string) error {
	_, err := h.call("tab", "close", tab)
	return err
}

// Pane is one Herdr pane, its terminal and its tab as pane list reports them.
type Pane struct {
	ID       string `json:"pane_id"`
	Terminal string `json:"terminal_id"`
	Tab      string `json:"tab_id"`
}

// Panes reads every pane of every workspace.
func (h HerdrRuntime) Panes() ([]Pane, error) {
	return decodePanes(h.call("pane", "list"))
}

// PanesContext is Panes until ctx ends. Then the Herdr process is killed, and
// its process group with it only when Ply is no process group leader itself
// (configureMetadataProcess); otherwise processes Herdr started may outlive it.
// cleanup bounds the wait for the output after that.
func (h HerdrRuntime) PanesContext(ctx context.Context, cleanup time.Duration) ([]Pane, error) {
	return decodePanes(result(h.callBytesContext(ctx, cleanup, "pane", "list")))
}

func decodePanes(raw json.RawMessage, e error) ([]Pane, error) {
	if e != nil {
		return nil, e
	}
	var v struct {
		Panes *[]Pane `json:"panes"`
	}
	if json.Unmarshal(raw, &v) != nil || v.Panes == nil {
		return nil, fmt.Errorf("herdr_panes_invalid")
	}
	return *v.Panes, nil
}
