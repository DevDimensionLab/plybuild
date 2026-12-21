package ghapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
)

type responseRunner struct {
	status  string
	headers string
	body    string
	err     error
	calls   int
	args    []string
}

func (r *responseRunner) Run(c process.Command) error {
	r.calls++
	r.args = c.Args
	fmt.Fprintf(c.Stdout, "HTTP/2.0 %s\n%s\r\n%s", r.status, r.headers, r.body)
	fmt.Fprint(c.Stderr, "gh: secret output")
	return r.err
}

func runResponse(root string, r *responseRunner) ([]byte, error) {
	return New(r, root, nil).Run(context.Background(), []string{"api", "graphql"})
}

func requireRateLimit(t *testing.T, err error, until time.Time) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "rate_limited") || !strings.Contains(err.Error(), until.UTC().Format(time.RFC3339)) {
		t.Fatalf("error %v, want rate_limited until %s", err, until)
	}
}

func TestRateLimitsUseRetryAfterThenResetThenBackoff(t *testing.T) {
	t.Parallel()
	fail := errors.New("exit status 1")
	for _, status := range []string{"403 Forbidden", "429 Too Many Requests"} {
		for _, tc := range []struct {
			name, headers, body string
			delay               time.Duration
		}{
			{"secondary message", "", `{"message":"You hit a secondary Rate Limit"}`, time.Minute},
			{"retry-after", "Retry-After: 18\r\nX-RateLimit-Remaining: 0\r\nX-RateLimit-Reset: 946685100\r\n", `{}`, 18 * time.Second},
			{"primary reset", "X-RateLimit-Remaining: 0\r\nX-RateLimit-Reset: 946685100\r\n", `{}`, 5 * time.Minute},
		} {
			t.Run(status+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				synctest.Test(t, func(t *testing.T) {
					r := &responseRunner{status: status, headers: tc.headers, body: tc.body, err: fail}
					_, err := runResponse(root, r)
					requireRateLimit(t, err, time.Now().Add(tc.delay))
					if r.calls != 1 || !strings.Contains(strings.Join(r.args, " "), "--include") {
						t.Fatalf("calls %d with %q", r.calls, r.args)
					}
				})
			})
		}
	}
}

func TestGraphQLRateLimitIsRememberedAcrossProcesses(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		r := &responseRunner{status: "200 OK", body: `{"data":{"viewer":{"login":"me"}},"errors":[{"type":"RATE_LIMITED"}]}`, err: errors.New("exit status 1")}
		_, err := runResponse(root, r)
		requireRateLimit(t, err, time.Now().Add(time.Minute))
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRememberedRateLimitInChild$")
	cmd.Env = append(os.Environ(), "PLY_RATE_LIMIT_CHILD=1", "PLY_RATE_LIMIT_STATE="+root)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child: %v\n%s", err, output)
	}
}

func TestRememberedRateLimitInChild(t *testing.T) {
	root := os.Getenv("PLY_RATE_LIMIT_STATE")
	if os.Getenv("PLY_RATE_LIMIT_CHILD") != "1" {
		return
	}
	synctest.Test(t, func(t *testing.T) {
		r := &responseRunner{}
		_, err := runResponse(root, r)
		requireRateLimit(t, err, time.Now().Add(time.Minute))
		if r.calls != 0 {
			t.Fatalf("the child called gh %d times", r.calls)
		}
	})
}

func TestRateLimitExpiryDoublesConsecutiveBackoffAndSuccessClearsIt(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		r := &responseRunner{status: "403 Forbidden", body: `{"message":"rate limit"}`, err: errors.New("exit status 1")}
		delays := []int{1, 2, 4, 8, 16, 32, 60, 60}
		for _, minutes := range delays {
			delay := time.Duration(minutes) * time.Minute
			_, err := runResponse(root, r)
			requireRateLimit(t, err, time.Now().Add(delay))
			time.Sleep(delay)
		}
		ok := &responseRunner{status: "200 OK", body: `{"data":{"viewer":{"login":"me"}}}`}
		if body, err := runResponse(root, ok); err != nil || string(body) != ok.body || ok.calls != 1 {
			t.Fatalf("successful response %q, %v after %d calls", body, err, ok.calls)
		}
		if _, err := os.Stat(filepath.Join(root, "ply", "github-rate-limit.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("state after success: %v", err)
		}
		_, err := runResponse(root, r)
		requireRateLimit(t, err, time.Now().Add(time.Minute))
		if r.calls != len(delays)+1 {
			t.Fatalf("gh called %d times", r.calls)
		}
	})
}

func TestOrdinaryForbiddenDoesNotTripRateLimit(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	r := &responseRunner{status: "403 Forbidden", body: `{"message":"Resource not accessible"}`, err: errors.New("exit status 1")}
	for range 2 {
		if _, err := runResponse(root, r); !errors.Is(err, ErrNotPermitted) {
			t.Fatalf("got %v, want ErrNotPermitted", err)
		}
	}
	if r.calls != 2 {
		t.Fatalf("gh called %d times", r.calls)
	}
}

func TestUnreadableRateLimitStateFailsWithoutCallingGh(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "ply")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "github-rate-limit.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := &responseRunner{status: "200 OK", body: `{}`}
	if _, err := runResponse(root, r); !errors.Is(err, ErrFailed) || strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), "rate limit state") {
		t.Fatalf("got %v, want a state error without a path", err)
	}
	if r.calls != 0 {
		t.Fatalf("gh called %d times", r.calls)
	}
}
