//go:build windows

package quota

import (
	"context"
	"time"
)

// readClaudeUsage is not supported on Windows: there is no Claude Code to ask.
func readClaudeUsage(context.Context, ClaudeUsageOptions, string, time.Time) ([]claudeModelLimit, error) {
	return nil, ErrCLINotFound
}
