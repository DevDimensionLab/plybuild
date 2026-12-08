package agentwork

import (
	"encoding/json"
	"fmt"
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

// Pane is one Herdr pane and its terminal as pane list reports them.
type Pane struct {
	ID       string `json:"pane_id"`
	Terminal string `json:"terminal_id"`
}

// Panes reads every pane of every workspace.
func (h HerdrRuntime) Panes() ([]Pane, error) {
	raw, e := h.call("pane", "list")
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
