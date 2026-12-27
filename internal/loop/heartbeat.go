package loop

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

// Heartbeat is the last time the scheduler listed the jobs, with its process
// ID and the IANA time zone name it schedules by. Ply stores it per machine and does not judge whether the scheduler lives.
type Heartbeat struct {
	At       time.Time `json:"at"`
	PID      *int      `json:"pid"`
	TimeZone *string   `json:"time_zone"`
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

// WriteHeartbeat stores now, the caller's process ID and its time zone name;
// pid <= 1 means the caller is unknown.
func WriteHeartbeat(stateRoot string, now time.Time, pid int, timeZone string) (*Heartbeat, error) {
	path := heartbeatPath(stateRoot)
	heartbeat := Heartbeat{At: now.UTC(), TimeZone: &timeZone}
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

// LocalZoneName gives the IANA name of the process's local time zone the way
// plyloop names the zone it schedules by.
func LocalZoneName() string {
	return zoneName(os.LookupEnv, os.Readlink, time.Local.String())
}

// zoneName reads TZ without a leading colon (an empty TZ means UTC), else the
// target of /etc/localtime after "zoneinfo/", else local.
func zoneName(lookupEnv func(string) (string, bool), readlink func(string) (string, error), local string) string {
	if tz, ok := lookupEnv("TZ"); ok {
		if tz == "" {
			return "UTC"
		}
		return strings.TrimPrefix(tz, ":")
	}
	if target, err := readlink("/etc/localtime"); err == nil {
		if _, name, found := strings.Cut(target, "zoneinfo/"); found {
			return name
		}
	}
	return local
}

func heartbeatPath(stateRoot string) string {
	return filepath.Join(stateRoot, "ply", "loop-heartbeat.json")
}
