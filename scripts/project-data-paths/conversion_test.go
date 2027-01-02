package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

type storedData struct {
	wrapper, job, copies, session, outside string
	originals                              map[string]string
}

func absoluteData(t *testing.T) storedData {
	wrapper := filepath.Join(t.TempDir(), "wrapper")
	plan := filepath.Join(wrapper, "plan")
	if err := os.MkdirAll(plan, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(plan, "prompt.md"), "sweep")
	d := storedData{wrapper: wrapper, outside: filepath.Join(t.TempDir(), "elsewhere"),
		job:     filepath.Join(wrapper, "data", "loop", "jobs", "sweep.json"),
		copies:  filepath.Join(wrapper, "data", "backlog-measurements", "tokens", "copies.json"),
		session: filepath.Join(wrapper, "data", "backlog-measurements", "tokens", "sessions", "abc.json")}
	d.originals = map[string]string{
		d.job: `{"kind":"PlyLoopJob@1","schema_version":1,"project":"test","id":"sweep","title":"Sweep","enabled":true,"schedule":"0 3 * * *",` +
			`"provider":"claude","provider_args":["--x"],"cwd":"` + plan + `","prompt_file":"prompt.md","max_duration":"1m","future_field":{"kept":true},` +
			`"requested_run_at":null,"created_at":"2027-01-01T00:00:00Z","updated_at":"2027-01-01T00:00:00Z"}` + "\n",
		d.copies: `{"` + wrapper + `/copy":{"path":"` + wrapper + `/copy","items":["a"],"named_since":"2027-01-01T00:00:00Z"},` +
			`"` + d.outside + `":{"path":"` + d.outside + `","items":["b"],"named_since":"2027-01-01T00:00:00Z"}}` + "\n",
		d.session: `{"actor":"codex:x","items":["a"],"tokens":null,"copy":"` + wrapper + `/copy","located":["/home/.codex/s.jsonl"]}` + "\n",
	}
	for path, body := range d.originals {
		writeFile(t, path, body)
	}
	return d
}

func TestConversionStoresPathsInsideTheWrapperRelativeAndKeepsEveryOtherField(t *testing.T) {
	d := absoluteData(t)
	if err := run(d.wrapper, true, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	job := readJSON(t, d.job)
	if job["cwd"] != "plan" || !reflect.DeepEqual(job["future_field"], map[string]any{"kept": true}) || job["title"] != "Sweep" {
		t.Fatalf("job = %v", job)
	}
	store, err := loop.Open("test", projectdata.For("test", d.wrapper))
	if err != nil {
		t.Fatal(err)
	}
	shown, err := store.Show("sweep")
	if err != nil || shown.CWD != filepath.Join(d.wrapper, "plan") {
		t.Fatalf("shown = %+v, %v", shown, err)
	}
	copies := readJSON(t, d.copies)
	inside, ok := copies["copy"].(map[string]any)
	if !ok || inside["path"] != "copy" || len(copies) != 2 {
		t.Fatalf("copies = %v", copies)
	}
	if outside, ok := copies[d.outside].(map[string]any); !ok || outside["path"] != d.outside {
		t.Fatalf("a working copy outside the wrapper changed: %v", copies)
	}
	session := readJSON(t, d.session)
	if session["copy"] != "copy" || !reflect.DeepEqual(session["located"], []any{"/home/.codex/s.jsonl"}) {
		t.Fatalf("session = %v", session)
	}
	changes, err := plan(d.wrapper)
	if err != nil || len(changes) != 0 {
		t.Fatalf("a second conversion plans %d changes, %v", len(changes), err)
	}
}

func TestRestoreGivesBackTheOriginalFiles(t *testing.T) {
	d := absoluteData(t)
	parent := t.TempDir()
	if err := run(d.wrapper, true, parent); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(filepath.Join(parent, "project-data-paths-*"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, %v", backups, err)
	}
	if err := restoreBackup(backups[0]); err != nil {
		t.Fatal(err)
	}
	for path, want := range d.originals {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s after restore = %q, %v", path, got, err)
		}
	}
}

func TestRestoreRefusesWhenAConvertedFileChangedSince(t *testing.T) {
	d := absoluteData(t)
	parent := t.TempDir()
	if err := run(d.wrapper, true, parent); err != nil {
		t.Fatal(err)
	}
	writeFile(t, d.session, `{"copy":"changed"}`+"\n")
	backups, _ := filepath.Glob(filepath.Join(parent, "project-data-paths-*"))
	if err := restoreBackup(backups[0]); err == nil {
		t.Fatal("restore over a changed file succeeded")
	}
	if got := readJSON(t, d.job); got["cwd"] != "plan" {
		t.Fatalf("restore wrote the job although it refused: %v", got)
	}
}

func TestRestoreFinishesAfterAPartialConversion(t *testing.T) {
	d := absoluteData(t)
	parent := t.TempDir()
	if err := run(d.wrapper, true, parent); err != nil {
		t.Fatal(err)
	}
	writeFile(t, d.session, d.originals[d.session])
	backups, _ := filepath.Glob(filepath.Join(parent, "project-data-paths-*"))
	if err := restoreBackup(backups[0]); err != nil {
		t.Fatal(err)
	}
	for path, want := range d.originals {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Fatalf("%s after restore = %q, %v", path, got, err)
		}
	}
}

func TestConversionWritesNothingWhilePlyHoldsAStoreLock(t *testing.T) {
	for _, lock := range []string{"data/loop/locks/.jobs.lock", "data/backlog-measurements/write.lock"} {
		d := absoluteData(t)
		path := filepath.Join(d.wrapper, lock)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		held, err := filelock.Acquire(path, filelock.Options{})
		if err != nil {
			t.Fatal(err)
		}
		if err := run(d.wrapper, true, t.TempDir()); err == nil {
			t.Fatalf("conversion ran while %s was held", lock)
		}
		if err := held.Release(); err != nil {
			t.Fatal(err)
		}
		for file, want := range d.originals {
			if got, _ := os.ReadFile(file); string(got) != want {
				t.Fatalf("%s changed while %s was held", file, lock)
			}
		}
	}
}
