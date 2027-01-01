package taskwork

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func archivedEpicName(id EpicID) string { return string(id) + ".yaml" }

func archivedEpicPath(work workspace.ProjectWork, id EpicID) string {
	return work.Archive() + string(os.PathSeparator) + archivedEpicName(id)
}

// SnapshotArchive reads every archived Epic of work, each as the registry of
// that Epic and everything it owns, with its evidence checked.
func (store *systemWorkItemStore) SnapshotArchive(work workspace.ProjectWork) ([]WorkItemRegistry, error) {
	return readEpicArchive(work, everyEpic, store.decodeStoredRegistry)
}

func everyEpic(EpicID) bool { return true }

func readEpicArchive(work workspace.ProjectWork, want func(EpicID) bool, decode func(workspace.ProjectWork, []byte) (WorkItemRegistry, error)) ([]WorkItemRegistry, error) {
	entries, err := os.ReadDir(work.Archive())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("cannot read the archive %s", work.Archive()), err)
	}
	var out []WorkItemRegistry
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		id, ok := strings.CutSuffix(entry.Name(), ".yaml")
		if !ok || validateWorkIdentifier("Epic", id) != nil {
			return nil, workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("the archive %s holds %s, which is not an archived Epic", work.Archive(), entry.Name()), nil)
		}
		if !want(EpicID(id)) {
			continue
		}
		registry, found, err := readArchivedEpic(work, EpicID(id), decode)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, registry)
		}
	}
	return out, nil
}

func (store *systemWorkItemStore) readArchivedEpic(work workspace.ProjectWork, id EpicID) (WorkItemRegistry, bool, error) {
	return readArchivedEpic(work, id, store.decodeStoredRegistry)
}

func readArchivedEpic(work workspace.ProjectWork, id EpicID, decode func(workspace.ProjectWork, []byte) (WorkItemRegistry, error)) (WorkItemRegistry, bool, error) {
	raw, found, err := readWorkspaceMetadata(work.Archive(), archivedEpicName(id))
	if err != nil || !found {
		return WorkItemRegistry{}, found, err
	}
	path := archivedEpicPath(work, id)
	registry, err := decode(work, raw)
	if err != nil {
		return WorkItemRegistry{}, true, workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("invalid archived Epic %s: %v", path, err), err)
	}
	if len(registry.Epics) != 1 || registry.Epics[0].ID != id {
		return WorkItemRegistry{}, true, workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("archived Epic %s does not hold exactly Epic %s", path, id), nil)
	}
	registry.RawSHA256 = digestTaskBytes(raw)
	return registry, true, nil
}

// splitEpic divides registry into what Epic id owns, with its Tasks and their
// records, and the rest. Records without an owner stay in the rest.
func splitEpic(registry WorkItemRegistry, id EpicID) (part, rest WorkItemRegistry) {
	part, rest = emptyWorkItemRegistry(), emptyWorkItemRegistry()
	rest.TaskResults, rest.HumanQARecords, rest.TaskResultSpecBindings, rest.TaskPreparations, rest.TaskSpecPolicies = registry.TaskResults, registry.HumanQARecords, registry.TaskResultSpecBindings, registry.TaskPreparations, registry.TaskSpecPolicies
	tasks := map[TaskID]bool{}
	for _, task := range registry.Tasks {
		tasks[task.ID] = task.ParentEpicID == id
	}
	authorities := map[IntegrationAuthorityID]bool{}
	for _, authority := range registry.IntegrationAuthorities {
		authorities[authority.ID] = tasks[authority.TaskID]
	}
	queues := map[string]bool{}
	for _, event := range registry.TaskQueueEvents {
		if epic, _ := event.Request["epic_id"].(string); epic == string(id) {
			queues[event.QueueID] = true
		}
	}
	part.Epics, rest.Epics = splitRecords(registry.Epics, func(e EpicRecord) bool { return e.ID == id })
	part.Tasks, rest.Tasks = splitRecords(registry.Tasks, func(t TaskRecord) bool { return tasks[t.ID] })
	part.WorktreeOperations, rest.WorktreeOperations = splitRecords(registry.WorktreeOperations, func(o WorktreeOperationRecord) bool { return tasks[o.TaskID] })
	part.IntegrationAuthorities, rest.IntegrationAuthorities = splitRecords(registry.IntegrationAuthorities, func(a IntegrationAuthority) bool { return authorities[a.ID] })
	part.IntegrationIntents, rest.IntegrationIntents = splitRecords(registry.IntegrationIntents, func(i IntegrationIntent) bool { return authorities[i.AuthorityID] })
	part.IntegrationAttempts, rest.IntegrationAttempts = splitRecords(registry.IntegrationAttempts, func(a IntegrationAttempt) bool { return authorities[a.AuthorityID] })
	part.IntegrationResults, rest.IntegrationResults = splitRecords(registry.IntegrationResults, func(r IntegrationResult) bool { return authorities[r.AuthorityID] })
	part.TaskProblemRevisions, rest.TaskProblemRevisions = splitRecords(registry.TaskProblemRevisions, func(r TaskProblemReference) bool { return tasks[r.TaskID] })
	part.TaskSpecRevisions, rest.TaskSpecRevisions = splitRecords(registry.TaskSpecRevisions, func(r TaskSpecReference) bool { return tasks[r.TaskID] })
	part.TaskSpecAssessments, rest.TaskSpecAssessments = splitRecords(registry.TaskSpecAssessments, func(r TaskAssessmentReference) bool { return tasks[r.TaskID] })
	part.TaskSolutionSelections, rest.TaskSolutionSelections = splitRecords(registry.TaskSolutionSelections, func(r TaskSelectionReference) bool { return tasks[r.TaskID] })
	part.TaskContentPublications, rest.TaskContentPublications = splitRecords(registry.TaskContentPublications, func(p TaskContentPublication) bool { return tasks[p.TaskID] })
	part.EpicBaseVersions, rest.EpicBaseVersions = splitRecords(registry.EpicBaseVersions, func(v EpicBaseVersion) bool { return v.EpicID == id })
	part.EpicBaseUpdates, rest.EpicBaseUpdates = splitRecords(registry.EpicBaseUpdates, func(u EpicBaseUpdate) bool { return u.Plan.Target.EpicID == id })
	part.TaskQueueEvents, rest.TaskQueueEvents = splitRecords(registry.TaskQueueEvents, func(e TaskQueueEvent) bool { return queues[e.QueueID] })
	part.EpicCreateOperations, rest.EpicCreateOperations = splitRecords(registry.EpicCreateOperations, func(o EpicCreateOperation) bool { return o.Request.EpicID == id })
	return part, rest
}

func splitRecords[T any](records []T, owned func(T) bool) (in, out []T) {
	in, out = []T{}, []T{}
	for _, record := range records {
		if owned(record) {
			in = append(in, record)
		} else {
			out = append(out, record)
		}
	}
	return in, out
}

// joinRegistries is the registries as one, in the order the registry keeps.
// It has no physical digest and no evidence references.
func joinRegistries(registries ...WorkItemRegistry) WorkItemRegistry {
	out := emptyWorkItemRegistry()
	for i, r := range registries {
		if i == 0 {
			out.TaskSpecPolicies = r.TaskSpecPolicies
		}
		out.Epics = append(out.Epics, r.Epics...)
		out.Tasks = append(out.Tasks, r.Tasks...)
		out.WorktreeOperations = append(out.WorktreeOperations, r.WorktreeOperations...)
		out.TaskResults = append(out.TaskResults, r.TaskResults...)
		out.HumanQARecords = append(out.HumanQARecords, r.HumanQARecords...)
		out.IntegrationAuthorities = append(out.IntegrationAuthorities, r.IntegrationAuthorities...)
		out.IntegrationIntents = append(out.IntegrationIntents, r.IntegrationIntents...)
		out.IntegrationAttempts = append(out.IntegrationAttempts, r.IntegrationAttempts...)
		out.IntegrationResults = append(out.IntegrationResults, r.IntegrationResults...)
		out.TaskProblemRevisions = append(out.TaskProblemRevisions, r.TaskProblemRevisions...)
		out.TaskSpecRevisions = append(out.TaskSpecRevisions, r.TaskSpecRevisions...)
		out.TaskSpecAssessments = append(out.TaskSpecAssessments, r.TaskSpecAssessments...)
		out.TaskSolutionSelections = append(out.TaskSolutionSelections, r.TaskSolutionSelections...)
		out.TaskResultSpecBindings = append(out.TaskResultSpecBindings, r.TaskResultSpecBindings...)
		out.TaskContentPublications = append(out.TaskContentPublications, r.TaskContentPublications...)
		out.EpicBaseVersions = append(out.EpicBaseVersions, r.EpicBaseVersions...)
		out.EpicBaseUpdates = append(out.EpicBaseUpdates, r.EpicBaseUpdates...)
		out.TaskQueueEvents = append(out.TaskQueueEvents, r.TaskQueueEvents...)
		out.TaskPreparations = append(out.TaskPreparations, r.TaskPreparations...)
		out.EpicCreateOperations = append(out.EpicCreateOperations, r.EpicCreateOperations...)
	}
	sortWorkRegistry(&out)
	sort.Slice(out.EpicCreateOperations, func(i, j int) bool { return out.EpicCreateOperations[i].ID < out.EpicCreateOperations[j].ID })
	return out
}

// snapshotHistory is the registry of work joined with its archive.
func (store *systemWorkItemStore) snapshotHistory(work workspace.ProjectWork) (WorkItemRegistry, error) {
	return store.snapshotHistoryWithArchive(work, everyEpic, store.decodeStoredRegistry)
}

func (store *systemWorkItemStore) snapshotHistoryWithArchive(work workspace.ProjectWork, want func(EpicID) bool, decode func(workspace.ProjectWork, []byte) (WorkItemRegistry, error)) (WorkItemRegistry, error) {
	registry, err := store.SnapshotRegistrations(work)
	if err != nil {
		return WorkItemRegistry{}, err
	}
	parts, err := readEpicArchive(work, want, decode)
	if err != nil {
		return WorkItemRegistry{}, err
	}
	return joinRegistries(append([]WorkItemRegistry{registry}, archivedOutside(registry, parts)...)...), nil
}

// archivedOutside is the parts whose Epic is not in registry. A part that an
// interrupted move left beside the registry is read from the registry.
func archivedOutside(registry WorkItemRegistry, parts []WorkItemRegistry) []WorkItemRegistry {
	var out []WorkItemRegistry
	for _, part := range parts {
		if epic, _ := findEpic(registry, part.Epics[0].ID); epic == nil {
			out = append(out, part)
		}
	}
	return out
}

// withArchive is registry joined with the archive of work, for the checks that
// keep identities and Git resources of archived work reserved.
func withArchive(d Dependencies, work workspace.ProjectWork, registry WorkItemRegistry) (WorkItemRegistry, error) {
	parts, err := d.WorkItems.SnapshotArchive(work)
	if err != nil {
		return registry, err
	}
	parts = archivedOutside(registry, parts)
	if len(parts) == 0 {
		return registry, nil
	}
	return joinRegistries(append([]WorkItemRegistry{registry}, parts...)...), nil
}

// EpicOpenElsewhere reports whether work outside the registry is still open
// for archived Epic epic or one of its tasks, such as a card that waits for an
// answer or a delivery that did not finish.
type EpicOpenElsewhere func(epic EpicID, tasks []TaskID) bool

// EpicGuard runs decide with what is open outside the registry, and keeps it
// from changing until decide returns, such as by holding the lock under which
// cards are created.
type EpicGuard func(decide func(EpicOpenElsewhere) error) error

// epicSettlement decides which archived Epics of one registry have nothing
// left to do. It reads each repository's worktrees once.
type epicSettlement struct {
	d         Dependencies
	registry  WorkItemRegistry
	lifecycle WorkItemLifecycleSnapshot
	elsewhere EpicOpenElsewhere
	worktrees map[string]map[string]bool
}

// settled reports whether archived Epic id has nothing left to do: its
// creation is complete; no base update or integration of it is open; no
// queued Goal waits for a Task of it that is neither retired nor archived; no Task of it holds or is getting a worktree; every Task of it with a
// lifecycle of its own is archived; no active Epic names one of its backlog
// items; Git has no worktree or branch of it or its Tasks left; and nothing
// is open elsewhere.
func (s *epicSettlement) settled(id EpicID) (bool, error) {
	r := s.registry
	epic, _ := findEpic(r, id)
	if s.lifecycle.Epic(id) != LifecycleArchived {
		return false, nil
	}
	if op, _ := findEpicCreate(r, id); op != nil && op.InProgress() {
		return false, nil
	}
	for _, update := range r.EpicBaseUpdates {
		if update.Plan.Target.EpicID == id && update.Phase == "intent" {
			return false, nil
		}
	}
	for _, other := range r.Epics {
		if other.ID != id && s.lifecycle.Epic(other.ID) == LifecycleActive && slices.ContainsFunc(epic.BacklogItems, func(item string) bool { return slices.Contains(other.BacklogItems, item) }) {
			return false, nil
		}
	}
	part, _ := splitEpic(r, id)
	for _, event := range part.TaskQueueEvents {
		for _, entry := range foldQueue(part, event.QueueID).Pending {
			if task, _ := findTask(part, entry.TaskID); task != nil && task.WorktreeState != WorkItemRetired && s.lifecycle.Task(entry.TaskID) != LifecycleArchived {
				return false, nil
			}
		}
	}
	var tasks []TaskID
	for _, task := range part.Tasks {
		tasks = append(tasks, task.ID)
		switch task.WorktreeState {
		case WorkItemCreating, WorkItemReady, WorkItemReconciliationRequired:
			return false, nil
		}
		if s.lifecycle.recorded("task", string(task.ID)) && s.lifecycle.Task(task.ID) != LifecycleArchived {
			return false, nil
		}
	}
	for _, authority := range part.IntegrationAuthorities {
		if !taskIntegrationAuthorityComplete(part, authority.ID) {
			return false, nil
		}
	}
	if s.elsewhere(id, tasks) {
		return false, nil
	}
	for _, binding := range epic.RepoBindings {
		if left, err := s.gitLeft(binding.GitCommonDir, binding.Worktree.Ref, binding.Worktree.Locator); left || err != nil {
			return false, err
		}
	}
	for _, task := range part.Tasks {
		if w := task.Worktree; w != nil {
			if left, err := s.gitLeft(task.GitCommonDir, w.Ref, w.Locator); left || err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// gitLeft reports whether the repository at common still has a worktree at
// locator or the branch ref. A repository that is gone has neither.
func (s *epicSettlement) gitLeft(common, ref, locator string) (bool, error) {
	if _, err := os.Stat(common); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	repo := workspace.RepoRecord{Locator: common, GitCommonDir: common}
	if s.worktrees[common] == nil {
		inventory, err := s.d.WorkGit.ListWorktrees(repo)
		if err != nil {
			return false, err
		}
		s.worktrees[common] = map[string]bool{}
		for _, entry := range inventory.Entries {
			s.worktrees[common][entry.Locator] = true
		}
	}
	if s.worktrees[common][locator] {
		return true, nil
	}
	if ref == "" {
		return false, nil
	}
	observed, err := s.d.WorkGit.ObserveRef(repo, ref)
	return observed.Exists, err
}

// ArchiveSettledEpics moves each archived Epic of work that has nothing left
// to do, with everything it owns, from the registry to the archive. Without
// apply it only reports them, counting the Tasks ArchiveSettledTasks would
// archive in the same run as archived. It holds the workspace ID lock, so a
// new Epic or Task ID is checked against the registry and archive as one, and
// decides and moves inside guard.
func ArchiveSettledEpics(d Dependencies, work workspace.ProjectWork, apply bool, guard EpicGuard) ([]EpicID, error) {
	if _, err := os.Lstat(work.Registry()); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var settled []EpicID
	err := withWorkIDsLock(work.Workspace, func() error {
		return d.WorkItems.WithLock(work, func(session WorkItemStoreSession) error {
			registry, err := session.Snapshot()
			if err != nil {
				return err
			}
			lifecycle, err := readWorkItemLifecycle(work)
			if err != nil {
				return err
			}
			if !apply {
				lifecycle = lifecycle.withArchivedTasks(settledTasks(registry, lifecycle))
			}
			return guard(func(elsewhere EpicOpenElsewhere) error {
				s := &epicSettlement{d: d, registry: registry, lifecycle: lifecycle, elsewhere: elsewhere, worktrees: map[string]map[string]bool{}}
				for _, epic := range registry.Epics {
					ok, err := s.settled(epic.ID)
					if err != nil {
						return workspace.WorkError(workspace.ErrorWorkGitObservation, fmt.Sprintf("cannot tell whether archived Epic %s has Git work left: %v", epic.ID, err), err)
					}
					if ok {
						settled = append(settled, epic.ID)
					}
				}
				if !apply || len(settled) == 0 {
					return nil
				}
				return moveEpicsToArchive(work, session, registry, settled)
			})
		})
	})
	return settled, err
}

func systemSession(session WorkItemStoreSession) (*systemWorkItemStoreSession, error) {
	system, ok := session.(*systemWorkItemStoreSession)
	if !ok {
		return nil, workspace.WorkError(workspace.ErrorWorkIO, "the archive of Epics needs the system work-item store", nil)
	}
	return system, nil
}

// moveEpicsToArchive writes and reads back each Epic's archive file before
// the registry is published without them. A file left by an interrupted move
// is accepted only when it holds the same records.
func moveEpicsToArchive(work workspace.ProjectWork, session WorkItemStoreSession, registry WorkItemRegistry, ids []EpicID) error {
	system, err := systemSession(session)
	if err != nil {
		return err
	}
	if err := makeArchiveDirectory(system.store, work); err != nil {
		return err
	}
	rest := registry
	for _, id := range ids {
		var part WorkItemRegistry
		part, rest = splitEpic(rest, id)
		if err := system.store.writeArchivedEpic(work, id, part, registry); err != nil {
			return err
		}
	}
	return system.publishWithoutArchived(rest, registry)
}

// makeArchiveDirectory creates the archive with each new directory synced in
// its parent, so the archive files survive a crash after the registry no
// longer holds their records.
func makeArchiveDirectory(store *systemWorkItemStore, work workspace.ProjectWork) error {
	archive := filepath.Dir(work.Archive())
	for _, dir := range []string{archive, work.Archive()} {
		if err := os.Mkdir(dir, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return workspace.WorkError(workspace.ErrorWorkIO, fmt.Sprintf("create the archive %s", dir), err)
		}
		if fault := store.fail("archive-directory-sync"); fault != nil {
			return workspace.WorkError(workspace.ErrorWorkIO, "sync the archive directory", fault)
		}
		if err := workspace.PlatformSyncDirectory(filepath.Dir(dir)); err != nil {
			return workspace.WorkError(workspace.ErrorWorkIO, fmt.Sprintf("sync %s", filepath.Dir(dir)), err)
		}
	}
	return nil
}

func (store *systemWorkItemStore) writeArchivedEpic(work workspace.ProjectWork, id EpicID, part, registry WorkItemRegistry) error {
	existing, found, err := store.readArchivedEpic(work, id)
	if err != nil {
		return err
	}
	if found {
		if sameRegistryRecords(existing, part) {
			return nil
		}
		return workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("the archive file of Epic %s holds other records than the registry; inspect %s before retrying", id, work.Archive()), nil)
	}
	raw, err := store.encodeStoredRegistry(work, &part, registry)
	if err != nil {
		return workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("cannot encode archived Epic %s: %v", id, err), err)
	}
	if err := (workspaceMetadataPublisher{}).publish(work.Archive(), archivedEpicName(id), raw); err != nil {
		return err
	}
	readback, found, err := store.readArchivedEpic(work, id)
	if err != nil {
		return err
	}
	if !found || !sameRegistryRecords(readback, part) {
		return workspace.WorkError(workspace.ErrorWorkStoreConflict, fmt.Sprintf("the archive file of Epic %s did not read back as written; inspect %s before retrying", id, work.Archive()), nil)
	}
	return nil
}

func sameRegistryRecords(a, b WorkItemRegistry) bool {
	encodedA, errA := encodeWorkItemRegistry(a)
	encodedB, errB := encodeWorkItemRegistry(b)
	return errA == nil && errB == nil && bytes.Equal(encodedA, encodedB)
}

// publishWithoutArchived publishes rest, which is old without the Epics just
// written to the archive. Moving is not a change of the moved records, so the
// checks that records stay unchanged do not apply.
func (session *systemWorkItemStoreSession) publishWithoutArchived(rest, old WorkItemRegistry) error {
	current, err := session.Snapshot()
	if err != nil {
		return err
	}
	if current.RawSHA256 != old.RawSHA256 {
		return workspace.WorkError(workspace.ErrorWorkStoreConflict, "the registry changed while Epics were archived; retry", nil)
	}
	return session.publishChecked(rest, false)
}

// restoreArchivedEpic moves Epic id with everything it owns from the archive
// back into the registry.
func restoreArchivedEpic(work workspace.ProjectWork, session WorkItemStoreSession, id EpicID) error {
	system, err := systemSession(session)
	if err != nil {
		return err
	}
	part, found, err := system.store.readArchivedEpic(work, id)
	if err != nil || !found {
		return err
	}
	registry, err := session.Snapshot()
	if err != nil {
		return err
	}
	if epic, _ := findEpic(registry, id); epic == nil {
		if err := session.Publish(joinRegistries(registry, part)); err != nil {
			return err
		}
	}
	if err := os.Remove(archivedEpicPath(work, id)); err != nil {
		return workspace.WorkError(workspace.ErrorWorkIO, fmt.Sprintf("remove the archive file of Epic %s, now back in the registry", id), err)
	}
	return workspace.PlatformSyncDirectory(work.Archive())
}

// archivedWorkError refuses a change to item, which is in the archive with
// archived Epic epic.
func archivedWorkError(item string, epic EpicID) error {
	return workspace.WorkError(workspace.ErrorWorkNotFound, fmt.Sprintf("%s is in the archive of archived Epics; bring Epic %s back with `ply workspace epic lifecycle set %s active` before changing it", item, epic, epic), nil)
}

// archivedHolder finds the archived Epic that holds what holds reports, in the
// archive of each of registries' Projects.
func archivedHolder(d Dependencies, registries []ProjectRegistry, holds func(WorkItemRegistry) bool) (workspace.ProjectWork, WorkItemRegistry, bool, error) {
	for _, r := range registries {
		parts, err := d.WorkItems.SnapshotArchive(r.Work)
		if err != nil {
			return workspace.ProjectWork{}, WorkItemRegistry{}, false, err
		}
		for _, part := range parts {
			if holds(part) {
				return r.Work, part, true, nil
			}
		}
	}
	return workspace.ProjectWork{}, WorkItemRegistry{}, false, nil
}
