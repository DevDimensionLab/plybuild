package taskwork

import (
	"fmt"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// TaskJournalBasis is a read-only projection. Optional content is validated
// separately so one unavailable document cannot hide independent registry facts.
type TaskJournalBasis struct {
	Workspace workspace.WorkspaceObservation
	Task      TaskRecord
	Registry  WorkItemRegistry
	Work      workspace.ProjectWork // the work of the Project whose registry holds Task
	// Departure says that the archived Task is read although its repository
	// has left its Project; empty otherwise.
	Departure string
	archived  bool
}

// RegistryFile is the file Registry was read from.
func (b TaskJournalBasis) RegistryFile() string {
	if b.archived {
		return archivedEpicPath(b.Work, b.Task.ParentEpicID)
	}
	return b.Work.Registry()
}

func ReadTaskJournalBasis(d Dependencies, id TaskID) (TaskJournalBasis, error) {
	return readTaskJournalBasis(d, id, false)
}

// ReadTaskJournalHistory is ReadTaskJournalBasis for reading. It also reads an
// archived Task whose repository is no longer a member of its Project, without
// the repository binding, and says so in Departure.
func ReadTaskJournalHistory(d Dependencies, id TaskID) (TaskJournalBasis, error) {
	return readTaskJournalBasis(d, id, true)
}

func readTaskJournalBasis(d Dependencies, id TaskID, history bool) (TaskJournalBasis, error) {
	var out TaskJournalBasis
	if _, err := ParseTaskID(string(id)); err != nil {
		return out, err
	}
	ws, err := workspace.ObserveContaining(d.Dependencies)
	if err != nil {
		return out, err
	}
	work, r, archived, err := locateTaskHistory(d, ws.Root, id)
	if err != nil {
		return out, err
	}
	if !archived {
		b, err := contentReadBounded(work.Registry(), 32<<20, false)
		if err != nil {
			return out, err
		}
		if r, err = newSystemWorkItemStore().decodeStoredRegistry(work, b); err != nil {
			return out, err
		}
		r.RawSHA256 = digestTaskBytes(b)
	}
	t, _ := findTask(r, id)
	if t == nil {
		return out, workspace.WorkError(workspace.ErrorWorkNotFound, "Task is not registered", nil)
	}
	projects, repos, err := d.Projects.Snapshot(ws.Root)
	if err != nil {
		return out, err
	}
	snapshot := workspace.ProjectSnapshot{Projects: projects, Repos: repos}
	if history && !isMember(snapshot, t.ProjectID, t.RepoID) {
		lifecycle, err := ReadProjectLifecycle(work)
		if err != nil {
			return out, err
		}
		if archived || lifecycle.Task(id) == LifecycleArchived {
			departure := fmt.Sprintf("repository %s is no longer a member of Project %s; archived Task %s is read without its repository binding", t.RepoID, t.ProjectID, id)
			return TaskJournalBasis{ws, *t, r, work, departure, archived}, nil
		}
	}
	_, repo, err := projectAndRepo(snapshot, t.ProjectID, t.RepoID)
	if err != nil {
		return out, err
	}
	if repo.GitCommonDir != t.GitCommonDir {
		return out, workspace.WorkError(workspace.ErrorWorkIdentityConflict, "Task repository binding differs", nil)
	}
	return TaskJournalBasis{ws, *t, r, work, "", archived}, nil
}

func isMember(snapshot workspace.ProjectSnapshot, project workspace.ProjectID, repo workspace.RepoID) bool {
	return slices.ContainsFunc(snapshot.Projects, func(p workspace.ProjectRecord) bool {
		return p.ID == project && slices.Contains(p.RepoIDs, repo)
	})
}

type TaskJournalSource struct{ Kind, Locator, SHA256 string }

// ReadTaskJournalContent exposes the versions read by the native validators,
// including document bytes. It never repairs or copies the content store.
func ReadTaskJournalContent(d Dependencies, b TaskJournalBasis, p TaskContentPublication) ([]TaskJournalSource, error) {
	root := b.Work
	sources := []TaskJournalSource{
		{"task_content", taskContentPath(root, "manifests", p.OutcomeRef.ManifestSHA256), p.OutcomeRef.ManifestSHA256},
		{"task_content_request", taskContentPath(root, "requests", p.RequestSHA256), p.RequestSHA256},
	}
	o, err := readRegisteredTaskManifest(d.TaskContent, root, b.Registry, p.OutcomeRef.ManifestSHA256)
	if err != nil {
		return sources, err
	}
	for _, v := range contentArray(contentFields(o), "documents") {
		m := contentFields(v)
		digest := contentString(m, "sha256")
		sources = append(sources, TaskJournalSource{"task_content_document", taskContentPath(root, "objects", digest), digest})
	}
	return sources, verifyManifestDocuments(d.TaskContent, root, o)
}

// Use the established Git observer with process-local settings that disable
// executable hooks and optional writes, including a configured fsmonitor hook.
func ObserveTaskJournalWorktree(d Dependencies, path string) (GitWorktreeObservation, error) {
	observer := d.WorkGit
	if g, ok := observer.(*systemWorkItemGit); ok {
		copy := *g
		copy.run = func(args, env []string) GitCommandOutcome {
			prefix := []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "submodule.recurse=false"}
			return g.run(append(prefix, args...), env)
		}
		observer = &copy
	}
	if observer == nil {
		return GitWorktreeObservation{}, workspace.WorkError(workspace.ErrorWorkGitObservation, "Git observer unavailable", nil)
	}
	return observer.ObserveWorktree(path)
}

func ValidateTaskJournalCandidate(d Dependencies, b TaskJournalBasis, oid, tree string) error {
	projects, repos, err := d.Projects.Snapshot(b.Workspace.Root)
	if err != nil {
		return err
	}
	_, repo, err := projectAndRepo(workspace.ProjectSnapshot{Projects: projects, Repos: repos}, b.Task.ProjectID, b.Task.RepoID)
	if err != nil {
		return err
	}
	g, ok := d.WorkGit.(TaskContentGit)
	if !ok {
		return workspace.WorkError(workspace.ErrorWorkGitObservation, "candidate Git observer unavailable", nil)
	}
	actual, err := g.ObserveContentCommit(repo, oid)
	if err != nil {
		return err
	}
	if actual != tree {
		return workspace.WorkError(workspace.ErrorWorkIdentityConflict, "candidate commit and tree differ", nil)
	}
	return nil
}
