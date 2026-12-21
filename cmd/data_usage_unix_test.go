//go:build !windows

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// awaitDataUsage waits for a run in a goroutine; the deadline only keeps a
// broken run from hanging the suite.
func awaitDataUsage(t *testing.T, done <-chan [2]string) (string, string) {
	t.Helper()
	select {
	case got := <-done:
		return got[0], got[1]
	case <-time.After(60 * time.Second):
		t.Fatal("ply data usage did not return")
	}
	return "", ""
}

// The Herdr servers of all markers share one budget: each is asked at once,
// and a server that has not answered when the budget ends is unknown.
func TestDataUsageAsksEveryHerdrWithinOneBudget(t *testing.T) {
	root := newAssignmentWorkspace(t)
	state := fixedStateDirectory(t.TempDir())
	tmp := filepath.Join(root, ".build", "tmp")
	dir := t.TempDir()
	hold := filepath.Join(dir, "hold")
	writeSized(t, hold, 0)
	t.Cleanup(func() { _ = os.Remove(hold) })
	script := "#!/bin/sh\necho $$ > \"" + dir + "/entered-$(basename \"$HERDR_SOCKET_PATH\")\"\n" +
		"while [ -f " + hold + " ]; do sleep 0.01; done\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "herdr"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// The test ends the budget itself, so the result does not depend on the clock.
	budget := agentTempHerdrBudget
	agentTempHerdrBudget = time.Hour
	t.Cleanup(func() { agentTempHerdrBudget = budget })
	ids := []string{"0000aaaa", "0000bbbb", "0000cccc", "0000dddd"}
	for _, id := range ids {
		writeSized(t, filepath.Join(tmp, id, "f"), 1)
		if err := os.WriteFile(filepath.Join(tmp, id+".json"), []byte(agentTempMarkerJSON("term-1", "/herdr/"+id+".sock", "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan [2]string, 1)
	go func() {
		out, err := runDataUsageWith(ctx, workspace.SystemDependencies(), state, "usage", "--format", "json")
		done <- [2]string{out, fmt.Sprint(err)}
	}()
	// Every server is asked while the first one still waits.
	deadline := time.Now().Add(60 * time.Second)
	pids := map[string]int{}
	for len(pids) < len(ids) {
		if time.Now().After(deadline) {
			t.Fatalf("Herdr asked on %v; want every socket at once", pids)
		}
		for _, id := range ids {
			if raw, err := os.ReadFile(filepath.Join(dir, "entered-"+id+".sock")); err == nil && strings.HasSuffix(string(raw), "\n") {
				var pid int
				fmt.Sscan(string(raw), &pid)
				pids[id] = pid
			}
		}
		time.Sleep(time.Millisecond)
	}
	for id, pid := range pids {
		if err := syscall.Kill(pid, 0); err != nil {
			t.Fatalf("Herdr on %s ended before the budget: %v", id, err)
		}
	}
	select {
	case got := <-done:
		t.Fatalf("returned before the budget ended: %v", got)
	default:
	}
	cancel()
	out, errText := awaitDataUsage(t, done)
	if errText != "<nil>" {
		t.Fatalf("err %s", errText)
	}
	rows := agentTempRows(t, out)
	for _, id := range ids {
		if rows["agent-tmp/"+id] != "unknown" {
			t.Fatalf("rows %v; want unknown", rows)
		}
	}
	// The ended reads leave no Herdr behind; hold is still there.
	deadline = time.Now().Add(60 * time.Second)
	for id, pid := range pids {
		for syscall.Kill(pid, 0) != syscall.ESRCH {
			if time.Now().After(deadline) {
				t.Fatalf("Herdr on %s (pid %d) is left after the run", id, pid)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// A marker that is no regular file is never opened: the row is unknown.
func TestDataUsageDoesNotOpenAMarkerThatIsNoRegularFile(t *testing.T) {
	root := newAssignmentWorkspace(t)
	state := fixedStateDirectory(t.TempDir())
	tmp := filepath.Join(root, ".build", "tmp")
	dataUsageHerdr(t, map[string][]string{testHerdrSocket: {"term-1"}})
	writeSized(t, filepath.Join(tmp, "0000aaaa", "f"), 3)
	if err := syscall.Mkfifo(filepath.Join(tmp, "0000aaaa.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSized(t, filepath.Join(tmp, "0000bbbb", "f"), 4)
	if err := os.Symlink(filepath.Join(root, "marker"), filepath.Join(tmp, "0000bbbb.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "marker"), []byte(agentTempMarkerJSON("term-1", testHerdrSocket, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan [2]string, 1)
	go func() {
		out, err := runDataUsageWith(context.Background(), workspace.SystemDependencies(), state, "usage", "--format", "json")
		done <- [2]string{out, fmt.Sprint(err)}
	}()
	out, errText := awaitDataUsage(t, done)
	if errText != "<nil>" {
		t.Fatalf("err %s", errText)
	}
	if rows := agentTempRows(t, out); rows["agent-tmp/0000aaaa"] != "unknown" || rows["agent-tmp/0000bbbb"] != "unknown" {
		t.Fatalf("rows %v", rows)
	}
}
