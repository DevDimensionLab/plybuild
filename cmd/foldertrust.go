package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/foldertrust"
)

const folderTrustHelp = "\n\nBefore launch, Ply registers folder trust in ~/.claude.json (or $CLAUDE_CONFIG_DIR/.claude.json) for Claude and ~/.codex/config.toml (or $CODEX_HOME/config.toml) for Codex. On stderr it prints 'folder trust: present <path>', 'folder trust: written <path> (<file>)', or a warning with the file and reason. A warning allows launch to continue."

const folderTrustResumeHelp = " If Ply reports trust_prompt during Codex startup, answer the folder trust question in the tab, then rerun the command with --resume."

func ensureFolderTrust(ctx context.Context, stderr io.Writer, stateRoot stateDirectory, config folderTrustConfig, provider, cwd string, env []string) {
	state, err := stateRoot.plyDir()
	var r foldertrust.Result
	if err == nil {
		var path string
		path, err = config(provider, cwd, env)
		if err == nil {
			r, err = foldertrust.Ensure(ctx, provider, cwd, path, state)
		}
	}
	var line string
	switch {
	case err != nil && r.File == "":
		line = fmt.Sprintf("Warning: folder trust: %v", err)
	case err != nil:
		line = fmt.Sprintf("Warning: folder trust: %s: %v", r.File, err)
	case r.Status == foldertrust.Written:
		line = fmt.Sprintf("folder trust: written %s (%s)", r.Path, r.File)
	default:
		line = fmt.Sprintf("folder trust: present %s", r.Path)
	}
	fmt.Fprintln(stderr, strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(line))
}
