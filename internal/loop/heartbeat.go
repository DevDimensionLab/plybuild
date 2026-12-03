package loop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

// Heartbeat is the last time the scheduler listed the jobs, with its process
// ID. Ply stores it per machine and does not judge whether the scheduler lives.
type Heartbeat struct {
	At  time.Time `json:"at"`
	PID *int      `json:"pid"`
}

// ReadHeartbeat returns the last heartbeat, or nil when none is stored.
func ReadHeartbeat() (*Heartbeat, error) {
	path, err := heartbeatPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var heartbeat Heartbeat
	if err := json.Unmarshal(data, &heartbeat); err != nil {
		return nil, err
	}
	return &heartbeat, nil
}

// WriteHeartbeat stores now and the caller's process ID; pid <= 1 means the
// caller is unknown.
func WriteHeartbeat(now time.Time, pid int) (*Heartbeat, error) {
	path, err := heartbeatPath()
	if err != nil {
		return nil, err
	}
	heartbeat := Heartbeat{At: now.UTC()}
	if pid > 1 {
		heartbeat.PID = &pid
	}
	data, err := json.Marshal(heartbeat)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return &heartbeat, atomicfile.Replace(path, append(data, '\n'), 0o600)
}

func heartbeatPath() (string, error) {
	root := os.Getenv("XDG_STATE_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(root, "ply", "loop-heartbeat.json"), nil
}
