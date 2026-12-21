package workspace

import (
	"os"

	"github.com/devdimensionlab/plybuild/internal/procenv"
)

func systemWorkspaceCeiling() string {
	return procenv.WorkspaceCeiling(os.Getenv)
}
