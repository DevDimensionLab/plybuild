package cmd

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentretire"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	notification "github.com/devdimensionlab/plybuild/internal/workflownotification"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

const (
	workspaceCleanAge   = 48 * time.Hour
	workspaceDiskLimit  = 80
	workspaceBuildLimit = 50_000_000_000
)

type workspaceCleanEnv struct {
	diskUsed func(string) (float64, error)
	send     func(string, notification.WorkspaceCleanAlert) (string, error)
	// state is the machine's state root ($XDG_STATE_HOME).
	state stateDirectory
	// herdr reads the agents Herdr shows; Error is set when the read failed.
	herdr func() agentregister.Herdr
}

func systemWorkspaceCleanEnv() workspaceCleanEnv {
	return workspaceCleanEnv{
		state:    systemAbsoluteStateDirectory,
		herdr:    func() agentregister.Herdr { return systemAgentRegisterDependencies().readHerdr().register() },
		diskUsed: workspaceDiskUsed,
		send: func(root string, alert notification.WorkspaceCleanAlert) (string, error) {
			d := notification.SystemDependencies()
			d.Getwd = func() (string, error) { return root, nil }
			return notification.SendWorkspaceCleanAlert(d, alert)
		},
	}
}

type workspaceCleanCount struct {
	Entries int   `json:"entries"`
	Bytes   int64 `json:"bytes"`
}

type workspaceCleanPreview struct {
	workspaceCleanCount
	Paths []string `json:"paths"`
}

type workspaceCleanIssue struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

type workspaceCleanArea struct {
	Path  string `json:"path"`
	Bytes *int64 `json:"bytes"`
}

type workspaceCleanNotice struct {
	Status  string `json:"status"`
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Error   string `json:"error,omitempty"`
}

type workspaceCleanDeletions struct {
	Deleted     int  `json:"deleted"`
	WouldDelete *int `json:"would_delete,omitempty"`
}

type workspaceCleanArchives struct {
	Archived     int  `json:"archived"`
	WouldArchive *int `json:"would_archive,omitempty"`
}

type workspaceCleanMoves struct {
	Moved     int  `json:"moved"`
	WouldMove *int `json:"would_move,omitempty"`
}

type workspaceCleanResult struct {
	DryRun      bool                    `json:"dry_run"`
	Deleted     workspaceCleanCount     `json:"deleted"`
	WouldDelete *workspaceCleanPreview  `json:"would_delete,omitempty"`
	Assignments workspaceCleanDeletions `json:"assignments"`
	Unanswered  workspaceCleanArchives  `json:"unanswered_messages"`
	Cards       workspaceCleanDeletions `json:"cards"`
	LoopRuns    workspaceCleanDeletions `json:"loop_runs"`
	Tasks       workspaceCleanArchives  `json:"archived_tasks"`
	Epics       workspaceCleanMoves     `json:"moved_epics"`
	Failures    []workspaceCleanIssue   `json:"failures"`
	Areas       []workspaceCleanArea    `json:"areas"`
	DiskUsed    *float64                `json:"disk_used_percent"`
	Alerts      []workspaceCleanNotice  `json:"alerts"`
}

func newWorkspaceCleanCommand(d taskwork.Dependencies, env workspaceCleanEnv) *cobra.Command {
	var dryRun bool
	c := &cobra.Command{
		Use:   "clean",
		Short: "Remove stale agent temporary files and report disk usage",
		Long: "Remove entries under each agent's workspace .build/tmp directory when their newest file or directory modification is at least two days old. " +
			"In the machine state, remove a post in $XDG_STATE_HOME/ply/agents when Herdr confirms its agent is absent, if it cannot be resumed, or if its starting Assignment is done and no open message to its name remains; " +
			"when Herdr cannot be read, every post is kept, and a linked directory or post is never followed or removed. " +
			"In every Project, delete the Assignments that were marked done more than two days ago, each with its lifecycle and delivery log, unless its started agent still has a post. " +
			"Archive open messages of removed agents as done. Keep messages for planners and other sessions. " +
			"Delete cards more than 48 hours after their answer or withdrawal. Keep linked backlog waiting periods. " +
			"Delete Loop runs that ended more than 48 hours ago, except each job's newest run, newest successful run and newest run with a worktree. " +
			"Archive Tasks whose worktree was removed; this archiving is not counted as activity. " +
			"Move each archived Epic that has nothing left to do (no open creation, base update or integration, no Task worktree, every Task with a lifecycle of its own archived), with its Tasks and records, from the registry to the archive (data/work/archive/epics), which only show, --all and history reads open; setting the Epic's lifecycle to another state brings it back. " +
			"Remove symbolic links without following them. Report deletions, errors and the sizes of workspace temp and repository .build directories. " +
			"Notify once per day for a workspace disk above 80% used or a repository .build directory above 50 GB. Use --dry-run to preview.",
		Args: viewNoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			cwd, err := workspace.ProjectPhysicalWorkingDirectory(d.Files)
			if err != nil {
				return err
			}
			root, err := d.LocateContainingWorkspace(cwd)
			if err != nil {
				return err
			}
			projects, err := workspace.DefinedProjects(d.Dependencies, root)
			if err != nil {
				return err
			}
			dir, err := os.OpenRoot(root)
			if err != nil {
				return err
			}
			defer func() { _ = dir.Close() }() // The directory handle has no buffered writes.
			result := workspaceCleanResult{
				DryRun: dryRun, Failures: []workspaceCleanIssue{}, Areas: []workspaceCleanArea{}, Alerts: []workspaceCleanNotice{},
			}
			if dryRun {
				result.WouldDelete = &workspaceCleanPreview{Paths: []string{}}
				result.Assignments.WouldDelete = new(int)
				result.Unanswered.WouldArchive = new(int)
				result.Cards.WouldDelete = new(int)
				result.LoopRuns.WouldDelete = new(int)
				result.Tasks.WouldArchive = new(int)
				result.Epics.WouldMove = new(int)
			}
			now := d.WorkClock.Now()
			result.cleanTemp(dir, now.Add(-workspaceCleanAge))
			result.cleanCards(root, projects.Projects, now.Add(-humaninput.Retention))
			result.cleanLoopRuns(env, projects.Projects, now.Add(-workspaceCleanAge), c.ErrOrStderr())
			result.archiveSettledTasks(d, root)
			result.moveSettledEpics(d, root, projects.Projects)
			result.cleanAssignments(env, projects.Projects, now.Add(-workspaceCleanAge))
			result.cleanAgentPosts(env, projects.Projects, d.WorkClock.Now, c.ErrOrStderr())
			result.measureBuilds(d, root, projects)
			result.addAlerts(env, root)
			if err := writeWorkspaceClean(c, result); err != nil {
				return err
			}
			return writeLoopReceipt(
				loop.Count{Label: "Slettet", Value: result.Deleted.Entries, Effect: loop.Removed},
				loop.Count{Label: "Slettede oppdrag", Value: result.Assignments.Deleted, Effect: loop.Removed},
				loop.Count{Label: "Archived unanswered messages", Value: result.Unanswered.Archived, Effect: loop.Changed},
				loop.Count{Label: "Slettede kort", Value: result.Cards.Deleted, Effect: loop.Removed},
				loop.Count{Label: "Slettede kjøringer", Value: result.LoopRuns.Deleted, Effect: loop.Removed},
				loop.Count{Label: "Arkiverte Tasks", Value: result.Tasks.Archived, Effect: loop.Changed},
				loop.Count{Label: "Epics flyttet til arkivet", Value: result.Epics.Moved, Effect: loop.Changed},
			)
		},
	}
	addViewFormat(c)
	c.Flags().BoolVar(&dryRun, "dry-run", false, "show what would be removed and what would trigger a notification")
	return c
}

func (r *workspaceCleanResult) failure(path string, err error) {
	r.Failures = append(r.Failures, workspaceCleanIssue{path, err.Error()})
}

// openCleanDirectory opens a single real directory relative to a pinned root.
// A missing directory is normal. Comparing identities detects replacement
// between inspecting the name and opening the directory.
func openCleanDirectory(parent *os.Root, name string, info fs.FileInfo) (*os.Root, error) {
	if info == nil {
		var err error
		info, err = parent.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if !info.IsDir() {
		return nil, errors.New("not a directory")
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := dir.Stat(".")
	if err == nil && !os.SameFile(info, opened) {
		err = errors.New("directory was replaced while opening it")
	}
	if err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

func (r *workspaceCleanResult) cleanTemp(root *os.Root, cutoff time.Time) {
	path := agentTempRoot(root.Name())
	area := workspaceCleanArea{Path: path}
	defer func() { r.Areas = append(r.Areas, area) }()

	build, err := openCleanDirectory(root, ".build", nil)
	if err != nil {
		r.failure(path, err)
		return
	}
	if build == nil {
		area.Bytes = new(int64)
		return
	}
	defer func() { _ = build.Close() }() // The directory handle has no buffered writes.
	tmp, err := openCleanDirectory(build, "tmp", nil)
	if err != nil {
		r.failure(path, err)
		return
	}
	if tmp == nil {
		area.Bytes = new(int64)
		return
	}
	defer func() { _ = tmp.Close() }() // The directory handle has no buffered writes.

	dirs, err := fs.ReadDir(tmp.FS(), ".")
	if err != nil {
		r.failure(path, err)
		return
	}
	for _, entry := range dirs {
		if !entry.IsDir() || !agentTempIDPattern.MatchString(entry.Name()) {
			continue
		}
		agentPath := filepath.Join(path, entry.Name())
		agent, err := openCleanDirectory(tmp, entry.Name(), nil)
		if err != nil {
			r.failure(agentPath, err)
		} else if agent != nil {
			r.cleanAgent(agent, agentPath, cutoff)
			_ = agent.Close()
		}
	}
	area.Bytes = r.measureArea(tmp, path)
}

func (r *workspaceCleanResult) cleanCards(root string, projects []workspace.ProjectRecord, cutoff time.Time) {
	for _, project := range projects {
		work, err := project.Work(root)
		if err != nil {
			r.failure(string(project.ID), err)
			continue
		}
		count, err := humaninput.RemoveExpired(work, cutoff, !r.DryRun, func(id string, p backlog.Period) error {
			dir, err := project.Data().Backlog()
			if err != nil {
				return err
			}
			archive, err := project.Data().BacklogArchive()
			if err != nil {
				return err
			}
			return backlog.Open(dir).KeepOwnerWait(backlog.OpenArchive(archive, project.Wrapper), id, p, !r.DryRun)
		})
		if err != nil {
			r.failure(work.HumanInput(), err)
		}
		if r.DryRun {
			*r.Cards.WouldDelete += count
		} else {
			r.Cards.Deleted += count
		}
	}
}

func (r *workspaceCleanResult) cleanLoopRuns(env workspaceCleanEnv, projects []workspace.ProjectRecord, cutoff time.Time, warnings io.Writer) {
	state, err := env.state()
	if err != nil {
		r.failure("$XDG_STATE_HOME", err)
		return
	}
	register := agentregister.OpenState(state, time.Now)
	pending, err := register.LoopRunsWithPosts()
	if err != nil {
		r.failure(filepath.Join(state, "ply", "agents"), err)
		return
	}

	for _, project := range projects {
		store, err := loop.Open(string(project.ID), project.Data())
		if err != nil {
			r.failure(string(project.ID), err)
			continue
		}
		store = store.WithAgentRetirement(func(id string) error {
			removed, archived, err := agentretire.EndLoop(register, env.herdr, projects, id, !r.DryRun, warnings)
			r.countRetiredAgents(removed, archived)
			if err != nil {
				return fmt.Errorf("%s: loop run %s: %w", filepath.Join(state, "ply", "agents"), id, err)
			}
			return nil
		})
		count, err := store.RemoveEndedBefore(cutoff, !r.DryRun, pending)
		if err != nil {
			r.failure(string(project.ID), err)
		}
		if r.DryRun {
			*r.LoopRuns.WouldDelete += count
		} else {
			r.LoopRuns.Deleted += count
		}
	}
}

func (r *workspaceCleanResult) archiveSettledTasks(d taskwork.Dependencies, root string) {
	works, err := workspace.DefinedWork(root)
	if err != nil {
		r.failure(root, err)
		return
	}
	for _, work := range works {
		settled, err := taskwork.ArchiveSettledTasks(d, work, !r.DryRun)
		if err != nil {
			r.failure(work.Dir, err)
			continue
		}
		if r.DryRun {
			*r.Tasks.WouldArchive += len(settled)
		} else {
			r.Tasks.Archived += len(settled)
		}
	}
}

func (r *workspaceCleanResult) moveSettledEpics(d taskwork.Dependencies, root string, projects []workspace.ProjectRecord) {
	for _, project := range projects {
		work, err := project.Work(root)
		if err != nil {
			r.failure(string(project.ID), err)
			continue
		}
		settled, err := taskwork.ArchiveSettledEpics(d, work, !r.DryRun, epicGuard(d, root, project, work))
		if err != nil {
			r.failure(work.Dir, err)
			continue
		}
		if r.DryRun {
			*r.Epics.WouldMove += len(settled)
		} else {
			r.Epics.Moved += len(settled)
		}
	}
}

// epicGuard reads what is open elsewhere for the archived Epics of project
// and decides under the store lock of its questions, so no question is
// created between the read and the move.
func epicGuard(d taskwork.Dependencies, root string, project workspace.ProjectRecord, work workspace.ProjectWork) taskwork.EpicGuard {
	return func(decide func(taskwork.EpicOpenElsewhere) error) error {
		return humaninput.WithStoreLock(work, func() error {
			elsewhere, err := epicsOpenElsewhere(d, root, project)
			if err != nil {
				return err
			}
			return decide(elsewhere)
		})
	}
}

// epicsOpenElsewhere is what keeps archived Epics of project in the registry
// outside it: cards that wait for an answer about an Epic or one of its
// Tasks, and deliveries of the Epic that are not installed, integrated or
// reverted.
func epicsOpenElsewhere(d taskwork.Dependencies, root string, project workspace.ProjectRecord) (taskwork.EpicOpenElsewhere, error) {
	waiting := map[string]bool{}
	state := humaninput.StateWaiting
	query := humaninput.ListQuery{ProjectID: string(project.ID), State: &state, Limit: humaninput.MaxListLimit}
	for {
		page, err := humaninput.List(humaninput.Dependencies{Workspace: d}, root, query)
		if err != nil {
			return nil, err
		}
		for _, question := range page.Questions {
			if question.Scope.TaskID != nil {
				waiting[*question.Scope.TaskID] = true
			}
			waiting[question.Scope.ActivityID] = true
		}
		if page.NextCursor == nil {
			break
		}
		query.Cursor = page.NextCursor
	}
	dir, err := project.Data().Deliveries()
	if err != nil {
		return nil, err
	}
	records, err := delivery.List(dir)
	if err != nil {
		return nil, err
	}
	unfinished := map[string]bool{}
	for _, record := range records {
		switch record.Status {
		case delivery.StatusInstalled, delivery.StatusIntegrated, delivery.StatusReverted:
		default:
			unfinished[record.EpicID] = true
		}
	}
	return func(epic taskwork.EpicID, tasks []taskwork.TaskID) bool {
		if unfinished[string(epic)] || waiting[string(epic)] {
			return true
		}
		return slices.ContainsFunc(tasks, func(task taskwork.TaskID) bool { return waiting[string(task)] })
	}, nil
}

func (r *workspaceCleanResult) cleanAssignments(env workspaceCleanEnv, projects []workspace.ProjectRecord, doneBefore time.Time) {
	visited := false
	state, err := env.state()
	if err == nil {
		err = agentregister.OpenState(state, time.Now).WithRecords(func(records []agentregister.Record) error {
			present := make(map[string]string, len(records))
			for _, post := range records {
				present[post.Actor] = post.Project
			}
			visited = true
			r.cleanDoneAssignments(projects, doneBefore, func(a assignment.StartedAgent) bool { return present[a.Actor] == a.Project })
			return nil
		})
	}
	if err != nil {
		r.failure("$XDG_STATE_HOME/ply/agents", err)
		if !visited {
			r.cleanDoneAssignments(projects, doneBefore, func(assignment.StartedAgent) bool { return true })
		}
	}
}

func (r *workspaceCleanResult) cleanDoneAssignments(projects []workspace.ProjectRecord, doneBefore time.Time, keep func(assignment.StartedAgent) bool) {
	for _, project := range projects {
		directory, err := project.Data().Assignments()
		if err != nil {
			r.failure(string(project.ID), err)
			continue
		}
		removed, err := assignment.Open(directory).RemoveDoneBefore(doneBefore, !r.DryRun, keep)
		if err != nil {
			r.failure(directory, err)
		}
		if r.DryRun {
			*r.Assignments.WouldDelete += removed
		} else {
			r.Assignments.Deleted += removed
		}
	}
}

func (r *workspaceCleanResult) cleanAgentPosts(env workspaceCleanEnv, projects []workspace.ProjectRecord, clock func() time.Time, warnings io.Writer) {
	state, err := env.state()
	if err != nil {
		r.failure("$XDG_STATE_HOME", err)
		return
	}
	path := filepath.Join(state, "ply", "agents")
	store := agentregister.OpenState(state, clock)
	rule := agentregister.RetirementRule{Match: func(agentregister.Record) bool { return true }}
	requiresFinished := func(r agentregister.Record) bool { return !agentCannotResume(r) }
	removed, archived, err := agentretire.Posts(store, env.herdr, projects, rule, requiresFinished, "", !r.DryRun, warnings)
	if err != nil {
		r.failure(path, err)
	}
	if !r.DryRun {
		agentretire.WarnMetadata(warnings, store.WithRecords(func(records []agentregister.Record) error {
			conversations := agentretire.RegisteredConversations(records, env.herdr, "")
			return agentretire.PreserveMetadata(projects, conversations, true, nil)
		}))
	}
	r.countRetiredAgents(removed, archived)
}

func (r *workspaceCleanResult) countRetiredAgents(removed []agentregister.Removed, archived int) {
	if r.DryRun {
		*r.Unanswered.WouldArchive += archived
	} else {
		r.Unanswered.Archived += archived
	}
	for _, post := range removed {
		count := &r.Deleted
		if r.DryRun {
			count = &r.WouldDelete.workspaceCleanCount
			r.WouldDelete.Paths = append(r.WouldDelete.Paths, post.Path)
		}
		count.Entries++
		count.Bytes += post.Bytes
	}
}

func (r *workspaceCleanResult) cleanAgent(agent *os.Root, path string, cutoff time.Time) {
	entries, err := fs.ReadDir(agent.FS(), ".")
	if err != nil {
		r.failure(path, err)
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		entryPath := filepath.Join(path, name)
		info, err := agent.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			r.failure(entryPath, err)
			continue
		}
		if info.ModTime().After(cutoff) {
			continue
		}
		tree, err := workspaceCleanTree(agent, name, info)
		if err != nil {
			r.failure(entryPath, err)
			continue
		}
		if tree.newest.After(cutoff) {
			continue
		}
		count := &r.Deleted
		if r.DryRun {
			count = &r.WouldDelete.workspaceCleanCount
			r.WouldDelete.Paths = append(r.WouldDelete.Paths, entryPath)
		} else {
			current, err := agent.Lstat(name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				r.failure(entryPath, err)
				continue
			}
			if !os.SameFile(info, current) || !info.ModTime().Equal(current.ModTime()) {
				continue
			}
			if err := taskwork.RemoveBuildEntry(agent, name); err != nil {
				r.failure(entryPath, err)
				continue
			}
		}
		count.Entries++
		count.Bytes += tree.bytes
	}
}

type cleanTreeStats struct {
	newest time.Time
	bytes  int64
}

// workspaceCleanTree measures logical file sizes and the newest modification
// of files and directories. No symlinks are followed, including when
// descending into a directory that another process may replace.
func workspaceCleanTree(parent *os.Root, name string, info fs.FileInfo) (cleanTreeStats, error) {
	stat := cleanTreeStats{newest: info.ModTime()}
	if !info.IsDir() {
		stat.bytes = info.Size()
		return stat, nil
	}
	dir, err := openCleanDirectory(parent, name, info)
	if err != nil {
		return stat, err
	}
	defer func() { _ = dir.Close() }() // The directory handle has no buffered writes.
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return stat, err
	}
	for _, entry := range entries {
		leaf := entry.Name()
		info, err := dir.Lstat(leaf)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return stat, err
		}
		child, err := workspaceCleanTree(dir, leaf, info)
		if err != nil {
			return stat, err
		}
		stat.bytes += child.bytes
		if child.newest.After(stat.newest) {
			stat.newest = child.newest
		}
	}
	latest, err := dir.Stat(".")
	if err == nil && latest.ModTime().After(stat.newest) {
		stat.newest = latest.ModTime()
	}
	return stat, err
}

func (r *workspaceCleanResult) measureArea(dir *os.Root, path string) *int64 {
	info, err := dir.Stat(".")
	if err != nil {
		r.failure(path, err)
		return nil
	}
	tree, err := workspaceCleanTree(dir, ".", info)
	if err != nil {
		r.failure(path, err)
		return nil
	}
	return &tree.bytes
}

func (r *workspaceCleanResult) measureBuilds(d taskwork.Dependencies, root string, projects workspace.ProjectSnapshot) {
	locators := map[string]bool{}
	add := func(path string) {
		if rel, err := filepath.Rel(root, path); err == nil && filepath.IsLocal(rel) {
			locators[path] = true
		}
	}
	for _, project := range projects.Projects {
		for _, companion := range project.Companions {
			if companion.Role == workspace.CompanionPlanning {
				add(companion.Locator)
			}
		}
	}
	for _, repo := range projects.Repos {
		add(repo.Locator)
		if availability, diagnostic := workspace.ObserveMember(repo); availability != "" {
			r.failure(repo.Locator, errors.New(diagnostic))
			continue
		}
		inventory, err := d.WorkGit.ListWorktrees(repo)
		if err != nil {
			r.failure(repo.Locator, err)
			continue
		}
		for _, entry := range inventory.Entries {
			if !entry.Bare && !entry.Prunable {
				add(entry.Locator)
			}
		}
	}
	for _, locator := range slices.Sorted(maps.Keys(locators)) {
		path := filepath.Join(locator, ".build")
		r.Areas = append(r.Areas, workspaceCleanArea{Path: path, Bytes: r.measureBuild(locator, path)})
	}
}

func (r *workspaceCleanResult) measureBuild(locator, path string) *int64 {
	root, err := os.OpenRoot(locator)
	if err != nil {
		r.failure(path, err)
		return nil
	}
	defer func() { _ = root.Close() }() // The directory handle has no buffered writes.
	build, err := openCleanDirectory(root, ".build", nil)
	if err != nil {
		r.failure(path, err)
		return nil
	}
	if build == nil {
		return new(int64)
	}
	defer func() { _ = build.Close() }() // The directory handle has no buffered writes.
	return r.measureArea(build, path)
}

func (r *workspaceCleanResult) addAlerts(env workspaceCleanEnv, root string) {
	largest := append([]workspaceCleanArea(nil), r.Areas...)
	slices.SortStableFunc(largest, func(a, b workspaceCleanArea) int {
		switch {
		case a.Bytes == nil && b.Bytes == nil:
			return 0
		case a.Bytes == nil:
			return 1
		case b.Bytes == nil:
			return -1
		default:
			return cmp.Compare(*b.Bytes, *a.Bytes)
		}
	})
	var names []string
	for _, area := range largest[:min(len(largest), 3)] {
		if area.Bytes != nil {
			rel, _ := filepath.Rel(root, area.Path)
			names = append(names, fmt.Sprintf("%s %.1f GB", quotaAlertText(strings.Join(strings.Fields(rel), " "), 19), float64(*area.Bytes)/1e9))
		}
	}
	summary := strings.TrimSpace(quotaAlertText("Størst: "+strings.Join(names, ", "), 100))
	if len(names) == 0 {
		summary = "Ingen områdestørrelser kunne leses."
	}
	add := func(condition, title string) {
		alert := notification.WorkspaceCleanAlert{
			Condition: condition, Title: strings.TrimSpace(quotaAlertText(title, 60)), Summary: summary,
			NextAction: "Se størrelsene med ply workspace clean --dry-run.",
		}
		n := workspaceCleanNotice{Status: quotaAlertWouldSend, Title: alert.Title, Summary: alert.Summary}
		if !r.DryRun {
			status, err := env.send(root, alert)
			n.Status = status
			if err != nil {
				n.Status, n.Error = "failed", err.Error()
			}
		}
		r.Alerts = append(r.Alerts, n)
	}

	used, err := env.diskUsed(root)
	if err != nil {
		r.failure(root, err)
	} else {
		r.DiskUsed = &used
		if used > workspaceDiskLimit {
			add("disk", fmt.Sprintf("Diskbruk %.1f %%", used))
		}
	}
	// The first area is workspace temp. Only repository/plan build areas
	// have the independent build-size threshold.
	for _, area := range r.Areas[1:] {
		if area.Bytes != nil && *area.Bytes > workspaceBuildLimit {
			rel, _ := filepath.Rel(root, area.Path)
			add(area.Path, fmt.Sprintf("%.1f GB i %s", float64(*area.Bytes)/1e9, strings.Join(strings.Fields(rel), " ")))
		}
	}
}

func writeWorkspaceClean(c *cobra.Command, r workspaceCleanResult) error {
	out := c.OutOrStdout()
	if viewFormat(c) == "json" {
		return writeAssignmentJSON(out, r)
	}
	var lines []string
	if r.DryRun {
		lines = append(lines, fmt.Sprintf("Would remove %d entries (%d bytes)", r.WouldDelete.Entries, r.WouldDelete.Bytes))
		lines = append(lines, r.WouldDelete.Paths...)
		lines = append(lines, fmt.Sprintf("Would remove %d done assignments", *r.Assignments.WouldDelete), fmt.Sprintf("Would archive %d unanswered messages", *r.Unanswered.WouldArchive), fmt.Sprintf("Would remove %d cards", *r.Cards.WouldDelete), fmt.Sprintf("Would remove %d loop runs", *r.LoopRuns.WouldDelete), fmt.Sprintf("Would archive %d Tasks with a removed worktree", *r.Tasks.WouldArchive), fmt.Sprintf("Would move %d archived Epics to the archive", *r.Epics.WouldMove))
	} else {
		lines = append(lines, fmt.Sprintf("Removed %d entries (%d bytes)", r.Deleted.Entries, r.Deleted.Bytes))
		lines = append(lines, fmt.Sprintf("Removed %d done assignments", r.Assignments.Deleted), fmt.Sprintf("Archived %d unanswered messages", r.Unanswered.Archived), fmt.Sprintf("Removed %d cards", r.Cards.Deleted), fmt.Sprintf("Removed %d loop runs", r.LoopRuns.Deleted), fmt.Sprintf("Archived %d Tasks with a removed worktree", r.Tasks.Archived), fmt.Sprintf("Moved %d archived Epics to the archive", r.Epics.Moved))
	}
	for _, issue := range r.Failures {
		lines = append(lines, fmt.Sprintf("%s: %s", issue.Path, issue.Error))
	}
	for _, area := range r.Areas {
		size := "size unavailable"
		if area.Bytes != nil {
			size = fmt.Sprintf("%d bytes", *area.Bytes)
		}
		lines = append(lines, fmt.Sprintf("%s: %s", area.Path, size))
	}
	if r.DiskUsed != nil {
		lines = append(lines, fmt.Sprintf("Workspace disk used: %.1f%%", *r.DiskUsed))
	}
	for _, alert := range r.Alerts {
		lines = append(lines, fmt.Sprintf("%s: %s. %s", alert.Status, alert.Title, alert.Summary))
		if alert.Error != "" {
			lines = append(lines, alert.Error)
		}
	}
	_, err := fmt.Fprintln(out, strings.Join(lines, "\n"))
	return err
}
