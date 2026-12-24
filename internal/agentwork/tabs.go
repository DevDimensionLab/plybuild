package agentwork

import (
	"context"
	"encoding/json"
	"fmt"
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

// RenameTab sets the label of one tab.
func (h HerdrRuntime) RenameTab(tab, label string) error {
	_, e := h.call("tab", "rename", tab, label)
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
