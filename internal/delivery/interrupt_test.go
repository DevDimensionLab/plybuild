package delivery

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/plybuild/ply-testkit/wait"
)

// Not parallel: the signal reaches every check this test process runs.
func TestAcceptInterruptedByASignalStopsTheWholeGroupOfTheCheckBeforeItEnds(t *testing.T) {
	f := newFixtureWith(t, true, func(f *fixture) {
		f.check = []string{"sh", "-c", `(trap "" HUP TERM; exec sleep 600) & echo $! > ` + f.state + `/pid.tmp; mv ` + f.state + `/pid.tmp ` + f.state + `/pid; wait`}
	})
	graceOver := make(chan time.Time)
	close(graceOver)
	f.after = func(time.Duration) <-chan time.Time { return graceOver }
	ended := make(chan error, 1)
	go func() {
		_, err := f.accept(t, "hiq_1")
		ended <- err
	}()
	child, err := strconv.Atoi(strings.TrimSpace(string(wait.File(t, filepath.Join(f.state, "pid"), time.Minute))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	requireClass(t, <-ended, ClassCheckInterrupted)
	wait.Until(t, "the child of the check that ignores SIGHUP and SIGTERM is killed", 30*time.Second, func() (bool, string) {
		err := syscall.Kill(child, 0)
		return errors.Is(err, syscall.ESRCH), fmt.Sprint(err)
	})
	f.requireUnchanged(t, f.base)
	f.requireCheckRun(t, CheckInterrupted, f.base, f.head)
	if f.left != 1 {
		t.Fatalf("accept left its turn %d times", f.left)
	}
}
