//go:build !windows

package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/loop"
)

func TestLoopRunHandlesTerminationSignals(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			root := newAssignmentWorkspace(t)
			cwd := filepath.Join(root, "a", "app")
			t.Chdir(cwd)
			if err := os.WriteFile("prompt.md", []byte("Synthetic prompt"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("claude", []byte("#!/bin/sh\nPLY_TEST_LOOP_PROCESS=agent exec \"$PLY_TEST_LOOP_BINARY\" -test.run='^TestLoopSignalProcessHelper$'\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			input, err := json.Marshal(loop.Job{
				ID: "sweep", Title: "Sweep", Enabled: true, Schedule: "0 3 * * *",
				Provider: "claude", CWD: cwd, PromptFile: "prompt.md", MaxDuration: "1m",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := executeLoop(t, string(input), "job", "add", "--project", "a"); err != nil {
				t.Fatal(err)
			}
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: "agent.sock", Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := listener.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}

			runner := exec.Command(executable, "-test.run=^TestLoopSignalProcessHelper$")
			runner.Env = append(os.Environ(), "PATH="+cwd, "PLY_TEST_LOOP_PROCESS=run", "PLY_TEST_LOOP_BINARY="+executable)
			var stdout, stderr bytes.Buffer
			runner.Stdout, runner.Stderr = &stdout, &stderr
			if err := runner.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				done <- runner.Wait()
				close(done)
			}()
			defer func() {
				_ = runner.Process.Kill()
				<-done
			}()
			agent, err := listener.AcceptUnix()
			if err != nil {
				t.Fatal(err)
			}
			defer agent.Close()
			if err := runner.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Ply did not exit after the signal")
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				t.Fatalf("run exited via %v instead of recording interruption, stdout=%q stderr=%q", err, &stdout, &stderr)
			}
			if err := agent.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := agent.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("fake agent survived %v: %v", sig, err)
			}
			var run loop.Run
			if err := json.Unmarshal(stdout.Bytes(), &run); err != nil || run.Status != loop.Interrupted ||
				run.EndedAt == nil || run.Error == nil || run.Error.Code != "interrupted" {
				t.Fatalf("invalid interrupted run: %s, %v", &stdout, err)
			}
			loopDir := filepath.Join(root, "a", "data", "loop")
			raw, err := os.ReadFile(filepath.Join(loopDir, "runs", "sweep", run.ID+".json"))
			var stored loop.Run
			if err == nil {
				err = json.Unmarshal(raw, &stored)
			}
			stored.Material = []loop.Material{}
			shown, _ := json.Marshal(stored)
			if err != nil || !bytes.Equal(append(shown, '\n'), stdout.Bytes()) {
				t.Fatalf("interruption was not persisted before exit: %s, %v", raw, err)
			}
			lock, err := filelock.Acquire(filepath.Join(loopDir, "locks", "sweep.lock"), filelock.Options{Nonblocking: true})
			if err != nil {
				t.Fatalf("run lock remained held: %v", err)
			}
			if err := lock.Release(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestLoopSignalProcessHelper runs either the real CLI command or its fake agent.
func TestLoopSignalProcessHelper(t *testing.T) {
	switch os.Getenv("PLY_TEST_LOOP_PROCESS") {
	case "run":
		RootCmd.SetArgs([]string{"loop", "run", "sweep", "--project", "a", "--trigger", "manual", "--format", "json"})
		os.Exit(ExitCode(ExecuteE()))
	case "agent":
		connection, err := net.Dial("unix", "agent.sock")
		if err != nil {
			t.Fatal(err)
		}
		defer connection.Close()
		if _, err := io.Copy(io.Discard, connection); err != nil {
			t.Fatal(err)
		}
	default:
		t.Skip("helper process only")
	}
}
