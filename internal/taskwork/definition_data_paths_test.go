package taskwork

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestProjectShowAcceptsUnknownDataPaths(t *testing.T) {
	t.Parallel()
	root, _, d := durableFixture(t)
	want, err := workspace.ShowProject(d.Dependencies, "sample")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, workspace.DefinitionsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(raw), `"wrapper":".",`, `"wrapper":".","data_paths":{"backlog":"data/backlog"},`, 1)
	if updated == string(raw) {
		t.Fatal("fixture definition not changed")
	}
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := workspace.ShowProject(d.Dependencies, "sample")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("show project = %+v, %v; want %+v", got, err, want)
	}
}
