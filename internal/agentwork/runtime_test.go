package agentwork

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeHerdr answers Herdr calls in memory, so a test waits on state instead
// of on process start under machine load. Process bounds have their own tests.
func fakeHerdr(answer func(ctx context.Context, args []string) (string, error)) HerdrRuntime {
	return HerdrRuntime{Executable: "herdr", run: func(ctx context.Context, stdout, _ io.Writer, args ...string) error {
		out, err := answer(ctx, args)
		if err == nil {
			_, err = io.WriteString(stdout, out)
		}
		return err
	}}
}

func TestHerdrRuntimeMalformedTruncatedUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(context.Context, []string) (string, error)
	}{
		{"malformed", func(context.Context, []string) (string, error) { return "synthetic-private-source", nil }},
		{"truncated", func(context.Context, []string) (string, error) { return `{"result":{"agents":[`, nil }},
		{"null", func(context.Context, []string) (string, error) { return `{"result":{"agents":null}}`, nil }},
		{"unavailable", func(context.Context, []string) (string, error) { return "", fmt.Errorf("synthetic-private-error") }},
		{"timeout", func(ctx context.Context, _ []string) (string, error) { <-ctx.Done(); return "", ctx.Err() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fakeHerdr(tc.answer)
			h.Timeout = 50 * time.Millisecond
			if _, e := h.List(); e == nil || strings.Contains(e.Error(), "synthetic-private") {
				t.Fatal(e)
			}
		})
	}
}
func TestHerdrRuntimeListReadsReadiness(t *testing.T) {
	raw := `{"result":{"agents":[{"agent":"codex","agent_status":"done","workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1","terminal_id":"secret-terminal","interactive_ready":true,"agent_session":{"agent":"codex","kind":"id","value":"secret-session"},"title":"secret-title","tokens":{"token":"secret-token"}}]}}`
	h := fakeHerdr(func(context.Context, []string) (string, error) { return raw, nil })
	agents, e := h.List()
	if e != nil || len(agents) != 1 || agents[0].LaunchPending || agents[0].Ready == nil || !*agents[0].Ready {
		t.Fatal(agents, e)
	}
}

func TestHerdrRuntimeWaitDecodesHerdrErrorsFromStderr(t *testing.T) {
	for _, tc := range []struct{ code, want string }{
		{"agent_not_found", "agent is gone"},
		{"timeout", "timed out waiting for agent state"},
		{"unavailable", "herdr_source_unavailable"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h := HerdrRuntime{run: func(_ context.Context, _, stderr io.Writer, args ...string) error {
				want := []string{"agent", "wait", "w1:p1", "--until", "idle", "--until", "done", "--timeout", "1500"}
				if !slices.Equal(args, want) {
					t.Fatalf("args %v, want %v", args, want)
				}
				fmt.Fprintf(stderr, `{"error":{"code":%q,"message":"synthetic-private"}}`, tc.code)
				return fmt.Errorf("exit status 1")
			}}
			timeout := uint64(1500)
			if _, err := h.Wait(t.Context(), Identity{Pane: "w1:p1"}, []string{"idle", "done"}, &timeout); err == nil || err.Error() != tc.want {
				t.Fatalf("wait returned %v, want %q", err, tc.want)
			}
		})
	}
}
func TestHerdrRuntimePaneTextReadsThePaneAsIs(t *testing.T) {
	var got [][]string
	h := fakeHerdr(func(_ context.Context, args []string) (string, error) {
		got = append(got, args)
		return "\x1b[2mdim\x1b[0m\r\nline", nil
	})
	styled, e := h.PaneText("w1:p1", 30, true)
	if e != nil || styled != "\x1b[2mdim\x1b[0m\r\nline" {
		t.Fatal(styled, e)
	}
	if _, e = h.PaneText("w1:p1", 12, false); e != nil {
		t.Fatal(e)
	}
	want := [][]string{{"pane", "read", "w1:p1", "--lines", "30", "--ansi"}, {"pane", "read", "w1:p1", "--lines", "12"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatal(got)
	}
	failing := fakeHerdr(func(context.Context, []string) (string, error) { return "", fmt.Errorf("synthetic-private-error") })
	if _, e = failing.PaneText("w1:p1", 30, true); e == nil || strings.Contains(e.Error(), "synthetic-private") {
		t.Fatal(e)
	}
}

func TestHerdrRuntimePromptUntilWorking(t *testing.T) {
	target := Identity{Provider: "claude", Pane: "w1:p1"}
	answer := func(stdout, stderr string, fail bool) (HerdrRuntime, *[]string) {
		var got []string
		return HerdrRuntime{Executable: "herdr", run: func(_ context.Context, out, errout io.Writer, args ...string) error {
			got = args
			_, _ = io.WriteString(out, stdout)
			_, _ = io.WriteString(errout, stderr)
			if fail {
				return fmt.Errorf("exit status 1")
			}
			return nil
		}}, &got
	}
	h, got := answer(`{"id":"cli:agent:prompt","result":{"type":"agent_prompted"}}`, "", false)
	if e := h.PromptUntilWorking(target, "hei"); e != nil {
		t.Fatal(e)
	}
	if want := []string{"agent", "prompt", "w1:p1", "hei", "--wait", "--until", "working", "--timeout", "10000"}; fmt.Sprint(*got) != fmt.Sprint(want) {
		t.Fatal(*got)
	}
	// Herdr refuses a blocked agent before any input is sent.
	h, _ = answer("", `{"error":{"code":"agent_blocked","message":"synthetic-private"},"id":"cli:agent:prompt"}`, true)
	if e := h.PromptUntilWorking(target, "hei"); e != ErrAgentBlocked {
		t.Fatal(e)
	}
	for _, stderr := range []string{`{"error":{"code":"agent_prompt_stalled","message":"synthetic-private"}}`, `{"error":{"code":"timeout"}}`, "synthetic-private", ""} {
		h, _ = answer("", stderr, true)
		if e := h.PromptUntilWorking(target, "hei"); e == nil || e == ErrAgentBlocked || strings.Contains(e.Error(), "synthetic-private") {
			t.Fatal(stderr, e)
		}
	}
	// A blocked code without a failed call is not a refusal.
	h, _ = answer(`{"result":null}`, `{"error":{"code":"agent_blocked"}}`, false)
	if e := h.PromptUntilWorking(target, "hei"); e == nil || e == ErrAgentBlocked {
		t.Fatal(e)
	}
}
