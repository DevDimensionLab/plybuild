package machine

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

type historyReader struct {
	booted time.Time
	output []byte
	err    error
}

func (r historyReader) Cores() int                           { return 8 }
func (r historyReader) BootTime() (time.Time, error)         { return r.booted, nil }
func (r historyReader) ProcessHistory() ([]byte, int, error) { return r.output, 99, r.err }

func TestReadHistoryMergesBeforeSelectingTopProcesses(t *testing.T) {
	booted := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	observed := booted.Add(100 * time.Second)
	var ps strings.Builder
	fmt.Fprint(&ps, "90 1:00.50 Wed Dec  9 12:00:01 2026 /opt/Browser Helper\n"+
		"91 0:59.50 Wed Dec  9 12:00:03 2026 /bin/Browser Helper\n"+
		"99 99:59.99 Wed Dec  9 12:01:40 2026 /bin/ps\n"+
		"15 0:NaN Wed Dec  9 12:00:01 2026 /bin/invalid\n"+
		"garbage line\n")
	for pid := 1; pid <= 12; pid++ {
		fmt.Fprintf(&ps, " %d 1:%02d.25 Wed Dec  9 12:00:02 2026 /opt/p%02d\n", pid, pid, pid)
	}

	h, err := ReadHistory(historyReader{booted: booted, output: []byte(ps.String())}, observed)
	if err != nil {
		t.Fatal(err)
	}
	if h.ObservedAt != observed.Format(time.RFC3339) || h.BootedAt != booted.Format(time.RFC3339) ||
		h.UptimeSeconds != 100 || h.Cores != 8 || h.ProcessesReason != nil {
		t.Fatalf("history metadata: %+v", h)
	}
	var names []string
	for _, p := range h.Processes {
		names = append(names, p.Name)
	}
	want := []string{"Browser Helper", "p12", "p11", "p10", "p09", "p08", "p07", "p06", "p05", "p04"}
	if !slices.Equal(names, want) {
		t.Fatalf("processes in rank order: got %v, want %v", names, want)
	}
	merged, single := h.Processes[0], h.Processes[1]
	if merged.Count != 2 || merged.PID != nil || merged.StartedAt != nil ||
		merged.CPUSeconds != 120 || merged.CPUPercentOfUptime != 120 {
		t.Fatalf("merged process: %+v", merged)
	}
	if single.Count != 1 || single.PID == nil || *single.PID != 12 ||
		single.StartedAt == nil || *single.StartedAt != "2026-12-09T12:00:02Z" ||
		single.CPUSeconds != 72.25 || single.CPUPercentOfUptime != 72.25 {
		t.Fatalf("single process: %+v", single)
	}
}

func TestReadHistoryReportsProcessReadFailure(t *testing.T) {
	booted := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	h, err := ReadHistory(historyReader{booted: booted, err: errors.New("ps failed")}, booted.Add(time.Second))
	if err != nil || h.Processes != nil || h.ProcessesReason == nil || *h.ProcessesReason != ReasonReadFailed {
		t.Fatalf("process read failure: %+v, %v", h, err)
	}
}
