package taskwork

import (
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"gopkg.in/yaml.v3"
)

// ActiveEpic is an active Epic and the backlog items it names.
type ActiveEpic struct {
	ID                EpicID
	BacklogItems      []string
	BacklogItemsSince time.Time
	// Worktree is set when the folder is in the Epic itself.
	Worktree  EpicWorktreeBinding
	RepoID    workspace.RepoID
	ParentRef string
}

// EpicFolders are the working copies of a Project's active Epics: each
// Epic's own, one per repository, and those of the Tasks under it.
type EpicFolders struct {
	folders []epicFolder
}

type epicFolder struct {
	path string
	epic ActiveEpic
}

// EpicBacklogWork reads, in one read of the registry and lifecycle of work's
// Project, what EpicBacklogPeriods gives and the working copies of its active
// Epics.
func EpicBacklogWork(work workspace.ProjectWork) (backlog.Periods, EpicFolders, error) {
	registry, err := newSystemWorkItemStore().snapshotHistory(work)
	if err != nil {
		return nil, EpicFolders{}, err
	}
	lifecycle, err := ReadProjectLifecycle(work)
	if err != nil {
		return nil, EpicFolders{}, err
	}
	periods, folders := epicBacklogWork(work, registry, lifecycle)
	return periods, folders, nil
}

// PipelineEpicBacklogWork is EpicBacklogWork without the archived Epics
// whose lifecycle ended before from: each of their periods ends before from.
func PipelineEpicBacklogWork(work workspace.ProjectWork, from time.Time) (backlog.Periods, EpicFolders, error) {
	lifecycle, err := ReadProjectLifecycle(work)
	if err != nil {
		return nil, EpicFolders{}, err
	}
	ended := epicsEndedBefore(lifecycle, from)
	registry, err := newSystemWorkItemStore().snapshotHistoryWithArchive(work, func(id EpicID) bool { return !ended[id] }, decodeArchivedEpicBacklog)
	if err != nil {
		return nil, EpicFolders{}, err
	}
	periods, folders := epicBacklogWork(work, registry, lifecycle)
	return periods, folders, nil
}

func epicBacklogWork(work workspace.ProjectWork, registry WorkItemRegistry, lifecycle WorkItemLifecycleSnapshot) (backlog.Periods, EpicFolders) {
	active := func(id EpicID) bool { return lifecycle.Epic(id) == LifecycleActive }
	return epicBacklogPeriods(registry, lifecycle, work.Project), newEpicFolders(registry, work.Project, active)
}

func decodeArchivedEpicBacklog(work workspace.ProjectWork, raw []byte) (WorkItemRegistry, error) {
	root, err := storedRegistryNode(work, raw)
	if err != nil {
		return WorkItemRegistry{}, err
	}
	epics := registryNodeField(root, "epics")
	if epics == nil || epics.Kind != yaml.SequenceNode || epics.Tag != "!!seq" || len(epics.Content) != 1 {
		return WorkItemRegistry{}, errors.New("archive must contain one Epic")
	}
	node := epics.Content[0]
	var epic EpicRecord
	if err := validateYAMLNodeShape(node, reflect.TypeOf(epic), "epics[0]"); err != nil {
		return WorkItemRegistry{}, err
	}
	if err := node.Decode(&epic); err != nil {
		return WorkItemRegistry{}, err
	}
	validation := workItemRegistryValidation{
		worktreeOwners: map[WorktreeID]string{},
		resourceOwners: map[string]string{},
	}
	if err := validation.validateEpic(epic); err != nil {
		return WorkItemRegistry{}, err
	}
	return WorkItemRegistry{Epics: []EpicRecord{epic}}, nil
}

// newEpicFolders keeps the locators the registry records for the active
// Epics of project and for the Tasks whose working copy is not retired.
func newEpicFolders(registry WorkItemRegistry, project workspace.ProjectID, active func(EpicID) bool) EpicFolders {
	epics := map[EpicID]ActiveEpic{}
	var f EpicFolders
	for _, epic := range registry.Epics {
		if epic.ProjectID != project || !active(epic.ID) {
			continue
		}
		named := ActiveEpic{ID: epic.ID, BacklogItems: epic.BacklogItems}
		if n := len(epic.BacklogItemChanges); n > 0 {
			named.BacklogItemsSince, _ = time.Parse(time.RFC3339Nano, epic.BacklogItemChanges[n-1].At) // validated by the registry reader
		}
		epics[epic.ID] = named
		for _, binding := range epic.RepoBindings {
			match := epics[epic.ID]
			match.Worktree, match.RepoID = binding.Worktree, binding.RepoID
			if op, _ := findEpicCreate(registry, epic.ID); op != nil && op.WorktreeID == binding.Worktree.ID {
				match.ParentRef = op.Request.ParentRef
			}
			f.add(match.Worktree.Locator, match)
		}
	}
	for _, task := range registry.Tasks {
		if task.Worktree == nil || task.WorktreeState == WorkItemRetired {
			continue
		}
		if epic, ok := epics[task.Worktree.ParentEpicID]; ok {
			f.add(task.Worktree.Locator, epic)
		}
	}
	return f
}

func (f *EpicFolders) add(locator string, epic ActiveEpic) {
	if filepath.IsAbs(locator) {
		f.folders = append(f.folders, epicFolder{path: filepath.Clean(locator), epic: epic})
	}
}

func (f EpicFolders) WorkingCopies() map[string]ActiveEpic {
	copies := make(map[string]ActiveEpic, len(f.folders))
	for _, folder := range f.folders {
		copies[folder.path] = folder.epic
	}
	return copies
}

func (f EpicFolders) BacklogRepos() map[string][]string {
	repos := map[string][]string{}
	for _, folder := range f.folders {
		if folder.epic.RepoID == "" {
			continue
		}
		for _, item := range folder.epic.BacklogItems {
			repos[item] = append(repos[item], string(folder.epic.RepoID))
		}
	}
	for item, ids := range repos {
		slices.Sort(ids)
		repos[item] = slices.Compact(ids)
	}
	return repos
}

// Epic is the active Epic whose working copy holds dir, itself or a folder
// below it; the deepest working copy decides. dir must be absolute.
func (f EpicFolders) Epic(dir string) (ActiveEpic, bool) {
	found := f.deepest(dir)
	if found == nil {
		return ActiveEpic{}, false
	}
	return found.epic, true
}

// WorkingCopy is the registered working copy of an active Epic or its Task
// that holds dir, itself or a folder below it; the deepest one decides. dir
// must be absolute and need not exist.
func (f EpicFolders) WorkingCopy(dir string) (string, bool) {
	found := f.deepest(dir)
	if found == nil {
		return "", false
	}
	return found.path, true
}

func (f EpicFolders) deepest(dir string) *epicFolder {
	if !filepath.IsAbs(dir) {
		return nil
	}
	dir = filepath.Clean(dir)
	var found *epicFolder
	for i, folder := range f.folders {
		if folder.contains(dir) && (found == nil || len(folder.path) > len(found.path)) {
			found = &f.folders[i]
		}
	}
	return found
}

// EpicWorktrees returns every active Epic whose own working copy contains dir.
// A caller must verify dir's actual Git root before using the candidates.
func (f EpicFolders) EpicWorktrees(dir string) []ActiveEpic {
	if !filepath.IsAbs(dir) {
		return nil
	}
	dir = filepath.Clean(dir)
	var matches []ActiveEpic
	for _, folder := range f.folders {
		if folder.epic.Worktree.Locator != "" && folder.contains(dir) {
			matches = append(matches, folder.epic)
		}
	}
	return matches
}

func (f epicFolder) contains(dir string) bool {
	return dir == f.path || strings.HasPrefix(dir, f.path+string(filepath.Separator))
}
