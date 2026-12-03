//go:build !windows

package filelock

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func platformLock(file *os.File, nonblocking bool) error {
	flags := unix.LOCK_EX
	if nonblocking {
		flags |= unix.LOCK_NB
	}
	err := unix.Flock(int(file.Fd()), flags)
	if nonblocking && errors.Is(err, unix.EWOULDBLOCK) {
		return ErrBusy
	}
	return err
}

func platformUnlock(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}
