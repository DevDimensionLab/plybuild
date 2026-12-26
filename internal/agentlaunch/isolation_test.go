package agentlaunch

import (
	"os"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/testutil"
	"github.com/plybuild/ply-testkit/fakecmd"
)

func TestMain(m *testing.M) {
	fakecmd.Dispatch()
	os.Exit(testutil.Isolate(m))
}
