package cmd

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agenttab"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// agentDisplay is what one sync reported as Herdr's display agent of an
// agent's pane: the text, or cleared when Ply has no emoji for it, the time
// limit in milliseconds (0 for none), and why Herdr could not take it.
type agentDisplay struct {
	Pane    string `json:"pane,omitempty"`
	Text    string `json:"text,omitempty"`
	Cleared bool   `json:"cleared,omitempty"`
	TTLMs   int64  `json:"ttl_ms,omitempty"`
	Error   string `json:"error,omitempty"`
}

// agentDisplayView is one reading of what decides the display of an agent:
// the register and the status posts and waiting questions of every Project
// of the workspace.
type agentDisplayView struct {
	records  []agentregister.Record
	inRepo   func(cwd string) bool
	statuses map[string]agentregister.Status
	waiting  map[string]bool
}

// local reports whether the post of r belongs to this workspace: its
// directory is under a path the workspace registry resolves. Only then are
// its status posts the ones this workspace holds.
func (v agentDisplayView) local(r agentregister.Record) bool {
	return v.inRepo != nil && r.Cwd != "" && v.inRepo(r.Cwd)
}

// boundPane is the pane the register binds actor to among the agents Herdr
// shows (agentregister.Bind), or "".
func boundPane(records []agentregister.Record, agents []agentwork.Observation, actor string) string {
	if binding, found := agentregister.Bind(records, herdrLiveAgents(agents))[actor]; found {
		return agents[binding.Indexes[0]].Pane
	}
	return ""
}

// text is what r's pane should show and for how long: the emoji of its role
// and effective state and its name, or "" when the owner has chosen no emoji.
// A waiting question shows needs_answer until a question event syncs again;
// a valid post holds until it expires; no post has no time limit.
func (v agentDisplayView) text(r agentregister.Record, now time.Time) (string, time.Duration) {
	if v.waiting[r.Actor] {
		return displayText(r, agentstatus.StateNeedsAnswer), 0
	}
	status, found := v.statuses[r.Actor]
	if !found || status.Expired {
		return displayText(r, ""), 0
	}
	expires, err := time.Parse(time.RFC3339, status.ExpiresAt)
	if ttl := expires.Sub(now); err == nil && ttl > 0 {
		return displayText(r, status.State), ttl
	}
	return displayText(r, ""), 0
}

func displayText(r agentregister.Record, state string) string {
	if prefix := agenttab.Prefix(r.Role, state); prefix != "" {
		return prefix + r.Name
	}
	return ""
}

// report gives pane the display text, or clears it when text is "".
func report(herdr agentHerdr, pane, provider, text string, ttl time.Duration) agentDisplay {
	if text == "" {
		result := agentDisplay{Pane: pane, Cleared: true}
		if err := herdr.ClearDisplayAgent(pane, provider); err != nil {
			result.Error = err.Error()
		}
		return result
	}
	result := agentDisplay{Pane: pane, Text: text, TTLMs: ttl.Milliseconds()}
	if err := herdr.ReportDisplayAgent(pane, provider, text, ttl); err != nil {
		result.Error = err.Error()
	}
	return result
}

// readCompleteRegister requires a readable and complete register.
func (d agentRegisterDependencies) readCompleteRegister() (agentDisplayView, error) {
	store, err := d.store()
	if err != nil {
		return agentDisplayView{}, errors.New("agent_register_unreadable")
	}
	records, invalid, err := store.List()
	if err != nil {
		return agentDisplayView{}, errors.New("agent_register_unreadable")
	}
	if len(invalid) > 0 {
		return agentDisplayView{}, errors.New("agent_register_invalid_files")
	}
	return agentDisplayView{records: records}, nil
}

// readDisplaySources reads the status posts and waiting questions of every
// Project. Any unreadable source or status file stops the sync.
func (d agentRegisterDependencies) readDisplaySources(v *agentDisplayView) error {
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
	return nil
}

// agentDisplayHerdrTimeout bounds each Herdr call of a sync, which holds the
// lock other Ply processes wait for.
const agentDisplayHerdrTimeout = 2 * time.Second

// displayHerdr is Herdr as the sync calls it: syncHerdr, else herdr.
func (d agentRegisterDependencies) displayHerdr() agentHerdr {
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

// lockDisplay holds the sync lock, so reading the posts and reporting is one
// step for every Ply process on this machine: a sync that read an older post
// cannot report after one that read the newer.
func (d agentRegisterDependencies) lockDisplay() (*filelock.Lock, error) {
	state, err := d.state.plyDir()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return nil, err
	}
	return filelock.Acquire(filepath.Join(state, "agent-display.lock"), d.displayLockOptions)
}

// syncAgentDisplay reports the display agent of the pane the register binds
// actor to, from its role and effective status. It returns nil when Ply has
// no post of actor, the post belongs to another workspace, or the register
// binds it to no pane Herdr shows.
func (d agentRegisterDependencies) syncAgentDisplay(actor string, warning io.Writer) *agentDisplay {
	return d.syncAgentDisplayWithWarning(actor, warning, false)
}

// syncAgentDisplayWithWarning preserves a delivered result when a source
// cannot be read, while reporting why the display could not be synced.
func (d agentRegisterDependencies) syncAgentDisplayWithWarning(actor string, warning io.Writer, deliveredMessage bool) *agentDisplay {
	lock, err := d.lockDisplay()
	if err != nil {
		return &agentDisplay{Error: "agent_display_lock_failed"}
	}
	defer func() {
		if releaseErr := lock.Release(); releaseErr != nil {
			fmt.Fprintf(warning, "warning: could not release the agent display lock: %s\n", releaseErr)
		}
	}()
	herdr := d.displayHerdr()
	v, err := d.readCompleteRegister()
	if err != nil {
		return &agentDisplay{Error: err.Error()}
	}
	var record *agentregister.Record
	for i := range v.records {
		if v.records[i].Actor == actor {
			record = &v.records[i]
		}
	}
	if record == nil {
		return nil
	}
	if err := d.readDisplaySources(&v); err != nil {
		if deliveredMessage {
			fmt.Fprintf(warning, "warning: delivered message, but could not sync the recipient display: %s\n", err)
		}
		return &agentDisplay{Error: err.Error()}
	}
	if !v.local(*record) {
		return nil
	}
	agents, err := herdr.List()
	if err != nil {
		return &agentDisplay{Error: err.Error()}
	}
	pane := boundPane(v.records, agents, record.Actor)
	if pane == "" {
		return nil
	}
	text, ttl := v.text(*record, d.now())
	result := report(herdr, pane, record.Provider, text, ttl)
	return &result
}

// forget removes actor's post. When the register, with the post still in it,
// binds actor to a pane, it also clears Ply's display of that pane; otherwise
// the display is left to its time limit and the next Ply event. Both happen
// under the display lock, so no sync reports in between. A display that
// cannot be cleared never stops the removal.
func (d agentRegisterDependencies) forget(store agentregister.Store, actor string, warning io.Writer) (bool, *agentDisplay, error) {
	lock, err := d.lockDisplay()
	if err != nil {
		removed, err := store.Forget(actor)
		return removed, &agentDisplay{Error: "agent_display_lock_failed"}, err
	}
	defer func() {
		if releaseErr := lock.Release(); releaseErr != nil {
			fmt.Fprintf(warning, "warning: could not release the agent display lock: %s\n", releaseErr)
		}
	}()
	herdr := d.displayHerdr()
	record, pane, display := d.boundPost(herdr, actor)
	removed, err := store.Forget(actor)
	if err != nil || pane == "" {
		return removed, display, err
	}
	result := report(herdr, pane, record.Provider, "", 0)
	return removed, &result, nil
}

// boundPost is actor's post and the pane the register binds it to, or why
// that could not be read; pane is "" when there is none.
func (d agentRegisterDependencies) boundPost(herdr agentHerdr, actor string) (agentregister.Record, string, *agentDisplay) {
	v, err := d.readCompleteRegister()
	if err != nil {
		return agentregister.Record{}, "", &agentDisplay{Error: err.Error()}
	}
	for _, r := range v.records {
		if r.Actor != actor {
			continue
		}
		agents, err := herdr.List()
		if err != nil {
			return r, "", &agentDisplay{Error: err.Error()}
		}
		return r, boundPane(v.records, agents, actor), nil
	}
	return agentregister.Record{}, "", nil
}

// writeAgentDisplayFailure writes why the display could not be set, if it
// could not.
func writeAgentDisplayFailure(w io.Writer, display *agentDisplay) {
	if display == nil || display.Error == "" {
		return
	}
	if display.Pane == "" {
		fmt.Fprintf(w, "display not set: %s\n", display.Error)
		return
	}
	fmt.Fprintf(w, "display of pane %s not set: %s\n", display.Pane, display.Error)
}

// questionDisplay syncs the display of the session that asked q, in the
// workspace at root, after q was asked, answered or withdrawn.
type questionDisplay func(stderr io.Writer, root string, q humaninput.Question)

// displayQuestion is the questionDisplay of d.
func (d agentRegisterDependencies) displayQuestion(stderr io.Writer, root string, q humaninput.Question) {
	if q.Source.SessionID == nil {
		return
	}
	d.workspace = workspace.SystemDependenciesAt(root)
	writeAgentDisplayFailure(stderr, d.syncAgentDisplay(q.Source.Provider+":"+*q.Source.SessionID, stderr))
}
