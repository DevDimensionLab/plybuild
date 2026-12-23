package machine

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const HistoryKind = "MachineHistoryReadback@1"

type HistoryReader interface {
	Cores() int
	BootTime() (time.Time, error)
	ProcessHistory() (out []byte, self int, err error)
}

type History struct {
	Kind                string           `json:"kind"`
	SchemaVersion       int              `json:"schema_version"`
	ObservedAt          string           `json:"observed_at"`
	BootedAt            string           `json:"booted_at"`
	UptimeSeconds       float64          `json:"uptime_seconds"`
	Cores               int              `json:"cores"`
	Processes           []HistoryProcess `json:"processes"`
	ProcessesReason     *string          `json:"processes_reason"`
	ProcessLabelsReason *string          `json:"process_labels_reason"`
}

type HistoryProcess struct {
	PID                *int    `json:"pid"`
	Name               string  `json:"name"`
	Count              int     `json:"count"`
	CPUSeconds         float64 `json:"cpu_seconds"`
	CPUPercentOfUptime float64 `json:"cpu_percent_of_uptime"`
	StartedAt          *string `json:"started_at"`
	DisplayName        *string `json:"display_name"`
	Category           *string `json:"category"`
}

func ReadHistory(r HistoryReader, now time.Time) (History, error) {
	booted, err := r.BootTime()
	if errors.Is(err, ErrUnsupportedOS) {
		return History{}, errors.New("unsupported_os: machine history reads macOS only")
	}
	if err != nil {
		return History{}, fmt.Errorf("%s: kern.boottime: %w", ReasonReadFailed, err)
	}
	uptime := now.Sub(booted).Seconds()
	if booted.IsZero() || uptime <= 0 {
		return History{}, fmt.Errorf("%s: invalid boot time %s", ReasonReadFailed, booted)
	}
	h := History{
		Kind: HistoryKind, SchemaVersion: 1, ObservedAt: now.UTC().Format(time.RFC3339),
		BootedAt: booted.UTC().Format(time.RFC3339), UptimeSeconds: uptime, Cores: r.Cores(),
	}
	out, self, err := r.ProcessHistory()
	if err != nil {
		h.ProcessesReason = ptr(ReasonReadFailed)
		return h, nil
	}
	h.Processes, err = parseProcessHistory(out, self, uptime)
	if err != nil {
		h.ProcessesReason = ptr(ReasonReadFailed)
	}
	return h, nil
}

// processRow is one process of ps -o pid=,time=,lstart=,comm=.
type processRow struct {
	pid     int
	name    string
	cpu     float64
	started time.Time
}

// parseProcessRows reads pid, time, lstart and comm from macOS ps.
// lstart has five fields in the C locale. The remaining text is the command
// path, which may contain spaces. Lines it cannot read and the ps process
// itself are left out.
func parseProcessRows(out []byte, self int) ([]processRow, error) {
	var rows []processRow
	lines := bufio.NewScanner(bytes.NewReader(out))
	for lines.Scan() {
		var fields [7]string
		name := processName(lines.Text(), fields[:])
		pid, pidErr := strconv.Atoi(fields[0])
		cpu, cpuOK := parseCPUTime(fields[1])
		started, startErr := time.Parse(time.ANSIC, strings.Join(fields[2:], " "))
		if name == "" || pidErr != nil || pid < 0 || pid == self || !cpuOK || startErr != nil {
			continue
		}
		rows = append(rows, processRow{pid: pid, name: name, cpu: cpu, started: started})
	}
	return rows, lines.Err()
}

func parseProcessHistory(out []byte, self int, uptime float64) ([]HistoryProcess, error) {
	processes, err := parseProcessRows(out, self)
	if err != nil {
		return nil, err
	}
	groups := make(map[string]HistoryProcess)
	for _, p := range processes {
		group := groups[p.name]
		group.Name = p.name
		group.Count++
		group.CPUSeconds += p.cpu
		if group.Count == 1 {
			group.PID, group.StartedAt = &p.pid, ptr(p.started.Format(time.RFC3339))
		} else {
			group.PID, group.StartedAt = nil, nil
		}
		groups[p.name] = group
	}
	rows := make([]HistoryProcess, 0, len(groups))
	for _, group := range groups {
		group.CPUPercentOfUptime = group.CPUSeconds * 100 / uptime
		rows = append(rows, group)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CPUSeconds != rows[j].CPUSeconds {
			return rows[i].CPUSeconds > rows[j].CPUSeconds
		}
		return rows[i].Name < rows[j].Name
	})
	return rows[:min(len(rows), maxProcesses)], nil
}

func parseCPUTime(value string) (float64, bool) {
	minutes, seconds, _ := strings.Cut(value, ":")
	m, minErr := strconv.Atoi(minutes)
	s, secErr := strconv.ParseFloat(seconds, 64)
	if minErr != nil || m < 0 || secErr != nil || !(s >= 0 && s < 60) {
		return 0, false
	}
	return float64(m)*60 + s, true
}

func (h *History) ApplyLabels(labels map[string]Label, err error) {
	h.ProcessLabelsReason = processLabelsReason(err)
	if h.ProcessLabelsReason != nil {
		return
	}
	for i := range h.Processes {
		p := &h.Processes[i]
		p.DisplayName, p.Category = processLabel(p.Name, labels)
	}
}

func (h History) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "CPU time since %s (%d cores)", h.BootedAt, h.Cores)
	if h.ProcessesReason != nil {
		fmt.Fprintf(&b, "\n  processes %s", unknown(h.ProcessesReason))
	}
	for _, p := range h.Processes {
		fmt.Fprintf(&b, "\n  %.2f s  %.2f%%  %s%s (count %d)", p.CPUSeconds, p.CPUPercentOfUptime,
			p.Name, processLabelText(p.DisplayName, p.Category), p.Count)
		if p.PID != nil && p.StartedAt != nil {
			fmt.Fprintf(&b, "  PID %d  started %s", *p.PID, *p.StartedAt)
		}
	}
	if h.ProcessLabelsReason != nil {
		fmt.Fprintf(&b, "\n  process labels %s", unknown(h.ProcessLabelsReason))
	}
	return b.String()
}
