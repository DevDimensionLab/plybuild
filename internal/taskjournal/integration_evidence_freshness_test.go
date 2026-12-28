package taskjournal

import (
	"encoding/json"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func integrationJournalFixture(t *testing.T) (Service, string) {
	t.Helper()
	dest, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command("go", "test", "./internal/taskwork", "-run", "^TestIntegrationEvidenceExportJournalFixture$", "-count=1")
	c.Dir = filepath.Clean("../..")
	c.Env = append(os.Environ(), "PLY_INTEGRATION_JOURNAL_FIXTURE="+dest)
	if b, err := c.CombinedOutput(); err != nil {
		t.Fatalf("synthetic integration fixture: %v: %s", err, b)
	}
	b, err := os.ReadFile(filepath.Join(dest, "fixture.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Root string `json:"root"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(m.Root) })
	source := filepath.Join(dest, "archive")
	err = filepath.WalkDir(source, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(m.Root, rel)
		info, err := e.Info()
		if err != nil {
			return err
		}
		if e.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		if e.Type()&os.ModeSymlink != 0 {
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatal(err)
	}
	d := taskwork.SystemDependencies()
	d.Files = cwdFiles{d.Files, m.Root}
	d.ProjectDataRoot = func(string) (string, error) { return filepath.Join(dest, "data"), nil }
	return New(d), m.Root
}
func corruptJournalEvidenceMode(t *testing.T, root string, directory bool) string {
	t.Helper()
	work := taskWork(t, taskwork.SystemDependencies(), root)
	r, err := taskwork.SystemDependencies().WorkItems.Snapshot(work)
	if err != nil {
		t.Fatal(err)
	}
	sources := taskwork.IntegrationEvidenceSources(work, r)
	if len(sources) == 0 {
		t.Fatal("missing referenced integration fixture")
	}
	path := sources[0].Locator
	mode := fs.FileMode(0600)
	if directory {
		path = filepath.Dir(path)
		mode = 0755
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return sources[0].Locator
}
func assertJournalEvidenceDowngraded(t *testing.T, s Snapshot, path string) {
	t.Helper()
	found := false
	for _, src := range s.Sources {
		if src.Locator == path {
			found = true
			if src.Status == "valid" {
				t.Fatal("invalid managed evidence remains valid")
			}
		}
	}
	if !found {
		t.Fatal("integration object omitted from source provenance")
	}
	if s.Current.Axes["integration"].BasisStatus == "current" {
		t.Fatal("invalid integration evidence remains current")
	}
	if len(s.Events) == 0 {
		t.Fatal("historical events disappeared")
	}
}
func TestIntegrationEvidenceJournalShowFinalFreshness(t *testing.T) {
	for _, directory := range []bool{false, true} {
		name := "object"
		if directory {
			name = "directory"
		}
		t.Run(name, func(t *testing.T) {
			s, root := integrationJournalFixture(t)
			healthy, err := s.Show("task", Options{})
			if err != nil {
				t.Fatal(err)
			}
			if healthy.Current.Axes["integration"].BasisStatus != "current" {
				t.Fatalf("healthy integration not current: %+v", healthy.Current.Axes["integration"])
			}
			path := ""
			s.fault = func(stage string) error {
				if stage == "before_freshness" {
					path = corruptJournalEvidenceMode(t, root, directory)
				}
				return nil
			}
			out, err := s.Show("task", Options{})
			if err != nil {
				t.Fatal(err)
			}
			assertJournalEvidenceDowngraded(t, out, path)
		})
	}
}
func TestIntegrationEvidenceJournalBatchCapturedSnapshot(t *testing.T) {
	for _, directory := range []bool{false, true} {
		name := "object"
		if directory {
			name = "directory"
		}
		t.Run(name, func(t *testing.T) {
			s, root := integrationJournalFixture(t)
			basis, err := taskwork.ReadViewBasis(s.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			in := EventBatchInput{Workspace: basis.Workspace, Projects: basis.Projects, Registries: basis.Registries}
			path := corruptJournalEvidenceMode(t, root, directory)
			batch, err := ReadEventBatch(s.Workspace, in)
			if err != nil {
				t.Fatal(err)
			}
			assertJournalEvidenceFromRegistryRead(t, s, batch.Tasks["task"], path)
		})
	}
}

func TestIntegrationEvidenceJournalBatchFinalFreshness(t *testing.T) {
	for _, directory := range []bool{false, true} {
		name := "object"
		if directory {
			name = "directory"
		}
		t.Run(name, func(t *testing.T) {
			s, root := integrationJournalFixture(t)
			basis, err := taskwork.ReadViewBasis(s.Workspace)
			if err != nil {
				t.Fatal(err)
			}
			in := EventBatchInput{Workspace: basis.Workspace, Projects: basis.Projects, Registries: basis.Registries}
			path := ""
			s.fault = func(stage string) error {
				if stage == "before_freshness" {
					path = corruptJournalEvidenceMode(t, root, directory)
				}
				return nil
			}
			batch, err := s.readEventBatch(in)
			if err != nil {
				t.Fatal(err)
			}
			assertJournalEvidenceFromRegistryRead(t, s, batch.Tasks["task"], path)
			if len(batch.Reasons) != 0 {
				t.Fatalf("batch verified evidence a second time: %+v", batch.Reasons)
			}
		})
	}
}

func assertJournalEvidenceFromRegistryRead(t *testing.T, s Service, snap Snapshot, path string) {
	t.Helper()
	found := false
	for _, src := range snap.Sources {
		if src.Locator == path {
			found = true
			if src.Status != "valid" {
				t.Fatalf("evidence verified by the registry read was read again: %+v", src)
			}
		}
	}
	if !found {
		t.Fatal("integration object omitted from source provenance")
	}
	if _, err := taskwork.ReadViewBasis(s.Workspace); err == nil {
		t.Fatal("next registry read accepted invalid evidence")
	}
}

func TestIntegrationEvidencePartialBatchUsesItsProjectBinding(t *testing.T) {
	s, root := integrationJournalFixture(t)
	otherRepo := filepath.Join(root, "other")
	if err := os.Mkdir(otherRepo, 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", otherRepo, "init", "-b", "main").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if _, err := workspace.AddProject(s.Workspace.Dependencies, workspace.ProjectAddInput{
		ProjectID: "other", Name: "Other", Wrapper: otherRepo, Repos: []workspace.RepoInput{{RepoID: "other", Path: otherRepo}},
	}); err != nil {
		t.Fatal(err)
	}
	basis, err := taskwork.ReadViewBasis(s.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	owner := taskWork(t, s.Workspace, root)
	var included, excluded taskwork.ProjectRegistry
	for _, project := range basis.Registries {
		if project.Work == owner {
			included = project
		} else {
			excluded = project
		}
	}
	if included.Work.Project == "" || excluded.Work.Project != "other" {
		t.Fatalf("fixture must have two project bindings: %+v", basis.Projects.Projects)
	}
	sources := taskwork.IntegrationEvidenceSources(included.Work, included.Registry)
	if len(sources) == 0 {
		t.Fatal("fixture has no managed evidence")
	}
	source := sources[0]

	t.Run("managed evidence cannot cross project bindings", func(t *testing.T) {
		cache := map[sourceKey]sourceRead{}
		for _, work := range []workspace.ProjectWork{included.Work, excluded.Work} {
			snap := Snapshot{Workspace: Workspace{Root: root}, sourceCache: cache, work: work}
			snap.source(source.Kind, source.Locator, &source.SHA256, nil, nil)
			if got, want := snap.Sources[0].Status == "valid", work == included.Work; got != want {
				t.Errorf("managed source accepted for %s: %v, want %v", work.Project, got, want)
			}
		}
	})

	t.Run("uses captured project in both checks", func(t *testing.T) {
		definitions := filepath.Join(root, workspace.DefinitionsFile)
		if err := os.Rename(definitions, definitions+".captured"); err != nil {
			t.Fatal(err)
		}
		batch, err := ReadEventBatch(s.Workspace, EventBatchInput{
			Workspace: basis.Workspace, Projects: basis.Projects, Registries: []taskwork.ProjectRegistry{included},
		})
		if err != nil {
			t.Fatal(err)
		}
		snap, ok := batch.Tasks["task"]
		if !ok || len(batch.Tasks) != 1 {
			t.Fatalf("partial batch Tasks = %d, task present = %v", len(batch.Tasks), ok)
		}
		for _, got := range snap.Sources {
			if got.Locator == source.Locator && got.Kind == source.Kind {
				if got.Status != "valid" {
					t.Fatalf("captured evidence status = %s, want valid", got.Status)
				}
				return
			}
		}
		t.Fatal("managed source missing from partial batch")
	})
}

func TestIntegrationEvidenceCacheKeepsManagedValidation(t *testing.T) {
	s, root := integrationJournalFixture(t)
	work := taskWork(t, s.Workspace, root)
	r, err := s.Workspace.WorkItems.Snapshot(work)
	if err != nil {
		t.Fatal(err)
	}
	path := taskwork.IntegrationEvidenceSources(work, r)[0].Locator
	key := sourceKey{path: path, work: work}
	cache := map[sourceKey]sourceRead{}
	if _, err := cachedSourceHash(cache, root, "artifact", key); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cachedSourceHash(cache, root, taskwork.IntegrationEvidenceSourceKind, key); err == nil {
		t.Fatal("generic cached hash bypassed managed validation")
	}
	if err := os.Chmod(path, 0400); err != nil {
		t.Fatal(err)
	}
	cache = map[sourceKey]sourceRead{}
	if _, err := cachedSourceHash(cache, root, taskwork.IntegrationEvidenceSourceKind, key); err != nil {
		t.Fatal(err)
	}
	if _, err := cachedSourceHash(cache, root, "artifact", key); err != nil {
		t.Fatal(err)
	}
	if cache[key].kind != taskwork.IntegrationEvidenceSourceKind {
		t.Fatal("generic source weakened final managed recheck")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := journalSourceHash(root, cache[key].kind, key); err == nil {
		t.Fatal("final cached-source recheck accepted writable evidence")
	}
}

// taskWork is the work of the Project that owns the fixtures' Task "task".
func taskWork(t *testing.T, d taskwork.Dependencies, root string) workspace.ProjectWork {
	t.Helper()
	work, err := taskwork.LocateTask(d, root, "task")
	if err != nil {
		t.Fatal(err)
	}
	return work
}
