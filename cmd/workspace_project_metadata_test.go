package cmd

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func TestWorkspaceProjectMetadataCommandsHaveExplicitEffectsAndJSON(t *testing.T) {
	for _, test := range []struct {
		args      []string
		operation string
		role      workspace.CompanionRole
		repo      workspace.RepoID
		locator   string
		repos     []workspace.RepoID
	}{
		{[]string{"companion", "add", "ply", "--role", "planning", "--path", "/work/planning", "--format", "json"}, workspace.ProjectCompanionAdd, workspace.CompanionPlanning, "", "/work/planning", nil},
		{[]string{"companion", "add", "ply", "--role", "planning", "--path", "/work/planning", "--repo", "ply", "--repo", "ply-code-map"}, workspace.ProjectCompanionAdd, workspace.CompanionPlanning, "", "/work/planning", []workspace.RepoID{"ply", "ply-code-map"}},
		{[]string{"companion", "remove", "ply", "--role", "docs", "--path", "/work/docs", "--format", "json"}, workspace.ProjectCompanionRemove, workspace.CompanionDocs, "", "/work/docs", nil},
		{[]string{"repo-wrapper", "set", "ply", "--repo", "ply", "--wrapper", "/work/ply", "--format", "json"}, workspace.ProjectRepoWrapperSet, "", "ply", "/work/ply", nil},
		{[]string{"repo-wrapper", "clear", "ply", "--repo", "ply", "--format", "json"}, workspace.ProjectRepoWrapperClear, "", "ply", "", nil},
	} {
		calls := 0
		services := workspaceProjectMetadataServices{update: func(input workspace.ProjectMetadataInput) (workspace.ProjectMetadataMutation, error) {
			calls++
			if want := (workspace.ProjectMetadataInput{Operation: test.operation, ProjectID: "ply", Role: test.role, RepoID: test.repo, Locator: test.locator, Repos: test.repos}); !reflect.DeepEqual(input, want) {
				t.Fatalf("input = %#v", input)
			}
			return workspace.ProjectMetadataMutation{ProjectResult: workspace.ProjectResult{Workspace: "/work", Project: workspace.ProjectRecord{ID: "ply", Name: "Ply", Wrapper: "/work/ply", RepoIDs: []workspace.RepoID{"ply"}}}, Changed: true}, nil
		}}
		out, err := executeProjectMetadata(t, services, test.args...)
		if len(test.repos) > 0 {
			if err != nil || out != "Updated Project ply metadata in ply-workspace.json.\n" || calls != 1 {
				t.Fatalf("output %q error %v calls %d", out, err, calls)
			}
			continue
		}
		var decoded map[string]any
		if err != nil || json.Unmarshal([]byte(out), &decoded) != nil || strings.Count(out, "\n") != 1 || decoded["kind"] != workspace.ProjectReadbackKind || decoded["changed"] != true || calls != 1 {
			t.Fatalf("output %q error %v calls %d", out, err, calls)
		}
	}
}

func TestWorkspaceProjectMetadataCommandsRejectInvalidInputBeforeServices(t *testing.T) {
	services := workspaceProjectMetadataServices{update: func(workspace.ProjectMetadataInput) (workspace.ProjectMetadataMutation, error) {
		t.Fatal("invalid input reached metadata service")
		return workspace.ProjectMetadataMutation{}, nil
	}}
	for _, args := range [][]string{
		{"companion", "add", "ply", "--role", "backup", "--path", "/work"},
		{"companion", "add", "ply", "--role", "planning"},
		{"companion", "add", "ply", "--role", "docs", "--path", "/work", "--repo", "ply"},
		{"companion", "add", "ply", "--role", "planning", "--path", "/work", "--repo", "Ply"},
		{"companion", "remove", "ply", "--role", "planning", "--path", "/work", "--repo", "ply"},
		{"companion", "add", "ply", "--role", "planning", "--path", "/work", "--actor", "codex"},
		{"companion", "remove", "ply", "--role", "docs", "--path", "/work", "--expected-revision", "0"},
		{"repo-wrapper", "set", "ply", "--repo", "ply"},
		{"repo-wrapper", "clear", "ply", "--repo", "ply", "--format", "yaml"},
		{"metadata", "show", "ply"},
	} {
		if out, err := executeProjectMetadata(t, services, args...); err == nil || out != "" {
			t.Fatalf("accepted %q: %q %v", args, out, err)
		}
	}
}

func executeProjectMetadata(t *testing.T, services workspaceProjectMetadataServices, args ...string) (string, error) {
	t.Helper()
	command := &cobra.Command{Use: "project", SilenceUsage: true, SilenceErrors: true}
	command.AddCommand(newWorkspaceProjectMetadataCommandsWithServices(services)...)
	var out, errors bytes.Buffer
	command.SetOut(&out)
	command.SetErr(&errors)
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}
