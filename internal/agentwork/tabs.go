package agentwork

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Tab is one Herdr tab as tab list reports it.
type Tab struct {
	Workspace string `json:"workspace_id"`
	ID        string `json:"tab_id"`
	Label     string `json:"label"`
	PaneCount int    `json:"pane_count"`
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

// RenameTab sets the label of tab. Herdr's reply is only checked for success;
// read Tabs again to see the label that holds.
func (h HerdrRuntime) RenameTab(tab, label string) error {
	if tab == "" || label == "" || strings.HasPrefix(tab, "-") || strings.HasPrefix(label, "-") {
		return fmt.Errorf("herdr_rename_invalid")
	}
	_, e := h.call("tab", "rename", tab, label)
	return e
}
