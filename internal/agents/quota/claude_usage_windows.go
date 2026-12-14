//go:build windows

package quota

import (
	"context"
	"time"
)

// claudeUsageExecutable is not supported on Windows: there is no Claude Code to ask.
func claudeUsageExecutable(ClaudeUsageOptions) (string, error) {
	return "", ErrCLINotFound
}

func readClaudeUsage(context.Context, string, time.Duration, string, time.Time) ([]claudeModelLimit, error) {
	return nil, ErrCLINotFound
}
