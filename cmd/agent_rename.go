package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const agentRenameLong = `Give the agent <old> of a Project the name <new>.

Ply writes the new name where the old one says who acts now: the agent
definition, the agent's learning (its directory is moved), its compaction
log (its attempts are moved into the log of the new name), the name and the
starter in the agent register, the owner of loop jobs, the agent, the
assessment agents and the note authors of backlog items (done ones too), the
owner and the step owners of plans that are not done (one new revision each)
and to and from of messages that are not done. The start receipt of the old
name is removed. Messages and the starter in the register are written in every
Project of the workspace, everything else in the agent's Project.

What says who did something keeps the old name: done plans and messages, plan
revisions, the backlog archive, publications and the other logs. A loop job
keeps its id.
The old name is no alias: afterwards agent start, message send, backlog add
and agent, and learning add do not know it.

The rename is refused while a session registered with the old name runs, when
Herdr cannot be read, and when a post of the agent register already has the
new name. Each store is written under its own lock and only where the field is
the old name, so a run that stopped continues when the same command is run
again. That also holds on a machine that got the workspace definitions with
the new name from elsewhere.

The output counts, per store, what changed and what still has the old name.
Herdr labels and the files of the planning repository are not changed.`

func newAgentRenameCommand(d agentRegisterDependencies) *cobra.Command {
	var project string
	c := &cobra.Command{Use: "rename <old> <new>", Short: "Give a defined agent a new name", Long: agentRenameLong, Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			rename, err := d.agentRename(project, args[0], args[1])
			if err != nil {
				return err
			}
			return rename.run(c.OutOrStdout())
		}}
	c.Flags().StringVar(&project, "project", "", "Project ID")
	return c
}

// agentRename is one rename that has passed its control: nothing is written
// before it runs.
type agentRename struct {
	d             agentRegisterDependencies
	root          string
	project       workspace.ProjectRecord   // the agent's Project
	projects      []workspace.ProjectRecord // every Project of the workspace
	name, newName string
	// defined is whether the old name is still defined. When it is not, the
	// new name is, and the run continues an earlier one.
	defined bool
	// actor writes the plan revisions.
	actor   string
	receipt string
}

// agentRename checks a rename without writing: the names, the definitions,
// that no session with the old name runs and that learning has one place.
func (d agentRegisterDependencies) agentRename(project, name, newName string) (agentRename, error) {
	r := agentRename{d: d, name: name, newName: newName}
	for _, n := range []string{name, newName} {
		if !agentregister.NamePattern.MatchString(n) {
			return r, fmt.Errorf("agent name must match %s", agentregister.NamePattern)
		}
	}
	if name == agentregister.OwnerName || newName == agentregister.OwnerName {
		return r, fmt.Errorf("%s is reserved", agentregister.OwnerName)
	}
	root, defs, err := agentDefinitions(d.workspace)
	if err != nil {
		return r, err
	}
	r.root = root
	p, err := selectAgentProject(defs, project)
	if err != nil {
		return r, err
	}
	if r.defined, err = agentRenameDefined(defs, p.ID, name, newName); err != nil {
		return r, err
	}
	if err = d.agentRenameRegistered(p.ID, newName, r.defined); err != nil {
		return r, err
	}
	if r.projects, err = dataUsageProjects(d.workspace, ""); err != nil {
		return r, err
	}
	at := slices.IndexFunc(r.projects, func(project workspace.ProjectRecord) bool { return string(project.ID) == p.ID })
	if at < 0 {
		return r, fmt.Errorf("select a registered Project with --project")
	}
	r.project = r.projects[at]
	switch pane, err := d.namedLivePane(name); {
	case err != nil:
		return r, fmt.Errorf("cannot establish whether %s runs: %w", name, err)
	case pane != "":
		return r, fmt.Errorf("agent_running: %s in %s; end that session before renaming the agent", name, pane)
	}
	if _, err := renameAgentLearning(root, p.ID, name, newName, false); err != nil {
		return r, err
	}
	if r.actor, err = d.registeredName(); err != nil {
		return r, err
	}
	state, err := d.state.plyDir()
	if err != nil {
		return r, err
	}
	r.receipt = agentStartReceiptPath(state, name)
	return r, nil
}

// agentRenameDefined reports whether name is defined in project. It is not
// when newName is defined there instead, which continues an earlier rename.
// Refused are: name defined in another Project, both defined, newName defined
// in another Project, and neither defined.
func agentRenameDefined(defs *workspacedef.Definitions, project, name, newName string) (bool, error) {
	in, newIn := "", ""
	for _, p := range defs.Projects {
		for _, a := range p.Agents {
			// The agent's own Project wins over another that has the name too.
			if a.Name == name && in != project {
				in = p.ID
			}
			if a.Name == newName {
				newIn = p.ID
			}
		}
	}
	switch {
	case in != "" && in != project:
		return false, fmt.Errorf("agent %s not found in Project %s; it is defined in Project %s", name, project, in)
	case in != "" && newIn != "":
		return false, fmt.Errorf("agent name %s is already defined in Project %s", newName, newIn)
	case in == "" && newIn != project:
		return false, fmt.Errorf("agent %s not found in Project %s", name, project)
	}
	return in != "", nil
}

// agentRenameRegistered refuses a new name that a post of the register has.
// When the run continues an earlier one, the posts of the agent's Project
// with the new name are the ones that run wrote, and do not stop it.
func (d agentRegisterDependencies) agentRenameRegistered(project, newName string, defined bool) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	records, _, err := store.List()
	if err != nil {
		return err
	}
	for _, record := range records {
		if record.Name == newName && (defined || record.Project != project) {
			return fmt.Errorf("agent name %s is already registered in Project %s by %s; choose another name, or end that session and remove its post with ply agent forget --actor %s", newName, record.Project, record.Actor, record.Actor)
		}
	}
	return nil
}

// registeredName is the name this session is registered with, and owner
// without a post or outside an agent session.
func (d agentRegisterDependencies) registeredName() (string, error) {
	provider, session, err := optionalAgentSession()
	if err != nil || session == "" {
		return agentregister.OwnerName, err
	}
	store, err := d.store()
	if err != nil {
		return "", err
	}
	if record, found, err := store.Find(provider + ":" + session); err != nil || found {
		return record.Name, err
	}
	return agentregister.OwnerName, nil
}

// agentRenameStore is one place that holds agent names. rename writes the new
// name there and still counts what has the old one; both count per Project.
// A store of the agent's Project alone counts under that Project.
type agentRenameStore struct {
	name        string
	perProject  bool
	rename      func() (map[string]int, error)
	still       func() (map[string]int, error)
	changed     map[string]int
	stillNaming map[string]int
}

// run renames in the stores in order, reads each back and writes the counts.
func (r agentRename) run(out io.Writer) error {
	stores := r.stores()
	changed := 0
	for i := range stores {
		counts, err := stores[i].rename()
		if err != nil {
			return err
		}
		stores[i].changed = counts
		for _, n := range counts {
			changed += n
		}
	}
	if !r.defined && changed == 0 {
		return fmt.Errorf("agent %s not found in Project %s", r.name, r.project.ID)
	}
	var report strings.Builder
	fmt.Fprintf(&report, "Agent %s of Project %s is now %s.\n", r.name, r.project.ID, r.newName)
	still := 0
	for i := range stores {
		s := &stores[i]
		var err error
		if s.stillNaming, err = s.still(); err != nil {
			return err
		}
		projects := map[string]bool{string(r.project.ID): true}
		for _, counts := range []map[string]int{s.changed, s.stillNaming} {
			for project, n := range counts {
				projects[project] = projects[project] || n != 0
			}
		}
		for _, project := range slices.Sorted(maps.Keys(projects)) {
			if !projects[project] {
				continue
			}
			label := s.name
			if s.perProject {
				label += " " + project
			}
			fmt.Fprintf(&report, "%s: %d changed, %d still named %s\n", label, s.changed[project], s.stillNaming[project], r.name)
			still += s.stillNaming[project]
		}
	}
	report.WriteString("Herdr tab and workspace labels and the files of the planning repository are not changed.\n")
	if _, err := io.WriteString(out, report.String()); err != nil {
		return err
	}
	if still != 0 {
		return fmt.Errorf("agent_rename_incomplete: %d places still name %s; run the command again", still, r.name)
	}
	return nil
}

// stores are the places a rename writes, in the order it writes them.
func (r agentRename) stores() []agentRenameStore {
	// own counts for a store of the agent's Project alone.
	own := func(n int, err error) (map[string]int, error) {
		return map[string]int{string(r.project.ID): n}, err
	}
	flag := func(set bool, err error) (map[string]int, error) {
		if set {
			return own(1, err)
		}
		return own(0, err)
	}
	return []agentRenameStore{
		{name: "learning",
			rename: func() (map[string]int, error) {
				return flag(renameAgentLearning(r.root, string(r.project.ID), r.name, r.newName, true))
			},
			still: func() (map[string]int, error) {
				return flag(pathExists(agentDataDir(r.root, string(r.project.ID), r.name)))
			}},
		{name: "definition",
			rename: func() (map[string]int, error) {
				if !r.defined {
					return own(0, nil)
				}
				result, err := workspacedef.Apply(r.root, func(defs *workspacedef.Definitions) (bool, error) {
					return workspacedef.RenameAgent(defs, string(r.project.ID), r.name, r.newName)
				}, func(workspacedef.Definitions) error { return nil })
				return flag(result.Changed, err)
			},
			still: func() (map[string]int, error) {
				defs, err := readAgentDefinitions(r.root)
				if err != nil {
					return nil, err
				}
				p, err := selectAgentProject(defs, string(r.project.ID))
				if err != nil {
					return nil, err
				}
				return flag(slices.ContainsFunc(p.Agents, func(a workspacedef.Agent) bool { return a.Name == r.name }), nil)
			}},
		{name: "register", perProject: true,
			rename: func() (map[string]int, error) {
				store, err := r.d.store()
				if err != nil {
					return nil, err
				}
				return store.RenameAgent(string(r.project.ID), r.name, r.newName)
			},
			still: func() (map[string]int, error) {
				store, err := r.d.store()
				if err != nil {
					return nil, err
				}
				records, _, err := store.List()
				still := map[string]int{}
				for _, record := range records {
					if (record.Project == string(r.project.ID) && record.Name == r.name) || (record.StartedByAgent != nil && *record.StartedByAgent == r.name) {
						still[record.Project]++
					}
				}
				return still, err
			}},
		{name: "compaction log",
			rename: func() (map[string]int, error) {
				logs, deliveries, err := r.compactionDirs()
				if err != nil {
					return nil, err
				}
				return own(agentmessage.RenameCompactLog(logs, deliveries, r.name, r.newName))
			},
			still: func() (map[string]int, error) {
				logs, _, err := r.compactionDirs()
				if err != nil {
					return nil, err
				}
				return flag(pathExists(filepath.Join(logs, r.name+".json")))
			}},
		{name: "loop",
			rename: func() (map[string]int, error) {
				jobs, err := loop.Open(string(r.project.ID), r.project.Data())
				if err != nil {
					return nil, err
				}
				return own(jobs.RenameOwner(r.name, r.newName))
			},
			still: func() (map[string]int, error) {
				store, err := loop.Open(string(r.project.ID), r.project.Data())
				if err != nil {
					return nil, err
				}
				jobs, err := store.Jobs()
				if err != nil {
					return nil, err
				}
				off, err := store.PlannerOverrides()
				still := 0
				if _, found := off[r.name]; found {
					still++
				}
				for _, job := range jobs {
					if job.Owner == r.name {
						still++
					}
				}
				return own(still, err)
			}},
		{name: "backlog",
			rename: func() (map[string]int, error) {
				directory, err := r.project.Data().Backlog()
				if err != nil {
					return nil, err
				}
				return own(backlog.Open(directory).RenameAgent(r.name, r.newName))
			},
			still: func() (map[string]int, error) {
				directory, err := r.project.Data().Backlog()
				if err != nil {
					return nil, err
				}
				items, _, err := backlog.Open(directory).ReadAll()
				still := 0
				for _, item := range items {
					if item.Agent == r.name || slices.ContainsFunc(item.Assessments, func(a backlog.Assessment) bool { return a.Agent == r.name }) ||
						slices.ContainsFunc(item.Notes, func(n backlog.Note) bool { return n.Author == r.name }) {
						still++
					}
				}
				return own(still, err)
			}},
		{name: "plans",
			rename: func() (map[string]int, error) { return own(r.renamePlanOwners()) },
			still: func() (map[string]int, error) {
				store, err := r.plans()
				if err != nil {
					return nil, err
				}
				plans, err := openPlansNaming(store, r.name)
				return own(len(plans), err)
			}},
		{name: "messages", perProject: true,
			rename: func() (map[string]int, error) {
				return r.perProject(func(store assignment.Store) (int, error) { return store.RenameParty(r.name, r.newName) })
			},
			still: func() (map[string]int, error) {
				return r.perProject(func(store assignment.Store) (int, error) {
					list, err := store.ListOpen(assignment.Filter{})
					still := 0
					for _, item := range list.Items {
						if item.To == r.name || item.From == r.name {
							still++
						}
					}
					return still, err
				})
			}},
		{name: "start receipt",
			rename: func() (map[string]int, error) {
				err := os.Remove(r.receipt)
				if errors.Is(err, fs.ErrNotExist) {
					return own(0, nil)
				}
				return flag(err == nil, err)
			},
			still: func() (map[string]int, error) { return flag(pathExists(r.receipt)) }},
	}
}

// pathExists reports whether something is at path.
func pathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// compactionDirs are the compaction log and the deliveries, whose locks a
// compaction holds, of the agent's Project.
func (r agentRename) compactionDirs() (string, string, error) {
	logs, err := r.project.Data().AgentCompact()
	if err != nil {
		return "", "", err
	}
	deliveries, err := r.project.Data().Assignments()
	return logs, deliveries, err
}

// perProject counts in the Assignments of every Project of the workspace.
func (r agentRename) perProject(count func(assignment.Store) (int, error)) (map[string]int, error) {
	counts := map[string]int{}
	for _, project := range r.projects {
		directory, err := project.Data().Assignments()
		if err != nil {
			return counts, err
		}
		if counts[string(project.ID)], err = count(assignment.Open(directory)); err != nil {
			return counts, err
		}
	}
	return counts, nil
}

// plans are the plans of the agent's Project.
func (r agentRename) plans() (plan.Store, error) {
	directory, err := r.project.Data().Plans()
	return plan.Open(directory), err
}

// planReader is what openPlansNaming reads plans with.
type planReader interface {
	List(status string, refs []string) (plan.ListResult, error)
	Show(id string, revision int) (plan.View, error)
}

// openPlansNaming are the plans in store that are not done and have name as
// owner of the plan or of a step.
func openPlansNaming(store planReader, name string) ([]plan.View, error) {
	list, err := store.List("", nil)
	if err != nil {
		return nil, err
	}
	var naming []plan.View
	for _, item := range list.Items {
		if item.Status == plan.StatusDone {
			continue
		}
		view, err := store.Show(item.ID, 0)
		if err != nil {
			return nil, err
		}
		// Someone may have finished the plan since it was listed.
		if view.Plan.Status == plan.StatusDone {
			continue
		}
		if view.Plan.Owner == name || slices.ContainsFunc(view.Plan.Steps, func(step plan.Step) bool { return step.Owner == name }) {
			naming = append(naming, view)
		}
	}
	return naming, nil
}

// renamePlanOwners stores each open plan that names the old agent as its next
// revision, with the new name as owner. A plan someone else wrote meanwhile
// is a conflict, and the next run takes it.
func (r agentRename) renamePlanOwners() (int, error) {
	store, err := r.plans()
	if err != nil {
		return 0, err
	}
	plans, err := openPlansNaming(store, r.name)
	if err != nil {
		return 0, err
	}
	changed := 0
	for _, view := range plans {
		p := view.Plan
		p.Steps = slices.Clone(p.Steps)
		if p.Owner == r.name {
			p.Owner = r.newName
		}
		for i := range p.Steps {
			if p.Steps[i].Owner == r.name {
				p.Steps[i].Owner = r.newName
			}
		}
		var snapshot bytes.Buffer
		encoder := json.NewEncoder(&snapshot)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode(p); err != nil {
			return changed, err
		}
		if _, err := store.Update(view.ID, view.Revision, snapshot.Bytes(), r.actor, fmt.Sprintf("agent renamed %s to %s", r.name, r.newName)); err != nil {
			return changed, err
		}
		changed++
	}
	return changed, nil
}
