// Package filelock holds one exclusive advisory lock on a physical file.
package filelock

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// ErrBusy means a nonblocking lock was held by another caller.
var ErrBusy = errors.New("lock is busy")

// Options.Fail is a test seam; ops are lock-open, lock, unlock and lock-close.
type Options struct {
	Fail        func(op string) error
	Nonblocking bool // return ErrBusy instead of waiting

	beforeIdentity func(*os.File) // package-test seam between open and identity reads
}

type Lock struct {
	file *os.File
	fail func(string) error
}

// Error records the failed step: inspect, not-regular, open, stat-opened,
// lstat-path, changed or lock. Injected marks an Options.Fail fault.
type Error struct {
	Op       string
	Injected bool
	Path     string
	Err      error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("%s %s", e.Op, e.Path)
	}
	return fmt.Sprintf("%s %s: %v", e.Op, e.Path, e.Err)
}
func (e *Error) Unwrap() error { return e.Err }

// ReleaseError keeps both release steps' failures in execution order.
type ReleaseError struct {
	Path                          string
	Unlock, Close                 error
	UnlockInjected, CloseInjected bool
}

func (e *ReleaseError) Error() string {
	return fmt.Sprintf("release %s: unlock: %v; close: %v", e.Path, e.Unlock, e.Close)
}

func (e *ReleaseError) Unwrap() []error {
	var errs []error
	for _, err := range []error{e.Unlock, e.Close} {
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

// Acquire opens or creates path as a regular file and locks it exclusively.
func Acquire(path string, o Options) (*Lock, error) {
	fail := o.Fail
	if fail == nil {
		fail = func(string) error { return nil }
	}
	for {
		info, err := os.Lstat(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, &Error{Op: "inspect", Path: path, Err: err}
		}
		if err == nil && (!info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0) {
			return nil, &Error{Op: "not-regular", Path: path}
		}
		flags := os.O_RDWR
		if errors.Is(err, fs.ErrNotExist) {
			flags |= os.O_CREATE | os.O_EXCL
		}
		if fault := fail("lock-open"); fault != nil {
			return nil, &Error{Op: "open", Injected: true, Path: path, Err: fault}
		}
		file, err := os.OpenFile(path, flags, 0o600)
		if err != nil && flags&os.O_EXCL != 0 && errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return nil, &Error{Op: "open", Path: path, Err: err}
		}
		if err := lockOpened(file, path, o.beforeIdentity, fail, o.Nonblocking); err != nil {
			return nil, err
		}
		return &Lock{file: file, fail: fail}, nil
	}
}

// AcquireExisting locks an existing regular file without creating it. The
// os.Open error is returned unwrapped.
func AcquireExisting(path string) (*Lock, error) {
	return acquireExisting(path, nil)
}

func acquireExisting(path string, beforeIdentity func(*os.File)) (*Lock, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	noFault := func(string) error { return nil }
	if err := lockOpened(file, path, beforeIdentity, noFault, false); err != nil {
		return nil, err
	}
	return &Lock{file: file, fail: noFault}, nil
}

// lockOpened verifies that file is still the regular file at path, then locks
// it. The file is closed on every failure.
func lockOpened(file *os.File, path string, beforeIdentity func(*os.File), fail func(string) error, nonblocking bool) *Error {
	lockErr := func() *Error {
		if beforeIdentity != nil {
			beforeIdentity(file)
		}
		opened, err := file.Stat()
		if err != nil {
			return &Error{Op: "stat-opened", Path: path, Err: err}
		}
		current, err := os.Lstat(path)
		if err != nil {
			return &Error{Op: "lstat-path", Path: path, Err: err}
		}
		if !opened.Mode().IsRegular() || !current.Mode().IsRegular() || current.Mode()&fs.ModeSymlink != 0 || !os.SameFile(opened, current) {
			return &Error{Op: "changed", Path: path}
		}
		if fault := fail("lock"); fault != nil {
			return &Error{Op: "lock", Injected: true, Path: path, Err: fault}
		}
		if err := lockWaiting(file, path, nonblocking); err != nil {
			return &Error{Op: "lock", Path: path, Err: err}
		}
		return nil
	}()
	if lockErr != nil {
		_ = file.Close()
	}
	return lockErr
}

// waitNotice gets the line a caller writes when it has to wait for a lock.
var waitNotice io.Writer = os.Stderr

// waitNoticeAfter is how long a caller waits for a lock before it says so.
var waitNoticeAfter = 2 * time.Second

// waiting, when set, is called when a caller finds the lock held and starts
// to wait (package-test seam).
var waiting func()

// lsofTimeout bounds the lookup of the processes that have a lock file open.
var lsofTimeout = time.Second

// lockWaiting locks file. A caller that still waits after waitNoticeAfter
// says on one line which lock it waits for and which other processes have
// the file open (the holder among them), and waits on; a shorter wait is
// silent. The lock file is not written.
func lockWaiting(file *os.File, path string, nonblocking bool) error {
	if nonblocking {
		return platformLock(file, true)
	}
	err := platformLock(file, true)
	if !errors.Is(err, ErrBusy) {
		return err
	}
	if waiting != nil {
		waiting()
	}
	said := make(chan struct{})
	notice := time.AfterFunc(waitNoticeAfter, func() {
		defer close(said)
		line := "ply: waiting for the lock " + path
		if open := openBy(path); open != "" {
			line += ", open by " + open
		}
		fmt.Fprintln(waitNotice, line)
	})
	err = platformLock(file, false)
	if !notice.Stop() {
		<-said // the line is written before the caller goes on
	}
	return err
}

// openBy lists the other processes lsof shows with path open, as
// pid <n> (<command>), or "" when lsof fails, is missing or shows none.
func openBy(path string) string {
	lsof, err := exec.LookPath("lsof")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), lsofTimeout)
	defer cancel()
	// Without name lookups; -F pc gives one p<pid> and one c<command> line
	// per process, followed by its f<descriptor> lines.
	out, err := exec.CommandContext(ctx, lsof, "-n", "-P", "-F", "pc", "--", path).Output()
	if err != nil {
		return ""
	}
	var open []string
	pid := 0
	for scanner := bufio.NewScanner(bytes.NewReader(out)); scanner.Scan(); {
		field := scanner.Text()
		switch {
		case strings.HasPrefix(field, "p"):
			pid, _ = strconv.Atoi(field[1:])
		case strings.HasPrefix(field, "c") && pid > 0 && pid != os.Getpid():
			open = append(open, fmt.Sprintf("pid %d (%s)", pid, field[1:]))
		}
	}
	return strings.Join(open, ", ")
}

// Path is the path the lock was acquired with.
func (l *Lock) Path() string { return l.file.Name() }

// Release always unlocks and then closes. A fault replaces only a successful step.
func (l *Lock) Release() *ReleaseError {
	result := ReleaseError{Path: l.file.Name(), Unlock: platformUnlock(l.file)}
	if fault := l.fail("unlock"); fault != nil && result.Unlock == nil {
		result.Unlock, result.UnlockInjected = fault, true
	}
	result.Close = l.file.Close()
	if fault := l.fail("lock-close"); fault != nil && result.Close == nil {
		result.Close, result.CloseInjected = fault, true
	}
	if result.Unlock == nil && result.Close == nil {
		return nil
	}
	return &result
}
