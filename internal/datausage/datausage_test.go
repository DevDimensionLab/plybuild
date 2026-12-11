package datausage

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func write(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

func byFirst(segments []string) string { return segments[0] }

// A running agent creates and removes files while they are counted: what is
// gone between the listing and its lstat or read is not counted.
func TestWalkSkipsWhatVanishesBelowTheRoot(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "gone"), 3)
	write(t, filepath.Join(root, "a", "kept"), 5)
	write(t, filepath.Join(root, "b", "sub", "x"), 7)
	removed := map[string]bool{}
	visit = func(path string) {
		switch path {
		case filepath.Join(root, "a", "gone"), filepath.Join(root, "b", "sub"):
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			removed[path] = true
		}
	}
	t.Cleanup(func() { visit = func(string) {} })
	counts := map[string]*Count{}
	if err := Walk(root, byFirst, counts); err != nil {
		t.Fatal(err)
	}
	if len(removed) != 2 {
		t.Fatalf("the hook removed %v", removed)
	}
	if want := map[string]*Count{"a": {Bytes: 5, Files: 1}}; !reflect.DeepEqual(counts, want) {
		t.Fatalf("counts %v", counts)
	}
}

func TestWalkFailsOnAnyOtherReadError(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "x"), 1)
	if err := os.Chmod(filepath.Join(root, "a"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "a"), 0o700) })
	if err := Walk(root, byFirst, map[string]*Count{}); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("err %v; want ErrUnreadable", err)
	}
}
