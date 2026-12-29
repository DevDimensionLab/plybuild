package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestChangesCommandIsRegistered(t *testing.T) {
	command, _, err := RootCmd.Find([]string{"changes"})
	if err != nil || command.Name() != "changes" {
		t.Fatalf("changes command unavailable: %v", err)
	}
}

func runChanges(t *testing.T, cwd string, args ...string) (changesResult, error) {
	t.Helper()
	c := newChangesCommand(workspace.SystemDependenciesAt(cwd))
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(io.Discard)
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(append([]string{"--format", "json"}, args...))
	var result changesResult
	if err := c.Execute(); err != nil {
		return result, err
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatalf("changes output %q: %v", out.String(), err)
	}
	if result.Kind != "PlyChanges@1" || result.SchemaVersion != 1 {
		t.Fatalf("changes envelope %q", out.String())
	}
	return result, nil
}

func changesAt(t *testing.T, root, project string) changedProject {
	t.Helper()
	result, err := runChanges(t, root, "--project", project)
	if err != nil || len(result.Changes) != 1 || len(result.ProjectOutcomes) != 1 || result.ProjectOutcomes[0].Outcome != "ok" {
		t.Fatalf("changes for %s: %+v, %v", project, result, err)
	}
	markers := result.Changes[0]
	if markers.Assignment == "" || markers.Publication == "" || markers.HumanInput == "" {
		t.Fatalf("missing marker: %+v", markers)
	}
	return markers
}

func checkChange(t *testing.T, read func() string) func(string) {
	t.Helper()
	previous := read()
	return func(operation string) {
		t.Helper()
		next := read()
		if next == previous {
			t.Fatalf("%s left the marker unchanged", operation)
		}
		if read() != next {
			t.Fatalf("%s left an unstable marker", operation)
		}
		previous = next
	}
}

func TestChangesReportsOneOutcomePerRequestedProject(t *testing.T) {
	root := createAssignmentWorkspace(t)
	data := filepath.Join(root, "b", "data")
	if err := os.WriteFile(data, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := runChanges(t, root, "--project", "b", "--project", "a")
	if err != nil || len(result.Changes) != 1 || result.Changes[0].ProjectID != "a" || len(result.ProjectOutcomes) != 2 {
		t.Fatalf("changes %+v: %v", result, err)
	}
	if a, b := result.ProjectOutcomes[1], result.ProjectOutcomes[0]; a.Project != "a" || a.Outcome != "ok" || a.Error != "" || b.Project != "b" || b.Outcome != "error" || b.Error == "" || b.ErrorCode == "" {
		t.Fatalf("outcomes %+v", result.ProjectOutcomes)
	}
	if single, err := runChanges(t, filepath.Join(root, "a")); err != nil || !reflect.DeepEqual(single.Changes, result.Changes) {
		t.Fatalf("default Project: %+v, %v", single, err)
	}
	for _, tc := range []struct {
		project string
		class   workspace.ErrorClass
		detail  string
	}{
		{"missing", workspace.ErrorProjectNotFound, "project missing is not registered"},
		{"a", workspace.ErrorProjectInvalidArguments, `--project repeats "a"`},
		{"", workspace.ErrorProjectInvalidArguments, "--project must not contain an empty value"},
	} {
		_, err := runChanges(t, root, "--project", "a", "--project", tc.project)
		var projectErr *workspace.ProjectError
		if !errors.As(err, &projectErr) || projectErr.Class != tc.class || projectErr.Detail != tc.detail {
			t.Errorf("extra Project %q: %v, want %s: %s", tc.project, err, tc.class, tc.detail)
		}
	}
}

func TestChangesReportsTheCauseOfAnUnreadableMarker(t *testing.T) {
	root := createAssignmentWorkspace(t)
	deps := workspace.SystemDependenciesAt(root)
	project, err := workspace.ResolveDefinedProject(deps, "b")
	if err != nil {
		t.Fatal(err)
	}
	directory, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, ".change"), []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readProjectChanges(project, root); err == nil || errors.Unwrap(err) == nil {
		t.Errorf("marker error %v does not wrap its cause", err)
	}
	result, err := runChanges(t, root, "--project", "a", "--project", "b")
	if err != nil || len(result.Changes) != 1 || result.Changes[0].ProjectID != "a" || len(result.ProjectOutcomes) != 2 {
		t.Fatalf("changes %+v: %v", result, err)
	}
	outcome := result.ProjectOutcomes[1]
	if outcome.Outcome != "error" || outcome.ErrorCode != "project_read_failed" || !strings.Contains(outcome.Error, "invalid change marker file") {
		t.Fatalf("outcome without marker cause: %+v", outcome)
	}
}

func TestAssignmentChangesAfterStoreWrites(t *testing.T) {
	registerSession(t, "", "")
	root := createAssignmentWorkspace(t)
	cwd := filepath.Join(root, "a")
	initial := changesAt(t, root, "a")
	other := changesAt(t, root, "b")
	changed := checkChange(t, func() string {
		current := changesAt(t, root, "a")
		if current.Publication != initial.Publication || current.HumanInput != initial.HumanInput || changesAt(t, root, "b") != other {
			t.Fatal("assignment write changed another store or Project")
		}
		return current.Assignment
	})
	dir := filepath.Join(cwd, "data", "assignments")
	store := assignment.Open(dir)
	run := func(args ...string) string {
		t.Helper()
		out, err := runAssignment(t, cwd, "body", args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		changed(strings.Join(args, " "))
		return out
	}
	id := strings.TrimSpace(run("add", "--title", "Work", "--repo", "a-app"))
	take := func(id, revision string) string {
		var result struct{ Lifecycle assignment.Lifecycle }
		decodeAssignmentJSON(t, run("take", id, "--revision", revision, "--as", "codex:tester", "--format", "json"), &result)
		return result.Lifecycle.Holder.Claim
	}
	if _, err := store.SetStartedAgent(id, assignment.StartedAgent{Name: "tester", Project: "a", Actor: "codex:tester", By: "a-plan"}); err != nil {
		t.Fatal(err)
	}
	changed("agent assignment or hello records the start")
	claim := take(id, "0")
	run("release", id, "--claim", claim)
	take(id, "2")
	run("release", id, "--revoke", "--revision", "3", "--as", "owner", "--reason", "Recover")
	claim = take(id, "4")
	run("done", id, "--claim", claim)

	addMessage := func(to, from string) string {
		t.Helper()
		message, err := store.AddMessage("Title", "Body", []string{"a-app"}, nil, to, from)
		if err != nil {
			t.Fatal(err)
		}
		changed("agent message send stores a message")
		return message.ID
	}
	ownerID := addMessage("owner", "a-plan")
	run("mark", ownerID, "--read")
	run("mark", ownerID, "--unread")
	deliveryID := addMessage("missing-agent", "owner")

	archive := filepath.Join(dir, "archive", deliveryID+".json")
	if n, err := store.RetireMessages(func(item assignment.ViewItem) assignment.State {
		if item.ID == deliveryID {
			return assignment.StateDone
		}
		return item.State
	}, true); err != nil || n != 1 {
		t.Fatalf("retire: %d, %v", n, err)
	}
	if _, err := os.Stat(archive); err != nil {
		t.Fatal(err)
	}
	changed("agent retirement archives a message")
	d := taskwork.SystemDependencies()
	d.Dependencies = workspace.SystemDependenciesAt(root)
	d.WorkClock = workspaceListClock{time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)}
	out, err := executeWorkspaceClean(t, d, changesCleanEnv(t), "--format", "json")
	if err != nil {
		t.Fatalf("workspace clean: %s, %v", out, err)
	}
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		t.Fatalf("archive after workspace clean: %v (%s)", err, out)
	}
	changed("workspace clean removes archived assignments")

	t.Run("agent message commands", func(t *testing.T) {
		root, herdr := messageWorld(t)
		changed := checkChange(t, func() string { return changesAt(t, root, "b").Assignment })
		herdr.agents[0].Status = "blocked"
		out, err := runMessage(t, herdr, root, "Question", "agent", "message", "send", "b-plan", "--title", "Choose")
		if err != nil || !strings.HasPrefix(out, "ASSIGNMENT-1\n") {
			t.Fatalf("send: %s, %v", out, err)
		}
		changed("agent message send")
		if out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "ASSIGNMENT-1", "--project", "b"); err == nil || !strings.Contains(err.Error(), "recipient_blocked") {
			t.Fatalf("deliver: %s, %v", out, err)
		}
		changed("agent message deliver with a blocked recipient")
		herdr.agents[0].Status = "idle"
		if out, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "b"); err != nil || !strings.Contains(out, " delivered") {
			t.Fatalf("deliver pending: %s, %v", out, err)
		}
		changed("agent message deliver --pending")
		t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
		if out, err := runMessage(t, herdr, root, "", "assignment", "take", "ASSIGNMENT-1", "--project", "b", "--revision", "0"); err != nil {
			t.Fatalf("take before reply: %s, %v", out, err)
		}
		changed("assignment take")
		changedSender := checkChange(t, func() string { return changesAt(t, root, "a").Assignment })
		if out, err := runMessage(t, herdr, root, "Answer", "agent", "message", "reply", "ASSIGNMENT-1", "--project", "b"); err == nil || !strings.Contains(err.Error(), "recipient_gone") || !strings.HasPrefix(out, "ASSIGNMENT-1\n") {
			t.Fatalf("reply with absent recipient: %s, %v", out, err)
		}
		changed("agent message reply completes the original")
		changedSender("agent message reply stores the reply in the sender's Project")
	})

	t.Run("agent rename", func(t *testing.T) {
		f := newAgentRenameFixture(t)
		a := checkChange(t, func() string { return changesAt(t, f.root, "a").Assignment })
		b := checkChange(t, func() string { return changesAt(t, f.root, "b").Assignment })
		if out, err := f.rename(t, "a-app", "a-utvikling", "--project", "a"); err != nil {
			t.Fatalf("rename: %s, %v", out, err)
		}
		a("agent rename rewrites the recipient")
		b("agent rename rewrites the sender")
	})
}

func TestPublicationChangesAfterStoreWrites(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	origin := filepath.Join(root, "a", "app")
	t.Chdir(origin)
	changed := checkChange(t, func() string { return changesAt(t, root, "a").Publication })
	dir := producerDir(t, root, "publication", map[string]string{"index.html": "Material"})
	args := []string{"--category", "advice", "--dir", dir, "--entry", "index.html", "--title", "Material"}
	view := publishJSON(t, root, args...)
	changed("publish")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launch := &fakeLaunch{result: agentlaunch.Result{State: "agent_observed", Pane: "p1", Tab: "t1", Agent: "claude", Session: "s1"}}
	launch.config, launch.checkCwd = checkLaunchTrust(t, "claude")
	if _, err := runShare(t, root, launch, "share", "--project", "a", "--category", "advice", "--claude-bin", exe, "--herdr-bin", exe); err != nil {
		t.Fatal(err)
	}
	changed("share")
	if _, err := runShare(t, root, launch, "share-result", "--project", "a", "--category", "advice", "--run", view.Run, "--url", "https://claude.ai/artifact/Abc_1-2"); err != nil {
		t.Fatal(err)
	}
	changed("share-result")
	withdrawJSON(t, root, "--project", "a", "--category", "advice")
	changed("withdraw")

	store := publication.Open(filepath.Join(root, "a", "data", "publications"))
	req := publication.Request{Project: "a", Category: "advice", Dir: dir, Entry: "index.html", Title: "Stored before failure"}
	failure := errors.New("failed after committing publication")
	previous := changesAt(t, root, "a").Publication
	listAdvice := func() []publication.View {
		t.Helper()
		return listJSON(t, root, "--project", "a", "--category", "advice", "--all").Items
	}
	if _, err := store.PublishWithCommit(req, func(commit func() error) error {
		if got := changesAt(t, root, "a").Publication; got != previous || len(listAdvice()) != 0 {
			t.Fatalf("publication became visible before committing: marker %q, previous %q", got, previous)
		}
		if err := commit(); err != nil {
			return err
		}
		if rows := listAdvice(); len(rows) != 1 || rows[0].Title != req.Title {
			t.Fatalf("rows after committing the run: %+v", rows)
		}
		return failure
	}); !errors.Is(err, failure) {
		t.Fatalf("expected post-commit error, got %v", err)
	}
	changed("publish that fails after storing a run")
	if rows := listAdvice(); len(rows) != 1 || rows[0].Title != req.Title {
		t.Fatalf("rows after the publication marker changed: %+v", rows)
	}

	registerSession(t, "", "publication-marker")
	reviewDir := producerDir(t, root, "review", map[string]string{"review.json": `{"format_version":2,"title":"Review"}`})
	review := []string{"--repo", "a-app", "--category", "review", "--dir", reviewDir, "--entry", "review.json", "--title", "Review"}
	ask := append([]string{"publish", "--project", "a", "--format", "json"}, review...)
	ask = append(ask, "--activity-id", "review", "--activity-title", "Review", "--text", "Approve?", "--reason", "The work awaits review.")
	out, err := runPublication(t, origin, ask...)
	var published struct {
		publication.View
		QuestionID string `json:"question_id"`
	}
	if err != nil || json.Unmarshal([]byte(out), &published) != nil || published.QuestionID == "" {
		t.Fatalf("publish and ask: %s, %v", out, err)
	}
	for range 2 {
		publishJSON(t, origin, review...)
	}
	changed("publish a review and newer runs")
	if _, err := os.Stat(published.Path); err != nil {
		t.Fatal(err)
	}
	if out, err := hiRun(t, humaninput.SystemDependencies(), "withdraw", published.QuestionID, "--workspace", root, "--reason", "Closed"); err != nil {
		t.Fatalf("withdraw review question: %s, %v", out, err)
	}
	if _, err := os.Stat(published.Path); !os.IsNotExist(err) {
		t.Fatalf("review after question closure: %v", err)
	}
	changed("closing the question prunes an old review")
}

func TestPublicationRetentionChangesMarkerAfterRemovingRun(t *testing.T) {
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "review", map[string]string{"review.json": `{"format_version":2,"title":"Retention"}`})
	store := publication.Open(filepath.Join(root, "a", "data", "publications"))
	req := publication.Request{
		Project: "a", Category: publication.ReviewCategory,
		Dir: dir, Entry: "review.json", Title: "Retention",
	}
	first, err := store.Publish(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Publish(req); err != nil {
		t.Fatal(err)
	}
	listReviews := func() []publication.View {
		t.Helper()
		return listJSON(t, root, "--project", "a", "--category", "review", "--all").Items
	}
	beforePublish := changesAt(t, root, "a").Publication
	var removed string
	withRetention := store.WithReviewRemoval(func(review publication.View, remove func() error) error {
		beforeRemove := changesAt(t, root, "a").Publication
		if rows := listReviews(); len(rows) != 3 || rows[2].Run != first.Run || review.Run != first.Run {
			t.Fatalf("reviews before retention: %+v, removing %s", rows, review.Run)
		}
		if beforeRemove == beforePublish {
			t.Fatal("the new run is visible but its publication marker did not change")
		}
		if err := remove(); err != nil {
			return err
		}
		afterRemove := changesAt(t, root, "a").Publication
		if rows := listReviews(); len(rows) != 2 || rows[0].Run == first.Run || rows[1].Run == first.Run {
			t.Fatalf("reviews after the retention marker: %+v", rows)
		}
		if afterRemove == beforeRemove {
			t.Fatal("retention did not change the publication marker separately from the new run")
		}
		removed = review.Run
		return nil
	})
	if _, err := withRetention.Publish(req); err != nil || removed != first.Run {
		t.Fatalf("publish with automatic retention: removed %q, %v", removed, err)
	}
}

func TestHumanInputChangesAfterStoreWrites(t *testing.T) {
	root := t.TempDir()
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	d, repo := hiWorkspace(t, root)
	changed := checkChange(t, func() string { return changesAt(t, root, "ply").HumanInput })
	run := func(args ...string) json.RawMessage {
		t.Helper()
		raw, err := hiRun(t, d, append(args, "--workspace", root)...)
		if err != nil {
			t.Fatalf("%v: %s, %v", args, raw, err)
		}
		return raw
	}
	write := func(file string, data []byte) string {
		t.Helper()
		path := filepath.Join(root, file)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	ask := func(file string) string {
		t.Helper()
		draft := humaninput.QuestionDraft{
			Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion,
			PublicationKey: hiPublishReview(t, root, "ply"), ProjectID: "ply", RepoID: ptrTo("ply"),
			ActivityID: "marker", ActivityTitle: "Choose", Provider: "codex", OriginCWD: repo,
			Text: "Which option?", Reason: "The plan needs a choice.", AnswerKind: humaninput.AnswerChoice,
			Options: []humaninput.Option{{ID: "yes", Label: "Yes", Consequence: "Proceed"}, {ID: "no", Label: "No", Consequence: "Stop"}},
		}
		raw := run("ask", "--file", write(file, mustRaw(t, draft)))
		changed("ask")
		return hiField(t, raw, "question_id")
	}
	id := ask("ask.json")
	const request = "app-marker-0001"
	raw := run("answer", "preview", id, "--request-id", request, "--option-id", "yes")
	var preview humaninput.Preview
	if err := json.Unmarshal(raw, &preview); err != nil {
		t.Fatal(err)
	}
	answerFile := write("answer.json", mustRaw(t, preview.Request))
	failure := errors.New("failed after recording the answer")
	failing := d
	previous := changesAt(t, root, "ply").HumanInput
	checkAnswer := func(state string) {
		t.Helper()
		raw := run("list", "--project", "ply")
		var list humaninput.ListResult
		if err := json.Unmarshal(raw, &list); err != nil || len(list.Questions) != 1 || list.Questions[0].QuestionID != id || list.Questions[0].State != state {
			t.Fatalf("input list expected %s for %s: %s, %v", state, id, raw, err)
		}
	}
	failing.Fault = func(point string) error {
		marker := changesAt(t, root, "ply").HumanInput
		switch point {
		case "before_answer_publish":
			if marker != previous {
				t.Fatalf("answer changed the marker before writing data: %q to %q", previous, marker)
			}
			checkAnswer(humaninput.StateWaiting)
		case "after_answer_publish":
			if marker == previous {
				t.Fatal("the written answer has the old marker")
			}
			checkAnswer(humaninput.StateAnswered)
			return failure
		}
		return nil
	}
	if raw, err := hiRun(t, failing, "answer", "apply", "--file", answerFile, "--workspace", root); !errors.Is(err, failure) || hiField(t, raw, "state") != "recorded" {
		t.Fatalf("answer after write failure: %s, %v", raw, err)
	}
	changed("answer apply after the answer is stored")
	beforeReplay := changesAt(t, root, "ply")
	run("answer", "apply", "--file", answerFile)
	if after := changesAt(t, root, "ply"); after != beforeReplay {
		t.Fatalf("replaying the saved answer changed the markers: %+v", after)
	}
	run("acknowledge", id, "--request-id", request, "--request-sha256", preview.RequestSHA256)
	changed("acknowledge")
	run("continue", id, "--request-id", request, "--request-sha256", preview.RequestSHA256, "--summary", "Work continued")
	changed("continue")
	withdrawn := ask("withdraw.json")
	run("withdraw", withdrawn, "--reason", "Closed")
	changed("withdraw")
	d.Workspace.WorkClock = workspaceListClock{d.Now().Add(49 * time.Hour)}
	if out, err := executeWorkspaceClean(t, d.Workspace, changesCleanEnv(t)); err != nil || !strings.Contains(out, "Removed 2 cards") {
		t.Fatalf("workspace clean: %s, %v", out, err)
	}
	changed("workspace clean removes closed cards and their facts")
}

func changesCleanEnv(t *testing.T) workspaceCleanEnv {
	t.Helper()
	env := workspaceCleanTestEnv(t)
	env.herdr = func() agentregister.Herdr { return agentregister.Herdr{} }
	return env
}
