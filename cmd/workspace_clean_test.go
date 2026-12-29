package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	notification "github.com/devdimensionlab/plybuild/internal/workflownotification"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func TestWorkspaceCleanUsesNewestModification(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		dry  bool
	}{{"apply", false}, {"dry run", true}} {
		t.Run(tc.name, func(t *testing.T) {
			d, root := viewFixture(t)
			tmp := filepath.Join(root, ".build", "tmp")
			agent := filepath.Join(tmp, "aabbccdd")
			otherAgent := filepath.Join(tmp, "eeff0011")
			kept := filepath.Join(agent, "checkout", "deep", "new")
			oldDir := filepath.Join(agent, "module")
			oldFile := filepath.Join(otherAgent, "old.txt")
			outside := filepath.Join(root, "outside")
			for _, dir := range []string{agent, outside} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			link := filepath.Join(agent, "link")
			if err := os.Symlink(outside, link); err != nil {
				t.Fatal(err)
			}
			linkInfo, err := os.Lstat(link)
			if err != nil {
				t.Fatal(err)
			}
			// Use the link's recorded mtime as the fixture's origin, then
			// set every other timestamp and the fake clock relative to it.
			old := linkInfo.ModTime()
			now := old.Add(72 * time.Hour)
			d.WorkClock = workspaceListClock{now}
			for _, file := range []string{filepath.Join(oldDir, "nested", "file"), oldFile, kept, filepath.Join(outside, "keep")} {
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte("abc"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, path := range []string{oldDir, filepath.Join(oldDir, "nested"), filepath.Join(oldDir, "nested", "file"), oldFile, filepath.Join(agent, "checkout"), filepath.Dir(kept)} {
				if err := os.Chtimes(path, old, old); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(kept, now, now); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filepath.Join(oldDir, "nested"), 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(filepath.Join(oldDir, "nested"), 0o700); err != nil && !errors.Is(err, fs.ErrNotExist) {
					t.Error(err)
				}
			})
			idLink := filepath.Join(tmp, "01234567")
			if err := os.Symlink(outside, idLink); err != nil {
				t.Fatal(err)
			}

			args := []string{"--format", "json"}
			if tc.dry {
				args = append(args, "--dry-run")
			}
			out, err := executeWorkspaceClean(t, d, workspaceCleanTestEnv(t), args...)
			if err != nil {
				t.Fatalf("workspace clean: %v", err)
			}
			var result struct {
				DryRun  bool `json:"dry_run"`
				Deleted struct {
					Entries int
					Bytes   int64
				}
				WouldDelete struct {
					Entries int
					Bytes   int64
					Paths   []string
				} `json:"would_delete"`
				Areas []struct {
					Path  string
					Bytes int64
				}
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			counts := result.Deleted
			if tc.dry {
				counts.Entries, counts.Bytes = result.WouldDelete.Entries, result.WouldDelete.Bytes
				if len(result.WouldDelete.Paths) != 3 {
					t.Fatalf("dry run did not list the candidates: %s", out)
				}
				if result.Deleted.Entries != 0 {
					t.Fatalf("dry run reported deletion: %s", out)
				}
			}
			if result.DryRun != tc.dry || counts.Entries != 3 || counts.Bytes != int64(6+len(outside)) {
				t.Fatalf("cleanup counts: %s", out)
			}
			wantBytes := int64(3 + len(outside))
			if tc.dry {
				wantBytes += counts.Bytes
			}
			if len(result.Areas) != 1 || result.Areas[0].Path != tmp || result.Areas[0].Bytes != wantBytes {
				t.Fatalf("temp area: %s", out)
			}
			for _, path := range []string{kept, filepath.Join(outside, "keep"), agent, otherAgent, idLink} {
				if _, err := os.Lstat(path); err != nil {
					t.Errorf("wanted to keep %s: %v", path, err)
				}
			}
			for _, path := range []string{oldDir, oldFile, link} {
				_, err := os.Lstat(path)
				if tc.dry && err != nil || !tc.dry && !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("unexpected state of %s: %v", path, err)
				}
			}
			if tc.dry {
				info, err := os.Stat(filepath.Join(oldDir, "nested"))
				if err != nil || info.Mode().Perm()&0o200 != 0 {
					t.Errorf("dry run changed the read-only directory: %v, %v", info, err)
				}
			}
		})
	}
}

func TestWorkspaceCleanRefusesLinkedTempRoot(t *testing.T) {
	t.Parallel()
	d, root := viewFixture(t)
	tmp := filepath.Join(root, ".build", "tmp")
	if err := os.MkdirAll(filepath.Dir(tmp), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, tmp); err != nil {
		t.Fatal(err)
	}
	out, err := runWorkspaceView(t, d, "clean", "--dry-run")
	if err != nil || !strings.Contains(out, tmp) || !strings.Contains(out, "not a directory") {
		t.Fatalf("linked temp root: %q, %v", out, err)
	}
	if info, err := os.Lstat(tmp); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("temp root entry was changed: %v, %v", info, err)
	}
}

func TestWorkspaceCleanAlertsOncePerDay(t *testing.T) {
	d, root := viewFixture(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	t.Setenv("HOME", root)
	posts := 0
	deps := notification.Dependencies{
		Getwd: func() (string, error) { return root, nil },
		Now:   func() time.Time { return now },
		LookupEnv: func(string) (string, bool) {
			return "https://hooks.slack.com/services/T00000000/B00000000/fixturetoken1234567890", true
		},
		Transport: func(_ context.Context, _ string, body []byte) notification.Observation {
			posts++
			if !bytes.Contains(body, []byte("81.0")) && !bytes.Contains(body, []byte("82.0")) {
				t.Errorf("alert does not show disk usage: %s", body)
			}
			return notification.Observation{Status: 200, Body: []byte("ok"), Dispatch: "started"}
		},
	}
	if _, err := notification.SetupSlack(deps, true, false); err != nil {
		t.Fatal(err)
	}
	percent := 80.0
	env := workspaceCleanTestEnv(t)
	env = workspaceCleanEnv{
		state: env.state, herdr: env.herdr,
		diskUsed: func(string) (float64, error) { return percent, nil },
		send: func(_ string, alert notification.WorkspaceCleanAlert) (string, error) {
			return notification.SendWorkspaceCleanAlert(deps, alert)
		},
	}
	check := func(want string, dry bool) {
		t.Helper()
		d.WorkClock = workspaceListClock{now}
		args := []string{"--format", "json"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := executeWorkspaceClean(t, d, env, args...)
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("want %s, got %q, %v", want, out, err)
		}
	}
	check(`"alerts": []`, false)
	percent = 81
	check(`"status": "would_send"`, true)
	if posts != 0 {
		t.Fatal("dry run sent a message")
	}
	if _, err := os.Stat(filepath.Join(root, "notification-events")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("dry run wrote notification state: %v", err)
	}
	check(`"status": "sent"`, false)
	percent = 82
	check(`"status": "already_sent"`, false)
	if posts != 1 {
		t.Fatalf("same day: %d notifications", posts)
	}
	now = now.AddDate(0, 0, 1)
	check(`"status": "sent"`, false)
	if posts != 2 {
		t.Fatalf("next day: %d notifications", posts)
	}
}

func executeWorkspaceClean(t *testing.T, d taskwork.Dependencies, env workspaceCleanEnv, args ...string) (string, error) {
	t.Helper()
	c := newWorkspaceCleanCommand(d, env)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func workspaceCleanTestEnv(t *testing.T) workspaceCleanEnv {
	state := t.TempDir()
	return workspaceCleanEnv{
		state: func() (string, error) { return state, nil },
		herdr: func() agentregister.Herdr {
			t.Fatal("unexpected Herdr read")
			return agentregister.Herdr{}
		},
		diskUsed: func(string) (float64, error) { return 0, nil },
		send: func(string, notification.WorkspaceCleanAlert) (string, error) {
			t.Fatal("unexpected alert")
			return "", nil
		},
	}
}

func TestWorkspaceCleanMeasuresWorktreesAndPlanningRepo(t *testing.T) {
	t.Parallel()
	d, root := repoCheckFixture(t, [][2]string{{"repo", ".build/\n"}})
	repo, linked, planning := filepath.Join(root, "repo"), filepath.Join(root, "linked"), filepath.Join(root, "plan")
	git := func(args ...string) {
		t.Helper()
		options := []string{"-C", repo, "-c", "commit.gpgSign=false", "-c", "core.hooksPath=/dev/null", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid"}
		if out, err := exec.Command("git", append(options, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("commit", "-qm", "Fixture", "--allow-empty")
	git("worktree", "add", "-qb", "linked", linked)
	gitInitDir(t, planning, ".build/\n")
	// A repo also registered as a planning companion has one size row.
	for _, locator := range []string{planning, repo} {
		_, err := workspace.UpdateProjectMetadata(d.Dependencies, workspace.ProjectMetadataInput{
			Operation: workspace.ProjectCompanionAdd, ProjectID: "project", Role: workspace.CompanionPlanning, Locator: locator,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sizes := map[string]int64{
		filepath.Join(repo, ".build"):     50,
		filepath.Join(linked, ".build"):   51,
		filepath.Join(planning, ".build"): 17,
	}
	for path, size := range sizes {
		file := filepath.Join(path, "go-build", "cached")
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(file, size); err != nil {
			t.Fatal(err)
		}
		stamp := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
		if err := os.Chtimes(file, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	d.Files = viewCWD{d.Files, linked}
	out, err := executeWorkspaceClean(t, d, workspaceCleanTestEnv(t), "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var result workspaceCleanResult
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Areas) != 4 || len(result.Failures) != 0 || result.Deleted.Entries != 0 {
		t.Fatalf("build areas or alerts: %s", out)
	}
	for _, area := range result.Areas[1:] {
		want, ok := sizes[area.Path]
		if !ok || area.Bytes == nil || *area.Bytes != want {
			t.Errorf("incorrect build area in %s", out)
		}
		delete(sizes, area.Path)
		info, err := os.Stat(filepath.Join(area.Path, "go-build", "cached"))
		if err != nil || info.Size() != want {
			t.Errorf("build cache was changed: %v, %v", info, err)
		}
	}
}

func TestWorkspaceCleanBuildAlertUsesStrictThreshold(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	linked := filepath.Join(root, "linked", ".build")
	zero, threshold, above := int64(0), int64(50_000_000_000), int64(51_000_000_000)
	result := workspaceCleanResult{Areas: []workspaceCleanArea{
		{Path: filepath.Join(root, ".build", "tmp"), Bytes: &zero},
		{Path: filepath.Join(root, "repo", ".build"), Bytes: &threshold},
		{Path: linked, Bytes: &above},
	}}
	env := workspaceCleanTestEnv(t)
	sends := 0
	env.send = func(_ string, alert notification.WorkspaceCleanAlert) (string, error) {
		sends++
		if alert.Condition != linked || !strings.Contains(alert.Summary, "51.0 GB") || !strings.Contains(alert.Summary, "50.0 GB") {
			t.Errorf("unexpected build alert: %+v", alert)
		}
		return "sent", nil
	}
	result.addAlerts(env, root)
	if sends != 1 {
		t.Fatalf("sent %d build alerts: %+v", sends, result.Alerts)
	}
}

func TestUnobservedAgentKeepsItsRegistrationAndMessages(t *testing.T) {
	for _, command := range []string{"clean", "hello"} {
		t.Run(command, func(t *testing.T) {
			root := newAssignmentWorkspace(t)
			registerSession(t, "outside", "")
			cwd := filepath.Join(root, "a", "app")
			herdr := &fakeAgentHerdr{}
			register := func() {
				agentHelloJSON(t, herdr, cwd, "--name", "shared", "--role", "delegate", "--project", "a", "--repo", "a-app")
			}
			register()
			store := agentregister.Open(registerDirectory(), time.Now)
			messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
			msg, err := messages.AddMessage("T", "text", []string{"a-app"}, nil, "shared", "owner", agentmessage.SessionRef("claude:outside"))
			if err != nil {
				t.Fatal(err)
			}
			switch command {
			case "hello":
				t.Setenv("CLAUDE_CODE_SESSION_ID", "new")
				register()
			case "clean":
				d := taskwork.SystemDependencies()
				d.Files = viewCWD{d.Files, root}
				env := workspaceCleanTestEnv(t)
				env.state = fixedStateDirectory(os.Getenv("XDG_STATE_HOME"))
				env.herdr = func() agentregister.Herdr { return agentregister.Herdr{} }
				if _, err := executeWorkspaceClean(t, d, env); err != nil {
					t.Fatal(err)
				}
			}
			if _, found, err := store.Find("claude:outside"); err != nil || !found {
				t.Errorf("unobserved post: found=%t, %v", found, err)
			}
			if life, err := messages.Lifecycle(msg.ID); err != nil || life.State != assignment.StateAvailable {
				t.Errorf("unobserved recipient's message: %+v, %v", life, err)
			}
		})
	}
}

func TestWorkspaceCleanReturnsDeadSessionsClaimToLivingNamesake(t *testing.T) {
	root := createAssignmentWorkspace(t)
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	env := workspaceCleanTestEnv(t)
	env.herdr = func() agentregister.Herdr {
		return agentregister.Herdr{Agents: []agentregister.LiveAgent{{Provider: "claude", Session: "new", Pane: "p-new"}}}
	}
	state, _ := env.state()
	store := agentregister.OpenState(state, time.Now)
	for _, session := range []string{"old", "new"} {
		r := agentregister.Record{Actor: "claude:" + session, Name: "shared", RegisteredPane: "p-" + session, Role: agentregister.RoleDelegate, Project: "a", Provider: "claude", Cwd: root, StartedBy: agentregister.StartedByAgent}
		if _, err := store.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	msg, err := messages.AddMessage("T", "text", []string{"a-app"}, nil, "shared", "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Take(msg.ID, 0, "claude:old"); err != nil {
		t.Fatal(err)
	}
	if _, err := executeWorkspaceClean(t, d, env, "--dry-run"); err != nil {
		t.Fatal(err)
	}
	if life, err := messages.Lifecycle(msg.ID); err != nil || life.State != assignment.StateTaken || life.Revision != 1 {
		t.Fatalf("preview changed claim: %+v, %v", life, err)
	}
	if _, err := executeWorkspaceClean(t, d, env); err != nil {
		t.Fatal(err)
	}
	life, err := messages.Lifecycle(msg.ID)
	if err != nil || life.State != assignment.StateAvailable || life.Revision != 2 || life.Events[1].Kind != assignment.EventRevoked || life.Events[1].Actor != assignment.AgentCloseActor {
		t.Fatalf("dead session's claim: %+v, %v", life, err)
	}
	if _, err := messages.Take(msg.ID, life.Revision, "claude:new"); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceCleanRemovesPostsOnFirstConfirmedAbsence(t *testing.T) {
	t.Parallel()
	d, _ := viewFixture(t)
	now := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)
	state := t.TempDir()
	store := agentregister.OpenState(state, func() time.Time { return now })
	hello := func(session, project string) {
		t.Helper()
		r := agentregister.Record{Actor: "claude:" + session, Name: session, RegisteredPane: "pane-" + session, Role: "delegate", Provider: "claude", Project: project, Cwd: state, StartedBy: agentregister.StartedByAgent}
		if _, err := store.Hello(r, nil, agentregister.HelloStart{}); err != nil {
			t.Fatal(err)
		}
	}
	hello("returned", "a")
	hello("expired", "a")
	hello("no-project", "")
	hello("live-again", "a")
	old := now.Add(-60 * 24 * time.Hour)
	posts, err := filepath.Glob(filepath.Join(state, "ply", "agents", "*.json"))
	if err != nil || len(posts) != 4 {
		t.Fatalf("post fixtures: %v, %v", posts, err)
	}
	for _, path := range posts {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	notifications := filepath.Join(state, "ply", "agent-notifications", "old-activity")
	if err := os.MkdirAll(notifications, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(notifications, old, old); err != nil {
		t.Fatal(err)
	}
	env := workspaceCleanTestEnv(t)
	env.state = func() (string, error) { return state, nil }
	var herdr agentregister.Herdr
	env.herdr = func() agentregister.Herdr { return herdr }
	clean := func(dry bool, want int) {
		t.Helper()
		d.WorkClock = workspaceListClock{now}
		args := []string{"--format", "json"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := executeWorkspaceClean(t, d, env, args...)
		if err != nil {
			t.Fatal(err)
		}
		var result workspaceCleanResult
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		count := result.Deleted.Entries
		if dry {
			count = result.WouldDelete.Entries
			if len(result.WouldDelete.Paths) != want {
				t.Fatalf("preview paths: %s", out)
			}
		}
		if len(result.Failures) != 0 || count != want {
			t.Fatalf("clean at %s, dry=%t, want %d: %s", now, dry, want, out)
		}
	}
	check := func(session string, want bool) {
		t.Helper()
		_, found, err := store.Find("claude:" + session)
		if err != nil || found != want {
			t.Fatalf("%s found=%t, want %t: %v", session, found, want, err)
		}
	}
	herdr.Error = "unavailable"
	clean(false, 0)
	herdr = agentregister.Herdr{Agents: []agentregister.LiveAgent{
		{Provider: "claude", Session: "live-again", Pane: "w1:p1"},
		{Name: "returned", Pane: "w1:p2"},
	}}
	clean(true, 2)
	check("expired", true)
	check("no-project", true)
	clean(false, 2)
	check("expired", false)
	check("no-project", false)
	check("returned", true)
	check("live-again", true)
	clean(false, 0)
	hello("expired", "a")
	check("expired", true)
	herdr.Agents = append(herdr.Agents, agentregister.LiveAgent{Provider: "claude", Session: "expired", Pane: "w1:p3"})
	clean(false, 0)
	if _, err := os.Stat(notifications); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceCleanBackfillsRegisteredConversationsAndRetiresPostsOnMetadataErrors(t *testing.T) {
	root := createWorkspaceWithQuestionRepos(t)
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	now := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)
	d.WorkClock = workspaceListClock{now}
	env := workspaceCleanTestEnv(t)
	env.herdr = func() agentregister.Herdr { return agentregister.Herdr{} }
	state, _ := env.state()
	store := agentregister.OpenState(state, func() time.Time { return now })
	dead := agentregister.Record{Actor: "claude:expired", RegisteredPane: "w1:p1", Name: "asker", Project: "b", Repo: "b-app", Model: "model-one", Provider: "claude", Role: agentregister.RoleDelegate, Cwd: root, StartedBy: agentregister.StartedByAgent}
	resumable := dead
	resumable.RegisteredPane, resumable.Actor, resumable.Name = "w1:p2", "claude:resumable", "worker"
	resumable.ResumeWorkspace = "w1"
	for _, post := range []agentregister.Record{dead, resumable} {
		if _, err := store.Put(post); err != nil {
			t.Fatal(err)
		}
	}
	assignments := assignment.Open(filepath.Join(root, "b", "data", "assignments"))
	message, err := assignments.AddMessage("T", "text", []string{"b-app"}, nil, dead.Name, "owner", agentmessage.SessionRef(dead.Actor))
	if err != nil {
		t.Fatal(err)
	}
	dir, err := inboxV2Directory(workspace.SystemDependenciesAt(root), "b")
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "broken", "v2")
	if err := os.MkdirAll(broken, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "names.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "healthy"), 0700); err != nil {
		t.Fatal(err)
	}
	chat, err := inbox.OpenConversations(dir, "b", "healthy")
	if err != nil {
		t.Fatal(err)
	}

	otherDir, err := inboxV2Directory(workspace.SystemDependenciesAt(root), "a")
	if err != nil {
		t.Fatal(err)
	}
	followed, err := inbox.OpenConversations(otherDir, "a", "followed")
	if err != nil {
		t.Fatal(err)
	}
	messaged, err := inbox.OpenConversations(otherDir, "a", "messaged")
	if err != nil {
		t.Fatal(err)
	}
	deadID := agentregister.ActorConversationID(dead.Actor)
	resumableID := agentregister.ActorConversationID(resumable.Actor)
	if _, err := followed.FollowSet([]string{deadID, resumableID}); err != nil {
		t.Fatal(err)
	}
	if _, err := messaged.PutMessage(inbox.MessagePutRequest{
		Kind: inbox.MessagePutRequestKindV2, ConversationID: deadID, MessageID: "msg_00000000000000000000000000000001",
		Direction: inbox.DirectionOwner, SentAtUTC: now.Format(time.RFC3339), Text: "Hei", WriteKind: inbox.WriteKindLive,
	}); err != nil {
		t.Fatal(err)
	}

	clean := func(args ...string) string {
		t.Helper()
		c := newWorkspaceCleanCommand(d, env)
		var out, stderr bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&stderr)
		c.SetArgs(append([]string{"--format", "json"}, args...))
		err := c.Execute()
		var result workspaceCleanResult
		if err != nil || json.Unmarshal(out.Bytes(), &result) != nil || len(result.Failures) != 0 {
			t.Fatalf("clean: %s, %s, %v", &out, &stderr, err)
		}
		return stderr.String()
	}
	clean("--dry-run")
	if names, err := chat.NameList(); err != nil || len(names.Names) != 0 {
		t.Fatalf("preview wrote metadata: %+v %v", names, err)
	}
	if stderr := clean(); !strings.Contains(stderr, "warning:") || !strings.Contains(stderr, "names:") {
		t.Fatalf("clean warnings: %q", stderr)
	}
	if _, found, err := store.Find(dead.Actor); found || err != nil {
		t.Fatalf("expired post found=%t, %v", found, err)
	}
	if _, found, err := store.Find(resumable.Actor); !found || err != nil {
		t.Fatalf("resumable post found=%t, %v", found, err)
	}
	if life, err := assignments.Lifecycle(message.ID); err != nil || life.State != assignment.StateDone {
		t.Fatalf("message after cleanup: %+v %v", life, err)
	}
	clean()
	names, err := chat.NameList()
	want := map[string]inbox.AgentMetadata{
		agentregister.ActorConversationID(dead.Actor):      {AgentName: dead.Name, AgentProject: dead.Project, Model: dead.Model},
		agentregister.ActorConversationID(resumable.Actor): {AgentName: resumable.Name, AgentProject: resumable.Project, Model: resumable.Model},
	}
	got := map[string]inbox.AgentMetadata{}
	for _, n := range names.Names {
		if n.Name != "" || n.NamedAtUTC != "" {
			t.Fatalf("invented name: %+v", n)
		}
		got[n.ConversationID] = n.AgentMetadata
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("names: %+v %v, want %+v", names, err, want)
	}
	for _, other := range []struct {
		chat *inbox.Conversations
		ids  []string
	}{
		{followed, []string{deadID, resumableID}},
		{messaged, []string{deadID}},
	} {
		otherNames, err := other.chat.NameList()
		var wantNames []inbox.ConversationName
		for _, id := range other.ids {
			wantNames = append(wantNames, inbox.ConversationName{ConversationID: id, AgentMetadata: want[id]})
		}
		slices.SortFunc(wantNames, func(a, b inbox.ConversationName) int {
			return strings.Compare(a.ConversationID, b.ConversationID)
		})
		if err != nil || !slices.Equal(otherNames.Names, wantNames) {
			t.Errorf("names in %s/%s: %+v %v, want %+v", otherNames.ProjectID, otherNames.Owner, otherNames.Names, err, wantNames)
		}
	}
	changes, err := chat.Changes("", 20)
	if err != nil || len(changes.Invalid) != 0 || len(changes.Changes) != len(want) {
		t.Fatalf("changes: %+v %v", changes, err)
	}
}

func TestWorkspaceCleanUsesTheLastPlannerGroupForTheSharedConversation(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct {
		name                                                  string
		registerSecondLater, observeFirstLater, keepFirstLive bool
		secondName, secondModel                               string
		want                                                  inbox.AgentMetadata
	}{
		{name: "different absence times", registerSecondLater: true, observeFirstLater: true, secondName: "second", secondModel: "model-two", want: inbox.AgentMetadata{AgentName: "first", AgentProject: "b", Model: "model-one"}},
		{name: "same absence, later registration", registerSecondLater: true, secondName: "second", secondModel: "model-two", want: inbox.AgentMetadata{AgentName: "second", AgentProject: "b", Model: "model-two"}},
		{name: "tied except model", secondName: "first", secondModel: "model-two", want: inbox.AgentMetadata{AgentName: "first", AgentProject: "b"}},
		{name: "tied except name", secondName: "second", secondModel: "model-one", want: inbox.AgentMetadata{AgentProject: "b", Model: "model-one"}},
		{name: "tied with only project in common", secondName: "second", secondModel: "model-two", want: inbox.AgentMetadata{AgentProject: "b"}},
		{name: "another planner still live", keepFirstLive: true, secondName: "second", secondModel: "model-two"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := createWorkspaceWithQuestionRepos(t)
			d := taskwork.SystemDependencies()
			d.Files = viewCWD{d.Files, root}
			now := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)
			env := workspaceCleanTestEnv(t)
			state, _ := env.state()
			store := agentregister.OpenState(state, func() time.Time { return now })
			first := agentregister.Record{Actor: "claude:z-first", RegisteredPane: "w1:p1", Provider: "claude", Role: agentregister.RolePlanner, Name: "first", Project: "b", Repo: "b-app", Model: "model-one", Cwd: root, StartedBy: agentregister.StartedByAgent}
			second := first
			second.RegisteredPane = "w1:p2"
			second.Actor, second.Name, second.Model = "claude:a-second", tc.secondName, tc.secondModel
			if _, err := store.Put(first); err != nil {
				t.Fatal(err)
			}
			if tc.registerSecondLater {
				now = now.Add(time.Hour)
			}
			if _, err := store.Put(second); err != nil {
				t.Fatal(err)
			}
			live := agentregister.Herdr{Agents: []agentregister.LiveAgent{{Provider: "claude", Session: "z-first", Pane: "w1:p1"}}}
			id := agentregister.Merge([]agentregister.Record{first}, live, nil, nil)[0].ConversationID
			inboxRoot, err := inboxV2Directory(workspace.SystemDependenciesAt(root), "b")
			if err != nil {
				t.Fatal(err)
			}
			c, err := inbox.OpenConversations(inboxRoot, "b", "reader")
			if err != nil {
				t.Fatal(err)
			}
			actorID := agentregister.ActorConversationID(second.Actor)
			if _, err := c.FollowSet([]string{id, actorID}); err != nil {
				t.Fatal(err)
			}
			herdr := agentregister.Herdr{}
			if tc.observeFirstLater || tc.keepFirstLive {
				herdr = live
			}
			env.herdr = func() agentregister.Herdr { return herdr }
			clean := func() {
				t.Helper()
				d.WorkClock = workspaceListClock{now}
				out, err := executeWorkspaceClean(t, d, env, "--format", "json")
				var result workspaceCleanResult
				if err != nil || json.Unmarshal([]byte(out), &result) != nil || len(result.Failures) > 0 {
					t.Fatalf("clean: %s, %v", out, err)
				}
			}
			clean()
			if tc.observeFirstLater {
				now = now.Add(day)
				herdr = agentregister.Herdr{}
				clean()
			}

			list, err := c.NameList()
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]inbox.AgentMetadata{}
			for _, n := range list.Names {
				got[n.ConversationID] = n.AgentMetadata
			}
			want := map[string]inbox.AgentMetadata{actorID: {AgentName: second.Name, AgentProject: "b", Model: second.Model}}
			want[id] = tc.want
			if tc.keepFirstLive {
				want[id] = inbox.AgentMetadata{AgentName: first.Name, AgentProject: first.Project, Model: first.Model}
			} else {
				firstID := agentregister.ActorConversationID(first.Actor)
				want[firstID] = inbox.AgentMetadata{AgentName: first.Name, AgentProject: first.Project, Model: first.Model}
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("metadata: got %+v, want %+v", got, want)
			}
		})
	}
}

// Clean neither follows a linked agents directory nor removes a linked post.
func TestWorkspaceCleanKeepsLinkedAgentPosts(t *testing.T) {
	t.Parallel()
	d, _ := viewFixture(t)
	now := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	d.WorkClock = workspaceListClock{now}
	old := now.Add(-60 * 24 * time.Hour)
	outside := t.TempDir()
	store := agentregister.OpenState(outside, func() time.Time { return now })
	if _, err := store.Put(agentregister.Record{Actor: "claude:gone", Name: "gone", Role: "delegate", Provider: "claude", Cwd: outside, StartedBy: agentregister.StartedByAgent}); err != nil {
		t.Fatal(err)
	}
	posts, _ := filepath.Glob(filepath.Join(outside, "ply", "agents", "*.json"))
	if len(posts) != 1 || os.Chtimes(posts[0], old, old) != nil {
		t.Fatal("post fixture")
	}
	linkedDir, linkedPost := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(linkedDir, "ply"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "ply", "agents"), filepath.Join(linkedDir, "ply", "agents")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(linkedPost, "ply", "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkedPost, "ply", "agents", filepath.Base(posts[0]))
	if err := os.Symlink(posts[0], link); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{linkedDir, linkedPost} {
		env := workspaceCleanTestEnv(t)
		env.state = func() (string, error) { return state, nil }
		env.herdr = func() agentregister.Herdr { return agentregister.Herdr{Agents: []agentregister.LiveAgent{}} }
		if _, err := executeWorkspaceClean(t, d, env, "--format", "json"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(posts[0]); err != nil {
			t.Fatalf("post behind a link removed: %v", err)
		}
	}
	if _, err := os.Lstat(link); err != nil {
		t.Fatalf("linked post removed: %v", err)
	}
}

// In a run of a ply loop job clean writes a receipt of what it removed to the
// file Ply names; its output is the same as outside a run.
func TestWorkspaceCleanWritesAReceiptInALoopRun(t *testing.T) {
	d, root := viewFixture(t)
	old := filepath.Join(root, ".build", "tmp", "aabbccdd", "old.txt")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, path := range []string{old, filepath.Dir(old)} {
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	d.WorkClock = workspaceListClock{at.Add(72 * time.Hour)}
	result := loopResultFile(t)
	out, err := executeWorkspaceClean(t, d, workspaceCleanTestEnv(t))
	if err != nil || !strings.HasPrefix(out, "Removed 1 entries") || !strings.Contains(out, "\nArchived 0 Tasks with a removed worktree\n") || strings.Contains(out, "PlyLoopResult") {
		t.Fatalf("clean in a loop run %q, %v", out, err)
	}
	want := `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Slettet","value":1,"effect":"removed"},{"label":"Slettede oppdrag","value":0,"effect":"removed"},{"label":"Archived unanswered messages","value":0,"effect":"changed"},{"label":"Slettede kort","value":0,"effect":"removed"},{"label":"Slettede kjøringer","value":0,"effect":"removed"},{"label":"Arkiverte Tasks","value":0,"effect":"changed"},{"label":"Epics flyttet til arkivet","value":0,"effect":"changed"}]}` + "\n"
	if got := readLoopResult(t, result); got != want {
		t.Fatalf("receipt %q", got)
	}
}

func writeCleanAssignment(t *testing.T, directory string, number int, events ...string) {
	t.Helper()
	id := fmt.Sprintf("ASSIGNMENT-%d", number)
	files := map[string]string{
		filepath.Join(directory, id+".json"): fmt.Sprintf(`{"id":%q,"title":"T","text":"x","created_at":"2026-12-01T00:00:00Z","repos":["a-app"]}`, id),
	}
	if len(events) > 0 {
		files[filepath.Join(directory, ".lifecycle", id+".json")] = fmt.Sprintf(`{"format":"ply-assignment-lifecycle/v1","id":%q,"events":[%s]}`, id, strings.Join(events, ","))
		files[filepath.Join(directory, ".delivery", id+".json")] = `{"attempts":[]}`
	}
	for path, contents := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func cleanAssignmentEvent(seq int, kind string, at time.Time) string {
	return fmt.Sprintf(`{"seq":%d,"at":%q,"kind":%q,"actor":"a","claim":"c_00000000000000000000000000000001"}`, seq, at.Format(time.RFC3339), kind)
}

func TestWorkspaceCleanRemovesAssignmentsDoneForMoreThanFortyEightHours(t *testing.T) {
	done := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		dry  bool
	}{{"apply", false}, {"dry run", true}} {
		t.Run(tc.name, func(t *testing.T) {
			d, root := viewFixture(t)
			if err := os.WriteFile(filepath.Join(root, workspacedef.File), []byte(assignmentDefinitions), 0o644); err != nil {
				t.Fatal(err)
			}
			a, b := filepath.Join(root, "a", "data", "assignments"), filepath.Join(root, "b", "data", "assignments")
			taken := cleanAssignmentEvent(1, "taken", done)
			writeCleanAssignment(t, a, 1, taken, cleanAssignmentEvent(2, "done", done))
			writeCleanAssignment(t, a, 2, taken, cleanAssignmentEvent(2, "done", done.Add(time.Second)))
			writeCleanAssignment(t, a, 3, taken)
			writeCleanAssignment(t, a, 4)
			writeCleanAssignment(t, b, 7, cleanAssignmentEvent(1, "taken", done.Add(-time.Hour)), cleanAssignmentEvent(2, "done", done.Add(-time.Hour)))
			for directory, counter := range map[string]string{a: "4\n", b: "7\n"} {
				if err := os.WriteFile(filepath.Join(directory, ".counter"), []byte(counter), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			d.WorkClock = workspaceListClock{done.Add(48*time.Hour + time.Second)}
			receipt := loopResultFile(t)
			args := []string{"--format", "json"}
			if tc.dry {
				args = append(args, "--dry-run")
			}
			out, err := executeWorkspaceClean(t, d, workspaceCleanTestEnv(t), args...)
			if err != nil {
				t.Fatalf("workspace clean: %v", err)
			}
			var result struct {
				Assignments struct {
					Deleted     int  `json:"deleted"`
					WouldDelete *int `json:"would_delete"`
				} `json:"assignments"`
				Failures []struct{ Path string } `json:"failures"`
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			stored := func(directory string, number int) []bool {
				var found []bool
				for _, path := range []string{"ASSIGNMENT-%d.json", ".lifecycle/ASSIGNMENT-%d.json", ".delivery/ASSIGNMENT-%d.json"} {
					_, err := os.Lstat(filepath.Join(directory, fmt.Sprintf(path, number)))
					found = append(found, err == nil)
				}
				return found
			}
			all, none := []bool{true, true, true}, []bool{false, false, false}
			expired, deleted, wouldDelete, removedCount := none, 2, (*int)(nil), 2
			if tc.dry {
				expired, deleted, wouldDelete, removedCount = all, 0, new(2), 0
			}
			if result.Assignments.Deleted != deleted || !reflect.DeepEqual(result.Assignments.WouldDelete, wouldDelete) {
				t.Fatalf("result %s", out)
			}
			for _, failure := range result.Failures {
				if strings.HasPrefix(failure.Path, a) || strings.HasPrefix(failure.Path, b) {
					t.Fatalf("failure %s in %s", failure.Path, out)
				}
			}
			for _, check := range []struct {
				directory string
				number    int
				want      []bool
			}{{a, 1, expired}, {b, 7, expired}, {a, 2, all}, {a, 3, all}, {a, 4, []bool{true, false, false}}} {
				if got := stored(check.directory, check.number); !slices.Equal(got, check.want) {
					t.Errorf("%s ASSIGNMENT-%d stored %v, want %v", filepath.Base(filepath.Dir(filepath.Dir(check.directory))), check.number, got, check.want)
				}
			}
			want := fmt.Sprintf(`{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Slettet","value":0,"effect":"removed"},{"label":"Slettede oppdrag","value":%d,"effect":"removed"},{"label":"Archived unanswered messages","value":0,"effect":"changed"},{"label":"Slettede kort","value":0,"effect":"removed"},{"label":"Slettede kjøringer","value":0,"effect":"removed"},{"label":"Arkiverte Tasks","value":0,"effect":"changed"},{"label":"Epics flyttet til arkivet","value":0,"effect":"changed"}]}`, removedCount) + "\n"
			if got := readLoopResult(t, receipt); got != want {
				t.Fatalf("receipt %q, want %q", got, want)
			}
			text, err := executeWorkspaceClean(t, d, workspaceCleanTestEnv(t), "--dry-run")
			if wantLine := map[bool]string{false: "Would remove 0 done assignments", true: "Would remove 2 done assignments"}[tc.dry]; err != nil || !strings.Contains(text, wantLine+"\n") {
				t.Fatalf("text %q, %v", text, err)
			}
		})
	}
}

func TestWorkspaceCleanReportsAnAssignmentStoreItCannotClean(t *testing.T) {
	d, root := viewFixture(t)
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), []byte(assignmentDefinitions), 0o644); err != nil {
		t.Fatal(err)
	}
	a := filepath.Join(root, "a", "data", "assignments")
	done := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)
	writeCleanAssignment(t, a, 1, cleanAssignmentEvent(1, "taken", done), cleanAssignmentEvent(2, "done", done))
	d.WorkClock = workspaceListClock{done.Add(72 * time.Hour)}
	out, err := executeWorkspaceClean(t, d, workspaceCleanTestEnv(t))
	wantFailure := a + ": assignment_invalid: the id counter .counter is missing; it must hold the highest ASSIGNMENT number ever given\n"
	if err != nil || !strings.Contains(out, "Removed 0 done assignments\n") || !strings.Contains(out, wantFailure) {
		t.Fatalf("clean %q, %v", out, err)
	}
	if _, err := os.Lstat(filepath.Join(a, "ASSIGNMENT-1.json")); err != nil {
		t.Fatal(err)
	}
}

func TestUnobservedAgentIsRetiredWhenItsDirectoryIsGone(t *testing.T) {
	for _, operation := range []string{"worktree removal", "workspace clean"} {
		t.Run(operation, func(t *testing.T) {
			root := createAssignmentWorkspace(t)
			work := taskwork.SystemDependencies()
			work.Files = viewCWD{work.Files, root}
			state := t.TempDir()
			store := agentregister.OpenState(state, time.Now)
			tree := filepath.Join(root, "removed")
			post, err := store.Put(agentregister.Record{Actor: "claude:old", Name: "delegate", Project: "a", Provider: "claude", Role: agentregister.RoleDelegate, Cwd: filepath.Join(tree, "source"), StartedBy: agentregister.StartedByAgent})
			if err != nil {
				t.Fatal(err)
			}
			messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
			msg, err := messages.AddMessage("T", "text", []string{"a-app"}, nil, post.Name, "owner")
			if err != nil {
				t.Fatal(err)
			}
			if operation == "worktree removal" {
				projects, err := workspace.DefinedProjects(work.Dependencies, root)
				if err != nil {
					t.Fatal(err)
				}
				d := agentRegisterDependencies{state: fixedStateDirectory(state), now: time.Now, herdr: &fakeAgentHerdr{}}
				if err := d.retireWorktreeAgents(projects.Projects, tree); err != nil {
					t.Fatal(err)
				}
			} else {
				env := workspaceCleanTestEnv(t)
				env.state = fixedStateDirectory(state)
				env.herdr = func() agentregister.Herdr { return agentregister.Herdr{} }
				if _, err := executeWorkspaceClean(t, work, env); err != nil {
					t.Fatal(err)
				}
			}
			if _, found, err := store.Find(post.Actor); err != nil || found {
				t.Errorf("post with missing directory: found=%t, %v", found, err)
			}
			if life, err := messages.Lifecycle(msg.ID); err != nil || life.Done == nil || life.Done.Actor != assignment.AgentCloseActor {
				t.Errorf("message after retirement: %+v, %v", life, err)
			}
		})
	}
}

func TestRemovingAWorktreeRetiresOnlyAbsentSessionsInsideIt(t *testing.T) {
	root := createAssignmentWorkspace(t)
	projects, err := workspace.DefinedProjects(workspace.SystemDependenciesAt(root), root)
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	store := agentregister.OpenState(state, time.Now)
	tree := filepath.Join(root, "removed")
	for name, dir := range map[string]string{"nested": filepath.Join(tree, "source"), "live": tree, "sibling": tree + "-other"} {
		r := agentregister.Record{Actor: "claude:" + name, Name: name, Role: agentregister.RoleDelegate, Project: "a", Provider: "claude", Cwd: dir, StartedBy: agentregister.StartedByPly}
		if _, err := store.Put(r); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetResume(r.Actor, "w1"); err != nil {
			t.Fatal(err)
		}
	}
	d := agentRegisterDependencies{state: fixedStateDirectory(state), now: time.Now, herdr: &fakeAgentHerdr{agents: []agentwork.Observation{herdrAgent("claude", "live", "p", "t", tree)}}}
	if err := d.retireWorktreeAgents(projects.Projects, tree); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"nested": false, "live": true, "sibling": true} {
		if _, found, err := store.Find("claude:" + name); err != nil || found != want {
			t.Fatalf("worktree removal: %s found=%t, want %t: %v", name, found, want, err)
		}
	}
	env := workspaceCleanTestEnv(t)
	env.state = d.state
	env.herdr = func() agentregister.Herdr { return d.readHerdr().register() }
	work := taskwork.SystemDependencies()
	work.Files = viewCWD{work.Files, root}
	if _, err := executeWorkspaceClean(t, work, env); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Find("claude:sibling"); found || err != nil {
		t.Fatalf("missing directory on next clean: found=%t %v", found, err)
	}
}

func TestWorkspaceCleanKeepsAnAbsentSessionDuringMessageDelivery(t *testing.T) {
	root := createAssignmentWorkspace(t)
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	env := workspaceCleanTestEnv(t)
	env.herdr = func() agentregister.Herdr { return agentregister.Herdr{} }
	state, _ := env.state()
	store := agentregister.OpenState(state, time.Now)
	post, err := store.Put(agentregister.Record{Actor: "claude:resuming", RegisteredPane: "p1", Name: "delegate", Role: agentregister.RoleDelegate, Project: "a", Provider: "claude", Cwd: root, StartedBy: agentregister.StartedByPly})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := agentmessage.LockRecipient(filepath.Join(root, "a", "data", "assignments"), post.Name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = executeWorkspaceClean(t, d, env)
	if releaseErr := lock.Release(); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.Find(post.Actor); err != nil || !ok {
		t.Fatalf("post during delivery: found=%t, %v", ok, err)
	}
	if _, err := executeWorkspaceClean(t, d, env); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.Find(post.Actor); err != nil || ok {
		t.Fatalf("post after delivery: found=%t, %v", ok, err)
	}
}

func TestWorkspaceCleanArchivesOpenMessagesWhenTheirRecipientDies(t *testing.T) {
	root := createAssignmentWorkspace(t)
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	env := workspaceCleanTestEnv(t)
	state, _ := env.state()
	store := agentregister.OpenState(state, time.Now)
	live := agentregister.LiveAgent{Provider: "claude", Session: "live", Pane: "p1"}
	env.herdr = func() agentregister.Herdr { return agentregister.Herdr{Agents: []agentregister.LiveAgent{live}} }
	for _, r := range []struct{ session, name, role string }{
		{"dead", "delegate", "delegate"}, {"live", "shared", "delegate"}, {"old", "shared", "delegate"}, {"planner", "planner", "planner"}, {"asleep", "asleep", "reviewer"},
	} {
		_, err := store.Put(agentregister.Record{Actor: "claude:" + r.session, RegisteredPane: "p-" + r.session, Name: r.name, Role: r.role, Project: "a", Provider: "claude", Cwd: state, StartedBy: agentregister.StartedByPly})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.SetResume("claude:asleep", "w1"); err != nil {
		t.Fatal(err)
	}
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	want := map[string]assignment.State{}
	for _, tc := range []struct {
		to, session, holder string
		state               assignment.State
	}{
		{"delegate", "", "", assignment.StateDone}, {"delegate", "", "claude:dead", assignment.StateDone},
		{"delegate", "", "claude:else", assignment.StateTaken}, {"delegate", "claude:unrelated", "", assignment.StateAvailable},
		{"shared", "", "", assignment.StateAvailable}, {"shared", "claude:old", "", assignment.StateDone},
		{"planner", "", "", assignment.StateAvailable}, {"asleep", "", "", assignment.StateAvailable},
	} {
		var refs []string
		if tc.session != "" {
			refs = []string{agentmessage.SessionRef(tc.session)}
		}
		msg, err := messages.AddMessage("T", "text", []string{"a-app"}, nil, tc.to, "owner", refs...)
		if err != nil {
			t.Fatal(err)
		}
		if tc.holder != "" {
			if _, err := messages.Take(msg.ID, 0, tc.holder); err != nil {
				t.Fatal(err)
			}
		}
		want[msg.ID] = tc.state
	}
	for _, dry := range []bool{true, false} {
		args := []string{"--format", "json"}
		counts := map[string]int{"archived": 3}
		if dry {
			args = append(args, "--dry-run")
			counts = map[string]int{"archived": 0, "would_archive": 3}
		}
		out, err := executeWorkspaceClean(t, d, env, args...)
		var result struct {
			Unanswered map[string]int `json:"unanswered_messages"`
		}
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || !reflect.DeepEqual(result.Unanswered, counts) {
			t.Fatalf("archive counts %v, want %v: %v", result.Unanswered, counts, err)
		}
		all, err := messages.ListAll(assignment.Filter{})
		if err != nil || len(all.Items) != len(want) || len(all.Invalid) > 0 {
			t.Fatalf("all messages: %+v %v", all, err)
		}
		for _, msg := range all.Items {
			if dry && msg.State == assignment.StateDone {
				t.Fatalf("preview archived %s", msg.ID)
			}
			if !dry && (msg.State != want[msg.ID] || (msg.State == assignment.StateDone && msg.Actor != "ply:agent-close")) {
				t.Errorf("%s state=%s actor=%s, want %s", msg.ID, msg.State, msg.Actor, want[msg.ID])
			}
		}
	}
	if _, found, err := store.Find("claude:asleep"); err != nil || !found {
		t.Fatalf("resumable reviewer found=%t: %v", found, err)
	}
}

func TestWorkspaceCleanExpiresCardsFromAnswerOrWithdrawal(t *testing.T) {
	d, root := viewFixture(t)
	if _, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "p", Name: "Project", Wrapper: root}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	hi := humaninput.Dependencies{Workspace: d, Now: func() time.Time { return now }}
	ask := func(key string) string {
		t.Helper()
		q, err := humaninput.AskDraft(hi, root, humaninput.QuestionDraft{Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, ProjectID: "p", PublicationKey: key, ActivityID: "test", ActivityTitle: "Test", Provider: "codex", OriginCWD: root, Text: "Which?", Reason: "Choose.", AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{}})
		if err != nil {
			t.Fatal(err)
		}
		return q.QuestionID
	}
	answer, withdrawn, boundary, waiting := ask("answer"), ask("withdrawn"), ask("boundary"), ask("waiting")
	text := "ok"
	preview, err := humaninput.PreviewAnswer(hi, root, answer, "request-one", humaninput.AnswerValue{AnswerKind: humaninput.AnswerText, Text: &text})
	if err != nil {
		t.Fatal(err)
	}
	if status, err := humaninput.Apply(hi, root, preview.Request); err != nil || status.State != humaninput.StatusRecorded {
		t.Fatalf("apply: %v %v", status, err)
	}
	if _, err := humaninput.Withdraw(hi, root, withdrawn, "Closed"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Nanosecond)
	if _, err := humaninput.Withdraw(hi, root, boundary, "Closed"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(48 * time.Hour)
	if _, err := humaninput.Continue(hi, root, answer, "", "", "Continued"); err != nil {
		t.Fatal(err)
	}
	d.WorkClock = workspaceListClock{now}
	env := workspaceCleanTestEnv(t)
	for _, tc := range []struct {
		args []string
		want string
	}{{[]string{"--dry-run"}, "Would remove 2 cards"}, {nil, "Removed 2 cards"}, {nil, "Removed 0 cards"}} {
		out, err := executeWorkspaceClean(t, d, env, tc.args...)
		if err != nil || !strings.Contains(out, tc.want+"\n") {
			t.Fatalf("clean: %s %v", out, err)
		}
	}
	for _, id := range []string{boundary, waiting} {
		if _, err := humaninput.Show(hi, root, id); err != nil {
			t.Fatal(err)
		}
	}
	work, err := workspace.DefinedProjectWork(root, "p")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{answer, withdrawn} {
		for _, dir := range []string{"questions", "answers", "withdrawals", "continuations", "receipts"} {
			if _, err := os.Lstat(filepath.Join(work.HumanInput(), dir, id+".json")); !os.IsNotExist(err) {
				t.Fatalf("%s/%s: %v", dir, id, err)
			}
		}
	}
}

func TestWorkspaceCleanRemovesLoopRunsEndedMoreThanFortyEightHoursAgo(t *testing.T) {
	d, root := viewFixture(t)
	added, err := workspace.AddProject(d.Dependencies, workspace.ProjectAddInput{ProjectID: "p", Name: "Project", Wrapper: root})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := added.Project.Data().Loop()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"expired", "boundary", "newest"} {
		ended := now.Add(-48*time.Hour - time.Second + time.Duration(i)*time.Second)
		run := loop.Run{Kind: loop.RunKind, SchemaVersion: 1, ID: id, Project: "p", Job: "record", ExitCode: new(1), Status: loop.Failed, StartedAt: ended, Trigger: "schedule", EndedAt: &ended}
		raw, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "runs", run.Job, id+".json")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d.WorkClock = workspaceListClock{now}
	env := workspaceCleanTestEnv(t)
	state, err := env.state()
	if err != nil {
		t.Fatal(err)
	}
	register := agentregister.OpenState(state, time.Now)
	post := agentregister.Record{Actor: "claude:old-job", Name: "old-job", Provider: "claude", Role: "night-job", Project: "p", Cwd: root, LoopRunID: "expired", StartedBy: agentregister.StartedByAgent}
	if _, err := register.Put(post); err != nil {
		t.Fatal(err)
	}
	messagesDir, err := added.Project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	messages := assignment.Open(messagesDir)
	msg, err := messages.AddMessage("Arbeid", "Tekst", []string{"repo"}, nil, post.Name, "owner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Take(msg.ID, 0, post.Actor); err != nil {
		t.Fatal(err)
	}
	env.herdr = func() agentregister.Herdr { return agentregister.Herdr{Error: "offline"} }
	out, err := executeWorkspaceClean(t, d, env)
	if err != nil || !strings.Contains(out, "offline") || !strings.Contains(out, "Removed 0 loop runs") {
		t.Fatalf("clean while uncertain: %s, %v", out, err)
	}
	env.herdr = func() agentregister.Herdr { return agentregister.Herdr{} }
	file := writeInvalidAgentPost(t, filepath.Join(state, "ply", "agents"))
	for _, tc := range []struct {
		args []string
		want string
	}{{[]string{"--dry-run"}, "Would remove 1 loop runs"}, {nil, "Removed 1 loop runs"}, {nil, "Removed 0 loop runs"}} {
		out, err := executeWorkspaceClean(t, d, env, tc.args...)
		if err != nil || !strings.Contains(out, tc.want+"\n") || !strings.Contains(out, file) {
			t.Fatalf("clean: %s %v", out, err)
		}
	}
	if _, ok, err := register.Find(post.Actor); err != nil || ok {
		t.Fatalf("ended job post after clean: %t %v", ok, err)
	}
	if life, err := messages.Lifecycle(msg.ID); err != nil || life.State != assignment.StateAvailable {
		t.Fatalf("message held by the retired session: %+v, %v", life, err)
	}
	store, err := loop.Open("p", added.Project.Data())
	if err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs("record", loop.MaxLimit)
	if err != nil || len(runs) != 2 || runs[0].ID != "newest" || runs[1].ID != "boundary" {
		t.Fatalf("kept %+v, %v", runs, err)
	}
}

func TestWorkspaceCleanKeepsArchivedEpicsWithACardOrAnUnfinishedDelivery(t *testing.T) {
	w := newInWorkWorld(t)
	shown, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	project := shown.Project
	writePublicationDeliveryRecord(t, project, delivery.Record{ID: "failed.code", Status: delivery.StatusInstallFailed, Basis: delivery.BasisMandate})
	writePublicationDeliveryRecord(t, project, delivery.Record{ID: "installed.code", Status: delivery.StatusInstalled, Basis: delivery.BasisMandate})
	if _, err := w.createEpic("work"); err != nil {
		t.Fatal(err)
	}
	w.workspace(t, "task", "create", "asked-task", "--title", "Asked", "--description", "Asked about", "--epic", "work", "--project", "example", "--repo", "code")
	d := humaninput.SystemDependencies()
	d.Now = func() time.Time { return historyTime(1) }
	task := "asked-task"
	ask := humaninput.QuestionDraft{Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, PublicationKey: "clean/asked", ActivityID: "asked", ActivityTitle: "Asked", ProjectID: "example", Provider: "codex", OriginCWD: w.repo, Text: "Which format?", Reason: "Choose a format.", AnswerKind: humaninput.AnswerText, Options: []humaninput.Option{}, BacklogItems: []string{}}
	if _, err := humaninput.AskDraft(d, w.root, ask); err != nil {
		t.Fatal(err)
	}
	repo := "code"
	ask.PublicationKey, ask.ActivityID, ask.TaskID, ask.RepoID = "clean/task", "other", &task, &repo
	if _, err := humaninput.AskDraft(d, w.root, ask); err != nil {
		t.Fatal(err)
	}
	open, err := epicsOpenElsewhere(w.d, w.root, project)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		epic  taskwork.EpicID
		tasks []taskwork.TaskID
		want  bool
	}{
		{"failed", nil, true},
		{"installed", nil, false},
		{"asked", nil, true},
		{"quiet", []taskwork.TaskID{"asked-task"}, true},
		{"quiet", []taskwork.TaskID{"other-task"}, false},
	} {
		if got := open(c.epic, c.tasks); got != c.want {
			t.Errorf("open(%s, %v) = %v, want %v", c.epic, c.tasks, got, c.want)
		}
	}
}

func TestWorkspaceCleanDecidesUnderTheQuestionStoreLock(t *testing.T) {
	w := newInWorkWorld(t)
	shown, err := workspace.ShowProject(w.d.Dependencies, "example")
	if err != nil {
		t.Fatal(err)
	}
	work, err := shown.Project.Work(w.root)
	if err != nil {
		t.Fatal(err)
	}
	var busy []bool
	err = epicGuard(w.d, w.root, shown.Project, work)(func(taskwork.EpicOpenElsewhere) error {
		lock, err := filelock.Acquire(filepath.Join(work.HumanInput(), "store.lock"), filelock.Options{Nonblocking: true})
		if err == nil {
			busy = append(busy, false)
			return lock.Release()
		}
		busy = append(busy, errors.Is(err, filelock.ErrBusy))
		return nil
	})
	if err != nil || !slices.Equal(busy, []bool{true}) {
		t.Fatalf("decided without the question store lock: %v %v", busy, err)
	}
}

func TestWorkspaceCleanRetainsStartingAssignmentUntilItsDelegateCanBeRetired(t *testing.T) {
	post, cwd, live, _ := startAssignment(t, nil, "", "child")
	root := filepath.Dir(filepath.Dir(cwd))
	for _, repo := range []string{"a/app", "a/lib", "b/app"} {
		loopGit(t, filepath.Join(root, repo), "init")
	}
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	taken, err := messages.Take("ASSIGNMENT-1", 0, post.Actor)
	if err != nil {
		t.Fatal(err)
	}
	done, err := messages.Done("ASSIGNMENT-1", taken.Holder.Claim)
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.Parse(time.RFC3339, done.Done.At)
	if err != nil {
		t.Fatal(err)
	}
	work := taskwork.SystemDependencies()
	work.Files = viewCWD{work.Files, root}
	work.WorkClock = workspaceListClock{at.Add(72 * time.Hour)}
	env := workspaceCleanTestEnv(t)
	env.state = systemAbsoluteStateDirectory
	env.herdr = func() agentregister.Herdr { return (agentRegisterDependencies{herdr: live}).readHerdr().register() }
	register := agentregister.Open(registerDirectory(), func() time.Time { return registerNow.Add(time.Hour) })
	if _, err := register.SetResume(post.Actor, "w1"); err != nil {
		t.Fatal(err)
	}
	clean := func(dry bool, wantPost, wantAssignment bool) {
		t.Helper()
		args := []string{"--format", "json"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := executeWorkspaceClean(t, work, env, args...)
		var result workspaceCleanResult
		if err != nil || json.Unmarshal([]byte(out), &result) != nil || len(result.Failures) != 0 {
			t.Fatalf("clean: %s, %v", out, err)
		}
		if _, found, err := register.Find(post.Actor); err != nil || found != wantPost {
			t.Fatalf("post found=%t, want %t: %v", found, wantPost, err)
		}
		if messages.Stored("ASSIGNMENT-1") != wantAssignment {
			t.Fatalf("starting assignment: want stored=%t after %s", wantAssignment, out)
		}
		if dry && result.WouldDelete.Entries != 1 {
			t.Fatalf("preview: %s", out)
		}
	}
	clean(false, true, true)
	successor := post
	successor.Actor = "codex:successor"
	if _, err := register.Put(successor); err != nil {
		t.Fatal(err)
	}
	clean(false, true, true)
	live.agents = nil
	// The other post has no assignment and can resume in its working directory.
	if _, err := register.SetResume(successor.Actor, "w1"); err != nil {
		t.Fatal(err)
	}
	pending, err := messages.AddMessage("Follow-up", "Body", []string{"a-app"}, nil, post.Name, "owner")
	if err != nil {
		t.Fatal(err)
	}
	clean(false, true, true)
	logDir := filepath.Join(root, "a", "data", "assignments", assignment.DeliveryDirectory)
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(logDir, pending.ID+".json")
	retry := fmt.Sprintf(`{"attempts":[{"at":%q,"outcome":"not_delivered","reason":"delivery_in_progress"}]}`, done.Done.At)
	if err := os.WriteFile(logFile, []byte(retry), 0600); err != nil {
		t.Fatal(err)
	}
	clean(false, true, true)
	lifecycle, err := messages.Lifecycle(pending.ID)
	if err != nil || lifecycle.State != assignment.StateAvailable {
		t.Fatalf("message after clean: %s, %v", lifecycle.State, err)
	}
	log := fmt.Sprintf(`{"attempts":[{"at":%q,"session":%q,"outcome":"delivered"}]}`, done.Done.At, post.Actor)
	if err := os.WriteFile(logFile, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	clean(false, true, true)
	taken, err = messages.Take(pending.ID, 0, post.Actor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Done(pending.ID, taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	clean(true, true, true)
	clean(false, false, true)
	clean(false, false, false)
}

type onCleanWarning func()

func (f onCleanWarning) Write(p []byte) (int, error) {
	f()
	return len(p), nil
}

func TestWorkspaceCleanKeepsMessageAddedAfterRetirementDecision(t *testing.T) {
	post, cwd, live, _ := startAssignment(t, nil, "", "child")
	root := filepath.Dir(filepath.Dir(cwd))
	messages := assignment.Open(filepath.Join(root, "a", "data", "assignments"))
	taken, err := messages.Take("ASSIGNMENT-1", 0, post.Actor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := messages.Done("ASSIGNMENT-1", taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	if _, err := agentregister.Open(registerDirectory(), time.Now).SetResume(post.Actor, "w1"); err != nil {
		t.Fatal(err)
	}
	live.agents = nil
	env := workspaceCleanTestEnv(t)
	env.state = systemAbsoluteStateDirectory
	env.herdr = func() agentregister.Herdr { return (agentRegisterDependencies{herdr: live}).readHerdr().register() }
	d := workspace.SystemDependenciesAt(root)
	project, err := resolveAssignmentProject(d, "a")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := inboxV2Directory(d, "a")
	if err != nil {
		t.Fatal(err)
	}
	broken := filepath.Join(dir, "owner", "v2")
	if err := os.MkdirAll(broken, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(broken, "names.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	var id string
	addAfterDecision := onCleanWarning(func() {
		if id != "" {
			return
		}
		msg, err := messages.AddMessage("Follow-up", "Body", []string{"a-app"}, nil, post.Name, "owner")
		if err != nil {
			t.Fatal(err)
		}
		id = msg.ID
	})
	var result workspaceCleanResult
	result.cleanAgentPosts(env, []workspace.ProjectRecord{project}, time.Now, addAfterDecision)
	if len(result.Failures) != 0 || id == "" {
		t.Fatalf("retirement: %+v, pending message %q", result.Failures, id)
	}
	if _, found, err := agentregister.Open(registerDirectory(), time.Now).Find(post.Actor); err != nil || found {
		t.Fatalf("retired post: found=%t, %v", found, err)
	}
	if life, err := messages.Lifecycle(id); err != nil || life.State != assignment.StateAvailable {
		t.Fatalf("message saved after the decision: %+v, %v", life, err)
	}
}
