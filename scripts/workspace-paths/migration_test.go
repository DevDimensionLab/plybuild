package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/storechange"
	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/testutil"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"gopkg.in/yaml.v3"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

func writeFixture(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) migration {
	t.Helper()
	root := t.TempDir()
	writeFixture(t, workspace.MarkerPath(root), "format_version: 1\nroot: "+root+"\n", 0644)
	writeFixture(t, filepath.Join(root, workspace.DefinitionsFile), `{"format_version":1,"projects":[{"id":"one","name":"One","wrapper":"one","repos":[]},{"id":"two","name":"Two","wrapper":"two","repos":[]}]}`, 0644)
	for _, name := range []string{"one", "two"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(t.TempDir(), "list")
	writeFixture(t, bin, "#!/bin/sh\nprintf '%s\\n' '{\"tasks\":[]}'\n", 0700)
	return migration{root: root, old: bin, candidate: bin, changedTaskState: map[string]bool{}}
}

func TestConversionVerifiesBackupAndRegistryIdentitiesBeforeReleasingLocks(t *testing.T) {
	m := fixture(t)
	works, err := workspace.DefinedWork(m.root)
	if err != nil {
		t.Fatal(err)
	}
	work := works[0]
	raw, err := yaml.Marshal(taskwork.WorkItemRegistry{})
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		Format   int       `yaml:"format_version"`
		Registry yaml.Node `yaml:"registry"`
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	envelope.Format, envelope.Registry = 11, *doc.Content[0]
	raw, err = yaml.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, work.Registry(), string(raw), 0644)
	unlock, err := m.lockStores()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, path := range []string{work.Lock(), works[1].Lock(), filepath.Join(works[1].HumanInput(), "store.lock"), filepath.Join(m.root, workspace.MarkerDirectory, "projects.lock"), filepath.Join(m.root, workspace.MarkerDirectory, "work-ids.lock")} {
		if l, err := filelock.Acquire(path, filelock.Options{Nonblocking: true}); err == nil {
			l.Release()
			t.Fatalf("unlocked: %s", path)
		}
	}
	if err := m.scan(true); err != nil {
		t.Fatal(err)
	}
	if m.files[len(m.files)-1].Path != workspace.MarkerPath(m.root) {
		t.Fatal("marker must be published last")
	}
	if err := m.checkBlockers(); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	if err := m.apply(parent); err != nil {
		t.Fatal(err)
	}
	ids, err := m.afterIDs()
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(ids)
	if !slices.Equal(ids, m.ids) {
		t.Fatalf("identities changed: %v -> %v", m.ids, ids)
	}
	dirs, err := os.ReadDir(parent)
	if err != nil || len(dirs) != 1 {
		t.Fatalf("backup: %v %v", dirs, err)
	}
	dir := filepath.Join(parent, dirs[0].Name())
	raw, err = os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest []saved
	if err := json.Unmarshal(raw, &manifest); err != nil || len(manifest) != len(m.files) {
		t.Fatalf("manifest: %v %v", manifest, err)
	}
	for _, entry := range manifest {
		old, err := load(filepath.Join(dir, entry.File))
		if err != nil || hash(old.Before) != entry.BeforeSHA256 {
			t.Fatalf("backup %s: %v", entry.File, err)
		}
		new, err := load(entry.Path)
		if err != nil || hash(new.Before) != entry.AfterSHA256 || new.Mode != entry.Mode {
			t.Fatalf("converted %s: %v", entry.Path, err)
		}
	}
	recipe, err := os.ReadFile(filepath.Join(dir, "GJENOPPRETTING.txt"))
	if err != nil || !bytes.Contains(recipe, []byte("--rollback")) {
		t.Fatalf("recipe: %v", err)
	}
}

func TestFailedCandidateReadRestoresOldFiles(t *testing.T) {
	m := fixture(t)
	if err := m.scan(true); err != nil {
		t.Fatal(err)
	}
	m.candidate = filepath.Join(t.TempDir(), "reject")
	writeFixture(t, m.candidate, "#!/bin/sh\nexit 2\n", 0700)
	if err := m.apply(t.TempDir()); err == nil || !strings.Contains(err.Error(), "restored original data") {
		t.Fatalf("apply: %v", err)
	}
	for _, c := range m.files {
		got, err := load(c.Path)
		if err != nil || !bytes.Equal(got.Before, c.Before) || got.Mode != c.Mode {
			t.Fatalf("restore %s: %v", c.Path, err)
		}
	}
}

func TestPreparedIntegrationAndChangedLegacyEvidenceBlockConversion(t *testing.T) {
	m := fixture(t)
	w, err := workspace.DefinedProjectWork(m.root, "one")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Create(); err != nil {
		t.Fatal(err)
	}
	store := new(taskwork.TaskContentStorage)
	ref, err := store.Publish(w, taskwork.IntegrationEvidenceSourceKind, []byte("id: intent\nstate: prepared\n"))
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, w.Registry(), "format_version: 11\nregistry:\n  tasks: []\n  integration_results: []\n  integration_intents: ["+ref+"]\n", 0644)
	if err := m.scan(true); err != nil || !strings.Contains(strings.Join(m.blockers, " "), "prepared integration intent") {
		t.Fatalf("prepared intent: %v, %v", m.blockers, err)
	}
	err = filepath.Walk(w.Content(), func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			if err := os.Chmod(path, 0600); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
				return err
			}
			return os.Chmod(path, info.Mode().Perm())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	m.blockers = nil
	if err := m.scan(true); err != nil {
		t.Fatal(err)
	}
	if len(m.blockers) != 1 || strings.Contains(m.blockers[0], "prepared integration") {
		t.Fatal("changed old evidence did not produce its own integrity error", m.blockers)
	}
}

func TestMissingJournalRemainsLockedThroughConversion(t *testing.T) {
	m := fixture(t)
	writeFixture(t, m.old, "#!/bin/sh\nprintf '%s\\n' '{\"tasks\":[{\"task_id\":\"example\",\"project_id\":\"two\"}]}'\n", 0700)
	w, err := workspace.DefinedProjectWork(m.root, "two")
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := m.lockStores()
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	l, err := filelock.Acquire(filepath.Join(taskjournal.JournalDir(w), "example", "append.lock"), filelock.Options{Nonblocking: true})
	if err == nil {
		l.Release()
		t.Fatal("journal writable")
	}
}

func TestPreviewRejectsRegistryTheCandidateCannotRead(t *testing.T) {
	m := fixture(t)
	work, err := workspace.DefinedProjectWork(m.root, "one")
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, work.Registry(), "format_version: 11\nregistry:\n  tasks: []\n  epics: [{id: example}]\n  integration_results: []\n  integration_intents: []\n", 0644)
	if err := m.scan(true); err != nil {
		t.Fatal(err)
	}
	if err := m.checkBlockers(); err == nil {
		t.Fatal("preview accepted unreadable target registry")
	}
	found := false
	for _, id := range m.ids {
		if strings.HasSuffix(id, ".epics[0].id example") {
			found = true
		}
	}
	if !found {
		t.Fatalf("missing Epic: %v", m.ids)
	}
}

func TestUnavailableNativeReferenceDoesNotCountAsResolved(t *testing.T) {
	s := taskjournal.Snapshot{Events: []taskjournal.Event{
		{EventID: "native_present", Origin: "native", Type: "task_state"},
		{EventID: "native_placeholder", Origin: "native", Type: "unavailable_reference"},
	}}
	ids := resolvedNativeEvents(s)
	if !ids["native_present"] || ids["native_placeholder"] {
		t.Fatalf("observed native events: %v", ids)
	}
}

func TestConversionRetainsJournalWhenLegacyReaderReportsRemovedRepository(t *testing.T) {
	for _, tc := range []struct {
		code     string
		retained bool
	}{
		{"workspace_work_project_conflict", true}, {"workspace_work_identity_conflict", false}, {"other_workspace_work_project_conflict", false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			m := fixture(t)
			statement := "#!/bin/sh\nif [ \"$3\" = list ]; then printf '%s\\n' '{\"tasks\":[{\"task_id\":\"legacy\",\"project_id\":\"one\",\"repo_id\":\"removed\"}]}'; else echo 'Error: " + tc.code + ": repository removed is not a member of Project one' >&2; exit 1; fi\n"
			writeFixture(t, m.old, statement, 0700)
			w, err := workspace.DefinedProjectWork(m.root, "one")
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(taskjournal.JournalDir(w), "legacy", "000000001.json")
			writeFixture(t, path, "original legacy bytes\n", 0600)
			if err := m.scan(true); err != nil {
				t.Fatal(err)
			}
			if !tc.retained {
				if err := m.checkBlockers(); err == nil {
					t.Fatal("another error must stop conversion")
				}
				return
			}
			if err := m.checkBlockers(); err != nil {
				t.Fatal(err)
			}
			if err := m.apply(t.TempDir()); err != nil {
				t.Fatal(err)
			}
			got, err := load(path)
			if err != nil || string(got.Before) != "original legacy bytes\n" || got.Mode != 0600 {
				t.Fatalf("retained journal: %v", err)
			}
			m.candidate = filepath.Join(t.TempDir(), "different-reader")
			writeFixture(t, m.candidate, strings.Replace(statement, tc.code, "workspace_work_identity_conflict", 1), 0700)
			if _, err := m.afterIDs(); err == nil {
				t.Fatal("different candidate error for retained journal was accepted")
			}
			m.candidate = m.old
			writeFixture(t, path, "changed after conversion", 0600)
			if _, err := m.afterIDs(); err == nil {
				t.Fatal("changed retained journal was accepted")
			}
		})
	}
}

func TestConversionAndRestoreMarkOnlyProjectsWithHumanInput(t *testing.T) {
	m := fixture(t)
	works, err := workspace.DefinedWork(m.root)
	if err != nil {
		t.Fatal(err)
	}
	id := "hiq_" + strings.Repeat("a", 32)
	item := map[string]any{"workspace": m.root, "question_id": id, "question_sha256": "digest", "scope": map[string]string{"project_id": "one"}}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(works[0].HumanInput(), "questions", id+".json"), string(raw), 0600)
	writeFixture(t, m.old, "#!/bin/sh\nif [ \"$1\" = workflow ]; then cat '"+filepath.Join(m.root, "readback.json")+"'; else echo '{\"tasks\":[]}'; fi\n", 0700)
	writeFixture(t, filepath.Join(m.root, "readback.json"), string(raw), 0600)
	read := func(i int) string {
		t.Helper()
		token, err := storechange.Read(works[i].HumanInput())
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	if err := m.scan(true); err != nil {
		t.Fatal(err)
	}
	if err := m.checkBlockers(); err != nil {
		t.Fatal(err)
	}
	if read(0) != "0" || read(1) != "0" {
		t.Fatal("preview changed marker")
	}
	parent := t.TempDir()
	if err := m.apply(parent); err != nil {
		t.Fatal(err)
	}
	applied := read(0)
	if applied == "0" || read(1) != "0" {
		t.Fatal("conversion did not mark just the changed store")
	}
	backups, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if err := restoreBackup(filepath.Join(parent, backups[0].Name())); err != nil {
		t.Fatal(err)
	}
	if read(0) == applied || read(1) != "0" {
		t.Fatal("restore did not mark just the restored store")
	}
}

func TestConversionKeepsEveryFieldOfAStoredAnswer(t *testing.T) {
	m := fixture(t)
	m.id = "ws_" + strings.Repeat("b", 32)
	works, err := workspace.DefinedWork(m.root)
	if err != nil {
		t.Fatal(err)
	}
	id := "hiq_" + strings.Repeat("c", 32)
	request := humaninput.AnswerRequest{Workspace: m.root, QuestionID: id, QuestionSHA256: "digest", Scope: humaninput.Scope{ProjectID: "one"}, RequestID: "request-1", QueueItems: []string{"20270101-aaaaaaaa"}}
	sha := humaninput.RequestSHA256(request)
	question, err := json.Marshal(map[string]any{"workspace": m.root, "question_id": id, "question_sha256": "digest", "scope": map[string]string{"project_id": "one"}})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(map[string]any{"request": request, "request_sha256": sha, "recorded_at_utc": "2027-01-01T00:00:00Z", "queued_items": []string{"20270101-aaaaaaaa"}})
	if err != nil {
		t.Fatal(err)
	}
	shown, err := json.Marshal(map[string]any{"workspace": m.root, "question_id": id, "question_sha256": "digest", "scope": map[string]string{"project_id": "one"}, "state": "answered", "answer": map[string]any{"request_sha256": sha}})
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(works[0].HumanInput(), "questions", id+".json"), string(question), 0600)
	writeFixture(t, filepath.Join(works[0].HumanInput(), "answers", id+".json"), string(answer), 0600)
	writeFixture(t, filepath.Join(m.root, "readback.json"), string(shown), 0600)
	writeFixture(t, m.old, "#!/bin/sh\ncat '"+filepath.Join(m.root, "readback.json")+"'\n", 0700)
	if err := m.question(works[0], id); err != nil {
		t.Fatal(err)
	}
	var converted map[string]json.RawMessage
	if err := json.Unmarshal(m.files[len(m.files)-1].After, &converted); err != nil {
		t.Fatal(err)
	}
	if string(converted["queued_items"]) != `["20270101-aaaaaaaa"]` || len(converted["evidence_sha256"]) == 0 {
		t.Fatalf("converted answer = %s", m.files[len(m.files)-1].After)
	}
}
