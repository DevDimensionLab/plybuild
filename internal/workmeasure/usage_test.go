package workmeasure

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func writeSession(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		t.Fatal(err)
	}
}

func stamp(seconds int) string { return at(seconds).UTC().Format(time.RFC3339Nano) }

func claudeMessage(seconds int, cwd, id string, input, cacheCreation, cacheRead, output int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":%q,"sessionId":"s","message":{"id":%q,"role":"assistant","content":[{"type":"text","text":"private words"}],"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d,"service_tier":"standard"}}}`+"\n",
		stamp(seconds), cwd, id, input, cacheCreation, cacheRead, output)
}

func claudeTurnEnd(seconds int, cwd, id string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":%q,"message":{"id":%q,"stop_reason":"end_turn","usage":{"input_tokens":0,"output_tokens":1}}}`+"\n", stamp(seconds), cwd, id)
}

func claudePrompt(seconds int) string {
	return fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"role":"user","content":"private words"}}`+"\n", stamp(seconds))
}

func codexTurn(seconds int, event string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":%q}}`+"\n", stamp(seconds), event)
}

func codexStart(seconds int, cwd string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"session_meta","payload":{"id":"thread","timestamp":%q,"cwd":%q}}`+"\n", stamp(seconds), stamp(seconds), cwd)
}

func codexTotal(seconds, total int) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":0,"output_tokens":0,"total_tokens":%d},"last_token_usage":{"total_tokens":7}}}}`+"\n",
		stamp(seconds), total, total)
}

func claudeFile(home, session string) string {
	return filepath.Join(home, "projects", "-work-copy", session+".jsonl")
}

func codexFile(home, session string) string {
	return filepath.Join(home, "sessions", "2026", "12", "30", "rollout-2026-12-30T10-41-52-"+session+".jsonl")
}

func sessionFiles(s Sessions, actor string) ([]string, error) {
	located, err := s.Locate(actor)
	if err != nil {
		return nil, err
	}
	return Files(actor, located)
}

func readUsage(t *testing.T, s Sessions, actor string) (SessionUsage, error) {
	t.Helper()
	files, err := sessionFiles(s, actor)
	if err != nil {
		return SessionUsage{}, err
	}
	return ReadUsage(actor, files)
}

func TestClaudeUsageCountsEachMessageOnceAcrossLinesAndSubagentFiles(t *testing.T) {
	s := Sessions{Claude: t.TempDir()}
	main := claudeFile(s.Claude, "one")
	writeSession(t, main,
		`{"type":"user","sessionId":"s","message":{"role":"user","content":"\"usage\" and \"assistant\" in the owner's words"}}`+"\n",
		claudeMessage(40, "/copy/cmd", "msg_a", 10, 100, 1000, 5),
		claudeMessage(41, "/copy/cmd", "msg_a", 10, 100, 1000, 5),
		`{"type":"api-request-blob","message":{"role":"assistant","content":"a copy of a request, without usage"},"sessionId":"s"}`+"\n",
		claudeMessage(42, "/copy/cmd", "msg_a", 10, 100, 1000, 5),
		claudeMessage(50, "/elsewhere", "msg_b", 1, 0, 2000, 3),
		claudeMessage(60, "/copy", "msg_shared", 2, 0, 0, 2),
		claudeTurnEnd(90, "/copy", "msg_end"),
	)
	subagents := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents")
	writeSession(t, filepath.Join(subagents, "agent-a1.jsonl"), claudeMessage(60, "/copy", "msg_shared", 2, 0, 0, 2), claudeMessage(70, "/copy", "msg_sub", 4, 0, 400, 6))
	writeSession(t, filepath.Join(subagents, "agent-a1.meta.json"), `{"agentType":"x"}`)
	writeSession(t, filepath.Join(subagents, "workflows", "wf", "agent-b2.jsonl"), claudeMessage(30, "/copy", "msg_nested", 0, 0, 30, 1))
	writeSession(t, claudeFile(s.Claude, "other"), claudeMessage(0, "/other", "msg_other", 7, 7, 7, 7))

	got, err := readUsage(t, s, "claude:one")
	want := SessionUsage{Total: 1115 + 2004 + 4 + 410 + 31 + 1, Amounts: TokenAmounts{Input: new(int64(17)), Output: new(int64(18))}, FirstUsageAt: at(30).UTC(), StartDir: "/copy", AtRest: true}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

func TestCodexUsageIsTheLatestCumulativeTotal(t *testing.T) {
	s := Sessions{Codex: t.TempDir()}
	writeSession(t, codexFile(s.Codex, "thread-1"), codexStart(10, "/copy"),
		`{"timestamp":"`+stamp(11)+`","type":"event_msg","payload":{"type":"token_count","info":null}}`+"\n",
		codexTotal(20, 1010),
		`{"type":"response_item","payload":{"type":"message","content":"token_count in private words"}}`+"\n",
		codexTotal(30, 5040),
		codexTotal(40, 5960),
		codexTurn(41, "task_complete"),
	)
	writeSession(t, codexFile(s.Codex, "thread-10"), codexStart(0, "/other"), codexTotal(1, 2))
	got, err := readUsage(t, s, "codex:thread-1")
	if want := (SessionUsage{Total: 5960, Amounts: TokenAmounts{Input: new(int64(5960)), CacheRead: new(int64(0)), Output: new(int64(0))}, FirstUsageAt: at(20).UTC(), StartDir: "/copy", AtRest: true}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
}

func TestASessionIsAtRestWhenItsLastTurnHasEndedAndEveryLineIsWritten(t *testing.T) {
	s := Sessions{Claude: t.TempDir(), Codex: t.TempDir()}
	working, answer := claudeMessage(20, "/copy", "msg_a", 1, 1, 1, 1), claudeTurnEnd(30, "/copy", "msg_b")
	started, counted, complete := codexTurn(15, "task_started"), codexTotal(20, 100), codexTurn(25, "task_complete")
	for name, c := range map[string]struct {
		actor  string
		lines  []string
		total  int64
		atRest bool
	}{
		"claude, a tool call as the last message":         {"claude:one", []string{working}, 4, false},
		"claude, the turn has ended":                      {"claude:one", []string{working, answer}, 5, true},
		"claude, a prompt after the last answer":          {"claude:one", []string{working, answer, claudePrompt(40)}, 5, false},
		"claude, a line still being written":              {"claude:one", []string{working, answer, `{"type":"assistant","message":{"id":"msg_partial","usage":{"input_tokens":9`}, 5, false},
		"codex, counts without a turn that ended":         {"codex:thread", []string{codexStart(10, "/copy"), counted, codexTotal(30, 400)}, 400, false},
		"claude, a file without a message of its own":     {"claude:one", []string{claudePrompt(10)}, 4, false},
		"codex, a turn that has started":                  {"codex:thread", []string{codexStart(10, "/copy"), started, counted}, 100, false},
		"codex, the turn is complete":                     {"codex:thread", []string{codexStart(10, "/copy"), started, counted, complete}, 100, true},
		"codex, a count written after the turn completed": {"codex:thread", []string{codexStart(10, "/copy"), started, counted, complete, codexTotal(22, 250)}, 250, true},
		"codex, a new turn after a complete one":          {"codex:thread", []string{codexStart(10, "/copy"), started, counted, complete, codexTurn(40, "task_started")}, 100, false},
		"codex, a line still being written":               {"codex:thread", []string{codexStart(10, "/copy"), started, counted, complete, strings.TrimSuffix(codexTotal(30, 250), "\n")}, 100, false},
	} {
		file := codexFile(s.Codex, "thread")
		if c.actor == "claude:one" {
			file = claudeFile(s.Claude, "one")
		}
		writeSession(t, file, c.lines...)
		subagent := filepath.Join(strings.TrimSuffix(file, ".jsonl"), "subagents", "agent-a1.jsonl")
		if strings.HasSuffix(name, "without a message of its own") {
			writeSession(t, subagent, working)
		} else if err := os.RemoveAll(filepath.Dir(subagent)); err != nil {
			t.Fatal(err)
		}
		if got, err := readUsage(t, s, c.actor); err != nil || got.Total != c.total || got.AtRest != c.atRest {
			t.Errorf("%s: got %+v, %v; want total %d, at rest %v", name, got, err, c.total, c.atRest)
		}
	}
	main := claudeFile(s.Claude, "one")
	writeSession(t, main, working, answer)
	writeSession(t, filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-a1.jsonl"), claudeMessage(25, "/copy", "msg_sub", 1, 1, 1, 1))
	if got, err := readUsage(t, s, "claude:one"); err != nil || got.Total != 9 || !got.AtRest {
		t.Errorf("a subagent that ended on a tool call: got %+v, %v", got, err)
	}
}

func TestUsageThatCannotBeReadIsAnErrorCodeAndNeverZero(t *testing.T) {
	s := Sessions{Claude: t.TempDir(), Codex: t.TempDir()}
	writeSession(t, claudeFile(s.Claude, "no-usage-field"), claudeMessage(0, "/copy", "msg_a", 1, 1, 1, 1), `{"type":"assistant","timestamp":"`+stamp(1)+`","message":{"id":"msg_b","role":"assistant","content":[]}}`+"\n")
	writeSession(t, claudeFile(s.Claude, "renamed-type"), `{"type":"model","message":{"id":"msg_b","role":"assistant","usage":{"input_tokens":1,"output_tokens":1}}}`+"\n")
	writeSession(t, claudeFile(s.Claude, "no-id"), `{"type":"assistant","timestamp":"`+stamp(1)+`","message":{"role":"assistant","usage":{"input_tokens":1,"output_tokens":1}}}`+"\n")
	writeSession(t, claudeFile(s.Claude, "no-time"), `{"type":"assistant","message":{"id":"msg_a","usage":{"input_tokens":1,"output_tokens":1}}}`+"\n")
	writeSession(t, claudeFile(s.Claude, "words-for-numbers"), `{"type":"assistant","timestamp":"`+stamp(1)+`","message":{"id":"msg_a","usage":{"input_tokens":"many","output_tokens":1}}}`+"\n")
	writeSession(t, claudeFile(s.Claude, "not-json"), `"assistant" in private words`+"\n")
	writeSession(t, claudeFile(s.Claude, "only-the-owner"), `{"type":"user","message":{"role":"user","content":"hello"}}`+"\n")
	writeSession(t, claudeFile(s.Claude, "empty"))
	writeSession(t, codexFile(s.Codex, "renamed-total"), codexStart(0, "/copy"), `{"timestamp":"`+stamp(1)+`","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":1,"output_tokens":1,"sum":2}}}}`+"\n")
	writeSession(t, codexFile(s.Codex, "falling-total"), codexStart(0, "/copy"), codexTotal(1, 5040), codexTotal(2, 101))
	writeSession(t, codexFile(s.Codex, "no-time"), codexStart(0, "/copy"), `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":2}}}}`+"\n")
	writeSession(t, codexFile(s.Codex, "no-count"), codexStart(0, "/copy"), `{"type":"response_item","payload":{"type":"message"}}`+"\n")
	writeSession(t, codexFile(s.Codex, "twice"), codexStart(0, "/copy"), codexTotal(1, 2))
	writeSession(t, filepath.Join(s.Codex, "sessions", "2026", "12", "31", "rollout-2026-12-31T00-00-01-twice.jsonl"), codexStart(0, "/copy"), codexTotal(1, 3))
	for actor, want := range map[string]UsageError{
		"claude:absent":            UsageSessionFileMissing,
		"claude:*":                 UsageSessionFileMissing,
		"claude:../no-usage-field": UsageSessionFileMissing,
		"claude:no-usage-field":    UsageUnknownFormat,
		"claude:renamed-type":      UsageNone,
		"claude:no-id":             UsageUnknownFormat,
		"claude:no-time":           UsageUnknownFormat,
		"claude:words-for-numbers": UsageUnknownFormat,
		"claude:not-json":          UsageUnknownFormat,
		"claude:only-the-owner":    UsageNone,
		"claude:empty":             UsageNone,
		"codex:absent":             UsageSessionFileMissing,
		"codex:renamed-total":      UsageUnknownFormat,
		"codex:falling-total":      UsageUnknownFormat,
		"codex:no-time":            UsageUnknownFormat,
		"codex:no-count":           UsageNone,
		"codex:twice":              UsageUnknownFormat,
		"other:session":            UsageUnsupportedProvider,
		"no-provider":              UsageUnsupportedProvider,
	} {
		got, err := readUsage(t, s, actor)
		var code UsageError
		if !errors.As(err, &code) || code != want || got != (SessionUsage{}) {
			t.Errorf("%s: got %+v, %v; want %s", actor, got, err, want)
		}
		if err != nil && (strings.Contains(err.Error(), s.Claude) || strings.Contains(err.Error(), s.Codex) || strings.Contains(err.Error(), "private")) {
			t.Errorf("%s: error carries a path or content: %v", actor, err)
		}
	}
	if got, err := readUsage(t, Sessions{}, "claude:no-usage-field"); !errors.Is(err, UsageSessionFileMissing) || got != (SessionUsage{}) {
		t.Errorf("without a provider directory: %+v, %v", got, err)
	}
}

func TestSignatureChangesWhenASubagentFileIsWritten(t *testing.T) {
	s := Sessions{Claude: t.TempDir()}
	main := claudeFile(s.Claude, "one")
	writeSession(t, main, claudeMessage(0, "/copy", "msg_a", 1, 1, 1, 1))
	sign := func() string {
		t.Helper()
		files, err := sessionFiles(s, "claude:one")
		if err != nil {
			t.Fatal(err)
		}
		signature, err := Signature(files)
		if err != nil || signature == "" {
			t.Fatalf("signature %q, %v", signature, err)
		}
		return signature
	}
	first := sign()
	if again := sign(); again != first {
		t.Fatalf("unchanged files: %q then %q", first, again)
	}
	sub := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-a1.jsonl")
	writeSession(t, sub, claudeMessage(1, "/copy", "msg_sub", 1, 1, 1, 1))
	second := sign()
	if second == first {
		t.Fatalf("a new subagent file left the signature %q", first)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(sub, later, later); err != nil {
		t.Fatal(err)
	}
	if third := sign(); third == second {
		t.Fatalf("a later write of the same size left the signature %q", second)
	}
}

func TestSystemSessionsFollowTheProvidersOwnVariables(t *testing.T) {
	env := map[string]string{"HOME": "/home/u"}
	getenv := func(key string) string { return env[key] }
	if got, want := SystemSessions(getenv), (Sessions{Claude: "/home/u/.claude", Codex: "/home/u/.codex"}); got != want {
		t.Fatalf("defaults: %+v", got)
	}
	env["CLAUDE_CONFIG_DIR"], env["CODEX_HOME"] = "/c", "/x"
	if got, want := SystemSessions(getenv), (Sessions{Claude: "/c", Codex: "/x"}); got != want {
		t.Fatalf("overrides: %+v", got)
	}
}

func TestClaudeUsagePricesDeduplicatedMessagesByTheirOwnOsloDateAndModel(t *testing.T) {
	claude := Sessions{Claude: t.TempDir()}
	line := func(at, id, model string, input, create, read, output int) string {
		return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":%q,"stop_reason":"end_turn","usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":0,"ephemeral_1h_input_tokens":%d}}}}`+"\n",
			at, id, model, input, create, read, output, create)
	}
	main := claudeFile(claude.Claude, "priced")
	writeSession(t, main,
		line("2027-01-01T22:59:59Z", "a", "claude-opus-5-5", 100, 200, 300, 400),
		line("2027-01-01T23:00:01Z", "a", "claude-opus-5-5", 100, 200, 300, 400),
		line("2027-01-01T23:00:02Z", "b", "claude-sonnet-5-5", 200, 0, 0, 100))
	got, err := readUsage(t, claude, "claude:priced")
	if err != nil || got.Total != 1300 || got.Amounts.CostUSD == nil || math.Abs(*got.Amounts.CostUSD-0.01146) > 1e-12 {
		t.Fatalf("usage = %+v, error = %v, want total 1300 and price 0.01146", got, err)
	}
}

func TestClaudeZeroTokenSyntheticMessageDoesNotHideTheSessionPrice(t *testing.T) {
	sessions := Sessions{Claude: t.TempDir()}
	writeSession(t, claudeFile(sessions.Claude, "priced"),
		`{"type":"assistant","timestamp":"2027-01-02T10:00:00Z","message":{"id":"error","model":"<synthetic>","usage":{"input_tokens":0,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0}}}`+"\n",
		`{"type":"assistant","timestamp":"2027-01-02T10:00:01Z","message":{"id":"answer","model":"claude-opus-5-5","stop_reason":"end_turn","usage":{"input_tokens":100,"cache_creation_input_tokens":0,"cache_read_input_tokens":0,"output_tokens":50}}}`+"\n")
	got, err := readUsage(t, sessions, "claude:priced")
	if err != nil || got.Total != 150 || got.Amounts.CostUSD == nil || math.Abs(*got.Amounts.CostUSD-0.0014) > 1e-12 {
		t.Fatalf("usage = %+v, error = %v, want total 150 and cost 0.0014", got, err)
	}
}
