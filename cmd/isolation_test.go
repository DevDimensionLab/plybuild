package cmd

import (
	"os"
	"os/signal"
	"syscall"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) {
	startSignalWatchersOutsideSynctestBubbles()
	os.Exit(testutil.Isolate(m))
}

func startSignalWatchersOutsideSynctestBubbles() {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGHUP)
	signal.Stop(c)
}
