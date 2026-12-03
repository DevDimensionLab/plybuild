package loop

import (
	"os"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) {
	if os.Getenv("PLY_TEST_LOOP_AGENT") != "" {
		os.Exit(fakeLoopAgent())
	}
	os.Exit(testutil.Isolate(m))
}
