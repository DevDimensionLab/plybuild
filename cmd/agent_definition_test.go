package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func runAgentDefinition(t *testing.T, args ...string) (string, error) {
	t.Helper()
	c := &cobra.Command{Use: "agent", SilenceErrors: true, SilenceUsage: true}
	c.AddCommand(newAgentDefinitionCommands(workspace.SystemDependencies())...)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func TestAgentDefinitionCommandsPreserveOtherDefinitions(t *testing.T) {
	root := newAssignmentWorkspace(t)
	file := filepath.Join(root, "agent.json")
	raw := `{"name":"planner","role":"planner","repo":"a-app","work":"expert","enabled":true,"read":["next.md"],"prompt":"Continue"}`
	if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runAgentDefinition(t, "define", "--project", "a", "--file", file)
	if err != nil || !strings.Contains(out, "all machines") {
		t.Fatalf("define: %s %v", out, err)
	}
	out, err = runAgentDefinition(t, "definition", "show", "planner", "--project", "a")
	if err != nil || !strings.Contains(out, `"name": "planner"`) {
		t.Fatalf("show: %s %v", out, err)
	}
	if err := os.WriteFile(file, []byte(strings.Replace(raw, `"a-app"`, `"b-app"`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = runAgentDefinition(t, "define", "--project", "a", "--file", file)
	if err == nil || !strings.Contains(err.Error(), "repo") {
		t.Fatalf("wrong repo accepted: %v", err)
	}
	out, err = runAgentDefinition(t, "definition", "list", "--project", "a")
	if err != nil || !strings.Contains(out, `"repo": "a-app"`) {
		t.Fatalf("list: %s %v", out, err)
	}
	if _, err = runAgentDefinition(t, "definition", "remove", "planner", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	_, err = runAgentDefinition(t, "definition", "show", "planner", "--project", "a")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("removed: %v", err)
	}
}

func TestAgentDefinitionsCanBeUsedByNameWithoutProjectFlag(t *testing.T) {
	root := newAssignmentWorkspace(t)
	file := filepath.Join(root, "agent.json")
	if err := os.WriteFile(file, []byte(`{"name":"planner","role":"planner","repo":"a-app","work":"expert","enabled":true,"read":[],"prompt":""}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"define", "--file", file}, {"definition", "show", "planner"}, {"definition", "list"}, {"definition", "remove", "planner"}} {
		out, err := runAgentDefinition(t, args...)
		if err != nil {
			t.Fatalf("%v: %s %v", args, out, err)
		}
	}
}

func TestAgentDefinitionWorkIsALevel(t *testing.T) {
	root := newAssignmentWorkspace(t)
	file := filepath.Join(root, "agent.json")
	for _, work := range []string{"light", "standard", "expert", "develop", "review"} {
		raw := `{"name":"planner","role":"planner","repo":"a-app","work":"` + work + `","enabled":true,"read":[],"prompt":""}`
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := runAgentDefinition(t, "define", "--project", "a", "--file", file)
		if valid := work != "develop" && work != "review"; valid != (err == nil) {
			t.Fatalf("work %s: %v", work, err)
		}
		if err != nil && !strings.Contains(err.Error(), "light, standard or expert") {
			t.Fatalf("work %s: %v", work, err)
		}
	}
}

func TestAgentDefinitionDesignIsSavedShownAndOmittedWhenFalse(t *testing.T) {
	root := newAssignmentWorkspace(t)
	file := filepath.Join(root, "agent.json")
	define := func(design string) {
		t.Helper()
		raw := `{"name":"designer","role":"planner","repo":"a-app","work":"standard","enabled":true,"read":[],"prompt":""` + design + `}`
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if out, err := runAgentDefinition(t, "define", "--project", "a", "--file", file); err != nil {
			t.Fatalf("define: %s %v", out, err)
		}
	}
	define(`,"design":true`)
	for _, args := range [][]string{{"definition", "show", "designer", "--project", "a"}, {"definition", "list", "--project", "a"}} {
		if out, err := runAgentDefinition(t, args...); err != nil || !strings.Contains(out, `"design": true`) {
			t.Fatalf("%v: %s %v", args, out, err)
		}
	}
	stored, err := os.ReadFile(filepath.Join(root, "ply-workspace.json"))
	if err != nil || !strings.Contains(string(stored), `"design": true`) {
		t.Fatalf("stored definitions lack design: %v\n%s", err, stored)
	}
	define("")
	if out, err := runAgentDefinition(t, "definition", "show", "designer", "--project", "a"); err != nil || strings.Contains(out, `"design"`) {
		t.Fatalf("show after design was left out: %s %v", out, err)
	}
}

func TestAgentDefinitionListAndShowAcceptOnlyJSONFormat(t *testing.T) {
	root := newAssignmentWorkspace(t)
	file := filepath.Join(root, "agent.json")
	if err := os.WriteFile(file, []byte(`{"name":"planner","role":"planner","repo":"a-app","work":"expert","enabled":true,"prompt":"Continue"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := runAgentDefinition(t, "define", "--project", "a", "--file", file); err != nil {
		t.Fatalf("define: %s %v", out, err)
	}
	for _, args := range [][]string{{"definition", "show", "planner", "--project", "a"}, {"definition", "list", "--project", "a"}} {
		plain, err := runAgentDefinition(t, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		withFormat, err := runAgentDefinition(t, append(args, "--format", "json")...)
		if err != nil || withFormat != plain {
			t.Fatalf("%v --format json: %q %v, want %q", args, withFormat, err, plain)
		}
		_, err = runAgentDefinition(t, append(args, "--format", "text")...)
		if err == nil || !strings.Contains(err.Error(), "only json") {
			t.Fatalf("%v --format text: %v", args, err)
		}
	}
}

func TestAgentDefinitionListForProjectWithoutDefinitionsIsEmptyList(t *testing.T) {
	newAssignmentWorkspace(t)
	out, err := runAgentDefinition(t, "definition", "list", "--project", "a")
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("list: %q %v", out, err)
	}
}
