package workspaceview

import (
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const WorktreeListKind = "WorkspaceWorktreeListReadback@1"

type WorktreeOptions struct {
	ProjectID, RepoID string
	Inspect           bool
}
type WorktreeBase struct {
	Kind     string `json:"kind"`
	Locator  string `json:"locator"`
	Ref      string `json:"ref"`
	OID      string `json:"oid"`
	Revision int    `json:"revision"`
}
type WorktreeItem struct {
	ProjectID      string                          `json:"project_id"`
	RepoID         string                          `json:"repo_id"`
	Locator        string                          `json:"locator"`
	Ref            *string                         `json:"ref"`
	OID            *string                         `json:"oid"`
	Clean          *bool                           `json:"clean"`
	Owner          string                          `json:"owner"`
	OwnerID        *string                         `json:"owner_id"`
	OwnerFreshness string                          `json:"owner_freshness"`
	OwnerTask      *WorktreeOwnerTask              `json:"owner_task"`
	Base           *WorktreeBase                   `json:"base"`
	Ahead          *int                            `json:"ahead"`
	Behind         *int                            `json:"behind"`
	MergedIntoBase *bool                           `json:"merged_into_base"`
	LastCommitUTC  *string                         `json:"last_commit_utc"`
	Locked         bool                            `json:"locked"`
	Prunable       bool                            `json:"prunable"`
	Bare           bool                            `json:"bare"`
	Detached       bool                            `json:"detached"`
	Freshness      taskwork.InventoryFactFreshness `json:"freshness"`
	Reasons        []string                        `json:"reasons"`
}
type WorktreeOwnerTask struct {
	TaskID       string                  `json:"task_id"`
	ProjectID    string                  `json:"project_id"`
	RepoID       string                  `json:"repo_id"`
	ParentEpicID string                  `json:"parent_epic_id"`
	Lifecycle    taskwork.LifecycleState `json:"lifecycle"`
	Title        *string                 `json:"title"`
}
type WorktreeRepository struct {
	ProjectID string   `json:"project_id"`
	RepoID    string   `json:"repo_id"`
	Freshness string   `json:"freshness"`
	Reasons   []string `json:"reasons"`
}
type WorktreeListResult struct {
	Kind            string                     `json:"kind"`
	SchemaVersion   int                        `json:"schema_version"`
	Workspace       WorkspaceRef               `json:"workspace"`
	AsOf            string                     `json:"as_of"`
	Worktrees       []WorktreeItem             `json:"worktrees"`
	Repositories    []WorktreeRepository       `json:"repositories"`
	Freshness       string                     `json:"freshness"`
	Reasons         []string                   `json:"reasons"`
	ProjectOutcomes []workspace.ProjectOutcome `json:"project_outcomes,omitempty"`
}
type inventoryOwner struct {
	kind, id, ref, common string
	base                  *WorktreeBase
	freshness             string
	task                  *WorktreeOwnerTask
}

func ListWorktrees(d taskwork.Dependencies, s *Snapshot, o WorktreeOptions) (WorktreeListResult, error) {
	out := WorktreeListResult{Kind: WorktreeListKind, SchemaVersion: 1, Workspace: WorkspaceRef{s.Workspace.Root}, AsOf: s.ObservedAtUTC, Worktrees: []WorktreeItem{}, Repositories: []WorktreeRepository{}, Freshness: s.Freshness, Reasons: []string{}}
	if err := validateProjectFilter(s, o.ProjectID); err != nil {
		return out, err
	}
	if o.RepoID != "" {
		id := workspace.RepoID(o.RepoID)
		if err := ValidateTaskFilters(s, taskwork.TaskListFilters{RepoID: &id}); err != nil {
			return out, err
		}
	}
	repos := map[workspace.RepoID]workspace.RepoRecord{}
	for _, r := range s.Projects.Repos {
		repos[r.ID] = r
	}
	type member struct {
		project workspace.ProjectID
		repo    workspace.RepoID
	}
	var members []member
	outcomeIndex := map[workspace.ProjectID]int{}
	for _, project := range s.Projects.Projects {
		if o.ProjectID != "" && string(project.ID) != o.ProjectID {
			continue
		}
		if o.RepoID != "" && !slices.Contains(project.RepoIDs, workspace.RepoID(o.RepoID)) {
			continue
		}
		i := slices.IndexFunc(s.ProjectOutcomes, func(outcome workspace.ProjectOutcome) bool {
			return outcome.Project == project.ID
		})
		if i >= 0 {
			outcomeIndex[project.ID] = len(out.ProjectOutcomes)
			out.ProjectOutcomes = append(out.ProjectOutcomes, s.ProjectOutcomes[i])
			if s.ProjectOutcomes[i].Outcome == "error" {
				out.Freshness = "unknown"
				continue
			}
		}
		for _, id := range project.RepoIDs {
			if o.RepoID != "" && string(id) != o.RepoID {
				continue
			}
			members = append(members, member{project.ID, id})
		}
	}
	type memberInventory struct {
		repository WorktreeRepository
		worktrees  []WorktreeItem
	}
	inventories := make([]memberInventory, len(members))
	read := func(i int) {
		target := members[i]
		repo, ok := repos[target.repo]
		if !ok {
			inventories[i].repository = WorktreeRepository{string(target.project), string(target.repo), "unknown", []string{"registered_repository_missing"}}
			return
		}
		inventories[i].repository, inventories[i].worktrees = readWorktreeRepository(d, s, target.project, repo, o.Inspect)
	}
	var pending sync.WaitGroup
	slots := make(chan struct{}, 4)
	for i := range members {
		if o.Inspect {
			read(i)
			continue
		}
		slots <- struct{}{}
		pending.Go(func() {
			defer func() { <-slots }()
			read(i)
		})
	}
	pending.Wait()
	for _, inventory := range inventories {
		out.Repositories = append(out.Repositories, inventory.repository)
		out.Worktrees = append(out.Worktrees, inventory.worktrees...)
		if inventory.repository.Freshness != "fresh" {
			out.Freshness = "unknown"
			project := workspace.ProjectID(inventory.repository.ProjectID)
			index, found := outcomeIndex[project]
			if found && len(inventory.worktrees) == 0 && len(inventory.repository.Reasons) != 0 && out.ProjectOutcomes[index].Outcome == "ok" {
				reason := strings.Join(inventory.repository.Reasons, "; ")
				out.ProjectOutcomes[index] = workspace.NewProjectOutcome(project, "worktree_inventory_unavailable", errors.New(reason))
			}
		}
	}
	sort.Slice(out.Worktrees, func(i, j int) bool {
		a, b := out.Worktrees[i], out.Worktrees[j]
		if a.ProjectID != b.ProjectID {
			return a.ProjectID < b.ProjectID
		}
		if a.RepoID != b.RepoID {
			return a.RepoID < b.RepoID
		}
		return a.Locator < b.Locator
	})
	sort.Slice(out.Repositories, func(i, j int) bool {
		a, b := out.Repositories[i], out.Repositories[j]
		if a.ProjectID != b.ProjectID {
			return a.ProjectID < b.ProjectID
		}
		return a.RepoID < b.RepoID
	})
	s.RefreshFreshness(d)
	if s.Freshness != "fresh" {
		out.Freshness = s.Freshness
		for i := range out.Worktrees {
			out.Worktrees[i].OwnerFreshness = "unknown"
		}
	}
	if len(out.ProjectOutcomes) < 2 {
		out.ProjectOutcomes = nil
	}
	out.Reasons = append(out.Reasons, s.Reasons...)
	return out, nil
}

func readWorktreeRepository(d taskwork.Dependencies, s *Snapshot, project workspace.ProjectID, repo workspace.RepoRecord, inspect bool) (WorktreeRepository, []WorktreeItem) {
	repository := WorktreeRepository{ProjectID: string(project), RepoID: string(repo.ID)}
	// Git would find a repository above a member without its own Git
	// identity; that repository's worktrees are not the member's.
	if availability, diagnostic := workspace.ObserveMember(repo); availability != "" {
		repository.Freshness = "unknown"
		repository.Reasons = []string{"repository_" + string(availability) + ": " + diagnostic}
		return repository, nil
	}
	owners := inventoryOwners(s, project, repo)
	bases := map[string]string{}
	for path, owner := range owners {
		if owner.base != nil {
			bases[path] = owner.base.OID
		}
	}
	facts, err := taskwork.ReadRegisteredWorktreeInventory(d, repo, bases, inspect)
	if err != nil {
		repository.Freshness = "unknown"
		repository.Reasons = []string{"worktree_inventory_unavailable: " + err.Error()}
		return repository, nil
	}
	repository.Freshness = facts.Freshness
	repository.Reasons = append([]string{}, facts.Reasons...)
	rows := make([]WorktreeItem, 0, len(facts.Worktrees))
	for _, f := range facts.Worktrees {
		entry := f.Entry
		row := WorktreeItem{ProjectID: string(project), RepoID: string(repo.ID), Locator: entry.Locator, Ref: stringValue(entry.Ref), OID: stringValue(entry.OID), Clean: f.Clean, Owner: "none", OwnerFreshness: s.Freshness, Ahead: f.Ahead, Behind: f.Behind, MergedIntoBase: f.MergedIntoBase, LastCommitUTC: f.LastCommitUTC, Locked: entry.Locked, Prunable: entry.Prunable, Bare: entry.Bare, Detached: entry.Detached, Freshness: f.Freshness, Reasons: append([]string{}, f.Reasons...)}
		if owner, ok := owners[entry.Locator]; ok {
			row.Owner, row.OwnerID, row.OwnerFreshness, row.Base, row.OwnerTask = owner.kind, stringValue(owner.id), owner.freshness, owner.base, owner.task
			if owner.ref != "" && entry.Ref != owner.ref || owner.common != repo.GitCommonDir {
				row.OwnerFreshness = "stale"
				row.Reasons = append(row.Reasons, "registered_worktree_binding_differs")
			}
			if f.Freshness.Identity != "fresh" {
				row.OwnerFreshness = "unknown"
			}
		}
		row.Reasons = sortedUnique(row.Reasons)
		rows = append(rows, row)
	}
	return repository, rows
}

func inventoryOwners(s *Snapshot, project workspace.ProjectID, repo workspace.RepoRecord) map[string]inventoryOwner {
	owners := map[string]inventoryOwner{repo.Locator: {kind: "project_main", id: string(project), common: repo.GitCommonDir, freshness: s.Freshness}}
	bases := map[taskwork.EpicID]*WorktreeBase{}
	for _, epic := range s.Registry.Epics {
		if epic.ProjectID != project {
			continue
		}
		for _, base := range taskwork.RegisteredEpicBases(s.Registry, epic) {
			if base.RepoID == repo.ID {
				b := &WorktreeBase{"registered_epic_base", base.Locator, base.Ref, base.OID, base.Revision}
				bases[epic.ID] = b
				owners[base.Locator] = inventoryOwner{"epic", string(epic.ID), base.Ref, base.GitCommonDir, b, s.Freshness, nil}
			}
		}
	}
	for _, task := range s.Registry.Tasks {
		if task.ProjectID != project || task.RepoID != repo.ID {
			continue
		}
		if task.WorktreeState == taskwork.WorkItemRetired {
			// A retired receipt is historical ownership, not permission to claim
			// a later checkout that happens to reuse the old physical locator.
			continue
		}
		facts := &WorktreeOwnerTask{string(task.ID), string(task.ProjectID), string(task.RepoID), string(task.ParentEpicID), s.Lifecycle.Task(task.ID), s.Titles[task.ID].Title}
		if task.Worktree != nil {
			w := task.Worktree
			owners[w.Locator] = inventoryOwner{"task", string(task.ID), w.Ref, w.GitCommonDir, bases[task.ParentEpicID], s.Freshness, facts}
			continue
		}
		for _, op := range s.Registry.WorktreeOperations {
			if op.TaskID == task.ID {
				owners[op.TargetLocator] = inventoryOwner{"task", string(task.ID), op.SourceRef, op.GitCommonDir, bases[task.ParentEpicID], "unknown", facts}
			}
		}
	}
	return owners
}
