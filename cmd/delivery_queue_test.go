package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/plybuild/ply-testkit/wait"
)

func (f deliveryFixture) addEpic(t *testing.T, id string) {
	t.Helper()
	path := filepath.Join(f.root, id)
	loopGit(t, f.repo, "worktree", "add", "-b", id, path, f.base)
	if _, err := taskwork.AdoptEpic(f.d, taskwork.EpicAdoptInput{EpicID: taskwork.EpicID(id), Title: id, ProjectID: "project", RepoID: "repo", Worktree: path, Ref: "refs/heads/" + id, ExpectedOID: f.base}); err != nil {
		t.Fatal(err)
	}
}

func (f deliveryFixture) commit(t *testing.T, epic, name, text string) string {
	t.Helper()
	dir := filepath.Join(f.root, epic)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	loopGit(t, dir, "add", name)
	loopGit(t, dir, "commit", "-m", "change "+name)
	return loopGit(t, dir, "rev-parse", "HEAD")
}

type deliveryQueueView struct {
	Kind      string `json:"kind"`
	ProjectID string `json:"project_id"`
	Repos     []struct {
		RepoID  string             `json:"repo_id"`
		Running []deliveryQueueJob `json:"running"`
		Waiting []deliveryQueueJob `json:"waiting"`
	} `json:"repos"`
}

func (f deliveryFixture) queueView(t *testing.T, args ...string) deliveryQueueView {
	t.Helper()
	out, err := f.delivery(t, append([]string{"queue", "--project", "project", "--format", "json"}, args...)...)
	var view deliveryQueueView
	if err != nil || json.Unmarshal([]byte(out), &view) != nil {
		t.Fatalf("queue: %s %v", out, err)
	}
	return view
}

func (v deliveryQueueView) epics() string {
	list := func(jobs []deliveryQueueJob) string {
		ids := []string{}
		for _, job := range jobs {
			id := "(unknown)"
			if job.EpicID != nil {
				id = *job.EpicID
			}
			ids = append(ids, id)
		}
		return strings.Join(ids, ",")
	}
	repos := []string{}
	for _, repo := range v.Repos {
		repos = append(repos, fmt.Sprintf("%s: running %s; waiting %s", repo.RepoID, list(repo.Running), list(repo.Waiting)))
	}
	return strings.Join(repos, " | ")
}

func (f deliveryFixture) awaitQueue(t *testing.T, want string) {
	t.Helper()
	wait.Until(t, "delivery queue "+want, time.Minute, func() (bool, string) {
		got := f.queueView(t).epics()
		return got == want, got
	})
}

type acceptResult struct {
	out string
	err error
}

func (f deliveryFixture) acceptInBackground(t *testing.T, epic string) <-chan acceptResult {
	done := make(chan acceptResult, 1)
	go func() {
		out, err := f.delivery(t, "accept", epic, "--repo", "repo", "--mandate", "--keep-worktree", "--format", "json")
		done <- acceptResult{out, err}
	}()
	return done
}

func TestDeliveryAcceptRejectsInvalidArgumentsBeforeJoiningQueue(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	f.queue.dir = func() (string, error) {
		t.Error("invalid delivery tried to enter the machine queue")
		return "", fmt.Errorf("queue unavailable")
	}
	for _, test := range []struct {
		name string
		args []string
		want string
	}{
		{"approval", []string{"--approval", "hiq_12345678=godta"}, `approval_missing: cannot read approval "hiq_12345678=godta": human_input_invalid_arguments: expected one exact hiq_ question ID`},
		{"missing approval", []string{"--approval", "hiq_" + strings.Repeat("0", 32)}, "approval_missing:"},
		{"message", []string{"--mandate", "--message", " "}, "delivery_invalid_arguments:"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := f.delivery(t, append([]string{"accept", "epic", "--repo", "repo"}, test.args...)...)
			if err == nil || !strings.HasPrefix(err.Error(), test.want) {
				t.Fatalf("accept error %v, want %s", err, test.want)
			}
		})
	}
}

func TestDeliveryAcceptWaitsForItsTurnPerRepoAndQueueShowsRunningAndWaiting(t *testing.T) {
	t.Parallel()
	f := newDeliveryFixture(t)
	release := filepath.Join(f.root, "release")
	recipe := fmt.Sprintf(`{"kind":%q,"check":["sh","-c","while ! test -f %s; do sleep 0.05; done"]}`, delivery.RecipeKind, release)
	f.commit(t, "epic", delivery.RecipeFile, recipe)
	f.addEpic(t, "second")
	f.commit(t, "second", delivery.RecipeFile, recipe)
	f.commit(t, "second", "second.txt", "second\n")
	if view := f.queueView(t); view.Kind != "PlyDeliveryQueue@1" || view.ProjectID != "project" || len(view.Repos) != 0 {
		t.Fatalf("empty queue %+v", view)
	}

	first := f.acceptInBackground(t, "epic")
	f.awaitQueue(t, "repo: running epic; waiting ")
	second := f.acceptInBackground(t, "second")
	f.awaitQueue(t, "repo: running epic; waiting second")

	view := f.queueView(t, "--repo", "repo")
	running, waiting := view.Repos[0].Running[0], view.Repos[0].Waiting[0]
	if running.Agent == nil || *running.Agent != "planner" || running.PID != os.Getpid() || running.StartedAt == nil || running.QueuedAt == "" || waiting.StartedAt != nil || waiting.QueuedAt == "" {
		t.Fatalf("running %+v, waiting %+v", running, waiting)
	}
	text, err := f.delivery(t, "queue", "--project", "project")
	if err != nil || !strings.HasPrefix(text, "repo: 1 running, 1 waiting\n  running  epic  agent planner  pid ") || !strings.Contains(text, "\n  waiting  second  agent planner  pid ") {
		t.Fatalf("text %q, %v", text, err)
	}
	if _, err := f.delivery(t, "queue", "--project", "project", "--repo", "other"); err == nil {
		t.Fatal("the queue of a repository outside the Project was shown")
	}

	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if done := <-first; done.err != nil {
		t.Fatalf("first accept: %s %v", done.out, done.err)
	}
	done := <-second
	var rec delivery.Record
	if done.err != nil || json.Unmarshal([]byte(done.out), &rec) != nil {
		t.Fatalf("second accept: %s %v", done.out, done.err)
	}
	head := loopGit(t, f.repo, "rev-parse", "main")
	if rec.CheckedOID == rec.ApprovedOID || rec.IntegratedOID != head || loopGit(t, f.remote, "rev-parse", "refs/heads/main") != head {
		t.Fatalf("second record %+v, main %s", rec, head)
	}
	if files := loopGit(t, f.repo, "ls-tree", "--name-only", "main"); files != delivery.RecipeFile+"\nsecond.txt\nwork.txt" {
		t.Fatalf("main holds %q, want the files of both Epics", files)
	}
	if view := f.queueView(t, "--repo", "repo"); len(view.Repos) != 1 || len(view.Repos[0].Running)+len(view.Repos[0].Waiting) != 0 {
		t.Fatalf("queue after both %+v", view)
	}
	if text, err := f.delivery(t, "queue", "--project", "project"); err != nil || text != "No deliveries are running or waiting\n" {
		t.Fatalf("empty text %q, %v", text, err)
	}
}
