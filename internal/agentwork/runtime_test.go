package agentwork

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runtimeScript(t *testing.T, body string) HerdrRuntime {
	t.Helper()
	p := filepath.Join(t.TempDir(), "herdr-fixture")
	if e := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0700); e != nil {
		t.Fatal(e)
	}
	return HerdrRuntime{Executable: p, Timeout: time.Second}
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
func TestHerdrRuntimeSerializerDefaultsAndPrivacy(t *testing.T) {
	raw := `{"result":{"agents":[{"agent":"codex","agent_status":"done","workspace_id":"w1","tab_id":"w1:t1","pane_id":"w1:p1","terminal_id":"secret-terminal","interactive_ready":true,"agent_session":{"agent":"codex","kind":"id","value":"secret-session"},"title":"secret-title","tokens":{"token":"secret-token"}}]}}`
	h := fakeHerdr(func(context.Context, []string) (string, error) { return raw, nil })
	agents, e := h.List()
	if e != nil || len(agents) != 1 || agents[0].LaunchPending || agents[0].Ready == nil || !*agents[0].Ready {
		t.Fatal(agents, e)
	}
	s, d, _ := fixture(t)
	s.Runtime = h
	v, e := s.Overview()
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "secret-") {
		t.Fatal("private source metadata escaped")
	}
	d.TargetRef = agents[0].Ref()
	if _, e = s.Register(s.onlyProject(), d); e != nil {
		t.Fatal(e)
	}
}
func TestAgentWorkLimitsAndPartialPreserveKnown(t *testing.T) {
	s, _, _ := fixture(t)
	rt := s.Runtime.(*fakeRuntime)
	one := rt.agents[0]
	for n := 0; n < 4097; n++ {
		rt.agents = append(rt.agents, one)
	}
	v, e := s.Overview()
	if e != nil || v.Sources[0].Status != "partial" {
		t.Fatal(v, e)
	}
	n := s.native()
	n.Partial = true
	s.Native = func() NativeSnapshot { return n }
	rt.agents = []Observation{one}
	v, e = s.Overview()
	if e != nil || v.Agents[0].Work == nil || v.Sources[1].Status != "partial" {
		t.Fatal(v, e)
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
