package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func runPublication(t *testing.T, cwd string, args ...string) (string, error) {
	t.Helper()
	return runPublicationWith(t, cwd, noQuestionDisplay, args...)
}

func runPublicationWith(t *testing.T, cwd string, display questionDisplay, args ...string) (string, error) {
	t.Helper()
	command := newPublicationCommandWith(workspace.SystemDependenciesAt(cwd), systemAbsoluteStateDirectory, systemFolderTrustConfig, agentlaunch.Start, systemShareWorkspace, display)
	command.SilenceUsage, command.SilenceErrors = true, true // as RootCmd under ExecuteE
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(args)
	err := command.Execute()
	return stdout.String(), err
}

// producerDir is a finished producer result with a nested file.
func producerDir(t *testing.T, root, name string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(root, "out", name)
	for file, contents := range files {
		path := filepath.Join(dir, filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func publishJSON(t *testing.T, root string, args ...string) publication.View {
	t.Helper()
	out, err := runPublication(t, root, append([]string{"publish", "--project", "a", "--format", "json"}, args...)...)
	if err != nil {
		t.Fatalf("publish %v: %v", args, err)
	}
	var v publication.View
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("publish json %q: %v", out, err)
	}
	return v
}

func listJSON(t *testing.T, cwd string, args ...string) publication.ListResult {
	t.Helper()
	out, err := runPublication(t, cwd, append([]string{"list", "--format", "json"}, args...)...)
	if err != nil {
		t.Fatalf("list %v: %v", args, err)
	}
	var result struct {
		Kind string `json:"kind"`
		publication.ListResult
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Kind != "PlyPublicationList@1" {
		t.Fatalf("list json %q: %v", out, err)
	}
	return result.ListResult
}

func requirePublicationClass(t *testing.T, err error, class string) {
	t.Helper()
	var e *publication.Error
	if !errors.As(err, &e) || e.Class != class {
		t.Fatalf("error %v, want %s", err, class)
	}
}

func addTestPlan(t *testing.T, root string) {
	t.Helper()
	if _, err := runPlan(t, root, planV1Snapshot, "add", "--project", "a", "--actor", "ply-epic", "--reason", "test"); err != nil {
		t.Fatal(err)
	}
}

func TestPublicationPublishReviewCreatesQuestionAndEpicChanges(t *testing.T) {
	registerSession(t, "", "review-publisher")
	f := newDeliveryFixture(t)
	const manifest = `{"format_version":2,"title":"Review","details":"details.md"}`
	dir := producerDir(t, f.root, "review", map[string]string{
		"slides.md": "# Review", "details.md": "Details", "review.json": manifest,
	})
	out, err := runPublication(t, f.root, "publish", "--project", "project", "--repo", "repo",
		"--category", "review", "--epic", "epic", "--dir", dir, "--entry", "slides.md", "--title", "Review",
		"--activity-id", "review", "--activity-title", "Review", "--text", "Godta endringen?", "--reason", "Godkjenning av Epic.",
		"--format", "json")
	var published struct {
		publication.View
		QuestionID string `json:"question_id"`
	}
	if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
		t.Fatalf("publish review: %s, %v", out, err)
	}
	q, err := humaninput.Show(humaninput.SystemDependencies(), f.root, published.QuestionID)
	if err != nil {
		t.Fatal(err)
	}
	key := "review/" + strings.ToLower(published.Run)
	if q.PublicationKey != key || q.Scope.ProjectID != "project" || q.Scope.RepoID == nil || *q.Scope.RepoID != "repo" ||
		q.Text != "Godta endringen?" || len(q.Options) != 3 || q.Options[0].ID != "godta" ||
		q.Options[0].Label != "Godta (anbefalt)" || q.Options[1].ID != "avvis" || q.Options[2] != humaninput.OtherOption {
		t.Fatalf("question %+v", q)
	}
	stored, err := os.ReadFile(filepath.Join(published.Path, "review.json"))
	if err != nil {
		t.Fatal(err)
	}
	var review struct {
		Details string
		Changes []struct {
			Repo, Branch, Base, Head string
			Files                    int
		}
	}
	if err := json.Unmarshal(stored, &review); err != nil || review.Details != "details.md" || len(review.Changes) != 1 {
		t.Fatalf("stored manifest %s, %v", stored, err)
	}
	if row := review.Changes[0]; row.Repo != "repo" || row.Branch != "refs/heads/epic" ||
		row.Base != f.base || row.Head != f.head || row.Files != 1 {
		t.Fatalf("change %+v", row)
	}
	for _, file := range published.Files {
		if file.Name == "review.json" && (file.Size != int64(len(stored)) || file.SHA256 != fmt.Sprintf("%x", sha256.Sum256(stored))) {
			t.Fatalf("manifest metadata %+v", file)
		}
	}
	if match, err := f.publications.ReviewHasChange("project", key, "repo", f.head); err != nil || !match {
		t.Fatalf("approval lookup: %t, %v", match, err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "review.json"))
	if err != nil || string(raw) != manifest {
		t.Fatalf("source manifest %s, %v", raw, err)
	}
}

func TestPublicationPublishRejectsReviewArgumentsBeforeStoring(t *testing.T) {
	for _, tc := range []struct {
		name, category, session, detail string
		extra                           []string
	}{
		{"category for epic", "code-map", "", "--category review", []string{"--epic", "epic"}},
		{"category for question", "code-map", "", "--category review", []string{"--text", "Review?"}},
		{"missing session", "review", "", "CODEX_THREAD_ID", []string{"--text", "Review?", "--reason", "Reason", "--activity-id", "review", "--activity-title", "Review"}},
		{"invalid options", "review", "review-publisher", "corresponding", []string{"--text", "Review?", "--reason", "Reason", "--activity-id", "review", "--activity-title", "Review", "--option", "yes"}},
		{"missing epic", "review", "", "not registered", []string{"--epic", "absent"}},
		{"backlog item without a question", "review", "review-publisher",
			"--backlog-item belongs to a question, which requires --activity-id, --activity-title, --text and --reason; to publish without a question, leave out --backlog-item",
			[]string{"--backlog-item", "20261226-a"}},
		{"incomplete question", "review", "review-publisher",
			"--text and --backlog-item belong to a question, which requires --activity-id, --activity-title, --text and --reason; to publish without a question, leave out --text and --backlog-item",
			[]string{"--backlog-item", "20261226-a", "--text", "Review?"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registerSession(t, "", tc.session)
			root := createAssignmentWorkspace(t)
			dir := producerDir(t, root, "review", map[string]string{
				"slides.md": "# Review", "review.json": `{"format_version":2,"title":"Review"}`,
			})
			args := []string{"publish", "--project", "a", "--category", tc.category, "--dir", dir, "--entry", "slides.md", "--title", "Review"}
			out, err := runPublication(t, filepath.Join(root, "a"), append(args, tc.extra...)...)
			if err == nil || !strings.Contains(err.Error(), tc.detail) || out != "" {
				t.Fatalf("publish: %q, %v, want %q", out, err, tc.detail)
			}
			if _, err := os.Stat(filepath.Join(root, "a", "data", "publications")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refusal left a publication store or it cannot be checked: %v", err)
			}
		})
	}
}

func TestPublicationPublishReviewDiffsFromDeliveryBranch(t *testing.T) {
	f := newDeliveryFixture(t)
	input := taskwork.EpicBaseInput{EpicID: "epic", RepoID: "repo"}
	preview, err := taskwork.UpdateEpicBase(f.d, input)
	if err != nil || preview.Confirmation == nil {
		t.Fatalf("preview Epic base update: %+v, %v", preview, err)
	}
	input.Apply, input.Confirmation = true, *preview.Confirmation
	if _, err := taskwork.UpdateEpicBase(f.d, input); err != nil {
		t.Fatal(err)
	}
	// Advance the delivery branch independently so the merge base differs
	// from both the registered Task base and the delivery branch tip.
	loopGit(t, f.repo, "commit", "--allow-empty", "-m", "advance target")
	loopGit(t, f.repo, "push", f.remote, "refs/heads/main")
	dir := producerDir(t, f.root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	out, err := runPublication(t, f.root, "publish", "--project", "project", "--category", "review",
		"--epic", "epic", "--dir", dir, "--entry", "review.json", "--title", "Review", "--format", "json")
	var run publication.View
	if err != nil || json.Unmarshal([]byte(out), &run) != nil {
		t.Fatalf("publish review: %s, %v", out, err)
	}
	stored, err := os.ReadFile(filepath.Join(run.Path, "review.json"))
	if err != nil {
		t.Fatal(err)
	}
	var review struct{ Changes []publication.ReviewChange }
	if err := json.Unmarshal(stored, &review); err != nil {
		t.Fatal(err)
	}
	if len(review.Changes) != 1 || review.Changes[0].Base != f.base ||
		review.Changes[0].Head != f.head || review.Changes[0].Files != 1 {
		t.Fatalf("changes %+v, want base %s, head %s and one changed file", review.Changes, f.base, f.head)
	}
}

func TestPublicationPublishReviewReportsStoredRunAndRecoverableQuestion(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	lock := filepath.Join(hiStoreDirs(t, root)["a"], "store.lock")
	if err := os.MkdirAll(lock, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	const questionText = "Use the owner's \"draft\" containing $HOME?"
	out, err := runPublication(t, origin, "publish", "--project", "a", "--repo", "a-lib", "--category", "review",
		"--dir", dir, "--entry", "review.json", "--title", "Review", "--format", "json",
		"--activity-id", "review", "--activity-title", "Review", "--text", questionText, "--reason", "Choose a draft.",
		"--option", "yes", "--label", "Yes (anbefalt)", "--consequence", "Proceed.",
		"--option", "no", "--label", "No", "--consequence", "Wait.")
	var run struct {
		publication.View
		QuestionID string `json:"question_id"`
	}
	if err == nil || json.Unmarshal([]byte(out), &run) != nil || run.Run == "" || run.QuestionID != "" {
		t.Fatalf("partial publish: %s, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(run.Path, "review.json")); err != nil {
		t.Fatal(err)
	}
	before, recovery, ok := strings.Cut(err.Error(), "\nply workflow input ask ")
	if !ok || !strings.Contains(before, "run "+run.Run+" was stored") {
		t.Fatalf("partial publish error: %v", err)
	}
	if err := os.Rename(lock, lock+"-blocked"); err != nil {
		t.Fatal(err)
	}
	// Let the shell parse the printed command and pass its exact arguments
	// to the in-process CLI. No installed Ply is involved.
	argv, parseErr := exec.Command("sh", "-c", "ply() { printf '%s\\0' \"$@\"; }\nply workflow input ask "+recovery).Output()
	if parseErr != nil {
		t.Fatal(parseErr)
	}
	args := strings.Split(strings.TrimSuffix(string(argv), "\x00"), "\x00")
	if len(args) < 3 || args[0] != "workflow" || args[1] != "input" || args[2] != "ask" {
		t.Fatalf("recovery arguments: %q", args)
	}
	raw, retryErr := hiRun(t, humaninput.SystemDependencies(), args[2:]...)
	var q humaninput.Question
	if retryErr != nil || json.Unmarshal(raw, &q) != nil || q.PublicationKey != publication.ReviewKey(run.Run) ||
		q.Scope.ProjectID != "a" || q.Scope.RepoID == nil || *q.Scope.RepoID != "a-lib" || q.Text != questionText ||
		len(q.Options) != 3 || q.Options[0].ID != "yes" || q.Options[1].ID != "no" || q.Options[2] != humaninput.OtherOption {
		t.Fatalf("recovery: %s, %v", raw, retryErr)
	}
	var inputErr *humaninput.Error
	if !errors.As(err, &inputErr) || inputErr.Code != humaninput.CodeOutcomeUnknown {
		t.Fatalf("partial publish error lost the human-input class: %v", err)
	}
}

// A review published with a question syncs the display of the session that
// asked it.
func TestPublicationPublishReviewQuestionSyncsTheDisplayOfTheAsker(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	var synced []string
	display := func(_ io.Writer, at string, q humaninput.Question) {
		synced = append(synced, at+" "+q.QuestionID+" "+q.Source.Provider+":"+*q.Source.SessionID)
	}
	out, err := runPublicationWith(t, origin, display, "publish", "--project", "a", "--category", "review",
		"--dir", dir, "--entry", "review.json", "--title", "Review", "--format", "json",
		"--activity-id", "review", "--activity-title", "Review", "--text", "Godta?", "--reason", "Saken venter.")
	var published struct {
		QuestionID string `json:"question_id"`
	}
	if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
		t.Fatalf("publish review: %s, %v", out, err)
	}
	if want := []string{root + " " + published.QuestionID + " codex:review-publisher"}; !reflect.DeepEqual(synced, want) {
		t.Fatalf("synced %q, want %q", synced, want)
	}
}

func TestPublicationPublishReviewQuestionCarriesBacklogItems(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependencies(), "a")
	if err != nil {
		t.Fatal(err)
	}
	backlogDir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	item, err := backlog.Open(backlogDir).Add("Review the export", "Waits on the owner", "planner")
	if err != nil {
		t.Fatal(err)
	}
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	args := []string{"publish", "--project", "a", "--repo", "a-lib", "--category", "review",
		"--dir", dir, "--entry", "review.json", "--title", "Review", "--format", "json",
		"--activity-id", "review", "--activity-title", "Review", "--text", "Godta?", "--reason", "Saken venter.",
		"--backlog-item", item.ID}
	out, err := runPublication(t, origin, args...)
	var published struct {
		QuestionID string `json:"question_id"`
	}
	if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
		t.Fatalf("publish review: %s, %v", out, err)
	}
	q, err := humaninput.Show(humaninput.SystemDependencies(), root, published.QuestionID)
	if err != nil || len(q.BacklogItems) != 1 || q.BacklogItems[0] != item.ID {
		t.Fatalf("question backlog items %+v, %v", q.BacklogItems, err)
	}
	recovery := publicationQuestion{root: root, draft: humaninput.QuestionDraft{ProjectID: "a", PublicationKey: q.PublicationKey,
		ActivityID: "review", ActivityTitle: "Review", Text: "Godta?", Reason: "Saken venter.", BacklogItems: q.BacklogItems}}.recoveryCommand()
	if !strings.Contains(recovery, " --backlog-item='"+item.ID+"'") {
		t.Fatalf("recovery command lacks the backlog item: %s", recovery)
	}
	writePublicationDeliveryRecord(t, project, delivery.Record{ID: "finished.a-lib", Status: delivery.StatusIntegrated, Basis: delivery.BasisMandate})
	linked, err := runPublication(t, origin, append(args, "--delivery", "finished.a-lib")...)
	if err != nil || json.Unmarshal([]byte(linked), &published) != nil || published.QuestionID == "" || published.QuestionID == q.QuestionID {
		t.Fatalf("publish review with delivery and question: %s, %v", linked, err)
	}
	runs := listJSON(t, origin, "--project", "a", "--repo", "a-lib", "--all")
	if len(runs.Items) != 2 {
		t.Fatalf("list review runs: %+v", runs.Items)
	}
	for _, run := range runs.Items {
		if !slices.Equal(run.BacklogItems, []string{item.ID}) {
			t.Errorf("list backlog items for %s: %v", run.Run, run.BacklogItems)
		}
		shown, err := runPublication(t, origin, "show", "--project", "a", "--repo", "a-lib", "--category", "review", "--run", run.Run, "--format", "json")
		var review publication.View
		if err != nil || json.Unmarshal([]byte(shown), &review) != nil || !slices.Equal(review.BacklogItems, []string{item.ID}) {
			t.Errorf("show backlog items: %s, %v", shown, err)
		}
	}
}

func writePublicationDeliveryRecord(t *testing.T, project workspace.ProjectRecord, rec delivery.Record) string {
	t.Helper()
	dir, err := project.Data().Deliveries()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	epic, repo, _ := strings.Cut(rec.ID, ".")
	rec.ProjectID, rec.EpicID, rec.RepoID = string(project.ID), epic, repo
	if rec.ApprovedOID == "" {
		rec.ApprovedOID = strings.Repeat("a", 40)
	}
	rec.CheckedOID = rec.ApprovedOID
	record := struct {
		Kind          string `json:"kind"`
		SchemaVersion int    `json:"schema_version"`
		delivery.Record
	}{delivery.RecordKind, 1, rec}
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, rec.ID+".json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPublicationReviewLinksCommitsInSelectedProject(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("GIT_AUTHOR_NAME", "Fixture")
	t.Setenv("GIT_COMMITTER_NAME", "Fixture")
	t.Setenv("GIT_AUTHOR_EMAIL", "fixture@example.invalid")
	t.Setenv("GIT_COMMITTER_EMAIL", "fixture@example.invalid")
	t.Setenv("GIT_AUTHOR_DATE", "2026-12-27T09:00:00Z")
	const committedAt = "2026-12-28T09:00:00+01:00"
	t.Setenv("GIT_COMMITTER_DATE", committedAt)
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	wrapper := filepath.Join(root, "agents")
	repo := filepath.Join(wrapper, "source")
	remote := filepath.Join(root, "upstream.git")
	loopGit(t, root, "init", "--bare", "-b", "trunk", remote)
	loopGit(t, root, "init", "-b", "trunk", repo)
	loopGit(t, repo, "remote", "add", "origin", remote)
	loopGit(t, repo, "commit", "--allow-empty", "-m", "first")
	first := loopGit(t, repo, "rev-parse", "HEAD")
	loopGit(t, repo, "commit", "--allow-empty", "-m", "second")
	loopGit(t, repo, "push", "origin", "trunk")
	project, err := workspace.AddProject(workspace.SystemDependenciesAt(root), workspace.ProjectAddInput{
		ProjectID: "agents", Name: "Agents", Wrapper: wrapper,
		Repos: []workspace.RepoInput{{RepoID: "dot-agents", Path: repo}},
	})
	if err != nil {
		t.Fatal(err)
	}
	loopGit(t, repo, "remote", "remove", "origin")
	loopGit(t, repo, "commit", "--allow-empty", "-m", "local only")
	localOnly := loopGit(t, repo, "rev-parse", "HEAD")
	loopGit(t, repo, "switch", "-c", "main")
	loopGit(t, repo, "commit", "--allow-empty", "-m", "off target")
	offTarget := loopGit(t, repo, "rev-parse", "HEAD")

	backlogDir, err := project.Project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	item, err := backlog.Open(backlogDir).Add("Review", "Review the commits", "planner")
	if err != nil {
		t.Fatal(err)
	}
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	scope := []string{"--project", "agents", "--repo", "dot-agents", "--category", "review", "--format", "json"}
	args := append([]string{"publish", "--dir", dir, "--entry", "review.json", "--title", "Review"}, scope...)
	valid := "dot-agents@" + first[:12]
	for _, tc := range []struct{ link, detail string }{
		{"a-app@" + first, "project agents"},
		{"dot-agents@" + strings.Repeat("0", len(first)), "does not exist"},
		{"dot-agents@" + offTarget, "refs/heads/trunk"},
		{"dot-agents@" + localOnly, "has not been pushed"},
		{"dot-agents@HEAD", "<repo>@<oid>"},
	} {
		_, err := runPublication(t, origin, append(slices.Clone(args), "--commit", valid, "--commit", tc.link)...)
		requirePublicationClass(t, err, publication.ClassInvalidArguments)
		if !strings.Contains(err.Error(), tc.detail) {
			t.Fatalf("link %s: %v, want %q", tc.link, err, tc.detail)
		}
	}
	_, err = runPublication(t, origin, append(slices.Clone(args), "--commit", valid, "--text", "Approve?")...)
	requirePublicationClass(t, err, publication.ClassInvalidArguments)
	if !strings.Contains(err.Error(), "question flags") {
		t.Fatalf("commit link with a question flag: %v", err)
	}
	listArgs := append([]string{"--all"}, scope...)
	if runs := listJSON(t, origin, listArgs...); len(runs.Items) != 0 {
		t.Fatalf("stored a package after rejecting a link: %+v", runs.Items)
	}
	publisher := filepath.Join(root, "publisher")
	loopGit(t, root, "clone", remote, publisher)
	loopGit(t, publisher, "commit", "--allow-empty", "-m", "remote only")
	remoteOnly := loopGit(t, publisher, "rev-parse", "HEAD")
	loopGit(t, publisher, "commit", "--allow-empty", "-m", "remote tip")
	loopGit(t, publisher, "push", "origin", "trunk")
	out, err := runPublication(t, origin, append(slices.Clone(args), "--commit", valid, "--commit", "dot-agents@"+remoteOnly, "--backlog-item", item.ID)...)
	if err != nil {
		t.Fatal(err)
	}
	if tip := loopGit(t, repo, "rev-parse", "refs/heads/trunk"); tip != localOnly {
		t.Fatalf("local trunk moved to %s, want %s", tip, localOnly)
	}
	type commitLink struct {
		Repo        string `json:"repo"`
		OID         string `json:"oid"`
		CommittedAt string `json:"committed_at"`
	}
	check := func(out string) string {
		t.Helper()
		var got struct {
			Run          string       `json:"run"`
			Commits      []commitLink `json:"commits"`
			BacklogItems []string     `json:"backlog_items"`
			QuestionID   string       `json:"question_id"`
		}
		want := []commitLink{{"dot-agents", first, committedAt}, {"dot-agents", remoteOnly, committedAt}}
		if err := json.Unmarshal([]byte(out), &got); err != nil || got.Run == "" || !slices.Equal(got.Commits, want) ||
			!slices.Equal(got.BacklogItems, []string{item.ID}) || got.QuestionID != "" {
			t.Fatalf("publication link: %s, %v", out, err)
		}
		return got.Run
	}
	run := check(out)
	for range 3 {
		if _, err := runPublication(t, origin, args...); err != nil {
			t.Fatal(err)
		}
	}
	show, err := runPublication(t, origin, append([]string{"show", "--run", run}, scope...)...)
	if err != nil {
		t.Fatal(err)
	}
	check(show)
	list, err := runPublication(t, origin, append([]string{"list"}, listArgs...)...)
	var runs struct {
		Items []json.RawMessage `json:"items"`
	}
	if err != nil || json.Unmarshal([]byte(list), &runs) != nil || len(runs.Items) != 3 {
		t.Fatalf("list after cleanup: %s, %v", list, err)
	}
	if check(string(runs.Items[2])) != run {
		t.Fatalf("kept the wrong linked run: %s", list)
	}
}

func TestPublicationPublishReviewLinksDeliveriesWithoutQuestion(t *testing.T) {
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	root := createWorkspaceWithQuestionRepos(t)
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"first.a-app", "second.a-lib"}
	installed := "2026-12-28T10:00:00Z"
	for _, id := range ids {
		writePublicationDeliveryRecord(t, project, delivery.Record{
			ID: id, Basis: delivery.BasisMandate, Status: delivery.StatusInstalled, InstalledAt: &installed,
		})
	}
	backlogDir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	items := backlog.Open(backlogDir)
	item, err := items.Add("Delivered review", "Review the delivery", "planner")
	if err != nil {
		t.Fatal(err)
	}
	archive, err := project.Data().BacklogArchive()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := items.SetStatus(item.ID, backlog.StatusDone); err != nil {
		t.Fatal(err)
	}
	if _, err := items.Archive(item.ID, backlog.OpenArchive(archive, project.Wrapper), "work", true); err != nil {
		t.Fatal(err)
	}
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	args := []string{"publish", "--project", "a", "--category", "review", "--dir", dir,
		"--entry", "review.json", "--title", "Review", "--format", "json", "--backlog-item", item.ID}
	_, err = runPublication(t, root, append(args, "--delivery", ids[0], "--delivery", "missing.a-lib")...)
	if e, ok := errors.AsType[*delivery.Error](err); !ok || e.Class != delivery.ClassNotFound {
		t.Fatalf("unknown delivery: %v", err)
	}
	if runs := listJSON(t, root, "--project", "a", "--category", "review", "--all"); len(runs.Items) != 0 {
		t.Fatalf("publication stored despite unknown delivery: %+v", runs.Items)
	}
	args = append(args, "--delivery", ids[0], "--delivery", ids[1])
	out, err := runPublication(t, root, args...)
	if err != nil {
		t.Fatal(err)
	}
	type links struct {
		Run          string   `json:"run"`
		Deliveries   []string `json:"deliveries"`
		BacklogItems []string `json:"backlog_items"`
		QuestionID   string   `json:"question_id"`
	}
	checkLinks := func(out string) links {
		t.Helper()
		var got links
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if got.Run == "" || !reflect.DeepEqual(got.Deliveries, ids) || !reflect.DeepEqual(got.BacklogItems, []string{item.ID}) || got.QuestionID != "" {
			t.Fatalf("publication links: %+v", got)
		}
		return got
	}
	run := checkLinks(out).Run
	show, err := runPublication(t, root, "show", "--project", "a", "--category", "review", "--run", run, "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	checkLinks(show)
	list, err := runPublication(t, root, "list", "--project", "a", "--category", "review", "--all", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var runs struct {
		Items []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(list), &runs); err != nil || len(runs.Items) != 1 {
		t.Fatalf("list: %s, %v", list, err)
	}
	checkLinks(string(runs.Items[0]))
	var deliveryOut bytes.Buffer
	command := newDeliveryListCommand(taskwork.Dependencies{Dependencies: workspace.SystemDependenciesAt(root)})
	command.SetOut(&deliveryOut)
	command.SetArgs([]string{"--project", "a", "--format", "json"})
	if err := command.Execute(); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Deliveries []delivery.Record `json:"deliveries"`
	}
	if err := json.Unmarshal(deliveryOut.Bytes(), &result); err != nil || len(result.Deliveries) != len(ids) {
		t.Fatalf("delivery list: %s, %v", deliveryOut.String(), err)
	}
	for _, rec := range result.Deliveries {
		if rec.PublicationKey == nil || *rec.PublicationKey != publication.ReviewKey(run) ||
			rec.InstalledAt == nil || *rec.InstalledAt != installed || rec.Status != delivery.StatusInstalled {
			t.Fatalf("delivery readback: %+v", rec)
		}
	}
	if _, err := runPublication(t, root, "withdraw", "--project", "a", "--category", "review"); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		publishJSON(t, root, "--category", "review", "--dir", dir, "--entry", "review.json", "--title", "Another review")
	}
	show, err = runPublication(t, root, "show", "--project", "a", "--category", "review", "--run", run, "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	checkLinks(show)
	_, err = runPublication(t, root, args...)
	if e, ok := errors.AsType[*delivery.Error](err); !ok || e.Class != delivery.ClassConflict {
		t.Fatalf("already linked delivery: %v", err)
	}
}

func TestDeliveryListFiltersReposAndFindsExistingReviews(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	backlogDir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	item, err := backlog.Open(backlogDir).Add("Delivered change", "Review the change", "planner")
	if err != nil {
		t.Fatal(err)
	}
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	args := []string{"--repo", "a-app", "--category", "review", "--dir", dir, "--entry", "review.json"}
	synctest.Test(t, func(t *testing.T) {
		base := append([]string{"publish", "--project", "a", "--format", "json"}, args...)
		publishCard := func(title string) publication.View {
			t.Helper()
			out, err := runPublication(t, origin, append(slices.Clone(base), "--title", title, "--backlog-item", item.ID,
				"--activity-id", "review", "--activity-title", title, "--text", "Godta?", "--reason", "Saken venter.")...)
			var view publication.View
			if err != nil || json.Unmarshal([]byte(out), &view) != nil || view.Run == "" {
				t.Fatalf("publish review: %s, %v", out, err)
			}
			return view
		}
		removed := publishCard("Deleted review")
		if err := os.RemoveAll(removed.Path); err != nil {
			t.Fatal(err)
		}
		card := publishCard("Card review")
		approved := publishCard("Approval review")
		approvedKey := publication.ReviewKey(approved.Run)
		writePublicationDeliveryRecord(t, project, delivery.Record{ID: "first.a-app", Status: delivery.StatusIntegrated, BacklogItems: []string{item.ID}, PublicationKey: &approvedKey})
		writePublicationDeliveryRecord(t, project, delivery.Record{ID: "second.a-lib", Status: delivery.StatusIntegrated, BacklogItems: []string{item.ID}})
		writePublicationDeliveryRecord(t, project, delivery.Record{ID: "other.other", Status: delivery.StatusIntegrated})
		direct := publishJSON(t, origin, append(slices.Clone(args), "--title", "Linked review", "--delivery", "second.a-lib")...)
		if _, err := runPublication(t, origin, "withdraw", "--project", "a", "--repo", "a-app", "--category", "review"); err != nil {
			t.Fatal(err)
		}

		var out bytes.Buffer
		cmd := newDeliveryListCommand(taskwork.Dependencies{Dependencies: workspace.SystemDependenciesAt(origin)})
		cmd.SetOut(&out)
		cmd.SetArgs([]string{"--project", "a", "--repo", "a-app", "--repo", "a-lib", "--format", "json"})
		if err := cmd.Execute(); err != nil {
			t.Fatal(err)
		}
		var got struct {
			Deliveries []struct {
				ID           string
				Title        json.RawMessage
				Publications []struct{ Key, Title string }
			}
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || len(got.Deliveries) != 2 {
			t.Fatalf("delivery list: %s, %v", out.String(), err)
		}
		want := map[string]map[string]string{
			"first.a-app":  {approvedKey: "Approval review", publication.ReviewKey(card.Run): "Card review"},
			"second.a-lib": {publication.ReviewKey(direct.Run): "Linked review", publication.ReviewKey(card.Run): "Card review", approvedKey: "Approval review"},
		}
		for _, rec := range got.Deliveries {
			packages := map[string]string{}
			for _, pub := range rec.Publications {
				packages[pub.Key] = pub.Title
			}
			if string(rec.Title) != "null" || len(packages) != len(rec.Publications) || !reflect.DeepEqual(packages, want[rec.ID]) {
				t.Errorf("delivery %s: title %s, reviews %v, want %v", rec.ID, rec.Title, rec.Publications, want[rec.ID])
			}
			delete(want, rec.ID)
		}
	})
}

func TestPublicationRetentionKeepsTheReviewNamedByDeliveryApproval(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	dir := producerDir(t, root, "review", map[string]string{"review.json": `{"format_version":2,"title":"Review"}`})
	args := []string{"--category", "review", "--dir", dir, "--entry", "review.json", "--title", "Review"}
	review := publishJSON(t, root, args...)
	key := publication.ReviewKey(review.Run)
	writePublicationDeliveryRecord(t, project, delivery.Record{ID: "approved.a-lib", Status: delivery.StatusInstalled, Basis: delivery.BasisApproval, PublicationKey: &key})
	pruned := publishJSON(t, root, args...)
	for range 2 {
		publishJSON(t, root, args...)
	}
	if _, err := os.Stat(review.Path); err != nil {
		t.Errorf("approval review was removed: %v", err)
	}
	if _, err := os.Stat(pruned.Path); !os.IsNotExist(err) {
		t.Errorf("ordinary review was retained: %v", err)
	}
}

func TestPublicationPublishReviewChecksDeliveryAndBacklogLinks(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	backlogDir, err := project.Data().Backlog()
	if err != nil {
		t.Fatal(err)
	}
	item, err := backlog.Open(backlogDir).Add("Review", "Check the delivery", "planner")
	if err != nil {
		t.Fatal(err)
	}
	key := "review/already-approved"
	writePublicationDeliveryRecord(t, project, delivery.Record{ID: "finished.a-lib", Status: delivery.StatusIntegrated, Basis: delivery.BasisMandate})
	writePublicationDeliveryRecord(t, project, delivery.Record{ID: "failed.a-lib", Status: delivery.StatusInstallFailed, Basis: delivery.BasisMandate})
	writePublicationDeliveryRecord(t, project, delivery.Record{ID: "approved.a-lib", Status: delivery.StatusInstalled, Basis: delivery.BasisApproval, PublicationKey: &key})
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	args := []string{"publish", "--project", "a", "--category", "review", "--dir", dir, "--entry", "review.json", "--title", "Review"}
	var tooMany []string
	for n := range humaninput.MaxBacklogItems + 1 {
		tooMany = append(tooMany, "--backlog-item", fmt.Sprintf("20261228-%08x", n))
	}
	for _, tc := range []struct {
		name, id, errorText string
		flags               []string
	}{
		{"failed install", "failed.a-lib", "failed installation", nil},
		{"already approved", "approved.a-lib", key, nil},
		{"duplicate item", "finished.a-lib", "unique", []string{"--backlog-item", item.ID, "--backlog-item", item.ID}},
		{"too many items", "finished.a-lib", "at most 32", tooMany},
		{"unknown item", "finished.a-lib", "20261228-deadc0de", []string{"--backlog-item", "20261228-deadc0de"}},
		{"invalid ID", "finished.a-lib", "backlog item IDs", []string{"--backlog-item", "invalid"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := listJSON(t, root, "--project", "a", "--all")
			call := append(slices.Clone(args), "--delivery", tc.id)
			if _, err := runPublication(t, root, append(call, tc.flags...)...); err == nil || !strings.Contains(err.Error(), tc.errorText) {
				t.Errorf("publish error = %v, want %q", err, tc.errorText)
			}
			if runs := listJSON(t, root, "--project", "a", "--all"); len(runs.Items) != len(before.Items) {
				t.Errorf("rejected publication was stored: %+v", runs.Items)
			}
		})
	}
}

func TestPublicationStagesReviewBeforeWaitingForDeliveryLock(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	publications, err := project.Data().Publications()
	if err != nil {
		t.Fatal(err)
	}
	deliveries := writePublicationDeliveryRecord(t, project, delivery.Record{
		ID: "finished.a-lib", Status: delivery.StatusInstallFailed, Basis: delivery.BasisMandate,
	})
	held, err := filelock.Acquire(filepath.Join(deliveries, "a-lib.lock"), filelock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if held != nil {
			_ = held.Release()
		}
	})
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	published := make(chan error, 1)
	go func() {
		_, err := runPublication(t, root, "publish", "--project", "a", "--category", "review",
			"--dir", dir, "--entry", "review.json", "--title", "Review", "--delivery", "finished.a-lib")
		published <- err
	}()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		if staged, err := filepath.Glob(filepath.Join(publications, "_project", "review", ".*.tmp", "publication.json")); err != nil {
			t.Fatal(err)
		} else if len(staged) == 1 {
			break
		}
		select {
		case err := <-published:
			t.Fatalf("publish returned with the delivery lock held: %v", err)
		case <-ticker.C:
		}
	}
	if runs, err := publication.Open(publications).List(publication.Filter{All: true}); err != nil || len(runs.Items) != 0 {
		t.Errorf("publications before release: %+v, %v", runs.Items, err)
	}
	writePublicationDeliveryRecord(t, project, delivery.Record{
		ID: "finished.a-lib", Status: delivery.StatusInstalled, Basis: delivery.BasisMandate,
	})
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	held = nil
	if err := <-published; err != nil {
		t.Fatal(err)
	}
	if runs := listJSON(t, root, "--project", "a", "--all"); len(runs.Items) != 1 || !slices.Equal(runs.Items[0].Deliveries, []string{"finished.a-lib"}) {
		t.Fatalf("published delivery links: %+v", runs.Items)
	}
}

func TestPublicationPublishReviewQuestionWaitsOnThePlan(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	addTestPlan(t, root)
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	out, err := runPublication(t, origin, "publish", "--project", "a", "--repo", "a-lib", "--category", "review",
		"--plan", "PLAN-1", "--dir", dir, "--entry", "review.json", "--title", "Review", "--format", "json",
		"--activity-id", "review", "--activity-title", "Review", "--text", "Godta?", "--reason", "Planen venter.")
	var published struct {
		QuestionID string `json:"question_id"`
	}
	if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
		t.Fatalf("publish review: %s, %v", out, err)
	}
	q, err := humaninput.Show(humaninput.SystemDependencies(), root, published.QuestionID)
	if err != nil || len(q.Plans) != 1 || q.Plans[0] != "PLAN-1" {
		t.Fatalf("question plans %+v, %v", q.Plans, err)
	}
	recovery := publicationQuestion{root: root, draft: humaninput.QuestionDraft{ProjectID: "a", PublicationKey: q.PublicationKey,
		ActivityID: "review", ActivityTitle: "Review", Text: "Godta?", Reason: "Planen venter.", Plans: q.Plans}}.recoveryCommand()
	if !strings.Contains(recovery, " --plan='PLAN-1'") {
		t.Fatalf("recovery command lacks the plan: %s", recovery)
	}
}

func TestPublicationPublishListShowRoundTrip(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	addTestPlan(t, root)
	files := map[string]string{"index.html": "<html>kart</html>", "data/map.json": `{"a":1}`}
	dir := producerDir(t, root, "map", files)
	v := publishJSON(t, root, "--repo", "a-app", "--category", "code-map", "--dir", dir, "--entry", "index.html",
		"--title", "Kodekart", "--source", "d585196", "--plan", "PLAN-1", "--actor", "ply-epic")
	if v.Kind != "PlyPublication@1" || v.Project != "a" || v.Repo != "a-app" || v.Category != "code-map" || v.Plan != "PLAN-1" ||
		v.Title != "Kodekart" || v.Entry != "index.html" || v.Source != "d585196" || v.Actor != "ply-epic" || v.Agent != "" {
		t.Fatalf("metadata %+v", v)
	}
	if want := filepath.Join(root, "a", "data", "publications", "a-app", "code-map", v.Run); v.Path != want {
		t.Fatalf("path %q, want %q", v.Path, want)
	}
	if len(v.Files) != 2 || v.Files[0].Name != "data/map.json" || v.Files[1].Name != "index.html" || v.Files[1].Size != int64(len(files["index.html"])) || len(v.Files[1].SHA256) != 64 {
		t.Fatalf("files %+v", v.Files)
	}
	for name, contents := range files {
		got, err := os.ReadFile(filepath.Join(v.Path, filepath.FromSlash(name)))
		if err != nil || string(got) != contents {
			t.Fatalf("%s: %q %v", name, got, err)
		}
	}
	list := listJSON(t, root, "--project", "a")
	if len(list.Items) != 1 || list.Items[0].Run != v.Run || list.Items[0].Path != v.Path || len(list.Invalid) != 0 {
		t.Fatalf("list %+v", list)
	}
	out, err := runPublication(t, root, "show", "--project", "a", "--repo", "a-app", "--category", "code-map", "--format", "json")
	var shown publication.View
	if err != nil || json.Unmarshal([]byte(out), &shown) != nil || shown.Run != v.Run || shown.Path != v.Path || shown.Files[0].SHA256 != v.Files[0].SHA256 {
		t.Fatalf("show %q %v", out, err)
	}
	if text, err := runPublication(t, root, "show", "--project", "a", "--repo", "a-app", "--category", "code-map", "--run", v.Run); err != nil || !strings.Contains(text, v.Path) {
		t.Fatalf("show text %q %v", text, err)
	}
}

func TestPublicationStoresThePublishersConversation(t *testing.T) {
	root := createAssignmentWorkspace(t)
	directory := registerSession(t, "", "publishing")
	cwd := filepath.Join(root, "a", "app")
	store := agentregister.Open(directory, func() time.Time { return registerNow })
	record := agentRecordForTest(root)
	record.Actor, record.Provider, record.Name, record.Role = "codex:publishing", "codex", "planner", "planner"
	record.Project, record.Repo = "a", "a-app"
	if _, err := store.Put(record); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	herdr := filepath.Join(bin, "herdr")
	script := `#!/bin/sh
[ "$1 $2" = "agent list" ] || exit 1
printf '%s\n' '{"result":{"agents":[{"agent":"codex","agent_session":{"agent":"codex","kind":"id","value":"publishing"},"workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1","terminal_id":"term-w1:p1"}]}}'
`
	if err := os.WriteFile(herdr, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	list := agentListJSON(t, &fakeAgentHerdr{agents: []agentwork.Observation{
		herdrAgent("codex", "publishing", "w1:p1", "w1:t1", cwd),
	}}, root)
	want := list.Agents[0].ConversationID
	if want == "" {
		t.Fatal("fixture has no conversation")
	}
	dir := producerDir(t, root, "review", map[string]string{
		"index.html":  "review",
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	publish := func(category, want string) string {
		t.Helper()
		out, err := runPublication(t, root, "publish", "--project", "a", "--format", "json",
			"--category", category, "--dir", dir, "--entry", "index.html", "--title", "Review",
			"--actor", "display actor", "--agent", "display-agent")
		if err != nil {
			t.Fatal(err)
		}
		var result struct {
			publication.View
			Conversation *string `json:"conversation_id"`
		}
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		if want == "" && result.Conversation != nil || want != "" && (result.Conversation == nil || *result.Conversation != want) {
			t.Errorf("%s conversation_id = %s, want %q", category, out, want)
		}
		raw, err := os.ReadFile(filepath.Join(result.Path, "publication.json"))
		if err != nil {
			t.Fatal(err)
		}
		var metadata map[string]any
		if err := json.Unmarshal(raw, &metadata); err != nil {
			t.Fatal(err)
		}
		got, present := metadata["conversation_id"]
		if want == "" && present || want != "" && got != want {
			t.Errorf("%s stored conversation_id = %v (present %t), want %q", category, got, present, want)
		}
		return result.Run
	}
	run := publish("review", want)
	if err := os.WriteFile(herdr, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	publish("offline", "")
	if err := os.WriteFile(herdr, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Forget(record.Actor); err != nil {
		t.Fatal(err)
	}
	publish("unregistered", "")
	t.Setenv("CODEX_THREAD_ID", "")
	publish("no-session", "")

	out, err := runPublication(t, root, "show", "--project", "a", "--category", "review",
		"--agent", "display-agent", "--run", run, "--format", "json")
	var shown map[string]any
	if err != nil || json.Unmarshal([]byte(out), &shown) != nil || shown["conversation_id"] != want {
		t.Errorf("stored review after publisher left = %q, %v", out, err)
	}
}

func TestPublicationKeepsProjectRepoAndAgentPathsApart(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "flow", map[string]string{"index.html": "flow"})
	repo := publishJSON(t, root, "--repo", "a-app", "--category", "workflow", "--dir", dir, "--entry", "index.html", "--title", "Repo")
	project := publishJSON(t, root, "--category", "workflow", "--dir", dir, "--entry", "index.html", "--title", "Prosjekt")
	agent := publishJSON(t, root, "--category", "workflow", "--agent", "ply-epic", "--dir", dir, "--entry", "index.html", "--title", "Agent")
	publications := filepath.Join(root, "a", "data", "publications")
	if project.Repo != "" || filepath.Dir(project.Path) != filepath.Join(publications, "_project", "workflow") ||
		filepath.Dir(agent.Path) != filepath.Join(publications, "_project", "workflow", "ply-epic") ||
		filepath.Dir(repo.Path) != filepath.Join(publications, "a-app", "workflow") {
		t.Fatalf("paths %s %s %s", repo.Path, project.Path, agent.Path)
	}
	if list := listJSON(t, root, "--project", "a", "--category", "workflow"); len(list.Items) != 3 {
		t.Fatalf("latest per path %+v", list.Items)
	}
	if list := listJSON(t, root, "--project", "a", "--agent", "ply-epic"); len(list.Items) != 1 || list.Items[0].Run != agent.Run {
		t.Fatalf("agent filter %+v", list.Items)
	}
	out, err := runPublication(t, root, "show", "--project", "a", "--category", "workflow", "--format", "json")
	if err != nil || !strings.Contains(out, project.Run) {
		t.Fatalf("project show %q %v", out, err)
	}
}

func TestPublicationListShowsLatestAndAllRuns(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "map", map[string]string{"index.html": "x"})
	first := publishJSON(t, root, "--repo", "a-app", "--category", "code-map", "--dir", dir, "--entry", "index.html", "--title", "1")
	second := publishJSON(t, root, "--repo", "a-app", "--category", "code-map", "--dir", dir, "--entry", "index.html", "--title", "2")
	if first.Run >= second.Run {
		t.Fatalf("runs out of order: %s %s", first.Run, second.Run)
	}
	if list := listJSON(t, root, "--project", "a"); len(list.Items) != 1 || list.Items[0].Run != second.Run {
		t.Fatalf("latest %+v", list.Items)
	}
	if list := listJSON(t, root, "--project", "a", "--all"); len(list.Items) != 2 || list.Items[0].Run != second.Run || list.Items[1].Run != first.Run {
		t.Fatalf("all %+v", list.Items)
	}
}

func TestPublicationRetentionKeepsPlanRuns(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	addTestPlan(t, root)
	dir := producerDir(t, root, "flow", map[string]string{"index.html": "x"})
	args := []string{"--category", "workflow", "--agent", "ply-epic", "--dir", dir, "--entry", "index.html", "--title", "t"}
	planned := publishJSON(t, root, append(args, "--plan", "PLAN-1")...)
	var runs []string
	for i := 0; i < 6; i++ {
		runs = append(runs, publishJSON(t, root, args...).Run)
	}
	all := listJSON(t, root, "--project", "a", "--all")
	if len(all.Items) != 3 {
		t.Fatalf("want 2 runs without plan and 1 with, got %+v", all.Items)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(planned.Path), runs[0])); !os.IsNotExist(err) {
		t.Fatalf("oldest run without plan was kept: %v", err)
	}
	if _, err := os.Stat(planned.Path); err != nil {
		t.Fatalf("plan run removed: %v", err)
	}
	if list := listJSON(t, root, "--project", "a", "--plan", "PLAN-1"); len(list.Items) != 1 || list.Items[0].Run != planned.Run {
		t.Fatalf("plan filter %+v", list.Items)
	}
}

func TestPublicationRetentionKeepsReviewUntilAnswerIsAcknowledged(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	dir := producerDir(t, root, "review", map[string]string{
		"review.json": `{"format_version":2,"title":"Review"}`,
	})
	synctest.Test(t, func(t *testing.T) {
		args := []string{"--category", "review", "--dir", dir, "--entry", "review.json", "--title", "Review"}
		ask := append([]string{"publish", "--project", "a", "--format", "json"}, args...)
		ask = append(ask, "--activity-id", "review", "--activity-title", "Review", "--text", "Godta?", "--reason", "Saken venter.")
		out, err := runPublication(t, origin, ask...)
		var published struct {
			publication.View
			QuestionID string `json:"question_id"`
		}
		if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
			t.Fatalf("publish review: %s, %v", out, err)
		}
		checkRuns := func(state string, want ...string) {
			t.Helper()
			q, err := humaninput.Show(humaninput.SystemDependencies(), root, published.QuestionID)
			if err != nil || q.State != state || q.PublicationKey != publication.ReviewKey(published.Run) {
				t.Fatalf("question: state %q, publication %q, error %v", q.State, q.PublicationKey, err)
			}
			result := listJSON(t, origin, "--project", "a", "--category", "review", "--all")
			var got []string
			for _, item := range result.Items {
				got = append(got, item.Run)
			}
			if !reflect.DeepEqual(got, want) || len(result.Invalid) != 0 {
				t.Fatalf("runs while question is %s: got %v, want %v, invalid %v", state, got, want, result.Invalid)
			}
		}
		second := publishJSON(t, origin, args...)
		third := publishJSON(t, origin, args...)
		checkRuns(humaninput.StateWaiting, third.Run, second.Run, published.Run)

		deps := humaninput.SystemDependencies()
		preview, err := humaninput.PreviewAnswer(deps, root, published.QuestionID, "answer-review", humaninput.AnswerValue{
			AnswerKind: humaninput.AnswerChoice, OptionID: ptrTo("godta"),
		})
		if err != nil {
			t.Fatal(err)
		}
		if status, err := humaninput.Apply(deps, root, preview.Request); err != nil || status.State != humaninput.StatusRecorded {
			t.Fatalf("answer review: %s, %v", status.State, err)
		}
		fourth := publishJSON(t, origin, args...)
		checkRuns(humaninput.StateAnswered, fourth.Run, third.Run, published.Run)

		if _, err := hiRun(t, deps, "acknowledge", published.QuestionID, "--workspace", root); err != nil {
			t.Fatal(err)
		}
		checkRuns(humaninput.StateReceived, fourth.Run, third.Run)
		if _, err := os.Stat(published.Path); !os.IsNotExist(err) {
			t.Fatalf("closed review remains on disk: %v", err)
		}
	})
}

func TestWorkflowInputAskRefusesAPrunedReview(t *testing.T) {
	registerSession(t, "", "review-publisher")
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	dir := producerDir(t, root, "review", map[string]string{"review.json": `{"format_version":2,"title":"Review"}`})
	args := []string{"--category", "review", "--dir", dir, "--entry", "review.json", "--title", "Review"}
	pruned := publishJSON(t, origin, args...)
	for range 2 {
		publishJSON(t, origin, args...)
	}
	if _, err := os.Stat(pruned.Path); !os.IsNotExist(err) {
		t.Fatalf("review to ask about must have been pruned: %v", err)
	}
	key := publication.ReviewKey(pruned.Run)
	draft := humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, PublicationKey: key,
		ProjectID: "a", ActivityID: "review", ActivityTitle: "Review", OriginCWD: origin, Provider: "codex",
		Text: "Which format?", Reason: "Choose a format.", AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{},
	}
	path := filepath.Join(root, "draft.json")
	if err := os.WriteFile(path, mustRaw(t, draft), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := humaninput.SystemDependencies()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"flags", []string{"--project", "a", "--publication", key, "--activity-id", draft.ActivityID, "--activity-title", draft.ActivityTitle, "--text", draft.Text, "--reason", draft.Reason}},
		{"file", []string{"--file", path}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"ask", "--workspace", root}, tc.args...)
			out, err := hiRun(t, deps, args...)
			var refusal humaninput.ErrorResult
			if err == nil || json.Unmarshal(out, &refusal) != nil || refusal.Code != humaninput.CodeNotFound || !strings.Contains(refusal.Detail, key) {
				t.Fatalf("ask for pruned review: %s, %v", out, err)
			}
		})
	}
	cards, err := humaninput.List(deps, root, humaninput.ListQuery{ProjectID: "a"})
	if err != nil || len(cards.Questions) != 0 {
		t.Fatalf("ask for a pruned review created a card: %+v, %v", cards.Questions, err)
	}
}

func TestPublicationRetentionOnReviewQuestionClosure(t *testing.T) {
	registerSession(t, "", "review-publisher")
	for _, tc := range []struct {
		name, verb string
		args       []string
		changes    string
		newer      int
		keep       bool
		sharing    bool
	}{
		{name: "withdraw old review", verb: "withdraw", args: []string{"--reason", "No answer needed"}, newer: 2},
		{name: "continue from answer", verb: "continue", args: []string{"--summary", "Used the answer"}, newer: 2},
		{name: "withdraw latest review", verb: "withdraw", args: []string{"--reason", "No answer needed"}, keep: true},
		{name: "withdraw review being shared", verb: "withdraw", args: []string{"--reason", "No answer needed"}, newer: 2, keep: true, sharing: true},
		{name: "acknowledge delivery approval", verb: "acknowledge", newer: 2, keep: true,
			changes: `,"changes":[{"repo":"a-app","head":"` + strings.Repeat("a", 40) + `"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := createWorkspaceWithQuestionRepos(t)
			origin := filepath.Join(root, "a", "app")
			t.Chdir(origin)
			dir := producerDir(t, root, "review", map[string]string{
				"review.json": `{"format_version":2,"title":"Review"` + tc.changes + `}`,
			})
			synctest.Test(t, func(t *testing.T) {
				args := []string{"--repo", "a-app", "--module", "app/component", "--agent", "plan", "--category", "review", "--dir", dir, "--entry", "review.json", "--title", "Review"}
				ask := append([]string{"publish", "--project", "a", "--format", "json"}, args...)
				ask = append(ask, "--activity-id", "review", "--activity-title", "Review", "--text", "Godta?", "--reason", "Saken venter.")
				out, err := runPublication(t, origin, ask...)
				var published struct {
					publication.View
					QuestionID string `json:"question_id"`
				}
				if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
					t.Fatalf("publish review: %s, %v", out, err)
				}
				for range tc.newer {
					publishJSON(t, origin, args...)
				}
				if tc.sharing {
					project, err := workspace.ResolveDefinedProject(workspace.SystemDependenciesAt(origin), "a")
					if err != nil {
						t.Fatal(err)
					}
					s, err := openProjectPublications(project, root, time.Now)
					if err != nil {
						t.Fatal(err)
					}
					p := publication.Path{Repo: published.Repo, Module: published.Module, Category: published.Category, Agent: published.Agent}
					if _, started, err := s.ReserveShare("a", p, published.Run, "review-publisher"); err != nil || !started {
						t.Fatalf("reserve share: started %t, %v", started, err)
					}
				}
				deps := humaninput.SystemDependencies()
				if tc.verb != "withdraw" {
					preview, err := humaninput.PreviewAnswer(deps, root, published.QuestionID, "answer-review", humaninput.AnswerValue{
						AnswerKind: humaninput.AnswerChoice, OptionID: ptrTo(delivery.ApprovalOptionID),
					})
					if err != nil {
						t.Fatal(err)
					}
					if status, err := humaninput.Apply(deps, root, preview.Request); err != nil || status.State != humaninput.StatusRecorded {
						t.Fatalf("answer review: %s, %v", status.State, err)
					}
				}
				close := append([]string{tc.verb, published.QuestionID, "--workspace", root}, tc.args...)
				for range 2 {
					if _, err := hiRun(t, deps, close...); err != nil {
						t.Fatal(err)
					}
					_, err := os.Stat(published.Path)
					if tc.keep && err != nil || !tc.keep && !os.IsNotExist(err) {
						t.Fatalf("review after %s: stat error %v, want kept %t", tc.verb, err, tc.keep)
					}
				}
			})
		})
	}
}

const donePlanSnapshot = `{"title":"Ferdig","goal":"Mål","scope":"Omfang","owner":"ply-epic","selection":"selected","status":"done",
  "summary":"Levert","next_action":"","steps":[{"id":"s1","title":"Steg","outcome":"Utfall","owner":"ply-epic","status":"done","next_action":""}]}`

// A run of a done plan is pruned like a run without plan; a run whose plan
// cannot be read is kept.
func TestPublicationRetentionPrunesRunsOfDonePlans(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	addTestPlan(t, root) // PLAN-1, active
	addTestPlan(t, root) // PLAN-2, made unreadable below
	dir := producerDir(t, root, "flow", map[string]string{"index.html": "x"})
	args := []string{"--category", "review-like", "--dir", dir, "--entry", "index.html", "--title", "t"}
	done := publishJSON(t, root, append(args, "--plan", "PLAN-1")...)
	unreadable := publishJSON(t, root, append(args, "--plan", "PLAN-2")...)
	if _, err := runPlan(t, root, donePlanSnapshot, "update", "PLAN-1", "--project", "a", "--revision", "1", "--actor", "ply-epic", "--reason", "levert"); err != nil {
		t.Fatal(err)
	}
	plans := filepath.Join(root, "a", "data", "plans")
	if err := os.WriteFile(filepath.Join(plans, "PLAN-2.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	publishJSON(t, root, args...)
	publishJSON(t, root, args...)
	if _, err := os.Stat(done.Path); !os.IsNotExist(err) {
		t.Fatalf("run of a done plan beyond the newest two was kept: %v", err)
	}
	if _, err := os.Stat(unreadable.Path); err != nil {
		t.Fatalf("run of an unreadable plan removed: %v", err)
	}
}

// A publication has no size limit; the earlier 20 MiB refusal is removed.
func TestPublicationStoresMoreThan20MiB(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	large := producerDir(t, root, "large", map[string]string{"index.html": "x"})
	const size = 20<<20 + 1
	if err := os.Truncate(filepath.Join(large, "index.html"), size); err != nil {
		t.Fatal(err)
	}
	v := publishJSON(t, root, "--category", "code-map", "--dir", large, "--entry", "index.html", "--title", "t")
	info, err := os.Stat(filepath.Join(v.Path, "index.html"))
	if err != nil || info.Size() != size {
		t.Fatalf("stored entry %v %v", info, err)
	}
}

func TestPublicationReviewRequiresManifest(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "review", map[string]string{"slides.md": "# Review"})
	out, err := runPublication(t, root, "publish", "--project", "a", "--category", "review",
		"--dir", dir, "--entry", "slides.md", "--title", "Review")
	if err == nil || err.Error() != "publication_invalid_arguments: review.json is required for --category review" || out != "" {
		t.Fatalf("publish output = %q, error = %v", out, err)
	}
}

func TestPublicationRefusesWithoutStoring(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "map", map[string]string{"index.html": "x"})
	linked := producerDir(t, root, "linked", map[string]string{"index.html": "x"})
	if err := os.Symlink(filepath.Join(dir, "index.html"), filepath.Join(linked, "other.html")); err != nil {
		t.Fatal(err)
	}
	reserved := producerDir(t, root, "reserved", map[string]string{"index.html": "x", "publication.json": "{}"})
	base := func(d string) []string {
		return []string{"publish", "--project", "a", "--category", "code-map", "--dir", d, "--entry", "index.html", "--title", "t"}
	}
	for name, c := range map[string]struct {
		args  []string
		class string
	}{
		"unknown repo":     {append(base(dir), "--repo", "b-app"), publication.ClassInvalidArguments},
		"unknown plan":     {append(base(dir), "--plan", "PLAN-9"), publication.ClassInvalidArguments},
		"invalid category": {[]string{"publish", "--project", "a", "--category", "Code_Map", "--dir", dir, "--entry", "index.html", "--title", "t"}, publication.ClassInvalidArguments},
		"invalid agent":    {append(base(dir), "--agent", "Ply Epic"), publication.ClassInvalidArguments},
		"missing entry":    {[]string{"publish", "--project", "a", "--category", "code-map", "--dir", dir, "--entry", "map.html", "--title", "t"}, publication.ClassInvalidArguments},
		"symlink":          {base(linked), publication.ClassInvalidArguments},
		"reserved name":    {base(reserved), publication.ClassInvalidArguments},
		"two line title":   {[]string{"publish", "--project", "a", "--category", "code-map", "--dir", dir, "--entry", "index.html", "--title", "a\nb"}, publication.ClassInvalidArguments},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := runPublication(t, root, c.args...)
			requirePublicationClass(t, err, c.class)
		})
	}
	if list := listJSON(t, root, "--project", "a", "--all"); len(list.Items) != 0 || len(list.Invalid) != 0 {
		t.Fatalf("refusal stored something: %+v", list)
	}
}

func TestPublicationHidesUnfinishedRunsAndOtherProjects(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "map", map[string]string{"index.html": "x"})
	v := publishJSON(t, root, "--repo", "a-app", "--category", "code-map", "--dir", dir, "--entry", "index.html", "--title", "t")
	unfinished := filepath.Join(filepath.Dir(v.Path), ".20991231T000000000Z-00000000.tmp")
	if err := os.MkdirAll(unfinished, 0o755); err != nil {
		t.Fatal(err)
	}
	if list := listJSON(t, root, "--project", "a", "--all"); len(list.Items) != 1 || list.Items[0].Run != v.Run || len(list.Invalid) != 0 {
		t.Fatalf("unfinished run visible: %+v", list)
	}
	if list := listJSON(t, root, "--project", "b", "--all"); len(list.Items) != 0 {
		t.Fatalf("project b sees a: %+v", list.Items)
	}
	_, err := runPublication(t, root, "show", "--project", "b", "--category", "code-map")
	requirePublicationClass(t, err, publication.ClassNotFound)
}

func withdrawJSON(t *testing.T, root string, args ...string) publication.Withdrawal {
	t.Helper()
	out, err := runPublication(t, root, append([]string{"withdraw", "--project", "a", "--format", "json"}, args...)...)
	if err != nil {
		t.Fatalf("withdraw %v: %v", args, err)
	}
	var w publication.Withdrawal
	if err := json.Unmarshal([]byte(out), &w); err != nil || w.Kind != "PlyPublicationWithdrawal@1" {
		t.Fatalf("withdraw json %q: %v", out, err)
	}
	return w
}

func TestPublicationWithdrawHidesThePathUntilANewRun(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "box", map[string]string{"index.html": "x"})
	args := []string{"--repo", "a-app", "--category", "code-health", "--dir", dir, "--entry", "index.html", "--title", "t"}
	first := publishJSON(t, root, args...)
	second := publishJSON(t, root, args...)
	other := publishJSON(t, root, "--category", "code-health", "--dir", dir, "--entry", "index.html", "--title", "prosjekt")
	agent := publishJSON(t, root, "--repo", "a-app", "--category", "code-health", "--agent", "ply-epic", "--dir", dir, "--entry", "index.html", "--title", "agent")

	w := withdrawJSON(t, root, "--repo", "a-app", "--category", "code-health", "--actor", "ply-code-map-plan")
	if w.Through != second.Run || w.Repo != "a-app" || w.Category != "code-health" || w.Agent != "" || w.Actor != "ply-code-map-plan" || w.WithdrawnAt == "" {
		t.Fatalf("withdrawal %+v", w)
	}
	for _, all := range [][]string{nil, {"--all"}} {
		list := listJSON(t, root, append([]string{"--project", "a"}, all...)...)
		if len(list.Items) != 2 || len(list.Invalid) != 0 {
			t.Fatalf("list %v after withdraw %+v", all, list)
		}
		for _, v := range list.Items {
			if v.Run == first.Run || v.Run == second.Run {
				t.Fatalf("withdrawn run listed: %+v", list.Items)
			}
		}
	}
	if list := listJSON(t, root, "--project", "a", "--agent", "ply-epic"); len(list.Items) != 1 || list.Items[0].Run != agent.Run {
		t.Fatalf("agent path withdrawn too: %+v", list.Items)
	}
	if list := listJSON(t, root, "--project", "a", "--repo", "_project"); len(list.Items) != 1 || list.Items[0].Run != other.Run {
		t.Fatalf("project path withdrawn too: %+v", list.Items)
	}
	_, err := runPublication(t, root, "show", "--project", "a", "--repo", "a-app", "--category", "code-health")
	requirePublicationClass(t, err, publication.ClassNotFound)
	if out, err := runPublication(t, root, "show", "--project", "a", "--repo", "a-app", "--category", "code-health", "--run", first.Run); err != nil || !strings.Contains(out, first.Run) {
		t.Fatalf("withdrawn run is no longer readable by ID: %q %v", out, err)
	}
	if _, err := os.Stat(second.Path); err != nil {
		t.Fatalf("withdraw removed a run: %v", err)
	}

	again := withdrawJSON(t, root, "--repo", "a-app", "--category", "code-health")
	if again != w {
		t.Fatalf("second withdraw changed the record: %+v, want %+v", again, w)
	}

	third := publishJSON(t, root, args...)
	if list := listJSON(t, root, "--project", "a", "--repo", "a-app", "--category", "code-health", "--all"); len(list.Items) != 2 {
		t.Fatalf("new run after withdraw: %+v", list.Items)
	} else if list.Items[0].Run != third.Run && list.Items[1].Run != third.Run {
		t.Fatalf("new run hidden: %+v", list.Items)
	}
}

func TestPublicationWithdrawRefusesWithoutRuns(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	_, err := runPublication(t, root, "withdraw", "--project", "a", "--repo", "a-app", "--category", "code-health")
	requirePublicationClass(t, err, publication.ClassNotFound)
	_, err = runPublication(t, root, "withdraw", "--project", "a", "--repo", "b-app", "--category", "code-health")
	requirePublicationClass(t, err, publication.ClassNotFound)
	_, err = runPublication(t, root, "withdraw", "--project", "a", "--category", "Code_Health")
	requirePublicationClass(t, err, publication.ClassInvalidArguments)
}

func TestRemovingARepoWithdrawsItsPublications(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "box", map[string]string{"index.html": "x"})
	publish := func(args ...string) publication.View {
		return publishJSON(t, root, append(args, "--dir", dir, "--entry", "index.html", "--title", "t")...)
	}
	publish("--repo", "a-app", "--category", "code-map")
	publish("--repo", "a-app", "--category", "code-health", "--agent", "ply-epic")
	kept := publish("--repo", "a-lib", "--category", "code-map")
	project := publish("--category", "code-map")
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}

	out, err := runWorkspaceView(t, d, "project", "remove-member", "a", "--repo", "a-app")
	if err != nil || !strings.Contains(out, "\na-app/code-map withdrawn through ") || !strings.Contains(out, "\na-app/code-health/ply-epic withdrawn through ") {
		t.Fatalf("remove-member = %q, %v", out, err)
	}
	list := listJSON(t, root, "--project", "a", "--all")
	if len(list.Items) != 2 || list.Items[0].Run != project.Run || list.Items[1].Run != kept.Run {
		t.Fatalf("publications after the removal = %+v", list.Items)
	}
}

func TestRemovingARepoWhosePublicationCannotBeWithdrawnSaysHowToFinish(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "box", map[string]string{"index.html": "x"})
	v := publishJSON(t, root, "--repo", "a-app", "--category", "code-map", "--dir", dir, "--entry", "index.html", "--title", "t")
	if err := os.Mkdir(filepath.Join(filepath.Dir(v.Path), "withdrawn.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}

	_, err := runWorkspaceView(t, d, "project", "remove-member", "a", "--repo", "a-app")
	if err == nil || !strings.Contains(err.Error(), "ply publication list --project a --repo a-app") || !strings.Contains(err.Error(), "ply publication withdraw --project a --repo a-app --category") {
		t.Fatalf("remove-member with a path that cannot be withdrawn: %v", err)
	}
}

func TestPublicationWithdrawOfARepoTakenOutEarlier(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "box", map[string]string{"index.html": "x"})
	v := publishJSON(t, root, "--repo", "a-lib", "--category", "code-map", "--dir", dir, "--entry", "index.html", "--title", "t")
	withoutLib := strings.Replace(assignmentDefinitions, `, {"id": "a-lib", "path": "a/lib"}`, "", 1)
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), []byte(withoutLib), 0o644); err != nil {
		t.Fatal(err)
	}
	if w := withdrawJSON(t, root, "--repo", "a-lib", "--category", "code-map"); w.Through != v.Run || w.Repo != "a-lib" {
		t.Fatalf("withdrawal %+v", w)
	}
	if list := listJSON(t, root, "--project", "a", "--all"); len(list.Items) != 0 {
		t.Fatalf("publications after the withdrawal = %+v", list.Items)
	}
}

func TestPublicationListReportsAnUnreadableWithdrawal(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "box", map[string]string{"index.html": "x"})
	v := publishJSON(t, root, "--repo", "a-app", "--category", "code-health", "--dir", dir, "--entry", "index.html", "--title", "t")
	if err := os.WriteFile(filepath.Join(filepath.Dir(v.Path), "withdrawn.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	list := listJSON(t, root, "--project", "a")
	if len(list.Items) != 1 || list.Items[0].Run != v.Run || len(list.Invalid) != 1 || list.Invalid[0].Run != "a-app/code-health/withdrawn.json" {
		t.Fatalf("unreadable withdrawal %+v", list)
	}
	if w := withdrawJSON(t, root, "--repo", "a-app", "--category", "code-health"); w.Through != v.Run {
		t.Fatalf("withdraw did not replace the unreadable withdrawal: %+v", w)
	}
	if list := listJSON(t, root, "--project", "a"); len(list.Items) != 0 || len(list.Invalid) != 0 {
		t.Fatalf("after repair %+v", list)
	}
}

func TestPublicationListSurvivesAWithdrawalThatCannotBeRead(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "box", map[string]string{"index.html": "x"})
	v := publishJSON(t, root, "--repo", "a-app", "--category", "code-health", "--dir", dir, "--entry", "index.html", "--title", "t")
	if err := os.Mkdir(filepath.Join(filepath.Dir(v.Path), "withdrawn.json"), 0o755); err != nil {
		t.Fatal(err)
	}
	if list := listJSON(t, root, "--project", "a"); len(list.Items) != 1 || len(list.Invalid) != 1 {
		t.Fatalf("list with a withdrawal directory %+v", list)
	}
}

func TestPublicationPublishPrintsExactShowCommand(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "readback", map[string]string{"index.html": "result"})
	out, err := runPublication(t, root, "publish", "--project", "a", "--repo", "a-app", "--module", "team's app",
		"--agent", "builder", "--category", "workflow", "--dir", dir, "--entry", "index.html", "--title", "Result")
	if err != nil {
		t.Fatal(err)
	}
	items := listJSON(t, root, "--project", "a", "--modules").Items
	if len(items) != 1 {
		t.Fatalf("published items: %+v", items)
	}
	want := "ply publication show --project='a' --repo='a-app' --module='team'\"'\"'s app' --category='workflow' --agent='builder' --run='" + items[0].Run + "'"
	if !strings.Contains(out, want+"\n") {
		t.Fatalf("publish output %q does not contain %q", out, want)
	}
	_, err = runPublication(t, root, "show", "--project", "a", "--category", "workflow", "--run", items[0].Run)
	requirePublicationClass(t, err, publication.ClassNotFound)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("module run hint does not contain %q: %v", want, err)
	}
}

func TestPublicationShowHintsAtRepoForExactRun(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "hint", map[string]string{"index.html": "result"})
	v := publishJSON(t, root, "--repo", "a-app", "--category", "workflow", "--dir", dir,
		"--entry", "index.html", "--title", "Result")

	_, err := runPublication(t, root, "show", "--project", "a", "--category", "workflow", "--run", v.Run)
	requirePublicationClass(t, err, publication.ClassNotFound)
	if !strings.Contains(err.Error(), "found under repo a-app") ||
		!strings.Contains(err.Error(), "--repo='a-app'") {
		t.Fatalf("missing repo hint: %v", err)
	}

	_, err = runPublication(t, root, "show", "--project", "a", "--category", "workflow")
	requirePublicationClass(t, err, publication.ClassNotFound)
	if strings.Contains(err.Error(), "found under repo") {
		t.Fatalf("unexpected repo hint without exact run: %v", err)
	}

	_, err = runPublication(t, root, "show", "--project", "a", "--category", "workflow", "--run", v.Run, "--format", "json")
	requirePublicationClass(t, err, publication.ClassNotFound)
	if strings.Contains(err.Error(), "found under repo") {
		t.Fatalf("unexpected repo hint for JSON output: %v", err)
	}
}

func TestPublicationListOfSeveralProjectsMatchesSingleLists(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "map", map[string]string{"index.html": "<html>kart</html>"})
	for _, id := range []string{"a", "b"} {
		if _, err := runPublication(t, root, "publish", "--project", id, "--category", "code-map", "--dir", dir,
			"--entry", "index.html", "--title", "Kart "+id, "--actor", "test"); err != nil {
			t.Fatal(err)
		}
	}
	checkCombinedProjectRows(t, func(args ...string) (string, error) {
		return runPublication(t, root, append([]string{"list", "--format", "json"}, args...)...)
	}, "items")
}

func TestPublicationCombinedListIsolatesAnUnreadableProject(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "map", map[string]string{"index.html": "<html>kart</html>"})
	publishJSON(t, root, "--category", "code-map", "--dir", dir, "--entry", "index.html", "--title", "Kart", "--actor", "test")
	blockProjectRegister(t, root, "publications")
	out, err := runPublication(t, root, "list", "--format", "json", "--project", "a", "--project", "b")
	assertProjectOutcomes(t, out, "items", err)
}
