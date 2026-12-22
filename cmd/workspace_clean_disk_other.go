//go:build !darwin && !linux && !windows

package cmd

import "errors"

func workspaceDiskUsed(string) (float64, error) {
	return 0, errors.New("disk usage is unavailable on this platform")
}
