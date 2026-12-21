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
func ReadHeartbeat(stateRoot string) (*Heartbeat, error) {
	path := heartbeatPath(stateRoot)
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
func WriteHeartbeat(stateRoot string, now time.Time, pid int) (*Heartbeat, error) {
	path := heartbeatPath(stateRoot)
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

func heartbeatPath(stateRoot string) string {
	return filepath.Join(stateRoot, "ply", "loop-heartbeat.json")
}
