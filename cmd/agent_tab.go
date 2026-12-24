package cmd

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// agentTab is what one sync did to the Herdr tab of an agent: the label it
// has now, whether Ply renamed it, and why it could not, without paths.
type agentTab struct {
	TabID   string `json:"tab_id,omitempty"`
	Label   string `json:"label,omitempty"`
	Renamed bool   `json:"renamed"`
	Error   string `json:"error,omitempty"`
}

// agentTabView is one reading of what decides the prefix of a tab: the
// register, the status posts and waiting questions of every Project of the
// workspace, and Herdr.
// paneTabs, the tab of each pane, is read when a post's agent is gone from
// its registered pane (see gone). Posts stay in the register until they are
// forgotten, so in practice that is at nearly every sync and agent list.
type agentTabView struct {
	records  []agentregister.Record
	inRepo   func(cwd string) bool
	statuses map[string]agentregister.Status
	waiting  map[string]bool
	agents   []agentwork.Observation
	labels   map[string]string
	bound    map[string]agentregister.Binding
	paneTabs map[string]string
	// forgotten is the post of an actor just forgotten, or nil.
	forgotten *agentregister.Record
}

// local reports whether the post of r belongs to this workspace: its
// directory is under a path the workspace registry resolves. Only then are
// its status posts the ones this workspace holds.
func (v agentTabView) local(r agentregister.Record) bool {
	return v.inRepo != nil && r.Cwd != "" && v.inRepo(r.Cwd)
}

// gone reports whether r is a post of this workspace whose agent Herdr no
// longer shows: unbound, with a registered pane where Herdr shows no agent.
func (v agentTabView) gone(r agentregister.Record) bool {
	if _, bound := v.bound[r.Actor]; bound || r.RegisteredPane == "" || !v.local(r) {
		return false
	}
	for _, a := range v.agents {
		if a.Pane == r.RegisteredPane {
			return false
		}
	}
	return true
}

// anyGone reports whether some post is gone, so the panes must be read; with
// old posts left in the register it nearly always is.
func (v agentTabView) anyGone() bool {
	for _, r := range v.records {
		if v.gone(r) {
			return true
		}
	}
	return false
}

// readPanes reads the tab of each pane from Herdr.
func (v *agentTabView) readPanes(herdr agentHerdr) error {
	panes, err := herdr.Panes()
	if err != nil {
		return err
	}
	v.paneTabs = map[string]string{}
	for _, pane := range panes {
		v.paneTabs[pane.ID] = pane.Tab
	}
	return nil
}

// boundTab is the tab Herdr shows the agent of a post in, or "".
func (v agentTabView) boundTab(actor string) string {
	if binding, found := v.bound[actor]; found {
		return v.agents[binding.Indexes[0]].Tab
	}
	return ""
}

// tabOf is the tab of r: where it is bound, else where Herdr shows its
// session or its registered pane, as for a post just forgotten, else the tab
// of its registered pane when its agent is gone from it.
func (v agentTabView) tabOf(r agentregister.Record) string {
	if tab := v.boundTab(r.Actor); tab != "" {
		return tab
	}
	for _, a := range v.agents {
		if a.Provider+":"+a.Session == r.Actor {
			return a.Tab
		}
	}
	for _, a := range v.agents {
		if r.RegisteredPane != "" && a.Pane == r.RegisteredPane {
			return a.Tab
		}
	}
	if v.gone(r) {
		return v.paneTabs[r.RegisteredPane]
	}
	return ""
}

// left reports whether tab, with no registered agent bound to it, still has
// Ply's prefix to remove: Herdr shows the agent of the post just forgotten in
// it, or shows no agent in it and it has the registered pane of a post of this
// workspace whose agent is gone. A tab with only agents without a post is not
// Ply's; another tool may have named it.
func (v agentTabView) left(tab string) bool {
	posts := append([]agentregister.Record{}, v.records...)
	if v.forgotten != nil {
		posts = append(posts, *v.forgotten)
		for _, a := range v.agents {
			if a.Tab == tab && a.Provider+":"+a.Session == v.forgotten.Actor {
				return true
			}
		}
	}
	for _, a := range v.agents {
		if a.Tab == tab {
			return false
		}
	}
	for _, r := range posts {
		if v.gone(r) && v.paneTabs[r.RegisteredPane] == tab {
			return true
		}
	}
	return false
}

// prefix is the prefix tab should have: that of its one registered agent, or
// none with several or when it is left (see left). known is false when Ply
// does not own the label: no registered agent and not left, or its one agent
// belongs to another workspace.
func (v agentTabView) prefix(tab string) (prefix string, known bool) {
	var agents []agentregister.Record
	for _, r := range v.records {
		if v.boundTab(r.Actor) == tab {
			agents = append(agents, r)
		}
	}
	if len(agents) == 0 {
		return "", v.left(tab)
	}
	if len(agents) > 1 {
		return "", true
	}
	r := agents[0]
	if !v.local(r) {
		return "", false
	}
	if v.waiting[r.Actor] {
		return agenttab.Prefix(r.Role, agentstatus.StateNeedsAnswer), true
	}
	state := ""
	if status, found := v.statuses[r.Actor]; found && !status.Expired {
		state = status.State
	}
	return agenttab.Prefix(r.Role, state), true
}

// deviates reports whether the label of tab differs from what it should be.
func (v agentTabView) deviates(tab string) bool {
	prefix, known := v.prefix(tab)
	label, found := v.labels[tab]
	return known && found && agenttab.Want(label, prefix) != label
}

// agentTabs are the tabs Herdr shows an agent in, and the tabs of the
// registered panes of gone posts, sorted.
func (v agentTabView) agentTabs() []string {
	seen := map[string]bool{}
	var tabs []string
	add := func(tab string) {
		if tab != "" && !seen[tab] {
			seen[tab] = true
			tabs = append(tabs, tab)
		}
	}
	for _, a := range v.agents {
		add(a.Tab)
	}
	for _, r := range v.records {
		if v.gone(r) {
			add(v.paneTabs[r.RegisteredPane])
		}
	}
	sort.Strings(tabs)
	return tabs
}

// rename gives tab the prefix it should have and returns what it did.
func (v agentTabView) rename(herdr agentHerdr, tab string) agentTab {
	label, found := v.labels[tab]
	if !found {
		return agentTab{TabID: tab, Error: "herdr_tab_not_found"}
	}
	prefix, known := v.prefix(tab)
	if !known {
		return agentTab{TabID: tab, Label: label}
	}
	want := agenttab.Want(label, prefix)
	if want == label {
		return agentTab{TabID: tab, Label: label}
	}
	if err := herdr.RenameTab(tab, want); err != nil {
		return agentTab{TabID: tab, Label: label, Error: err.Error()}
	}
	v.labels[tab] = want
	return agentTab{TabID: tab, Label: want, Renamed: true}
}

// errTabRegisterInvalid: a register file cannot be read, so which agents a
// tab has is not known.
var errTabRegisterInvalid = errors.New("agent_register_invalid_files")

// readTabRegister requires a readable and complete register for tab operations.
func (d agentRegisterDependencies) readTabRegister() (agentTabView, error) {
	store, err := d.store()
	if err != nil {
		return agentTabView{}, errors.New("agent_register_unreadable")
	}
	records, invalid, err := store.List()
	if err != nil {
		return agentTabView{}, errors.New("agent_register_unreadable")
	}
	if len(invalid) > 0 {
		return agentTabView{}, errTabRegisterInvalid
	}
	return agentTabView{records: records}, nil
}

// readTabSources reads the status posts and waiting questions of every Project
// and Herdr. Any unreadable source or status file stops the sync.
func (d agentRegisterDependencies) readTabSources(v *agentTabView) error {
	found, err := d.readWorkspace()
	if err != nil {
		return fmt.Errorf("%s", agentWorkspaceError(err))
	}
	v.inRepo = found.inRepo
	v.waiting = map[string]bool{}
	var posts []agentregister.Status
	for _, project := range found.projects {
		read, invalid, err := agentStatusPosts(project)
		if err != nil {
			return fmt.Errorf("agent-status %s: %s", project.ID, agentStatusErrorClass(err))
		}
		if len(invalid) > 0 {
			return fmt.Errorf("agent-status %s: invalid files", project.ID)
		}
		posts = append(posts, read...)
		waiting, err := d.waitingQuestionActors(project)
		if err != nil {
			return fmt.Errorf("workflow-input %s: %w", project.ID, err)
		}
		maps.Copy(v.waiting, waiting)
	}
	v.statuses = agentStatuses(v.records, posts)
	herdr := d.tabHerdr()
	if v.agents, err = herdr.List(); err != nil {
		return err
	}
	tabs, err := herdr.Tabs()
	if err != nil {
		return err
	}
	v.labels = map[string]string{}
	for _, tab := range tabs {
		v.labels[tab.ID] = tab.Label
	}
	v.bound = agentregister.Bind(v.records, herdrLiveAgents(v.agents))
	if v.anyGone() {
		return v.readPanes(herdr)
	}
	return nil
}

// agentTabHerdrTimeout bounds each Herdr call of a sync, which holds the
// lock other Ply processes wait for.
const agentTabHerdrTimeout = 2 * time.Second

// tabHerdr is Herdr as the sync calls it: syncHerdr, else herdr.
func (d agentRegisterDependencies) tabHerdr() agentHerdr {
	if d.syncHerdr != nil {
		return d.syncHerdr
	}
	return d.herdr
}

// agentStatusErrorClass is the class of an agent-status error, without paths.
func agentStatusErrorClass(err error) string {
	var typed *agentstatus.Error
	if errors.As(err, &typed) {
		return typed.Class
	}
	return agentstatus.ClassIOError
}

// herdrLiveAgents are the agents Herdr listed as the register binds them.
func herdrLiveAgents(agents []agentwork.Observation) []agentregister.LiveAgent {
	live := make([]agentregister.LiveAgent, 0, len(agents))
	for _, a := range agents {
		live = append(live, agentregister.LiveAgent{Provider: a.Provider, Session: a.Session, Pane: a.Pane, Tab: a.Tab})
	}
	return live
}

// lockTabs holds the sync lock, so reading the posts, reading the label and
// renaming is one step for every Ply process on this machine.
func (d agentRegisterDependencies) lockTabs() (*filelock.Lock, error) {
	if d.beforeTabLock != nil {
		d.beforeTabLock()
	}
	state, err := d.state.plyDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return nil, err
	}
	return filelock.Acquire(filepath.Join(state, "agent-tab.lock"), filelock.Options{})
}

// syncAgentTab gives the tab of actor the prefix of its role and effective
// status. It returns nil when Ply has no post of actor or Herdr shows the
// agent in no tab and has no pane it registered from.
// forgotten is the post of an actor just forgotten, or nil.
func (d agentRegisterDependencies) syncAgentTab(actor string, forgotten *agentregister.Record) *agentTab {
	return d.syncAgentTabWithWarning(actor, forgotten, io.Discard)
}

// syncAgentTabWithWarning preserves a delivered result when a tab source
// cannot be read, while reporting why the tab could not be corrected.
func (d agentRegisterDependencies) syncAgentTabWithWarning(actor string, forgotten *agentregister.Record, warning io.Writer) *agentTab {
	lock, err := d.lockTabs()
	if err != nil {
		return &agentTab{Error: "agent_tab_lock_failed"}
	}
	defer lock.Release()
	v, err := d.readTabRegister()
	if err != nil {
		return &agentTab{Error: err.Error()}
	}
	var record *agentregister.Record
	for i := range v.records {
		if v.records[i].Actor == actor {
			record = &v.records[i]
		}
	}
	if record == nil {
		record = forgotten
		v.forgotten = forgotten
	}
	if record == nil {
		return nil
	}
	if err := d.readTabSources(&v); err != nil {
		fmt.Fprintf(warning, "warning: delivered message, but could not sync the recipient tab: %s\n", err)
		return &agentTab{Error: err.Error()}
	}
	// A post just forgotten is no longer in the register, so readTabSources
	// did not read the panes for it; nothing points at its tab afterwards.
	if v.paneTabs == nil && v.gone(*record) {
		if err := v.readPanes(d.tabHerdr()); err != nil {
			return &agentTab{Error: err.Error()}
		}
	}
	tab := v.tabOf(*record)
	if tab == "" {
		return nil
	}
	result := v.rename(d.tabHerdr(), tab)
	return &result
}

// syncAgentTabs corrects every tab Herdr shows an agent in, or that has the
// registered pane of a gone post, whose label deviates, reading everything again under the lock, and returns the label of
// each tab as it is now. Nothing is read again when no tab deviates.
func (d agentRegisterDependencies) syncAgentTabs(seen agentTabView) (map[string]string, []agentTab) {
	if seen.anyGone() {
		if err := seen.readPanes(d.tabHerdr()); err != nil {
			return nil, []agentTab{{Error: err.Error()}}
		}
	}
	deviating := false
	for _, tab := range seen.agentTabs() {
		deviating = deviating || seen.deviates(tab)
	}
	if !deviating {
		return nil, nil
	}
	lock, err := d.lockTabs()
	if err != nil {
		return nil, []agentTab{{Error: "agent_tab_lock_failed"}}
	}
	defer lock.Release()
	v, err := d.readTabRegister()
	if err != nil {
		return nil, []agentTab{{Error: err.Error()}}
	}
	if err := d.readTabSources(&v); err != nil {
		return nil, []agentTab{{Error: err.Error()}}
	}
	var failed []agentTab
	for _, tab := range v.agentTabs() {
		if result := v.rename(d.tabHerdr(), tab); result.Error != "" {
			failed = append(failed, result)
		}
	}
	return v.labels, failed
}

// writeAgentTabFailure writes why a tab could not be renamed, if it could not.
func writeAgentTabFailure(w io.Writer, tab *agentTab) {
	if tab == nil || tab.Error == "" {
		return
	}
	if tab.TabID == "" {
		fmt.Fprintf(w, "tab not renamed: %s\n", tab.Error)
		return
	}
	fmt.Fprintf(w, "tab %s not renamed: %s\n", tab.TabID, tab.Error)
}

// agentSourcesOK reports whether every source ply agent list read answered.
func agentSourcesOK(sources []agentListSource) bool {
	for _, source := range sources {
		if source.Status != "ok" {
			return false
		}
	}
	return true
}

// correctTabs is the side effect of ply agent list: tabs whose prefix no
// longer matches are renamed, and herdr carries their labels as they are now.
func (d agentRegisterDependencies) correctTabs(stderr io.Writer, herdr *agentHerdrReading, records []agentregister.Record,
	statuses map[string]agentregister.Status, waiting map[string]bool, inRepo func(cwd string) bool) {
	seen := agentTabView{records: records, statuses: statuses, waiting: waiting, agents: herdr.agents, inRepo: inRepo, labels: map[string]string{}}
	for _, tab := range herdr.tabs {
		seen.labels[tab.ID] = tab.Label
	}
	seen.bound = agentregister.Bind(records, herdrLiveAgents(herdr.agents))
	labels, failed := d.syncAgentTabs(seen)
	for i := range failed {
		writeAgentTabFailure(stderr, &failed[i])
	}
	for i, tab := range herdr.tabs {
		if label, found := labels[tab.ID]; found {
			herdr.tabs[i].Label = label
		}
	}
}
