package cmd

import (
	"errors"

	"golang.org/x/sys/windows"
)

func workspaceDiskUsed(path string) (float64, error) {
	dir, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	var available, total uint64
	if err := windows.GetDiskFreeSpaceEx(dir, &available, &total, nil); err != nil {
		return 0, err
	}
	if total == 0 || available > total {
		return 0, errors.New("filesystem capacity is unavailable")
	}
	return 100 * float64(total-available) / float64(total), nil
}
