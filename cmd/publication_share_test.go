package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/agentlaunch"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/publication"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type fakeLaunch struct {
	config   folderTrustConfig
	checkCwd func(string)
	calls    []agentlaunch.Request
	result   agentlaunch.Result
	err      error
	// workspaces are the Herdr workspace IDs by label; findErr fails each
	// lookup, and finds are the labels looked up.
	workspaces map[string]string
	findErr    error
	finds      []string
	// duringFind and duringStart run inside the lookup and the start.
	duringFind, duringStart func()
}

func (f *fakeLaunch) find(_ context.Context, _, label string) (string, error) {
	f.finds = append(f.finds, label)
	if f.duringFind != nil {
		f.duringFind()
	}
	return f.workspaces[label], f.findErr
}

func (f *fakeLaunch) start(_ context.Context, in agentlaunch.Request) (agentlaunch.Result, error) {
	if f.checkCwd != nil {
		f.checkCwd(in.Cwd)
	}
	f.calls = append(f.calls, in)
	if f.duringStart != nil {
		f.duringStart()
	}
	return f.result, f.err
}

func runShare(t *testing.T, cwd string, launch *fakeLaunch, args ...string) (publication.Share, error) {
	t.Helper()
	t.Setenv("HERDR_ENV", "1")
	config := launch.config
	if config == nil {
		config = systemFolderTrustConfig
	}
	command := newPublicationCommandWith(workspace.SystemDependenciesAt(cwd), systemAbsoluteStateDirectory, config, launch.start, launch.find, noQuestionDisplay)
	command.SilenceUsage, command.SilenceErrors = true, true
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs(append(args, "--format", "json"))
	err := command.Execute()
	var share publication.Share
	if stdout.Len() > 0 {
		if decodeErr := json.Unmarshal(stdout.Bytes(), &share); decodeErr != nil {
			t.Fatalf("share json %q: %v", stdout.String(), decodeErr)
		}
	}
	return share, err
}

func TestPublicationShareStartsOneClaudeInTheRunDirectory(t *testing.T) {
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "graf", map[string]string{"index.html": "graf"})
	v := publishJSON(t, root, "--repo", "a-app", "--category", "code-health-history", "--dir", dir, "--entry", "index.html", "--title", "graf")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launch := &fakeLaunch{result: agentlaunch.Result{State: "agent_observed", Pane: "p1", Tab: "t1", Agent: "claude", Session: "s1"}}
	args := []string{"share", "--project", "a", "--repo", "a-app", "--category", "code-health-history", "--claude-bin", exe, "--herdr-bin", exe, "--actor", "plyapp-server"}
	launch.config, launch.checkCwd = checkLaunchTrust(t, "claude")
	share, err := runShare(t, root, launch, args...)
	if err != nil || share.Kind != publication.ShareKind || share.State != publication.ShareStatePending || share.Run != v.Run ||
		share.Session == nil || share.Session.Pane != "p1" || share.Session.ID != "s1" || share.Actor != "plyapp-server" {
		t.Fatalf("share %+v %v", share, err)
	}
	if len(launch.calls) != 1 {
		t.Fatalf("launches %d", len(launch.calls))
	}
	in := launch.calls[0]
	wantPrompt := "/ply-publication-share --project a --workspace " + root + " --repo a-app --category code-health-history --run " + v.Run
	if in.Agent != "claude" || in.Executable != exe || in.Cwd != v.Path || in.Workspace != "" || in.NewWorkspace != "ply-publication-share" || in.InitialPrompt != wantPrompt ||
		in.Label != "share a-app/code-health-history" || !slices.Contains(in.Env, "PLY_ACTOR=claude:publication-share") {
		t.Fatalf("launch %+v", in)
	}
	if _, err := runShare(t, root, launch, args...); err == nil {
		t.Fatal("second share while pending")
	} else {
		requirePublicationClass(t, err, publication.ClassSharePending)
	}
	result := []string{"share-result", "--project", "a", "--repo", "a-app", "--category", "code-health-history", "--run", v.Run, "--url", "https://claude.ai/artifact/Abc_1-2"}
	shared, err := runShare(t, root, launch, result...)
	if err != nil || shared.State != publication.ShareStateShared || *shared.URL != "https://claude.ai/artifact/Abc_1-2" {
		t.Fatalf("result %+v %v", shared, err)
	}
	if again, err := runShare(t, root, launch, args...); err != nil || again.State != publication.ShareStateShared || len(launch.calls) != 1 {
		t.Fatalf("same run again %+v %v %d", again, err, len(launch.calls))
	}
	list := listJSON(t, root, "--project", "a")
	if len(list.Items) != 1 || list.Items[0].Share == nil || *list.Items[0].Share.SharedRun != v.Run {
		t.Fatalf("list %+v", list.Items)
	}
}

func TestPublicationShareRecordsTheLaunchOutcome(t *testing.T) {
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "graf", map[string]string{"index.html": "graf"})
	publishJSON(t, root, "--category", "code-health-history", "--dir", dir, "--entry", "index.html", "--title", "graf")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"share", "--project", "a", "--category", "code-health-history", "--claude-bin", exe, "--herdr-bin", exe}
	failed, err := runShare(t, root, &fakeLaunch{result: agentlaunch.Result{State: "not_started"}, err: errors.New("launch requires a Herdr-managed caller")}, args...)
	requirePublicationClass(t, err, publication.ClassShareLaunchFailed)
	if failed.State != publication.ShareStateFailed || failed.Error == nil || *failed.Error != "launch requires a Herdr-managed caller" || failed.Session != nil {
		t.Fatalf("failed %+v", failed)
	}
	unknown, err := runShare(t, root, &fakeLaunch{result: agentlaunch.Result{State: "submission_unknown", Pane: "p2", Tab: "t2", EffectUnknown: true}, err: errors.New("timeout")}, args...)
	requirePublicationClass(t, err, publication.ClassShareLaunchFailed)
	if unknown.State != publication.ShareStateUnknown || unknown.Session == nil || unknown.Session.Pane != "p2" {
		t.Fatalf("unknown %+v", unknown)
	}
	if _, err := runShare(t, root, &fakeLaunch{}, args...); err == nil {
		t.Fatal("share while unknown")
	} else {
		requirePublicationClass(t, err, publication.ClassSharePending)
	}
}

func TestPublicationShareChecksBeforeAnyEffect(t *testing.T) {
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launch := &fakeLaunch{}
	_, err = runShare(t, root, launch, "share", "--project", "a", "--category", "code-health-history", "--claude-bin", exe, "--herdr-bin", exe)
	requirePublicationClass(t, err, publication.ClassNotFound)
	_, err = runShare(t, root, launch, "share", "--project", "a", "--repo", "b-app", "--category", "x", "--claude-bin", exe, "--herdr-bin", exe)
	requirePublicationClass(t, err, publication.ClassInvalidArguments)
	_, err = runShare(t, root, launch, "share-result", "--project", "a", "--category", "x", "--run", "20261128T000000000Z-00000000")
	requirePublicationClass(t, err, publication.ClassInvalidArguments) // neither --url nor --error
	dir := producerDir(t, root, "graf", map[string]string{"index.html": "graf"})
	publishJSON(t, root, "--category", "x", "--dir", dir, "--entry", "index.html", "--title", "graf")
	command := newPublicationCommandWith(workspace.SystemDependenciesAt(root), systemAbsoluteStateDirectory, systemFolderTrustConfig, launch.start, launch.find, noQuestionDisplay)
	command.SilenceUsage, command.SilenceErrors = true, true
	command.SetOut(&bytes.Buffer{})
	command.SetArgs([]string{"share", "--project", "a", "--category", "x", "--claude-bin", exe, "--herdr-bin", exe})
	t.Setenv("HERDR_ENV", "")
	requirePublicationClass(t, command.Execute(), publication.ClassInvalidArguments)
	if v, err := runPublication(t, root, "show", "--project", "a", "--category", "x", "--format", "json"); err != nil || !strings.Contains(v, `"share": null`) {
		t.Fatalf("a refused caller reserved the share: %s %v", v, err)
	}
	if len(launch.calls) != 0 {
		t.Fatal("launched")
	}
}

// A stored run is data, not a working directory: the share agent gets no
// write locations in it, also where Git ignores .build/ in the run directory.
func TestPublicationShareCreatesNoBuildDirInTheRunDirectory(t *testing.T) {
	root := createAssignmentWorkspace(t)
	ignoreBuildDir(t, root)
	dir := producerDir(t, root, "graf", map[string]string{"index.html": "graf"})
	v := publishJSON(t, root, "--repo", "a-app", "--category", "code-health-history", "--dir", dir, "--entry", "index.html", "--title", "graf")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launch := &fakeLaunch{result: agentlaunch.Result{State: "agent_observed", Pane: "p1", Tab: "t1", Agent: "claude", Session: "s1"}}
	if _, err := runShare(t, root, launch, "share", "--project", "a", "--repo", "a-app", "--category", "code-health-history", "--claude-bin", exe, "--herdr-bin", exe); err != nil {
		t.Fatal(err)
	}
	if len(launch.calls) != 1 || !slices.Equal(launch.calls[0].Env, []string{"PLY_ACTOR=claude:publication-share"}) {
		t.Fatalf("launches %+v", launch.calls)
	}
	if _, err := os.Lstat(filepath.Join(v.Path, ".build")); !os.IsNotExist(err) {
		t.Fatalf("the run directory got .build: %v", err)
	}
}

// The share tab opens in the Herdr workspace labelled with the path's agent,
// or ply-publication-share without one, as ply agent start finds it; a
// missing workspace is created by the launch. A failed lookup ends the
// reserved attempt as failed.
func TestPublicationShareOpensInTheWorkspaceOfTheAgent(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, agent, label string
		workspaces         map[string]string
		workspace, create  string
		findErr            error
	}{
		{name: "agent workspace exists", agent: "b-plan", label: "b-plan", workspaces: map[string]string{"b-plan": "w9", "ply-publication-share": "w4"}, workspace: "w9"},
		{name: "agent workspace missing", agent: "b-plan", label: "b-plan", workspaces: map[string]string{"ply-publication-share": "w4"}, create: "b-plan"},
		{name: "share workspace exists", label: "ply-publication-share", workspaces: map[string]string{"ply-publication-share": "w4"}, workspace: "w4"},
		{name: "lookup fails", agent: "b-plan", label: "b-plan", findErr: errors.New("herdr_workspace_ambiguous: 2 Herdr workspaces are labelled b-plan")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := createAssignmentWorkspace(t)
			dir := producerDir(t, root, "graf", map[string]string{"index.html": "graf"})
			publish := []string{"--category", "x", "--dir", dir, "--entry", "index.html", "--title", "graf"}
			args := []string{"share", "--project", "a", "--category", "x", "--claude-bin", exe, "--herdr-bin", exe}
			if tc.agent != "" {
				publish = append(publish, "--agent", tc.agent)
				args = append(args, "--agent", tc.agent)
			}
			publishJSON(t, root, publish...)
			launch := &fakeLaunch{result: agentlaunch.Result{State: "agent_observed", Pane: "p1", Tab: "t1", Agent: "claude", Session: "s1"}, workspaces: tc.workspaces, findErr: tc.findErr}
			share, err := runShare(t, root, launch, args...)
			if !slices.Equal(launch.finds, []string{tc.label}) {
				t.Fatalf("looked up %q, want %q", launch.finds, tc.label)
			}
			if tc.findErr != nil {
				if err == nil || !strings.Contains(err.Error(), "herdr_workspace_ambiguous") || len(launch.calls) != 0 {
					t.Fatalf("err %v, launches %d", err, len(launch.calls))
				}
				// The failed lookup ends the reserved attempt as failed.
				if share.State != publication.ShareStateFailed || share.Error == nil || !strings.Contains(*share.Error, "herdr_workspace_ambiguous") {
					t.Fatalf("share %+v", share)
				}
				return
			}
			if err != nil || len(launch.calls) != 1 {
				t.Fatalf("share: %v, launches %d", err, len(launch.calls))
			}
			if in := launch.calls[0]; in.Workspace != tc.workspace || in.NewWorkspace != tc.create {
				t.Fatalf("launch in workspace %q, new %q; want %q, %q", in.Workspace, in.NewWorkspace, tc.workspace, tc.create)
			}
		})
	}
}

func TestPublicationShareHasNoHerdrWorkspaceFlag(t *testing.T) {
	root := createAssignmentWorkspace(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	launch := &fakeLaunch{}
	_, err = runShare(t, root, launch, "share", "--project", "a", "--category", "x", "--herdr-workspace", "w7", "--claude-bin", exe, "--herdr-bin", exe)
	if err == nil || !strings.HasSuffix(err.Error(), "unknown flag: --herdr-workspace") || len(launch.finds) != 0 {
		t.Fatalf("err %v, finds %q", err, launch.finds)
	}
}

// Finding and creating the share's workspace is one step for every Ply
// process on the machine: the lock is held through the lookup and the start
// that may create the workspace, so two first shares create one workspace.
func TestPublicationShareHoldsTheWorkspaceLockThroughLookupAndStart(t *testing.T) {
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "graf", map[string]string{"index.html": "graf"})
	publishJSON(t, root, "--category", "x", "--dir", dir, "--entry", "index.html", "--title", "graf")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if err != nil {
		t.Fatal(err)
	}
	held := func(step string) func() {
		return func() {
			lock, err := filelock.Acquire(filepath.Join(state, shareWorkspaceLock), filelock.Options{Nonblocking: true})
			if err == nil {
				lock.Release()
				t.Errorf("the workspace lock is free during the %s", step)
			} else if !errors.Is(err, filelock.ErrBusy) {
				t.Errorf("lock during the %s: %v", step, err)
			}
		}
	}
	launch := &fakeLaunch{result: agentlaunch.Result{State: "agent_observed", Pane: "p1", Tab: "t1", Agent: "claude", Session: "s1"},
		duringFind: held("lookup"), duringStart: held("start")}
	if _, err := runShare(t, root, launch, "share", "--project", "a", "--category", "x", "--claude-bin", exe, "--herdr-bin", exe); err != nil || len(launch.calls) != 1 {
		t.Fatalf("share: %v, launches %d", err, len(launch.calls))
	}
}

// A run the path already shows is returned from the share record, before
// Herdr is asked, so a failing lookup does not stop it.
func TestPublicationShareOfASharedRunAsksNoHerdr(t *testing.T) {
	root := createAssignmentWorkspace(t)
	dir := producerDir(t, root, "graf", map[string]string{"index.html": "graf"})
	v := publishJSON(t, root, "--category", "x", "--dir", dir, "--entry", "index.html", "--title", "graf")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"share", "--project", "a", "--category", "x", "--claude-bin", exe, "--herdr-bin", exe}
	if _, err := runShare(t, root, &fakeLaunch{result: agentlaunch.Result{State: "agent_observed", Pane: "p1", Tab: "t1", Agent: "claude", Session: "s1"}}, args...); err != nil {
		t.Fatal(err)
	}
	if _, err := runShare(t, root, &fakeLaunch{}, "share-result", "--project", "a", "--category", "x", "--run", v.Run, "--url", "https://claude.ai/artifact/Abc"); err != nil {
		t.Fatal(err)
	}
	failing := &fakeLaunch{findErr: errors.New("herdr_workspace_ambiguous: 2 Herdr workspaces are labelled ply-publication-share")}
	share, err := runShare(t, root, failing, args...)
	if err != nil || share.State != publication.ShareStateShared || len(failing.finds) != 0 || len(failing.calls) != 0 {
		t.Fatalf("share %+v %v, finds %q", share, err, failing.finds)
	}
}
