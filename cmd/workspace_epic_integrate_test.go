package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
)

func TestEpicIntegratePassesExactInputAndRendersJSON(t *testing.T) {
	var got taskwork.EpicIntegrateInput
	c := newWorkspaceEpicIntegrateCommandWith(func(input taskwork.EpicIntegrateInput) (taskwork.EpicIntegrateResult, error) {
		got = input
		return taskwork.EpicIntegrateResult{EpicID: input.EpicID, Applied: true, Effect: "fast_forwarded"}, nil
	})
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	c.SetArgs([]string{"code-map-d1", "--repo", "ply-code-map", "--target-ref", "refs/heads/main", "--expected-target-oid", a, "--expected-epic-oid", b, "--apply", "--format", "json"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	want := taskwork.EpicIntegrateInput{EpicID: "code-map-d1", RepoID: "ply-code-map", TargetRef: "refs/heads/main", ExpectedTargetOID: a, ExpectedEpicOID: b, Apply: true}
	if got != want || !strings.Contains(out.String(), `"kind": "WorkspaceEpicIntegrate@1"`) {
		t.Fatalf("input %+v output %s", got, out.String())
	}
	called := false
	c = newWorkspaceEpicIntegrateCommandWith(func(taskwork.EpicIntegrateInput) (taskwork.EpicIntegrateResult, error) {
		called = true
		return taskwork.EpicIntegrateResult{}, nil
	})
	c.SetOut(&bytes.Buffer{})
	c.SetErr(&bytes.Buffer{})
	c.SetArgs([]string{"code-map-d1", "--repo", "ply-code-map", "--target-ref", "refs/heads/main", "--expected-target-oid", a})
	if err := c.Execute(); err == nil || called {
		t.Fatal("missing --expected-epic-oid accepted")
	}
}

func TestEpicIntegrateValidatesSquashMessage(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"missing", []string{"--squash"}, "--squash requires a nonblank --message"},
		{"blank", []string{"--squash", "--message", " \t "}, "--squash requires a nonblank --message"},
		{"without squash", []string{"--message", "Epic work"}, "--message requires --squash"},
		{"empty without squash", []string{"--message="}, "--message requires --squash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newWorkspaceEpicIntegrateCommandWith(func(input taskwork.EpicIntegrateInput) (taskwork.EpicIntegrateResult, error) {
				return taskwork.IntegrateEpic(taskwork.Dependencies{}, input)
			})
			c.SetOut(&bytes.Buffer{})
			c.SetErr(&bytes.Buffer{})
			oid := strings.Repeat("a", 40)
			c.SetArgs(append([]string{"work", "--repo", "code", "--target-ref", "refs/heads/main", "--expected-target-oid", oid, "--expected-epic-oid", oid}, tc.args...))
			if err := c.Execute(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}
