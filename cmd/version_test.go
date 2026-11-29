package cmd

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/buildinfo"
)

func runVersion(t *testing.T, args ...string) string {
	t.Helper()
	command := newVersionCommand()
	var out bytes.Buffer
	command.SetOut(&out)
	command.SetArgs(args)
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestVersionShowsTheBuildDateAndCommit(t *testing.T) {
	version, commit, built := buildinfo.Version, buildinfo.SourceCommit, buildinfo.BuiltAt
	t.Cleanup(func() { buildinfo.Version, buildinfo.SourceCommit, buildinfo.BuiltAt = version, commit, built })
	buildinfo.Version, buildinfo.SourceCommit, buildinfo.BuiltAt = "2026.11.29-077f5ee", "077f5ee75284d23c4288efc51f86581a17e1c79d", "2026-11-29T10:15:00Z"
	if got := runVersion(t); got != "2026.11.29-077f5ee\n" {
		t.Fatalf("text %q", got)
	}
	var identity map[string]any
	if err := json.Unmarshal([]byte(runVersion(t, "--format", "json")), &identity); err != nil {
		t.Fatal(err)
	}
	if identity["kind"] != "PlyExecutable@1" || identity["version"] != "2026.11.29-077f5ee" || identity["built_at"] != "2026-11-29T10:15:00Z" ||
		identity["source_commit"] != "077f5ee75284d23c4288efc51f86581a17e1c79d" {
		t.Fatalf("json %v", identity)
	}
}
