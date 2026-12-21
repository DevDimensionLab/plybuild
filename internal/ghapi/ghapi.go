// Package ghapi runs one read-only gh api call and classifies its failure
// with the error codes every ply github command reports.
package ghapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/githubrepo"
)

// CallTimeout bounds each gh call.
const CallTimeout = 20 * time.Second

var (
	ErrMissing     = errors.New("gh_missing")
	ErrAuth        = errors.New("gh_auth")
	ErrScope       = errors.New("gh_scope")
	ErrTimeout     = errors.New("timeout")
	ErrRateLimited = errors.New("rate_limited")
	ErrFailed      = errors.New("gh_failed")
)

// ErrNotPermitted is an HTTP 403 or 404; the caller decides what it means.
var ErrNotPermitted = errors.New("not permitted")

// Codes are the error codes above, in the order a caller reports them.
var Codes = []error{ErrMissing, ErrAuth, ErrScope, ErrTimeout, ErrRateLimited, ErrFailed}

// Client runs GitHub reads using a caller's state directory.
type Client struct {
	runner    process.Runner
	statePath string
	stateErr  error
}

func New(runner process.Runner, stateRoot string, stateErr error) Client {
	return Client{runner: runner, statePath: filepath.Join(stateRoot, "ply", "github-rate-limit.json"), stateErr: stateErr}
}

// Run runs gh with args and returns its response body. GraphQL can return
// usable data with FORBIDDEN errors even when gh exits with status 1.
func (c Client) Run(ctx context.Context, args []string) ([]byte, error) {
	if c.stateErr != nil {
		return nil, ErrRateLimitState
	}
	path := c.statePath
	state, err := readRateLimit(path)
	if err != nil {
		return nil, err
	}
	if time.Now().Before(state.Until) {
		return nil, &RateLimitError{RetryAt: state.Until}
	}

	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	var stdout bytes.Buffer
	args = append(append([]string{}, args...), "--include")
	runErr := c.runner.Run(process.Command{Name: "gh", Args: args, Context: ctx,
		Env: githubrepo.Env(os.Environ()), Stdout: &stdout, Stderr: io.Discard})
	status, headers, body, responseErr := splitResponse(stdout.Bytes())
	if reason := rateLimitReason(status, headers, body); reason != "" {
		return nil, rememberRateLimit(path, headers, reason, time.Now())
	}

	var exitErr *exec.ExitError
	switch {
	case errors.Is(runErr, exec.ErrNotFound):
		return nil, fmt.Errorf("%w: gh is not installed", ErrMissing)
	case errors.Is(runErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return nil, fmt.Errorf("%w: gh api did not answer within %s", ErrTimeout, CallTimeout)
	case errors.As(runErr, &exitErr) && exitErr.ExitCode() == 4:
		return nil, fmt.Errorf("%w: gh is not logged in", ErrAuth)
	case responseErr != nil:
		return nil, responseErr
	case status == http.StatusUnauthorized:
		return nil, fmt.Errorf("%w: gh credentials were rejected", ErrAuth)
	case status == http.StatusForbidden || status == http.StatusNotFound:
		return nil, ErrNotPermitted
	case len(args) > 1 && args[1] == "graphql":
		if status != http.StatusOK || !usableGraphQLResponse(body, runErr) {
			return nil, fmt.Errorf("%w: gh GraphQL request failed", ErrFailed)
		}
	case runErr != nil || status < 200 || status >= 300:
		return body, fmt.Errorf("%w: gh api failed", ErrFailed)
	}
	if !state.Until.IsZero() {
		if err := clearRateLimit(path, state); err != nil {
			return nil, err
		}
	}
	return body, nil
}

func usableGraphQLResponse(body []byte, runErr error) bool {
	var exitErr *exec.ExitError
	if runErr != nil && (!errors.As(runErr, &exitErr) || exitErr.ExitCode() != 1) {
		return false
	}
	var response struct {
		Data   *json.RawMessage
		Errors []struct{ Type string }
	}
	if json.Unmarshal(body, &response) != nil || response.Data == nil || (runErr != nil && len(response.Errors) == 0) {
		return false
	}
	for _, apiError := range response.Errors {
		if apiError.Type != "FORBIDDEN" {
			return false
		}
	}
	return true
}

// gh prints the HTTP status line with LF and the headers with CRLF.
func splitResponse(stdout []byte) (int, textproto.MIMEHeader, []byte, error) {
	if !bytes.HasPrefix(stdout, []byte("HTTP/")) {
		return 0, nil, stdout, nil
	}
	reader := bufio.NewReader(bytes.NewReader(stdout))
	wire := textproto.NewReader(reader)
	line, err := wire.ReadLine()
	parts := strings.Fields(line)
	if err != nil || len(parts) < 2 {
		return 0, nil, nil, fmt.Errorf("%w: unreadable gh response status", ErrFailed)
	}
	status, err := strconv.Atoi(parts[1])
	if err != nil || status < 100 || status > 599 {
		return 0, nil, nil, fmt.Errorf("%w: unreadable gh response status", ErrFailed)
	}
	headers, err := wire.ReadMIMEHeader()
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: unreadable gh response headers", ErrFailed)
	}
	body, _ := io.ReadAll(reader)
	return status, headers, body, nil
}

// Get runs one `gh api --method GET path` with fields and decodes its stdout into out.
func (c Client) Get(ctx context.Context, path string, fields []string, out interface{}) error {
	args := []string{"api", "--method", "GET", path}
	for _, f := range fields {
		args = append(args, "-f", f)
	}
	stdout, err := c.Run(ctx, args)
	if err != nil {
		return err
	}
	if json.Unmarshal(stdout, out) != nil {
		return fmt.Errorf("%w: unreadable gh api response", ErrFailed)
	}
	return nil
}
