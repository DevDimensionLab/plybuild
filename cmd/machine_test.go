package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/machine"
	"github.com/spf13/cobra"
)

func runMachine(t *testing.T, read func() (machine.Status, error), args ...string) (string, string, error) {
	t.Helper()
	return runMachineWith(t, read, func() ([]machine.Process, error) { return nil, errors.New("not called") }, args...)
}

func runMachineWith(t *testing.T, read func() (machine.Status, error), processes func() ([]machine.Process, error), args ...string) (string, string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "process-labels.json")
	return runMachineCommand(t, read, processes, path, append([]string{"status"}, args...)...)
}

func runMachineCommand(t *testing.T, read func() (machine.Status, error), processes func() ([]machine.Process, error), labels string, args ...string) (string, string, error) {
	t.Helper()
	c := newMachineCommand(read, processes, nil, func() (string, error) { return labels, nil })
	c.SilenceUsage, c.SilenceErrors = true, true // as ExecuteE sets on the root
	var out, errOut bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&errOut)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), errOut.String(), err
}

func TestMachineProcessLabelNamesTheStatusRow(t *testing.T) {
	labels := filepath.Join(t.TempDir(), "ply", "process-labels.json")
	read := func() (machine.Status, error) {
		return machine.Status{Kind: machine.StatusKind, SchemaVersion: 1, Cores: 1}, nil
	}
	processes := func() ([]machine.Process, error) {
		return []machine.Process{{PID: 9, Name: "Google Chrome Helper (Renderer)", CPUPercent: 3}}, nil
	}
	run := func(args ...string) string {
		t.Helper()
		out, _, err := runMachineCommand(t, read, processes, labels, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	run("status", "--processes", "--format", "json")
	if _, err := os.Stat(filepath.Dir(labels)); err == nil {
		t.Fatal("status created the label table")
	}
	if out := run("process-label", "set", "Google Chrome Helper (Renderer)", "--display-name", "Chrome tab", "--category", "browser", "--format", "json"); out != `{"name":"Google Chrome Helper (Renderer)","display_name":"Chrome tab","category":"browser"}`+"\n" {
		t.Fatalf("set %q", out)
	}
	if out := run("status", "--processes", "--format", "json"); !strings.Contains(out, `"name":"Google Chrome Helper (Renderer)","cpu_percent":3,"rss_bytes":0,"display_name":"Chrome tab","category":"browser"}],"processes_reason":null,"process_labels_reason":null}`) {
		t.Fatalf("status %q", out)
	}
	if out := run("process-label", "list", "--format", "json"); out != `{"kind":"MachineProcessLabels@1","schema_version":1,"labels":[{"name":"Google Chrome Helper (Renderer)","display_name":"Chrome tab","category":"browser"}]}`+"\n" {
		t.Fatalf("list %q", out)
	}
	if out := run("process-label", "list"); out != "Google Chrome Helper (Renderer): Chrome tab (browser)\n" {
		t.Fatalf("list text %q", out)
	}
	if out := run("process-label", "remove", "Google Chrome Helper (Renderer)", "--format", "json"); out != `{"name":"Google Chrome Helper (Renderer)","removed":true}`+"\n" {
		t.Fatalf("remove %q", out)
	}
	if out := run("process-label", "remove", "Google Chrome Helper (Renderer)"); out != "No label for Google Chrome Helper (Renderer)\n" {
		t.Fatalf("remove again %q", out)
	}
	if out, _, err := runMachineCommand(t, read, processes, labels, "process-label", "set", "x", "--display-name", "X", "--category", "antivirus"); err == nil || out != "" || !strings.HasPrefix(err.Error(), "invalid_arguments: ") {
		t.Fatalf("bad category: %v %q", err, out)
	}
	if !strings.Contains(run("process-label", "set", "--help"), "security, agent, development, browser, sync, system") {
		t.Fatal("help lacks the categories")
	}
}

func TestMachineAnswerPlaceDefaultsAndPersists(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".config", "ply", "answer-place")
	run := func(args ...string) (string, error) {
		t.Helper()
		out, _, err := runMachineCommand(t, nil, nil, "", append([]string{"answer-place"}, args...)...)
		return out, err
	}
	show := func(want string) {
		t.Helper()
		out, err := run("show", "--format", "json")
		if err != nil || out != want+"\n" {
			t.Fatalf("show: got %q, %v; want %s", out, err, want)
		}
	}
	show(`{"value":"plyapp","set":false}`)
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config directory after read: %v", err)
	}
	if _, err := run("set", "terminal"); err != nil {
		t.Fatal(err)
	}
	show(`{"value":"terminal","set":true}`)
	if out, err := run("set", "other"); err == nil || out != "" {
		t.Fatalf("invalid set: got %q, %v", out, err)
	}
	show(`{"value":"terminal","set":true}`)
	if _, err := run("set", "plyapp"); err != nil {
		t.Fatal(err)
	}
	show(`{"value":"plyapp","set":true}`)
	if data, err := os.ReadFile(path); err != nil || string(data) != "plyapp\n" {
		t.Fatalf("stored setting: got %q, %v", data, err)
	}
	if err := os.WriteFile(path, []byte("other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := run("show", "--format", "json"); err == nil || out != "" {
		t.Fatalf("invalid stored setting: got %q, %v", out, err)
	}
}

func TestMachineStatusFormats(t *testing.T) {
	pressure := "normal"
	s := machine.Status{Kind: machine.StatusKind, SchemaVersion: 1, Cores: 16,
		Load: machine.Windows{M1: 4.91, M5: 9.34, M15: 9.97}, LoadPercent: machine.Windows{M1: 30.7, M5: 58.4, M15: 62.3}, MemoryPressure: &pressure}
	read := func() (machine.Status, error) { return s, nil }
	out, _, err := runMachine(t, read, "--format", "json")
	if err != nil || !strings.Contains(out, `"kind":"MachineStatusReadback@1"`) {
		t.Fatalf("json: %v %q", err, out)
	}
	out, _, err = runMachine(t, read)
	if err != nil || out != "Load 31% (1m) 58% (5m) 62% (15m) of 16 cores; memory unknown, swap unknown; memory pressure normal\n" {
		t.Fatalf("text: %v %q", err, out)
	}
	if strings.Contains(out, "processes") {
		t.Fatalf("default call shows processes: %q", out)
	}
	out, _, err = runMachineWith(t, read, func() ([]machine.Process, error) {
		return []machine.Process{{PID: 7, Name: "node", CPUPercent: 99.5, RSSBytes: 1 << 20}}, nil
	}, "--processes", "--format", "json")
	if err != nil || !strings.Contains(out, `"processes":[{"pid":7,"name":"node","cpu_percent":99.5,"rss_bytes":1048576,"display_name":null,"category":null}],"processes_reason":null,"process_labels_reason":null`) {
		t.Fatalf("processes json: %v %q", err, out)
	}
	out, _, err = runMachineWith(t, read, func() ([]machine.Process, error) { return nil, errors.New("boom") }, "--processes")
	if err != nil || !strings.HasSuffix(out, "\n  processes unknown (read_failed)\n") {
		t.Fatalf("processes failure: %v %q", err, out)
	}
	if _, _, err = runMachine(t, read, "--format", "yaml"); err == nil {
		t.Fatal("accepted an unknown format")
	}
}

func TestMachineStatusFailureWritesNothingToStdout(t *testing.T) {
	read := func() (machine.Status, error) { return machine.Status{}, errors.New("read_failed: boom") }
	out, _, err := runMachine(t, read, "--format", "json")
	if err == nil || out != "" || !strings.HasPrefix(err.Error(), "read_failed") {
		t.Fatalf("got %v %q", err, out)
	}
}

// Acceptance 5 and 6: the real command reads macOS without a workspace or profile.
func TestMachineStatusReadsThisMachineWithoutWorkspace(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("machine status reads macOS only")
	}
	t.Setenv("HOME", t.TempDir())
	t.Chdir(t.TempDir())
	var out bytes.Buffer
	RootCmd.SetOut(&out)
	RootCmd.SetArgs([]string{"machine", "status", "--format", "json"})
	t.Cleanup(func() { RootCmd.SetOut(nil); RootCmd.SetArgs(nil) })
	if err := ExecuteE(); err != nil {
		t.Fatal(err)
	}
	var s machine.Status
	if err := json.Unmarshal(out.Bytes(), &s); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	raw, err := exec.Command("sysctl", "-n", "hw.logicalcpu").Output()
	if err != nil {
		t.Fatal(err)
	}
	cores, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if s.Cores != cores || s.Load.M1 < 0 || s.Load.M5 < 0 || s.Load.M15 < 0 || s.MemoryPressure == nil {
		t.Fatalf("got %+v, want %d cores", s, cores)
	}
	raw, err = exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		t.Fatal(err)
	}
	memsize, _ := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	if s.MemoryTotalBytes != memsize || s.MemoryUsedPercent == nil || *s.MemoryUsedPercent <= 0 || *s.MemoryUsedPercent > 100 || s.SwapUsedBytes == nil || s.SwapTotalBytes == nil || *s.SwapUsedBytes > *s.SwapTotalBytes {
		t.Fatalf("memory or swap: %+v, want %d bytes", s, memsize)
	}
}

func TestMachineHistoryJSON(t *testing.T) {
	labels := filepath.Join(t.TempDir(), "process-labels.json")
	category := "browser"
	if _, err := machine.SetLabel(io.Discard, labels, machine.Label{Name: "Browser Helper", DisplayName: "Browser tabs", Category: &category}); err != nil {
		t.Fatal(err)
	}
	read := func() (machine.History, error) {
		return machine.History{
			Kind: machine.HistoryKind, SchemaVersion: 1, ObservedAt: "2026-12-09T12:01:40Z",
			BootedAt: "2026-12-09T12:00:00Z", UptimeSeconds: 100, Cores: 8,
			Processes: []machine.HistoryProcess{{
				Name: "Browser Helper", Count: 2, CPUSeconds: 120, CPUPercentOfUptime: 120,
			}},
		}, nil
	}
	c := newMachineCommand(nil, nil, read, func() (string, error) { return labels, nil })
	c.SilenceUsage, c.SilenceErrors = true, true
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs([]string{"history", "--format", "json"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"MachineHistoryReadback@1","schema_version":1,"observed_at":"2026-12-09T12:01:40Z","booted_at":"2026-12-09T12:00:00Z","uptime_seconds":100,"cores":8,"processes":[{"pid":null,"name":"Browser Helper","count":2,"cpu_seconds":120,"cpu_percent_of_uptime":120,"started_at":null,"display_name":"Browser tabs","category":"browser"}],"processes_reason":null,"process_labels_reason":null}` + "\n"
	if out.String() != want {
		t.Fatalf("got  %s\nwant %s", out.String(), want)
	}
}

func TestMachineHistoryReportsUnreadableProcessLabels(t *testing.T) {
	labels := t.TempDir() // A directory cannot be read as the label file.
	read := func() (machine.History, error) {
		return machine.History{Processes: []machine.HistoryProcess{{Name: "node", Count: 1}}}, nil
	}
	for _, tc := range []struct{ format, want string }{
		{"json", `"process_labels_reason":"read_failed"`},
		{"text", "process labels unknown (read_failed)"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			c := newMachineCommand(nil, nil, read, func() (string, error) { return labels, nil })
			c.SilenceUsage, c.SilenceErrors = true, true
			var out bytes.Buffer
			c.SetOut(&out)
			c.SetArgs([]string{"history", "--format", tc.format})
			if err := c.Execute(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("output %q does not contain %q", out.String(), tc.want)
			}
		})
	}
}

func runCobra(t *testing.T, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	c.SilenceUsage, c.SilenceErrors = true, true
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

func TestMachineTimelineReadsTheLastDayByDefaultAndNamesPrograms(t *testing.T) {
	labels := filepath.Join(t.TempDir(), "process-labels.json")
	if _, err := machine.SetLabel(io.Discard, labels, machine.Label{Name: "wdavdaemon", DisplayName: "Defender"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	var gotSince, gotUntil time.Time
	read := func(since, until time.Time) (machine.Timeline, error) {
		gotSince, gotUntil = since, until
		return machine.Timeline{Kind: machine.TimelineKind, SchemaVersion: 1, Records: []machine.TimelineRecord{{
			At: now, IntervalSeconds: 60, Cores: 10,
			Programs: []machine.TimelineProgram{{ProgramCPU: machine.ProgramCPU{Name: "wdavdaemon", CPUSeconds: 120}, CoresUsed: 2}},
		}}, Invalid: []machine.TimelineInvalid{}}, nil
	}
	c := newMachineTimelineCommand(read, func() time.Time { return now }, func() (string, error) { return labels, nil })
	out, err := runCobra(t, c, "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	if !gotSince.Equal(now.Add(-24*time.Hour)) || !gotUntil.Equal(now) {
		t.Fatalf("default period: %s to %s", gotSince, gotUntil)
	}
	var doc struct {
		Records []struct {
			Programs []struct {
				DisplayName *string `json:"display_name"`
			} `json:"programs"`
		} `json:"records"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil || doc.Records[0].Programs[0].DisplayName == nil ||
		*doc.Records[0].Programs[0].DisplayName != "Defender" {
		t.Fatalf("timeline json: %s, %v", out, err)
	}

	c = newMachineTimelineCommand(read, func() time.Time { return now }, func() (string, error) { return labels, nil })
	if _, err := runCobra(t, c, "--since", "2026-12-23T10:00:00Z", "--until", "2026-12-23T11:00:00Z"); err != nil ||
		!gotSince.Equal(now.Add(-2*time.Hour)) || !gotUntil.Equal(now.Add(-time.Hour)) {
		t.Fatalf("explicit period: %s to %s, %v", gotSince, gotUntil, err)
	}
	c = newMachineTimelineCommand(read, func() time.Time { return now }, func() (string, error) { return labels, nil })
	if _, err := runCobra(t, c, "--since", "2h"); err == nil || !strings.Contains(err.Error(), "--since must be an RFC 3339 time") {
		t.Fatalf("invalid --since: %v", err)
	}
	c = newMachineTimelineCommand(read, func() time.Time { return now }, func() (string, error) { return labels, nil })
	if _, err := runCobra(t, c, "--since", "2026-12-23T11:00:00Z", "--until", "2026-12-23T10:00:00Z"); err == nil ||
		!strings.Contains(err.Error(), "--since must not be after --until") {
		t.Fatalf("reversed period: %v", err)
	}
}

func TestMachineRecordReportsWhatItStored(t *testing.T) {
	reason := machine.BaselineFirst
	c := newMachineRecordCommand(func(io.Writer) (machine.RecordResult, error) {
		return machine.RecordResult{Kind: machine.RecordKind, SchemaVersion: 1, ObservedAt: "2026-12-23T12:00:00Z", BaselineReason: &reason}, nil
	})
	out, err := runCobra(t, c)
	if err != nil || !strings.Contains(out, "Baseline at 2026-12-23T12:00:00Z (first)") {
		t.Fatalf("record text: %q, %v", out, err)
	}
}
