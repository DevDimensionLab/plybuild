package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestInterruptedPublicationLeavesQuestionInventoryReadable(t *testing.T) {
	if path := os.Getenv("PLY_TEST_REPLACE_TARGET"); path != "" {
		c, err := load(path)
		if err != nil {
			t.Fatal(err)
		}
		err = c.replaceWith(c.Before, []byte("replacement"), func(string, string) error {
			p, err := os.FindProcess(os.Getpid())
			if err != nil {
				return err
			}
			if err := p.Kill(); err != nil {
				return err
			}
			select {}
		})
		t.Fatalf("child survived interrupted replacement: %v", err)
	}
	m := fixture(t)
	work, err := workspace.DefinedProjectWork(m.root, "one")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(work.HumanInput(), "questions")
	// The existing inode is a pending publication that the inventory already ignores.
	path := filepath.Join(dir, ".publish-original")
	writeFixture(t, path, "original", 0600)
	cmd := exec.Command(os.Args[0], "-test.run=^TestInterruptedPublicationLeavesQuestionInventoryReadable$")
	cmd.Env = append(os.Environ(), "PLY_TEST_REPLACE_TARGET="+path)
	out, err := cmd.CombinedOutput()
	if e, ok := err.(*exec.ExitError); !ok || e.ExitCode() != -1 {
		t.Fatalf("child was not killed: %s %v", out, err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 2 {
		t.Fatalf("interrupted temporary file missing: %v %v", files, err)
	}
	original, err := os.ReadFile(path)
	if err != nil || string(original) != "original" {
		t.Fatalf("original: %s %v", original, err)
	}
	if _, err := humaninput.PublicationQuestion(work, "review/example"); err != nil {
		t.Fatal(err)
	}
	if ids, err := questionIDs(work); err != nil || len(ids) != 0 {
		t.Fatalf("conversion inventory: %v %v", ids, err)
	}
}

func TestRestoreCommandContinuesPastChangedFileAndIsRepeatable(t *testing.T) {
	m := fixture(t)
	work, err := workspace.DefinedProjectWork(m.root, "one")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{work.Registry(), filepath.Join(work.Archive(), "one.yaml"), workspace.MarkerPath(m.root)} {
		if path != workspace.MarkerPath(m.root) {
			writeFixture(t, path, "original", 0640)
		}
		c, err := load(path)
		if err != nil {
			t.Fatal(err)
		}
		c.After = []byte("converted")
		m.files = append(m.files, c)
	}
	dir, err := m.backup(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range m.files {
		if err := c.replace(c.Before, c.After); err != nil {
			t.Fatal(err)
		}
	}
	changed := m.files[0]
	writeFixture(t, changed.Path, "later change", changed.Mode)
	runRestore := func() ([]byte, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMigrationCLIHelper$")
		cmd.Env = append(os.Environ(), "PLY_TEST_RESTORE_BACKUP="+dir)
		return cmd.CombinedOutput()
	}
	marker := m.files[len(m.files)-1]
	writeFixture(t, marker.Path, "later marker", marker.Mode)
	report, err := runRestore()
	first, second := bytes.Index(report, []byte(marker.Path)), bytes.Index(report, []byte(changed.Path))
	if err == nil || first < 0 || second <= first {
		t.Fatalf("marker and other failed file in restore order: %s %v", report, err)
	}
	writeFixture(t, marker.Path, string(marker.After), marker.Mode)
	out, err := runRestore()
	if err == nil || !strings.Contains(string(out), changed.Path) {
		t.Fatalf("failed files: %s %v", out, err)
	}
	for _, c := range m.files[1:] {
		got, err := load(c.Path)
		if err != nil || !bytes.Equal(got.Before, c.Before) || got.Mode != c.Mode {
			t.Fatalf("restore %s: %s %v", c.Path, got.Before, err)
		}
	}
	got, _ := os.ReadFile(changed.Path)
	if string(got) != "later change" {
		t.Fatal("overwrote later change")
	}
	writeFixture(t, changed.Path, string(changed.After), changed.Mode)
	for i := 0; i < 2; i++ {
		if out, err = runRestore(); err != nil {
			t.Fatalf("retry: %s %v", out, err)
		}
	}
	recipe, err := os.ReadFile(filepath.Join(dir, "GJENOPPRETTING.txt"))
	if err != nil || !bytes.Contains(recipe, []byte("--restore")) {
		t.Fatal("missing restore command")
	}
}

func TestMigrationCLIHelper(t *testing.T) {
	dir := os.Getenv("PLY_TEST_RESTORE_BACKUP")
	if dir == "" {
		return
	}
	os.Args = []string{"workspace-paths", "--restore", dir}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	if err := run(); err != nil {
		t.Fatal(err)
	}
}

func TestInstalledCandidateUsesInstallerReceiptAtCustomDestination(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tools", "ply")
	writeFixture(t, path, "candidate", 0700)
	receipt := func(dest, state, sha string) {
		b, err := json.Marshal(map[string]any{"kind": "PlyInstallReceipt@1", "schema_version": 1, "state": state, "destination": dest, "release": map[string]any{"sha256": sha}})
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, path+".install.json", string(b), 0600)
	}
	sha := "sha256:" + hash([]byte("candidate"))
	receipt(path, "installed", sha)
	got, err := installedCandidate(path)
	if err != nil || got != path {
		t.Fatalf("custom installed binary: %q %v", got, err)
	}
	for _, r := range [][3]string{{path, "pending", sha}, {path, "installed", "wrong"}, {path + "-other", "installed", sha}} {
		receipt(r[0], r[1], r[2])
		if _, err := installedCandidate(path); err == nil {
			t.Fatal("accepted inconsistent receipt", r)
		}
	}
}
