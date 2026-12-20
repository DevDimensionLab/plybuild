package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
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

type integrateFixture struct {
	d                              taskwork.Dependencies
	root, repo, remote, base, head string
	publications                   publication.Store
}

func newIntegrateFixture(t *testing.T) integrateFixture {
	t.Helper()
	d, root := viewFixture(t)
	f := integrateFixture{d: d, root: root, repo: filepath.Join(root, "repo"), remote: filepath.Join(root, "remote.git")}
	loopGit(t, root, "init", "--bare", f.remote)
	loopGit(t, root, "init", "-b", "main", f.repo)
	loopGit(t, f.repo, "config", "user.name", "Fixture")
	loopGit(t, f.repo, "config", "user.email", "fixture@example.invalid")
	loopGit(t, f.repo, "commit", "--allow-empty", "-m", "base")
	f.base = loopGit(t, f.repo, "rev-parse", "HEAD")
	loopGit(t, f.repo, "remote", "add", "origin", f.remote)
	loopGit(t, f.repo, "push", "origin", "refs/heads/main")
	project, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "project", Name: "Project", Wrapper: root, Repos: []workspace.RepoInput{{RepoID: "repo", Path: f.repo}}})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Project.Data().Publications()
	if err != nil {
		t.Fatal(err)
	}
	f.publications = publication.Open(dir)
	loopGit(t, f.repo, "remote", "remove", "origin")
	epic := filepath.Join(root, "epic")
	loopGit(t, f.repo, "worktree", "add", "-b", "epic", epic)
	if _, err := taskwork.AdoptEpic(d, taskwork.EpicAdoptInput{EpicID: "epic", Title: "Epic", ProjectID: "project", RepoID: "repo", Worktree: epic, Ref: "refs/heads/epic", ExpectedOID: f.base}); err != nil {
		t.Fatal(err)
	}
	loopGit(t, epic, "commit", "--allow-empty", "-m", "work")
	f.head = loopGit(t, epic, "rev-parse", "HEAD")
	return f
}

func (f integrateFixture) integrate(t *testing.T, args ...string) (string, error) {
	t.Helper()
	base := []string{"epic", "integrate", "epic", "--repo", "repo", "--target-ref", "refs/heads/main", "--expected-target-oid", f.base, "--expected-epic-oid", f.head}
	return runWorkspaceView(t, f.d, append(base, args...)...)
}

func (f integrateFixture) approval(t *testing.T, change, answer string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := fmt.Sprintf(`{"format_version":2,"title":"Review"%s}`, change)
	if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(manifest), 0600); err != nil {
		t.Fatal(err)
	}
	v, err := f.publications.Publish(publication.Request{Project: "project", Repo: "repo", Agent: "reviewer", Category: "review", Title: "Review", Dir: dir, Entry: "review.json"})
	if err != nil {
		t.Fatal(err)
	}
	d := humaninput.Dependencies{Workspace: f.d}
	q, err := humaninput.AskDraft(d, f.root, humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, ProjectID: "project", PublicationKey: "review/" + strings.ToLower(v.Run),
		ActivityID: "review/epic", ActivityTitle: "Epic review", Provider: "codex", OriginCWD: f.repo, Text: "Integrate the change?", Reason: "Review this delivery.",
		AnswerKind: humaninput.AnswerChoice, Options: []humaninput.Option{{ID: "godta", Label: "Godta", Consequence: "Integrate."}, {ID: "avvis", Label: "Avvis", Consequence: "Keep the branch."}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if answer != "" {
		p, err := humaninput.PreviewAnswer(d, f.root, q.QuestionID, "request-review", humaninput.AnswerValue{AnswerKind: humaninput.AnswerChoice, OptionID: &answer})
		if err != nil {
			t.Fatal(err)
		}
		if status, err := humaninput.Apply(d, f.root, p.Request); err != nil || status.State != humaninput.StatusRecorded {
			t.Fatalf("answer: %+v, %v", status, err)
		}
	}
	return q.QuestionID
}

func TestEpicIntegrationChecksApproval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, answer, changes, failure string }{
		{"approved", "godta", `,"changes":[{"head":7},{"repo":"repo","head":"HEAD"}]`, ""},
		{"rejected", "avvis", `,"changes":[{"repo":"repo","head":"HEAD"}]`, "approval_not_godta"},
		{"unanswered", "", `,"changes":[{"repo":"repo","head":"HEAD"}]`, "approval_missing"},
		{"missing changes", "godta", "", "approval_change_mismatch"},
		{"other head", "godta", `,"changes":[{"repo":"repo","head":"other"}]`, "approval_change_mismatch"},
		{"other repo", "godta", `,"changes":[{"repo":"other","head":"HEAD"}]`, "approval_change_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newIntegrateFixture(t)
			id := f.approval(t, strings.ReplaceAll(tc.changes, "HEAD", f.head), tc.answer)
			flags := []string{"--approval", id}
			preview, err := f.integrate(t, flags...)
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("preview: %v", err)
				}
				_, err = f.integrate(t, append(flags, "--apply", "--push")...)
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("apply: %v", err)
				}
				if loopGit(t, f.repo, "rev-parse", "HEAD") != f.base || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != f.base {
					t.Fatal("refused approval moved target")
				}
				return
			}
			if err != nil || !strings.Contains(preview, id) || loopGit(t, f.repo, "rev-parse", "HEAD") != f.base {
				t.Fatalf("preview: %s %v", preview, err)
			}
			for _, effect := range []string{"fast_forwarded", "already_integrated"} {
				out, err := f.integrate(t, append(flags, "--apply", "--push")...)
				if err != nil || !strings.Contains(out, effect) || loopGit(t, f.repo, "rev-parse", "HEAD") != f.head || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != f.head {
					t.Fatalf("apply: %s %v", out, err)
				}
			}
		})
	}
}

func TestEpicIntegrationPushesExactResult(t *testing.T) {
	t.Parallel()
	for _, squash := range []bool{false, true} {
		t.Run(fmt.Sprintf("squash=%t", squash), func(t *testing.T) {
			t.Parallel()
			f := newIntegrateFixture(t)
			flags := []string{"--apply", "--push", "--format", "json"}
			if squash {
				flags = append(flags, "--squash", "--message", "Delivery")
			}
			for _, want := range []string{"pushed", "already_pushed"} {
				out, err := f.integrate(t, flags...)
				var got struct {
					PushOutcome string `json:"push_outcome"`
					PushedOID   string `json:"pushed_oid"`
				}
				head := loopGit(t, f.repo, "rev-parse", "HEAD")
				if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.PushOutcome != want || got.PushedOID != head || head == f.base || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != head {
					t.Fatalf("push: %s %v", out, err)
				}
			}
		})
	}
}

func TestEpicIntegrationPushRequiresApply(t *testing.T) {
	t.Parallel()
	f := newIntegrateFixture(t)
	if _, err := f.integrate(t, "--push"); err == nil || !strings.Contains(err.Error(), "--push requires --apply") {
		t.Fatal(err)
	}
	if loopGit(t, f.repo, "rev-parse", "HEAD") != f.base || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != f.base {
		t.Fatal("preview moved target")
	}
}

func TestEpicIntegrationRetriesPushAfterRemoteMoved(t *testing.T) {
	t.Parallel()
	f := newIntegrateFixture(t)
	moved := loopGit(t, f.repo, "commit-tree", "HEAD^{tree}", "-p", f.base, "-m", "other")
	loopGit(t, f.repo, "push", f.remote, moved+":refs/heads/main")
	if _, err := f.integrate(t, "--apply", "--push"); err == nil || !strings.Contains(err.Error(), "push_remote_moved") {
		t.Fatal(err)
	}
	if loopGit(t, f.repo, "rev-parse", "HEAD") != f.head || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != moved {
		t.Fatal("wrong local or remote target after rejection")
	}
	loopGit(t, f.remote, "update-ref", "refs/heads/main", f.base, moved)
	out, err := f.integrate(t, "--apply", "--push")
	if err != nil || !strings.Contains(out, "already_integrated") || !strings.Contains(out, "pushed") || !strings.Contains(out, f.head) || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != f.head {
		t.Fatalf("retry: %s %v", out, err)
	}
}

func TestRetiredEpicCannotPushALaterTargetCommit(t *testing.T) {
	t.Parallel()
	f := newIntegrateFixture(t)
	if _, err := f.integrate(t, "--apply"); err != nil {
		t.Fatal(err)
	}
	loopGit(t, f.repo, "commit", "--allow-empty", "-m", "later")
	f.head = loopGit(t, f.repo, "rev-parse", "HEAD")
	if _, err := f.integrate(t, "--apply", "--push"); err == nil {
		t.Fatal("pushed a later target commit as the retired Epic")
	}
	if loopGit(t, f.remote, "rev-parse", "refs/heads/main") != f.base {
		t.Fatal("remote moved")
	}
}
