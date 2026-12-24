//go:build !windows

package workflownotification

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Open every component relative to a pinned directory descriptor. O_NOFOLLOW on
// the leaf alone would still allow a parent symlink to redirect an effect.
func openDirectory(path string) (*os.File, error) {
	return walkDirectory(path, false)
}

func walkDirectory(path string, create bool) (*os.File, error) {
	if !validPath(path) {
		return nil, invalid()
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if part == "" {
			continue
		}
		const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		next, e := unix.Openat(fd, part, flags, 0)
		if create && errors.Is(e, os.ErrNotExist) {
			e = unix.Mkdirat(fd, part, 0700)
			if e == nil || errors.Is(e, syscall.EEXIST) {
				e = unix.Fsync(fd)
			}
			if e == nil {
				next, e = unix.Openat(fd, part, flags, 0)
			}
		}
		_ = unix.Close(fd)
		if e != nil {
			return nil, e
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), path), nil
}
func privateInfo(info os.FileInfo) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Getuid()) && info.Mode().Perm()&0o077 == 0
}

// credentialInfo is the contract of a stored secret: owned by the current
// user, exactly 0600 also in the setuid, setgid and sticky bits, and reachable
// through one name only.
func credentialInfo(info os.FileInfo) bool {
	s, ok := info.Sys().(*syscall.Stat_t)
	return ok && s.Uid == uint32(os.Getuid()) && uint32(s.Mode)&0o7777 == 0o600 && s.Nlink == 1
}
func readAt(dir *os.File, name string, limit int64, private bool) ([]byte, error) {
	var accept func(os.FileInfo) bool
	if private {
		accept = privateInfo
	}
	return readAccepted(dir, name, limit, private, accept)
}
func readAccepted(dir *os.File, name string, limit int64, private bool, accept func(os.FileInfo) bool) ([]byte, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	before, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if !before.Mode().IsRegular() || before.Size() > limit || (accept != nil && !accept(before)) {
		return nil, invalid()
	}
	data, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil {
		return nil, e
	}
	after, e := f.Stat()
	if e != nil {
		return nil, e
	}
	if int64(len(data)) > limit || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, invalid()
	}
	var leaf unix.Stat_t
	if e = unix.Fstatat(int(dir.Fd()), name, &leaf, unix.AT_SYMLINK_NOFOLLOW); e != nil {
		return nil, e
	}
	old := after.Sys().(*syscall.Stat_t)
	if uint64(old.Ino) != uint64(leaf.Ino) || uint64(old.Dev) != uint64(leaf.Dev) || leaf.Mode&unix.S_IFMT != unix.S_IFREG {
		if private {
			return nil, fail(4, "state_changed", "Notification state changed during readback; inspect it again.")
		}
		return nil, invalid()
	}
	return data, nil
}
func readFile(path string, limit int64, private bool) ([]byte, error) {
	var accept func(os.FileInfo) bool
	if private {
		accept = privateInfo
	}
	return readFileAccepted(path, limit, private, accept)
}

// readCredentialFile reads a secret that must satisfy credentialInfo.
func readCredentialFile(path string, limit int64) ([]byte, error) {
	return readFileAccepted(path, limit, true, credentialInfo)
}
func readFileAccepted(path string, limit int64, private bool, accept func(os.FileInfo) bool) ([]byte, error) {
	if !validPath(path) {
		return nil, invalid()
	}
	parent, e := openDirectory(filepath.Dir(path))
	if e != nil {
		return nil, e
	}
	defer func() { _ = parent.Close() }()
	b, e := readAccepted(parent, filepath.Base(path), limit, private, accept)
	if e != nil {
		return nil, e
	}
	current, e := openDirectory(filepath.Dir(path))
	if e != nil {
		return nil, e
	}
	defer func() { _ = current.Close() }()
	a, _ := parent.Stat()
	c, _ := current.Stat()
	if a == nil || c == nil || !os.SameFile(a, c) {
		return nil, invalid()
	}
	return b, nil
}
func stateDirectory(path string, create bool) (*os.File, error) {
	d, e := openDirectory(path)
	if errors.Is(e, os.ErrNotExist) {
		parent, err := openDirectory(filepath.Dir(path))
		if err != nil {
			return nil, fail(2, "invalid_state_parent", "State root requires an existing physical parent directory.")
		}
		defer func() { _ = parent.Close() }()
		if !create {
			return nil, os.ErrNotExist
		}
		if err = unix.Mkdirat(int(parent.Fd()), filepath.Base(path), 0o700); err != nil && !errors.Is(err, syscall.EEXIST) {
			return nil, err
		}
		if err = parent.Sync(); err != nil {
			return nil, err
		}
		d, e = openDirectory(path)
	}
	if e != nil {
		return nil, e
	}
	i, e := d.Stat()
	if e != nil || !privateInfo(i) {
		_ = d.Close()
		return nil, fail(2, "unsafe_state", "Notification state must be private and owned by the current user.")
	}
	return d, nil
}
func lockState(dir *os.File) (func(), error) {
	fd, e := unix.Openat(int(dir.Fd()), ".lock", unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if e != nil {
		if errors.Is(e, os.ErrNotExist) {
			return nil, fail(4, "state_changed", "The state root or lock changed during reservation; inspect it again.")
		}
		return nil, e
	}
	f := os.NewFile(uintptr(fd), ".lock")
	i, e := f.Stat()
	if e != nil || !i.Mode().IsRegular() || !privateInfo(i) {
		_ = f.Close()
		return nil, invalid()
	}
	if e = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); e != nil {
		_ = f.Close()
		return nil, fail(4, "busy", "A notification operation is already holding this state root.")
	}
	return func() { _ = unix.Flock(fd, unix.LOCK_UN); _ = f.Close() }, nil
}
func writePrivateStateFile(dir *os.File, leaf string, data []byte) error {
	// A unique exclusive temporary inode; the committed name is never opened for write.
	name := ".pending-" + strings.TrimPrefix(digestValue([]any{os.Getpid(), timeNonce()}), "sha256:")
	fd, e := unix.Openat(int(dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if e != nil {
		return e
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = unix.Unlinkat(int(dir.Fd()), name, 0) }()
	if _, e = f.Write(data); e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); closeErr != nil {
		if e == nil {
			e = closeErr
		} else {
			e = errors.Join(e, closeErr)
		}
	}
	if e != nil {
		return e
	}
	if e = unix.Renameat(int(dir.Fd()), name, int(dir.Fd()), leaf); e != nil {
		return e
	}
	return dir.Sync()
}

// bindRoot is a separate durable tombstone: deleting the database must not make
// an already used root look like a new empty destination for another attempt.
func bindRoot(dir *os.File, name, sha string) error {
	return createPrivateFile(dir, "binding", []byte(name+"\n"+sha+"\n"), fail(1, "state_corrupt", "The state root binding does not match."))
}

// createPrivateFile creates leaf with data and never replaces it: an existing
// leaf must hold the same bytes, otherwise mismatch is returned.
func createPrivateFile(dir *os.File, leaf string, data []byte, mismatch error) error {
	fd, e := unix.Openat(int(dir.Fd()), leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if errors.Is(e, syscall.EEXIST) {
		b, err := readAt(dir, leaf, max(int64(len(data)), 1024), true)
		if err != nil {
			return err
		}
		if string(b) != string(data) {
			return mismatch
		}
		return nil
	}
	if e != nil {
		return e
	}
	f := os.NewFile(uintptr(fd), leaf)
	if _, e = f.Write(data); e == nil {
		e = f.Sync()
	}
	if closeErr := f.Close(); closeErr != nil {
		if e == nil {
			e = closeErr
		} else {
			e = errors.Join(e, closeErr)
		}
	}
	if e != nil {
		return e
	}
	return dir.Sync()
}
