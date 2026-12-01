package ghapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// RateLimitHelp describes the shared behavior of the GitHub read commands.
const RateLimitHelp = "Ply remembers a GitHub rate limit and returns rate_limited without calling GitHub until it expires."

// RateLimitError reports when GitHub may be called again.
type RateLimitError struct {
	RetryAt    time.Time
	saveFailed bool
}

func (e *RateLimitError) Unwrap() error { return ErrRateLimited }

func (e *RateLimitError) Error() string {
	message := fmt.Sprintf("%s: GitHub rate limit, retry at %s", ErrRateLimited, e.RetryAt.UTC().Format(time.RFC3339))
	if e.saveFailed {
		message += " (could not save the rate limit state)"
	}
	return message
}

// ErrRateLimitState is a local state failure. It also matches ErrFailed.
var ErrRateLimitState = fmt.Errorf("%w: could not read or update the GitHub rate limit state", ErrFailed)

type rateLimitState struct {
	Until       time.Time `json:"until"`
	Reason      string    `json:"reason"`
	Consecutive int       `json:"consecutive"`
}

func rateLimitPath() (string, error) {
	root := os.Getenv("XDG_STATE_HOME")
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", ErrRateLimitState
		}
		root = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(root, "ply", "github-rate-limit.json"), nil
}

func readRateLimit(path string) (rateLimitState, error) {
	var state rateLimitState
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return state, ErrRateLimitState
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		// A successful caller may have removed the expired state after Lstat.
		return state, nil
	}
	if err != nil || json.Unmarshal(data, &state) != nil || state.Until.IsZero() || state.Reason == "" || state.Consecutive < 1 {
		return rateLimitState{}, ErrRateLimitState
	}
	return state, nil
}

func rateLimitReason(status int, headers textproto.MIMEHeader, body []byte) string {
	var response struct {
		Message string
		Errors  []struct{ Type string }
	}
	httpLimit := status == http.StatusForbidden || status == http.StatusTooManyRequests
	if httpLimit {
		switch {
		case headers.Get("X-RateLimit-Remaining") == "0":
			return "primary"
		case len(headers.Values("Retry-After")) > 0:
			return "http_rate_limit"
		}
	}
	if err := json.Unmarshal(body, &response); err != nil && httpLimit {
		response.Message = string(body)
	}
	if httpLimit && strings.Contains(strings.ToLower(response.Message), "rate limit") {
		return "http_rate_limit"
	}
	for _, e := range response.Errors {
		if e.Type == "RATE_LIMITED" {
			return "graphql_rate_limit"
		}
	}
	return ""
}

func retryAt(headers textproto.MIMEHeader, now time.Time, consecutive int) time.Time {
	if seconds, err := strconv.ParseInt(headers.Get("Retry-After"), 10, 64); err == nil && seconds >= 0 && seconds <= math.MaxInt64/int64(time.Second) {
		if seconds == 0 {
			return now.Truncate(time.Second)
		}
		return ceilSecond(now.Add(time.Duration(seconds) * time.Second))
	}
	if headers.Get("X-RateLimit-Remaining") == "0" {
		if seconds, err := strconv.ParseInt(headers.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			if reset := time.Unix(seconds, 0); !reset.Before(now) && reset.Year() <= 9999 {
				return reset.UTC()
			}
		}
	}
	return ceilSecond(now.Add(min(time.Hour, time.Minute<<min(consecutive, 6))))
}

func ceilSecond(t time.Time) time.Time {
	second := t.Truncate(time.Second)
	if second.Before(t) {
		return second.Add(time.Second)
	}
	return second
}

// Update under a short lock so a concurrent success cannot overwrite a rate
// limit observed by another reader. The GitHub call itself holds no lock.
func rememberRateLimit(path string, headers textproto.MIMEHeader, reason string, now time.Time) error {
	now = now.UTC()
	until := retryAt(headers, now, 0)
	err := withRateLimitLock(path, func() error {
		state, err := readRateLimit(path)
		if err != nil {
			return err
		}
		until = retryAt(headers, now, state.Consecutive)
		if state.Until.After(until) {
			until, reason = state.Until, state.Reason
		}
		next := rateLimitState{Until: until, Reason: reason, Consecutive: min(state.Consecutive, math.MaxInt-1) + 1}
		body, err := json.Marshal(next)
		if err != nil {
			return err
		}
		return atomicfile.Replace(path, append(body, '\n'), 0o600)
	})
	return &RateLimitError{RetryAt: until, saveFailed: err != nil}
}

func clearRateLimit(path string, observed rateLimitState) error {
	return withRateLimitLock(path, func() error {
		current, err := readRateLimit(path)
		if err != nil || current != observed {
			return err
		}
		return os.Remove(path)
	})
}

func withRateLimitLock(path string, update func() error) error {
	if os.MkdirAll(filepath.Dir(path), 0o700) != nil {
		return ErrRateLimitState
	}
	lock, err := filelock.Acquire(path+".lock", filelock.Options{})
	if err != nil {
		return ErrRateLimitState
	}
	updateErr := update()
	if lock.Release() != nil || updateErr != nil {
		return ErrRateLimitState
	}
	return nil
}
