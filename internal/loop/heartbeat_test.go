package loop

import (
	"errors"
	"os"
	"testing"
	"time"
)

func TestZoneNameFollowsPlyloopRules(t *testing.T) {
	noLink := func(string) (string, error) { return "", errors.New("no link") }
	link := func(target string) func(string) (string, error) {
		return func(string) (string, error) { return target, nil }
	}
	env := func(value string, set bool) func(string) (string, bool) {
		return func(string) (string, bool) { return value, set }
	}
	tests := []struct {
		name     string
		lookup   func(string) (string, bool)
		readlink func(string) (string, error)
		want     string
	}{
		{"TZ wins", env("Europe/Oslo", true), link("/usr/share/zoneinfo/Asia/Tokyo"), "Europe/Oslo"},
		{"TZ leading colon removed", env(":Europe/Oslo", true), noLink, "Europe/Oslo"},
		{"TZ empty means UTC", env("", true), link("/usr/share/zoneinfo/Asia/Tokyo"), "UTC"},
		{"localtime target", env("", false), link("/var/db/timezone/zoneinfo/America/New_York"), "America/New_York"},
		{"no zoneinfo in target falls back to local", env("", false), link("/etc/other"), "LocalName"},
		{"no link falls back to local", env("", false), noLink, "LocalName"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := zoneName(tt.lookup, tt.readlink, "LocalName"); got != tt.want {
				t.Fatalf("zoneName = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHeartbeatStoresTimeZoneAndOldHeartbeatHasNone(t *testing.T) {
	root := t.TempDir()
	written, err := WriteHeartbeat(root, time.Now(), 42, "Europe/Oslo")
	if err != nil || written.TimeZone == nil || *written.TimeZone != "Europe/Oslo" {
		t.Fatalf("written %+v, err %v, want time zone Europe/Oslo", written, err)
	}
	read, err := ReadHeartbeat(root)
	if err != nil || read.TimeZone == nil || *read.TimeZone != "Europe/Oslo" {
		t.Fatalf("read %+v, err %v, want time zone Europe/Oslo", read, err)
	}
	old := `{"at":"2026-12-01T10:00:00Z","pid":42}` + "\n"
	if err := os.WriteFile(heartbeatPath(root), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err = ReadHeartbeat(root)
	if err != nil || read.TimeZone != nil {
		t.Fatalf("old heartbeat %+v, err %v, want no time zone", read, err)
	}
}
