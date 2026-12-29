package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/plybuild/ply-testkit/wait"
)

func installFake(t *testing.T, dir, provider string) {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		provider += ".exe"
	}
	if err := os.Link(path, filepath.Join(dir, provider)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	t.Setenv("PLY_TEST_LOOP_AGENT", "reply")
}

func fakeLoopAgent() int {
	switch os.Getenv("PLY_TEST_LOOP_AGENT") {
	case "hang":
		child := exec.Command(os.Args[0])
		child.Env = append(os.Environ(), "PLY_TEST_LOOP_AGENT=descendant")
		if err := child.Run(); err != nil {
			return 90
		}
		return 0
	case "runner":
		root, err := os.Getwd()
		if err != nil {
			return 99
		}
		store, err := Open("test", projectdata.For("test", root))
		if err != nil || os.Setenv("PLY_TEST_LOOP_AGENT", "descendant") != nil {
			return 99
		}
		if _, err := store.Run(context.Background(), "sweep", "manual"); err != nil {
			return 99
		}
		return 0
	case "descendant":
		connection, err := net.Dial("unix", os.Getenv("PLY_TEST_LOOP_SOCKET"))
		if err != nil {
			return 91
		}
		defer connection.Close()
		_, err = io.Copy(io.Discard, connection)
		if err != nil {
			return 92
		}
		return 0
	}
	prompt, err := io.ReadAll(os.Stdin)
	env := strings.Join([]string{os.Getenv("PLY_LOOP_RUN_ID"), os.Getenv("PLY_LOOP_LAST_OK_AT"), string(prompt)}, "\n")
	if err != nil || os.WriteFile("agent-env", []byte(env), 0o600) != nil ||
		os.WriteFile("agent-epic", []byte(os.Getenv("PLY_LOOP_EPIC")), 0o600) != nil {
		return 93
	}
	if os.Getenv("PLY_TEST_AGENT_EXIT") != "" {
		return 1
	}
	reply := os.Getenv("PLY_TEST_AGENT_REPLY")
	switch strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") {
	case "claude":
		if !slices.Equal(os.Args[1:], []string{"-p", "--output-format", "json"}) {
			return 94
		}
		if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"result": reply}); err != nil {
			return 95
		}
	case "codex":
		args := os.Args[1:]
		if len(args) != 8 || !slices.Equal(args[:6], []string{"exec", "-m", "test-model", "--test-value", "one value", "-o"}) || args[7] != "-" {
			return 96
		}
		if err := os.WriteFile(args[6], []byte(reply), 0o600); err != nil {
			return 97
		}
	default:
		return 98
	}
	return 0
}

func TestRunLeaseAndTimeoutKillTheAgentGroup(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	t.Chdir(job.CWD)
	listener := agentListener(t)
	installFake(t, job.CWD, "claude")
	t.Setenv("PLY_TEST_LOOP_AGENT", "hang")
	ctx, expire := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	finished := make(chan struct{})
	defer func() {
		expire(context.Canceled)
		<-finished
	}()
	go func() {
		defer close(finished)
		run, err := store.Run(ctx, job.ID, "manual")
		if run.Status != "timeout" {
			err = fmt.Errorf("run status = %q, %w", run.Status, err)
		}
		done <- err
	}()
	connection, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	_, err = store.Run(context.Background(), job.ID, "manual")
	requireCode(t, err, "already_running")
	requireCode(t, store.Remove(job.ID), "already_running")
	jobs, err := store.Jobs()
	if err != nil || len(jobs) != 1 || !jobs[0].Running || jobs[0].LastRun == nil || jobs[0].LastRun.Status != "running" {
		t.Fatalf("jobs during run: %+v, %v", jobs, err)
	}
	expire(context.DeadlineExceeded)
	requireCode(t, <-done, "timeout")
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("descendant survived group timeout: %v", err)
	}
}

func TestCancelRunInterruptsAndReleasesAgentGroup(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	t.Chdir(job.CWD)
	listener := agentListener(t)
	installFake(t, job.CWD, "claude")
	t.Setenv("PLY_TEST_LOOP_AGENT", "hang")
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := store.Run(ctx, job.ID, "manual")
		done <- err
		close(done)
	}()
	defer func() {
		cancel(context.Canceled)
		for range done {
		}
	}()
	connection, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()

	cancel(errors.New("run owner canceled"))
	runErr := <-done
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("descendant survived cancellation: %v", err)
	}
	runs, err := store.readRuns(job.ID)
	if err != nil || len(runs) != 1 || runs[0].Status != Interrupted || runs[0].EndedAt == nil {
		t.Fatalf("canceled run = %+v, %v (run error %v)", runs, err, runErr)
	}
	requireCode(t, runErr, "interrupted")
	if err := store.Remove(job.ID); err != nil {
		t.Fatalf("run lock remained held: %v", err)
	}
}

func TestRunsRecoversAfterRunnerProcessIsKilled(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	t.Chdir(job.CWD)
	listener := agentListener(t)
	installFake(t, job.CWD, "claude")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	runner := exec.Command(executable)
	runner.Dir = job.CWD
	runner.Env = append(os.Environ(), "PLY_TEST_LOOP_AGENT=runner")
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if runner.ProcessState == nil {
			_ = runner.Process.Kill()
			_ = runner.Wait()
		}
	}()
	connection, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	runs, err := store.Runs(job.ID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != Running || runs[0].PID != runner.Process.Pid {
		t.Fatalf("before kill: %+v, %v", runs, err)
	}
	wait.Until(t, "runner recorded the child process group", 30*time.Second, func() (bool, string) {
		runs, err := store.readRuns(job.ID)
		return err == nil && len(runs) == 1 && runs[0].processGroup > 1, fmt.Sprint(runs, err)
	})
	if err := runner.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := runner.Wait(); err == nil {
		t.Fatal("killed runner exited successfully")
	}
	runs, err = store.Runs(job.ID, 1)
	if err != nil || len(runs) != 1 || runs[0].Status != Interrupted {
		t.Fatalf("after kill: %+v, %v", runs, err)
	}
	retired := false
	store = store.WithAgentRetirement(func(string) error { retired = true; return nil })
	clean := func() bool {
		t.Helper()
		if _, err := store.RemoveEndedBefore(time.Now(), true, map[string]bool{runs[0].ID: true}); err != nil {
			t.Fatal(err)
		}
		return retired
	}
	if runtime.GOOS != "windows" && clean() {
		t.Fatal("retired the orphan while it was still connected")
	}
	if err := connection.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := connection.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := connection.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("fake agent did not close after test: %v", err)
	}
	wait.Until(t, "clean retired the terminated agent", 30*time.Second, func() (bool, string) {
		return clean(), fmt.Sprintf("interrupted run %s, process group %d", runs[0].ID, runs[0].processGroup)
	})
}

func agentListener(t *testing.T) *net.UnixListener {
	t.Helper()
	const socket = "control.sock"
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	// This deadline bounds a failed handshake. No assertion waits for a timer.
	if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLY_TEST_LOOP_SOCKET", socket)
	return listener
}
