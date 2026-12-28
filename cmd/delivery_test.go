package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	deliverylist "github.com/devdimensionlab/plybuild/schemas/ply-delivery-list-v1"
)

type deliveryFixture struct {
	d                              taskwork.Dependencies
	root, repo, remote, base, head string
	publications                   publication.Store
	backlog                        backlog.Store
	archive                        backlog.Archive
	queue                          machineQueue
}

func newDeliveryFixture(t *testing.T) deliveryFixture {
	t.Helper()
	d, root := viewFixture(t)
	f := deliveryFixture{d: d, root: root, repo: filepath.Join(root, "repo"), remote: filepath.Join(root, "remote.git")}
	queueDir := filepath.Join(t.TempDir(), "machine-queue")
	f.queue = machineQueue{dir: func() (string, error) { return queueDir, nil }, now: time.Now, actor: func() string { return "planner" }, poll: time.Millisecond}
	loopGit(t, root, "init", "--bare", "-b", "main", f.remote)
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
	dir, err = project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	f.backlog = backlog.Open(dir)
	dir, err = project.Project.Data().BacklogArchive()
	if err != nil {
		t.Fatal(err)
	}
	f.archive = backlog.OpenArchive(dir, root)
	loopGit(t, f.repo, "remote", "remove", "origin")
	epic := filepath.Join(root, "epic")
	loopGit(t, f.repo, "worktree", "add", "-b", "epic", epic)
	if _, err := taskwork.AdoptEpic(d, taskwork.EpicAdoptInput{EpicID: "epic", Title: "Epic", ProjectID: "project", RepoID: "repo", Worktree: epic, Ref: "refs/heads/epic", ExpectedOID: f.base}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(epic, "work.txt"), []byte("work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopGit(t, epic, "add", "work.txt")
	loopGit(t, epic, "commit", "-m", "work")
	f.head = loopGit(t, epic, "rev-parse", "HEAD")
	return f
}

func TestDeliveryAcceptAndRevertUpdateLinkedBacklogItems(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	open, err := f.backlog.Add("Open", "Work delivered by the Epic", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	done, err := f.backlog.Add("Done", "Work already complete", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	done, err = f.backlog.SetStatus(done.ID, backlog.StatusDone)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{open.ID, done.ID}
	if _, err := taskwork.SetEpicBacklogItems(f.d, "epic", ids); err != nil {
		t.Fatal(err)
	}
	check := func(id string, status backlog.Status, commits ...string) {
		t.Helper()
		item, err := f.backlog.Read(id)
		if err != nil || item.Status != status || len(item.Notes) != len(commits) {
			t.Fatalf("backlog item %s: %+v, %v", id, item, err)
		}
		for i, commit := range commits {
			if !strings.Contains(item.Notes[i].Text, commit) || !strings.Contains(item.Notes[i].Text, "Epic epic") {
				t.Fatalf("backlog item %s note %d: %q", id, i, item.Notes[i].Text)
			}
		}
	}

	args := []string{"accept", "epic", "--repo", "repo", "--mandate", "--keep-worktree", "--format", "json"}
	out, err := f.delivery(t, args...)
	var rec delivery.Record
	if err != nil || json.Unmarshal([]byte(out), &rec) != nil || !slices.Equal(rec.BacklogItems, ids) {
		t.Fatalf("accept: %s %v", out, err)
	}
	check(open.ID, backlog.StatusDone, rec.IntegratedOID)
	check(done.ID, backlog.StatusDone)
	if _, err := f.delivery(t, args...); err != nil {
		t.Fatal(err)
	}
	check(open.ID, backlog.StatusDone, rec.IntegratedOID)

	out, err = f.delivery(t, "revert", rec.ID, "--project", "project", "--format", "json")
	var reverted delivery.Record
	if err != nil || json.Unmarshal([]byte(out), &reverted) != nil || reverted.RevertOID == nil {
		t.Fatalf("revert: %s %v", out, err)
	}
	check(open.ID, backlog.StatusOpen, rec.IntegratedOID, *reverted.RevertOID)
	check(done.ID, backlog.StatusDone)
}

func TestDeliveryAcceptAfterKeepingWorktree(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	epic := filepath.Join(f.root, "epic")
	args := []string{"accept", "epic", "--repo", "repo", "--mandate", "--keep-worktree", "--format", "json"}
	first, err := f.delivery(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := f.delivery(t, args...); err != nil || again != first {
		t.Fatalf("accept without new commits: %s, %v; want %s", again, err, first)
	}

	if err := os.WriteFile(filepath.Join(epic, "work.txt"), []byte("follow-up\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopGit(t, epic, "commit", "-am", "follow-up")
	head := loopGit(t, epic, "rev-parse", "HEAD")
	delivered := loopGit(t, f.repo, "rev-parse", "main")
	out, err := f.delivery(t, args...)
	if err == nil || out != "" {
		t.Fatalf("accept of new commit %s: output %q, error %v", head, out, err)
	}
	for _, want := range []string{delivery.ClassState, "Epic epic", delivered, head, "new Epic from refs/heads/main"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should contain %q", err, want)
		}
	}
	if loopGit(t, f.repo, "rev-parse", "main") != delivered || loopGit(t, f.remote, "rev-parse", "main") != delivered {
		t.Fatal("refused delivery moved main")
	}
}

func TestDeliveryAcceptClosesItemAfterLastActiveEpic(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	item, err := f.backlog.Add("Shared work", "Work delivered in two Epics", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	followup := filepath.Join(f.root, "followup")
	loopGit(t, f.repo, "worktree", "add", "-b", "followup", followup)
	if _, err := taskwork.AdoptEpic(f.d, taskwork.EpicAdoptInput{EpicID: "followup", Title: "Follow-up", ProjectID: "project", RepoID: "repo", Worktree: followup, Ref: "refs/heads/followup", ExpectedOID: f.base}); err != nil {
		t.Fatal(err)
	}
	for _, epic := range []taskwork.EpicID{"epic", "followup"} {
		if _, err := taskwork.SetEpicBacklogItems(f.d, epic, []string{item.ID}); err != nil {
			t.Fatal(err)
		}
	}

	accept := func(epic string, flags ...string) string {
		t.Helper()
		args := []string{"accept", epic, "--repo", "repo", "--mandate", "--format", "json"}
		out, err := f.delivery(t, append(args, flags...)...)
		var rec delivery.Record
		if err != nil || json.Unmarshal([]byte(out), &rec) != nil || !slices.Equal(rec.BacklogItems, []string{item.ID}) {
			t.Fatalf("accept %s: %s %v", epic, out, err)
		}
		return rec.IntegratedOID
	}
	check := func(status backlog.Status, phase backlog.PipelinePhase, notes ...string) {
		t.Helper()
		got, err := f.backlog.Read(item.ID)
		if err != nil || got.Status != status || len(got.Notes) != len(notes) {
			t.Fatalf("item after delivery = %+v, %v, want status %s and %d notes", got, err, status, len(notes))
		}
		for i, note := range notes {
			if got.Notes[i].Text != note {
				t.Errorf("note %d = %q, want %q", i, got.Notes[i].Text, note)
			}
		}
		c := newBacklogCommandReading(f.d.Dependencies, pipelineReaders{
			agents: func(workspace.ProjectRecord) (pipelineAgents, error) { return pipelineAgents{}, nil },
			jobs:   func() (machine.Queue, error) { return machine.Queue{}, nil },
		})
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetArgs([]string{"pipeline", "--project", "project", "--format", "json"})
		var pipeline backlog.Pipeline
		if err := c.Execute(); err != nil || json.Unmarshal(out.Bytes(), &pipeline) != nil {
			t.Fatalf("pipeline: %s %v", &out, err)
		}
		if len(pipeline.Items) != 1 || pipeline.Items[0].ID != item.ID || pipeline.Items[0].Phase != phase {
			t.Fatalf("pipeline items = %+v, want %s in %s", pipeline.Items, item.ID, phase)
		}
	}

	first := "Delivered part of this item in Epic epic at commit " + accept("epic", "--keep-worktree") + "."
	check(backlog.StatusOpen, backlog.PipelineDevelopment, first)
	accept("epic", "--keep-worktree")
	check(backlog.StatusOpen, backlog.PipelineDevelopment, first)

	loopGit(t, followup, "merge", "--ff-only", "main")
	if err := os.WriteFile(filepath.Join(followup, "followup.txt"), []byte("follow-up\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopGit(t, followup, "add", "followup.txt")
	loopGit(t, followup, "commit", "-m", "follow-up")
	second := "Delivered in Epic followup at commit " + accept("followup") + "."
	check(backlog.StatusDone, backlog.PipelineProd, first, second)
}

func TestDeliveryAcceptAfterRetiringWorktree(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	args := []string{"accept", "epic", "--repo", "repo", "--mandate", "--format", "json"}
	first, err := f.delivery(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	if branches := loopGit(t, f.repo, "branch", "--list", "epic"); branches != "" {
		t.Fatalf("Epic branch still exists: %s", branches)
	}
	if again, err := f.delivery(t, args...); err != nil || again != first {
		t.Fatalf("accept after retirement: %s, %v; want %s", again, err, first)
	}
}

func TestDeliveryLeavesArchivedBacklogItemsInTheArchive(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	prior, err := f.backlog.Add("Prior", "Work already complete", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	current, err := f.backlog.Add("Current", "Work delivered by the Epic", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.SetEpicBacklogItems(f.d, "epic", []string{prior.ID, current.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backlog.SetStatus(prior.ID, backlog.StatusDone); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backlog.Archive(prior.ID, f.archive, "work", true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--mandate", "--keep-worktree"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backlog.Archive(current.ID, f.archive, "work", false); err != nil {
		t.Fatal(err)
	}
	c := newDeliveryCommand(f.d, f.queue)
	var out, log bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&log)
	c.SetArgs([]string{"revert", "epic.repo", "--project", "project"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "epic.repo reverted") || !strings.Contains(log.String(), current.ID) || !strings.Contains(log.String(), "archived") || strings.Contains(log.String(), prior.ID) {
		t.Fatalf("revert output %q, stderr %q", out.String(), log.String())
	}
	for _, id := range []string{prior.ID, current.ID} {
		if _, _, err := f.archive.FindItem(id); err != nil {
			t.Fatal(err)
		}
	}
}

func (f deliveryFixture) delivery(t *testing.T, args ...string) (string, error) {
	t.Helper()
	c := newDeliveryCommand(f.d, f.queue)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func (f deliveryFixture) approval(t *testing.T, change, answer string) string {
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

// The real wiring: the godta answer and review package are read from the
// workspace, the Epic is squashed onto main and main is pushed to the remote.
func TestDeliveryAcceptChecksApprovalIntegratesAndPushes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, answer, failure string }{
		{"godta", "godta", ""},
		{"avvis", "avvis", "approval_not_godta"},
		{"unanswered", "", "approval_missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newDeliveryFixture(t)
			id := f.approval(t, fmt.Sprintf(`,"changes":[{"repo":"repo","head":"%s"}]`, f.head), tc.answer)
			out, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--approval", id, "--message", "Deliver", "--keep-worktree", "--format", "json")
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("want %s, got %v", tc.failure, err)
				}
				if loopGit(t, f.repo, "rev-parse", "HEAD") != f.base || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != f.base {
					t.Fatal("refused delivery moved the target")
				}
				return
			}
			var rec struct {
				Status        string `json:"status"`
				Basis         string `json:"basis"`
				QuestionID    string `json:"question_id"`
				IntegratedOID string `json:"integrated_oid"`
			}
			if err != nil || json.Unmarshal([]byte(out), &rec) != nil {
				t.Fatalf("accept: %s %v", out, err)
			}
			head := loopGit(t, f.repo, "rev-parse", "HEAD")
			if rec.Status != "integrated" || rec.Basis != "approval" || rec.QuestionID != id || rec.IntegratedOID != head || loopGit(t, f.repo, "rev-parse", "HEAD^") != f.base || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != head {
				t.Fatalf("record %+v", rec)
			}
			shown, err := runPublication(t, f.root, "show", "--project", "project", "--repo", "repo", "--category", "review", "--agent", "reviewer", "--format", "json")
			var review publication.View
			if err != nil || json.Unmarshal([]byte(shown), &review) != nil || !slices.Equal(review.Deliveries, []string{"epic.repo"}) {
				t.Fatalf("approved review delivery: %s, %v", shown, err)
			}
		})
	}
}

func TestDeliveryAcceptOnACardMergesAMovedTargetIntoTheEpic(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	id := f.approval(t, fmt.Sprintf(`,"changes":[{"repo":"repo","head":"%s"}]`, f.head), "godta")
	if err := os.WriteFile(filepath.Join(f.repo, "other.txt"), []byte("other\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopGit(t, f.repo, "add", "other.txt")
	loopGit(t, f.repo, "commit", "-m", "other")
	loopGit(t, f.repo, "push", f.remote, "main")
	moved := loopGit(t, f.repo, "rev-parse", "HEAD")
	out, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--approval", id, "--message", "Deliver", "--keep-worktree", "--format", "json")
	var rec delivery.Record
	if err != nil || json.Unmarshal([]byte(out), &rec) != nil {
		t.Fatalf("accept: %s %v", out, err)
	}
	merged := loopGit(t, filepath.Join(f.root, "epic"), "rev-parse", "HEAD")
	if rec.ApprovedOID != f.head || rec.CheckedOID != merged || loopGit(t, f.repo, "rev-list", "--parents", "-n", "1", merged) != merged+" "+f.head+" "+moved {
		t.Fatalf("record %+v, Epic at %s", rec, merged)
	}
	head := loopGit(t, f.repo, "rev-parse", "HEAD")
	if rec.IntegratedOID != head || loopGit(t, f.repo, "rev-parse", "HEAD^") != moved || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != head || loopGit(t, f.repo, "ls-tree", "--name-only", "HEAD") != "other.txt\nwork.txt" {
		t.Fatalf("main at %s after %s", head, moved)
	}
}

func TestDeliveryAcceptChecksAnEpicThatWasIntegratedLocallyWithoutCheck(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	head := f.commit(t, "epic", delivery.RecipeFile, fmt.Sprintf(`{"kind":%q,"check":["sh","-c","exit 3"]}`, delivery.RecipeKind))
	if out, err := runWorkspaceView(t, f.d, "epic", "integrate", "epic", "--repo", "repo", "--target-ref", "refs/heads/main", "--expected-target-oid", f.base, "--expected-epic-oid", head, "--squash", "--message", "Integrated locally", "--apply", "--keep-worktree"); err != nil {
		t.Fatalf("integrate: %s %v", out, err)
	}
	if loopGit(t, f.repo, "rev-parse", "main") == f.base {
		t.Fatal("the Epic was not integrated locally")
	}
	_, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--mandate", "--keep-worktree")
	if err == nil || !strings.Contains(err.Error(), delivery.ClassCheckFailed) {
		t.Fatalf("accept of an unchecked local integration: %v", err)
	}
	if loopGit(t, f.remote, "rev-parse", "refs/heads/main") != f.base {
		t.Fatal("an unchecked local integration was pushed")
	}
}

// A revert reaches the remote the delivery was pushed to.
func TestDeliveryRevertPushesToTheRegisteredRemote(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	if _, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--mandate", "--keep-worktree"); err != nil {
		t.Fatal(err)
	}
	delivered := loopGit(t, f.repo, "rev-parse", "HEAD")
	if loopGit(t, f.repo, "log", "-1", "--format=%s") != "Epic" {
		t.Fatal("the squash commit does not default to the Epic title")
	}
	out, err := f.delivery(t, "revert", "epic.repo", "--project", "project", "--format", "json")
	var rec struct {
		Status    string `json:"status"`
		RevertOID string `json:"revert_oid"`
	}
	if err != nil || json.Unmarshal([]byte(out), &rec) != nil {
		t.Fatalf("revert: %s %v", out, err)
	}
	head := loopGit(t, f.repo, "rev-parse", "HEAD")
	if rec.Status != "reverted" || rec.RevertOID != head || loopGit(t, f.repo, "rev-parse", "HEAD^") != delivered || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != head {
		t.Fatalf("record %+v, remote %s", rec, loopGit(t, f.remote, "rev-parse", "refs/heads/main"))
	}
}

// The list output satisfies the schema's types, enums and patterns.
func TestDeliveryListMatchesSchema(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	if _, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--mandate", "--keep-worktree", "--message", "Custom squash message"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.delivery(t, "revert", "epic.repo", "--project", "project"); err != nil {
		t.Fatal(err)
	}
	out, err := f.delivery(t, "list", "--project", "project", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var schema, list any
	if json.Unmarshal(deliverylist.Schema, &schema) != nil || json.Unmarshal([]byte(out), &list) != nil {
		t.Fatalf("decode %s", out)
	}
	root := schema.(map[string]any)
	deliveries := list.(map[string]any)["deliveries"].([]any)
	if len(deliveries) != 1 {
		t.Fatalf("list %s", out)
	}
	rec := deliveries[0].(map[string]any)
	if rec["title"] != "Epic" {
		t.Errorf("title = %v, want Epic", rec["title"])
	}
	if publications, ok := rec["publications"].([]any); !ok || len(publications) != 0 {
		t.Errorf("publications = %v, want empty array", rec["publications"])
	}
	for _, problem := range schemaProblems(root, root, list, "$") {
		t.Error(problem)
	}
}

// schemaProblems checks value against the subset of JSON Schema the delivery
// list uses: $ref, anyOf, type, const, enum, pattern, format date-time,
// required, properties, additionalProperties false and items.
func schemaProblems(root, s map[string]any, value any, at string) []string {
	if ref, ok := s["$ref"].(string); ok {
		s = root["$defs"].(map[string]any)[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
	}
	if anyOf, ok := s["anyOf"].([]any); ok {
		for _, alt := range anyOf {
			if len(schemaProblems(root, alt.(map[string]any), value, at)) == 0 {
				return nil
			}
		}
		return []string{at + ": matches no alternative"}
	}
	var problems []string
	if types, ok := s["type"]; ok {
		names := []any{types}
		if list, ok := types.([]any); ok {
			names = list
		}
		if !slices.ContainsFunc(names, func(name any) bool { return jsonType(value) == name }) {
			return []string{fmt.Sprintf("%s: %s is not %v", at, jsonType(value), types)}
		}
	}
	if c, ok := s["const"]; ok && c != value {
		problems = append(problems, fmt.Sprintf("%s: %v is not %v", at, value, c))
	}
	if enum, ok := s["enum"].([]any); ok && !slices.Contains(enum, value) {
		problems = append(problems, fmt.Sprintf("%s: %v is not in %v", at, value, enum))
	}
	if text, ok := value.(string); ok {
		if pattern, ok := s["pattern"].(string); ok && !regexp.MustCompile(pattern).MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s: %q does not match %s", at, text, pattern))
		}
		if s["format"] == "date-time" {
			if _, err := time.Parse(time.RFC3339, text); err != nil {
				problems = append(problems, fmt.Sprintf("%s: %q is not a date-time", at, text))
			}
		}
	}
	if object, ok := value.(map[string]any); ok {
		properties, _ := s["properties"].(map[string]any)
		for _, name := range s["required"].([]any) {
			if _, ok := object[name.(string)]; !ok {
				problems = append(problems, at+": lacks "+name.(string))
			}
		}
		for name, v := range object {
			p, known := properties[name]
			if !known {
				if s["additionalProperties"] == false {
					problems = append(problems, at+": unknown field "+name)
				}
				continue
			}
			problems = append(problems, schemaProblems(root, p.(map[string]any), v, at+"."+name)...)
		}
	}
	if array, ok := value.([]any); ok {
		if items, ok := s["items"].(map[string]any); ok {
			for i, v := range array {
				problems = append(problems, schemaProblems(root, items, v, fmt.Sprintf("%s[%d]", at, i))...)
			}
		}
	}
	return problems
}

func jsonType(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	case float64:
		if v == float64(int64(v)) {
			return "integer"
		}
		return "number"
	}
	return "unknown"
}

func TestDeliveryAcceptHoldsItemOpenAfterALateNoteFromOutsideTheWork(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	add := func(title string) backlog.Item {
		t.Helper()
		item, err := f.backlog.Add(title, "Epic work", "late-planner")
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	byDelegate, byOther := add("Delegate note"), add("Other note")
	if _, err := taskwork.SetEpicBacklogItems(f.d, "epic", []string{byDelegate.ID, byOther.ID}); err != nil {
		t.Fatal(err)
	}
	state, err := systemAbsoluteStateDirectory()
	if err != nil {
		t.Fatal(err)
	}
	starter := "late-planner"
	delegate := agentregister.Record{Actor: "claude:late-delegate", Name: "late-delegate", Role: "delegate", Project: "project", Cwd: f.root, Provider: "claude", StartedBy: agentregister.StartedByAgent, StartedByAgent: &starter}
	if _, err := agentregister.OpenState(state, time.Now).Put(delegate); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backlog.AddNoteAs(byDelegate.ID, "Found while testing", "late-delegate"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backlog.AddNoteAs(byOther.ID, "A new requirement", "late-other"); err != nil {
		t.Fatal(err)
	}

	out, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--mandate", "--keep-worktree")
	if want := "held open " + byOther.ID + ": note 1 by late-other came after the work started\n"; err != nil || !strings.Contains(out, want) || strings.Contains(out, byDelegate.ID) {
		t.Fatalf("accept output = %q, %v, want the line %q", out, err, want)
	}
	for id, status := range map[string]backlog.Status{byDelegate.ID: backlog.StatusDone, byOther.ID: backlog.StatusOpen} {
		if item, err := f.backlog.Read(id); err != nil || item.Status != status {
			t.Errorf("item %s = %+v, %v, want %s", id, item, err, status)
		}
	}
}

func TestDeliveryAcceptCountsALateNoteFromTheFirstEpicThatNamedTheItem(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	item, err := f.backlog.Add("Shared work", "Work delivered in two Epics", "late-first-planner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.SetEpicBacklogItems(f.d, "epic", []string{item.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backlog.AddNoteAs(item.ID, "A new requirement", "late-first-other"); err != nil {
		t.Fatal(err)
	}
	followup := filepath.Join(f.root, "followup")
	loopGit(t, f.repo, "worktree", "add", "-b", "followup", followup)
	if _, err := taskwork.AdoptEpic(f.d, taskwork.EpicAdoptInput{EpicID: "followup", Title: "Follow-up", ProjectID: "project", RepoID: "repo", Worktree: followup, Ref: "refs/heads/followup", ExpectedOID: f.base}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.SetEpicBacklogItems(f.d, "followup", []string{item.ID}); err != nil {
		t.Fatal(err)
	}
	accept := func(epic string) {
		t.Helper()
		out, err := f.delivery(t, "accept", epic, "--repo", "repo", "--mandate")
		if want := "held open " + item.ID + ": note 1 by late-first-other came after the work started\n"; err != nil || !strings.Contains(out, want) {
			t.Fatalf("accept %s = %q, %v, want the line %q", epic, out, err, want)
		}
	}

	accept("epic")
	loopGit(t, followup, "merge", "--ff-only", "main")
	if err := os.WriteFile(filepath.Join(followup, "followup.txt"), []byte("follow-up\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopGit(t, followup, "add", "followup.txt")
	loopGit(t, followup, "commit", "-m", "follow-up")
	accept("followup")
	if got, err := f.backlog.Read(item.ID); err != nil || got.Status != backlog.StatusOpen {
		t.Fatalf("item = %+v, %v, want open", got, err)
	}
}

func TestDeliveryAcceptClosesAHeldItemAfterItsAgentAssessedItAgain(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	item, err := f.backlog.Add("Held work", "Work continued in a new Epic", "late-reassessing-planner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.SetEpicBacklogItems(f.d, "epic", []string{item.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.backlog.AddNoteAs(item.ID, "A new requirement", "late-reassessing-other"); err != nil {
		t.Fatal(err)
	}
	if out, err := f.delivery(t, "accept", "epic", "--repo", "repo", "--mandate"); err != nil || !strings.Contains(out, "held open "+item.ID) {
		t.Fatalf("first accept = %q, %v, want %s held open", out, err, item.ID)
	}
	if _, err := f.backlog.Assess(item.ID, backlog.Assessment{Outcome: backlog.OutcomeReady, Why: "The new requirement is the next Epic", Agent: "late-reassessing-planner"}); err != nil {
		t.Fatal(err)
	}
	followup := filepath.Join(f.root, "followup")
	loopGit(t, f.repo, "worktree", "add", "-b", "followup", followup, f.base)
	if _, err := taskwork.AdoptEpic(f.d, taskwork.EpicAdoptInput{EpicID: "followup", Title: "Follow-up", ProjectID: "project", RepoID: "repo", Worktree: followup, Ref: "refs/heads/followup", ExpectedOID: f.base}); err != nil {
		t.Fatal(err)
	}
	if _, err := taskwork.SetEpicBacklogItems(f.d, "followup", []string{item.ID}); err != nil {
		t.Fatal(err)
	}
	loopGit(t, followup, "merge", "--ff-only", "main")
	if err := os.WriteFile(filepath.Join(followup, "followup.txt"), []byte("follow-up\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	loopGit(t, followup, "add", "followup.txt")
	loopGit(t, followup, "commit", "-m", "follow-up")

	if out, err := f.delivery(t, "accept", "followup", "--repo", "repo", "--mandate"); err != nil || strings.Contains(out, "held open") {
		t.Fatalf("second accept = %q, %v, want no held item", out, err)
	}
	if got, err := f.backlog.Read(item.ID); err != nil || got.Status != backlog.StatusDone {
		t.Fatalf("item = %+v, %v, want done", got, err)
	}
}
