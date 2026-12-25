//go:build !windows

package detached

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// detachedHelperVariable names the file the helper process reports to.
const detachedHelperVariable = "PLYTEST_DETACHED_HELPER"

// TestDetachedHelper is the started process: it reports its process, session
// and process group, its working directory and whether its input and output
// are the null device.
func TestDetachedHelper(t *testing.T) {
	report := os.Getenv(detachedHelperVariable)
	if report == "" {
		return
	}
	null, err := os.Stat(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	silent := true
	for _, stream := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		info, err := stream.Stat()
		silent = silent && err == nil && os.SameFile(info, null)
	}
	session, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("%d %d %d %t %s\n", os.Getpid(), session, syscall.Getpgrp(), silent, cwd)
	if err := os.WriteFile(report, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStartRunsTheProcessInItsOwnSessionWithoutInputOrOutput(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// A working directory with a space in its name is reported whole.
	dir := filepath.Join(base, "work dir")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The helper reports through a FIFO, so the read ends when it has written.
	fifo := filepath.Join(dir, "report")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	report, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer report.Close()
	t.Setenv(detachedHelperVariable, fifo)
	if err := Start(dir, os.Args[0], "-test.run=^TestDetachedHelper$"); err != nil {
		t.Fatal(err)
	}
	read := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(report).ReadString('\n')
		read <- line
	}()
	var line string
	select {
	case line = <-read:
	case <-time.After(time.Minute): // only ends a test whose helper never reported
		t.Fatal("the started process did not report")
	}
	var pid, session, group int
	var silent bool
	// The working directory is the rest of the line, spaces included.
	fields := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 5)
	if len(fields) != 5 {
		t.Fatalf("report %q has %d fields, want 5", line, len(fields))
	}
	if _, err := fmt.Sscan(strings.Join(fields[:4], " "), &pid, &session, &group, &silent); err != nil {
		t.Fatalf("report %q: %v", line, err)
	}
	cwd := fields[4]
	own, err := unix.Getsid(0)
	if err != nil {
		t.Fatal(err)
	}
	if pid == os.Getpid() || session != pid || group != pid || session == own || group == syscall.Getpgrp() {
		t.Fatalf("process %d runs in session %d and group %d; the starter %d is in session %d and group %d", pid, session, group, os.Getpid(), own, syscall.Getpgrp())
	}
	if !silent || cwd != dir {
		t.Fatalf("null input and output %t, working directory %q, want %q", silent, cwd, dir)
	}
}

func TestStartFailsWhenTheProgramDoesNotExist(t *testing.T) {
	if err := Start(t.TempDir(), filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("started a program that does not exist")
	}
}
