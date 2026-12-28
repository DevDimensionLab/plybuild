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
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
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

// Clean removes gone agent posts that have not changed for 30 days from the
// machine state and leaves the notification state alone.
func TestWorkspaceCleanRemovesOldPostsOfGoneAgents(t *testing.T) {
	t.Parallel()
	for _, dry := range []bool{false, true} {
		t.Run(fmt.Sprintf("dry=%v", dry), func(t *testing.T) {
			d, _ := viewFixture(t)
			now := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
			d.WorkClock = workspaceListClock{now}
			old, recent := now.Add(-31*24*time.Hour), now.Add(-29*24*time.Hour)
			state := t.TempDir()
			notifications := filepath.Join(state, "ply", "agent-notifications")
			touch := func(path string, at time.Time) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, at, at); err != nil {
					t.Fatal(err)
				}
			}
			oldActivity := filepath.Join(notifications, "old-activity")
			touch(filepath.Join(oldActivity, "notification-events", "e.json"), old)
			for _, dir := range []string{filepath.Join(oldActivity, "notification-events"), oldActivity} {
				if err := os.Chtimes(dir, old, old); err != nil {
					t.Fatal(err)
				}
			}
			store := agentregister.OpenState(state, func() time.Time { return now })
			post := func(session string, at time.Time) string {
				t.Helper()
				before, _ := filepath.Glob(filepath.Join(state, "ply", "agents", "*.json"))
				if _, err := store.Put(agentregister.Record{Actor: "claude:" + session, Name: session, Role: "delegate", Provider: "claude", Cwd: state, StartedBy: agentregister.StartedByAgent}); err != nil {
					t.Fatal(err)
				}
				after, _ := filepath.Glob(filepath.Join(state, "ply", "agents", "*.json"))
				for _, m := range after {
					if !slices.Contains(before, m) {
						if err := os.Chtimes(m, at, at); err != nil {
							t.Fatal(err)
						}
						return m
					}
				}
				t.Fatalf("no post file for %s", session)
				return ""
			}
			goneOld, goneRecent, liveOld := post("gone-old", old), post("gone-recent", recent), post("live-old", old)
			env := workspaceCleanTestEnv(t)
			env.state = func() (string, error) { return state, nil }
			env.herdr = func() agentregister.Herdr {
				return agentregister.Herdr{Agents: []agentregister.LiveAgent{{Provider: "claude", Session: "live-old", Pane: "w1:p1"}}}
			}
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
			if len(result.Failures) != 0 {
				t.Fatalf("failures: %s", out)
			}
			if dry {
				if result.WouldDelete.Entries != 1 || !slices.Contains(result.WouldDelete.Paths, goneOld) {
					t.Fatalf("dry run: %s", out)
				}
			} else if result.Deleted.Entries != 1 {
				t.Fatalf("deleted: %s", out)
			}
			for _, path := range []string{oldActivity, goneRecent, liveOld} {
				if _, err := os.Stat(path); err != nil {
					t.Errorf("wanted to keep %s: %v", path, err)
				}
			}
			for _, path := range []string{goneOld} {
				_, err := os.Stat(path)
				if dry && err != nil || !dry && !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("unexpected state of %s: %v", path, err)
				}
			}
		})
	}
}

// Clean keeps every agent post when Herdr cannot be read.
func TestWorkspaceCleanKeepsAgentPostsWithoutHerdr(t *testing.T) {
	t.Parallel()
	d, _ := viewFixture(t)
	now := time.Date(2026, 12, 25, 4, 0, 0, 0, time.UTC)
	d.WorkClock = workspaceListClock{now}
	state := t.TempDir()
	store := agentregister.OpenState(state, func() time.Time { return now })
	if _, err := store.Put(agentregister.Record{Actor: "claude:gone", Name: "gone", Role: "delegate", Provider: "claude", Cwd: state, StartedBy: agentregister.StartedByAgent}); err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(filepath.Join(state, "ply", "agents", "*.json"))
	old := now.Add(-60 * 24 * time.Hour)
	if len(matches) != 1 || os.Chtimes(matches[0], old, old) != nil {
		t.Fatal("post fixture")
	}
	env := workspaceCleanTestEnv(t)
	env.state = func() (string, error) { return state, nil }
	env.herdr = func() agentregister.Herdr { return agentregister.Herdr{Error: "herdr unavailable"} }
	if _, err := executeWorkspaceClean(t, d, env, "--format", "json"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(matches[0]); err != nil {
		t.Fatalf("post removed without Herdr: %v", err)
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
	want := `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Slettet","value":1,"effect":"removed"},{"label":"Slettede oppdrag","value":0,"effect":"removed"},{"label":"Slettede ubesvarte meldinger","value":0,"effect":"removed"},{"label":"Slettede kort","value":0,"effect":"removed"},{"label":"Slettede kjøringer","value":0,"effect":"removed"},{"label":"Arkiverte Tasks","value":0,"effect":"changed"},{"label":"Epics flyttet til arkivet","value":0,"effect":"changed"}]}` + "\n"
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
			want := fmt.Sprintf(`{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Slettet","value":0,"effect":"removed"},{"label":"Slettede oppdrag","value":%d,"effect":"removed"},{"label":"Slettede ubesvarte meldinger","value":0,"effect":"removed"},{"label":"Slettede kort","value":0,"effect":"removed"},{"label":"Slettede kjøringer","value":0,"effect":"removed"},{"label":"Arkiverte Tasks","value":0,"effect":"changed"},{"label":"Epics flyttet til arkivet","value":0,"effect":"changed"}]}`, removedCount) + "\n"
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

func TestWorkspaceCleanExpiresUntakenMessagesAfterObservedAbsence(t *testing.T) {
	root := createAssignmentWorkspace(t)
	d := taskwork.SystemDependencies()
	d.Files = viewCWD{d.Files, root}
	var definitions workspacedef.Definitions
	if err := json.Unmarshal([]byte(assignmentDefinitions), &definitions); err != nil {
		t.Fatal(err)
	}
	definitions.Projects[0].Agents = []workspacedef.Agent{folderAgent("defined", "a-app")}
	data, err := json.Marshal(definitions)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, workspacedef.File), data, 0o600); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "a", "data", "assignments")
	origin := time.Date(2026, 12, 1, 1, 2, 3, 456789000, time.UTC)
	now := origin.Add(-72 * time.Hour)
	env := workspaceCleanTestEnv(t)
	state, _ := env.state()
	store := agentregister.OpenState(state, func() time.Time { return now })
	post := func(actor, name, role string) {
		t.Helper()
		_, err := store.Put(agentregister.Record{Actor: "claude:" + actor, Name: name, Role: role, Project: "a", Provider: "claude", Cwd: state, StartedBy: agentregister.StartedByPly})
		if err != nil {
			t.Fatal(err)
		}
	}
	names := []string{"delegate", "developer", "reviewer", "taken", "planner", "defined", "unknown", "owner", "ply:build", "loop:run", "active", "restarted", "returned", "unknown-session"}
	for _, name := range []string{"delegate", "taken", "defined", "active", "restarted", "returned"} {
		post(name, name, "delegate")
	}
	for _, role := range []string{"developer", "reviewer", "planner"} {
		post(role, role, role)
	}
	post("second", "active", "developer")
	herdr := agentregister.Herdr{Agents: []agentregister.LiveAgent{{Provider: "claude", Session: "second", Pane: "p1"}}}
	env.herdr = func() agentregister.Herdr { return herdr }
	messages := assignment.Open(directory)
	ids := make(map[string]string)
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(now))
		for _, name := range names {
			to := name
			var refs []string
			if name == "unknown-session" {
				to = "delegate"
				refs = []string{agentmessage.SessionRef("claude:unknown")}
			}
			message, err := messages.AddMessage("T", "x", []string{"a-app"}, nil, to, "owner", refs...)
			if err != nil {
				t.Fatal(err)
			}
			ids[name] = message.ID
			if name == "taken" || name == "reviewer" {
				l, err := messages.Take(message.ID, 0, "reader")
				if err != nil {
					t.Fatal(err)
				}
				if name == "reviewer" {
					if _, err := messages.Release(message.ID, l.Holder.Claim); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	})
	clean := func(at time.Time, dry bool) string {
		t.Helper()
		now = at
		posts, err := filepath.Glob(filepath.Join(state, "ply", "agents", "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range posts {
			if err := os.Chtimes(path, origin, origin); err != nil {
				t.Fatal(err)
			}
		}
		d.WorkClock = workspaceListClock{now}
		args := []string{}
		if dry {
			args = append(args, "--dry-run")
		}
		out, err := executeWorkspaceClean(t, d, env, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	clean(origin.Add(-time.Hour*60), true)
	clean(origin, false)
	clean(origin.Add(47*time.Hour), false)
	herdr.Agents = append(herdr.Agents, agentregister.LiveAgent{Provider: "claude", Session: "returned", Pane: "p2"})
	clean(origin.Add(48*time.Hour), false)
	herdr.Agents = herdr.Agents[:1]
	post("restarted", "restarted", "delegate")
	after := origin.Add(48*time.Hour + time.Nanosecond)
	herdr.Error = "unavailable"
	clean(after, false)
	herdr.Error = ""
	text := clean(after, true)
	for _, name := range names {
		if _, err := os.Stat(filepath.Join(directory, ids[name]+".json")); err != nil {
			t.Errorf("before deletion, %s: %v", name, err)
		}
	}
	receipt := loopResultFile(t)
	out := clean(after, false)
	if got := readLoopResult(t, receipt); !strings.Contains(got, `{"label":"Slettede ubesvarte meldinger","value":3,"effect":"removed"}`) {
		t.Errorf("receipt %s", got)
	}
	for _, name := range names {
		_, err := os.Stat(filepath.Join(directory, ids[name]+".json"))
		expired := name == "delegate" || name == "developer" || name == "reviewer"
		if (expired && !errors.Is(err, fs.ErrNotExist)) || (!expired && err != nil) {
			t.Errorf("%s: stat error %v", name, err)
		}
	}
	if !strings.Contains(text, "Would remove 3 unanswered messages") || !strings.Contains(out, "Removed 3 unanswered messages") {
		t.Errorf("preview %s, apply %s", text, out)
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
		run := loop.Run{Kind: loop.RunKind, SchemaVersion: 1, ID: id, Project: "p", Job: "record", Status: loop.Failed, StartedAt: ended, Trigger: "schedule", EndedAt: &ended}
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
	for _, tc := range []struct {
		args []string
		want string
	}{{[]string{"--dry-run"}, "Would remove 1 loop runs"}, {nil, "Removed 1 loop runs"}, {nil, "Removed 0 loop runs"}} {
		out, err := executeWorkspaceClean(t, d, env, tc.args...)
		if err != nil || !strings.Contains(out, tc.want+"\n") {
			t.Fatalf("clean: %s %v", out, err)
		}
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
