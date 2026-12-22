//go:build darwin || linux

package cmd

import (
	"errors"

	"golang.org/x/sys/unix"
)

func workspaceDiskUsed(path string) (float64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	used := float64(stat.Blocks) - float64(stat.Bfree)
	total := used + float64(stat.Bavail)
	if total <= 0 {
		return 0, errors.New("filesystem capacity is unavailable")
	}
	return 100 * used / total, nil
}
