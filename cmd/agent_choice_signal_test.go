//go:build !windows

package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

// SIGINT while choose measures cancels the reads, so the readers stop their
// process groups, and choose then fails instead of choosing.
func TestAgentChooseStopsOnAnInterruptWhileMeasuring(t *testing.T) {
	quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fakes := goalQuota(40, 60)
	canceled := false
	fakes.claudeModels = func(ctx context.Context) ([]quota.Report, error) {
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		canceled = true
		return nil, ctx.Err()
	}
	out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	if !canceled || !errors.Is(err, errQuotaReadInterrupted) || out != "" {
		t.Fatalf("canceled %v, out %q, err %v", canceled, out, err)
	}
}

// The preference file is a FIFO, so choose waits in its read. The test sends
// SIGINT only while choose holds the FIFO open, waits until the reads are
// canceled and then lets the read end: choose must still fail.
func TestAgentChooseStopsOnAnInterruptAfterMeasuring(t *testing.T) {
	reports := quotaReportState(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	fifo := filepath.Join(filepath.Dir(reports), "quota-preference.json")
	if err := os.MkdirAll(filepath.Dir(fifo), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	measured := make(chan context.Context, 1)
	fakes := goalQuota(40, 60)
	fakes.claudeModels = func(ctx context.Context) ([]quota.Report, error) {
		measured <- ctx
		return nil, nil
	}
	stop, released := make(chan struct{}), make(chan error, 1)
	go func() {
		for {
			// ENXIO: choose does not read the FIFO yet.
			f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			if errors.Is(err, syscall.ENXIO) {
				select {
				case <-stop:
					released <- errors.New("choose never read the preference")
					return
				case <-time.After(time.Millisecond):
					continue
				}
			}
			if err == nil {
				err = syscall.Kill(os.Getpid(), syscall.SIGINT)
				if err == nil {
					var ctx context.Context
					select {
					case ctx = <-measured:
					case <-time.After(time.Minute):
						err = errors.New("choose read the preference without measuring")
					}
					if err == nil {
						select {
						case <-ctx.Done():
						case <-time.After(time.Minute):
							err = errors.New("SIGINT did not cancel the reads")
						}
					}
				}
				_ = f.Close()
			}
			released <- err
			return
		}
	}()
	out, _, err := runAgent(t, fakes, "agent", "choose", "--level", "expert", "--reason", "r", "--format", "json")
	close(stop)
	if released := <-released; released != nil {
		t.Fatal(released)
	}
	if !errors.Is(err, errQuotaReadInterrupted) || out != "" {
		t.Fatalf("out %q, err %v", out, err)
	}
}
