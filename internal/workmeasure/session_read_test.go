package workmeasure

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCodexSessionStartUsesTheLastModelBeforeUsageOrCompaction(t *testing.T) {
	const firstModel = `{"type":"turn_context","timestamp":"2026-12-30T10:00:00Z","payload":{"model":"astra"}}`
	const nextModel = `{"type":"turn_context","timestamp":"2026-12-30T10:00:01Z","payload":{"model":"nova"}}`
	const usage = `{"type":"event_msg","timestamp":"2026-12-30T10:00:02Z","payload":{"type":"token_count","info":{"total_token_usage":{}}}}`
	const compacted = `{"type":"compacted","timestamp":"2026-12-30T10:00:00Z"}`
	for _, tc := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"compaction before context", []string{compacted, nextModel, usage}, ""},
		{"usage before context", []string{usage, nextModel}, ""},
		{"two contexts before usage", []string{firstModel, nextModel, usage, firstModel}, "nova"},
		{"two contexts before compaction", []string{firstModel, nextModel, compacted, firstModel}, "nova"},
		{"two contexts without a boundary", []string{firstModel, nextModel}, "nova"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "codex.jsonl")
			writeSessionLines(t, file, tc.lines...)
			start, err := ReadSessionStart("codex:c1", file)
			if err != nil || start.Model != tc.want {
				t.Errorf("ReadSessionStart model %q, want %q, error %v", start.Model, tc.want, err)
			}
			full, err := ReadSession("codex:c1", []string{file}, nil)
			if err != nil || full.Model != tc.want {
				t.Errorf("ReadSession model %q, want %q, error %v", full.Model, tc.want, err)
			}
		})
	}
}

func TestCodexSessionStartValidatesOnlyThroughTheFirstUsageOrCompaction(t *testing.T) {
	const model = `{"type":"turn_context","payload":{"model":"astra"}}`
	const compaction = `{"type":"compacted","timestamp":"2026-12-30T10:00:00Z"}`
	const countWithoutInfo = `{"type":"event_msg","payload":{"type":"token_count","info":null}}`
	const invalidCount = `{"type":"event_msg","timestamp":"2026-12-30T10:00:01Z","payload":{"type":"token_count","info":{}}}`
	const invalidCompaction = `{"type":"compacted"}`
	for _, tc := range []struct {
		name  string
		lines []string
		want  error
	}{
		{"invalid usage after context", []string{model, invalidCount}, UsageUnknownFormat},
		{"invalid compaction after context", []string{model, invalidCompaction}, UsageUnknownFormat},
		{"invalid usage after the first boundary", []string{countWithoutInfo, model, compaction, invalidCount}, nil},
		{"invalid compaction after the first boundary", []string{model, compaction, invalidCompaction}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "codex.jsonl")
			writeSessionLines(t, file, tc.lines...)
			start, err := ReadSessionStart("codex:c1", file)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if tc.want == nil {
				wantAt := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
				if start.Model != "astra" || !start.FirstEventAt.Equal(wantAt) {
					t.Fatalf("start %+v, want model astra at %s", start, wantAt)
				}
			}
		})
	}
}

func writeSessionLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	writeSession(t, path, strings.Join(lines, "\n")+"\n")
}

func claudeLine(id, model, at string, input, creation, cacheRead, output int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d,"output_tokens":%d}}}`,
		at, id, model, input, creation, cacheRead, output)
}

func codexCount(at string, input, cached, output int) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}}`,
		at, input, cached, output, input+output)
}

func codexModel(at, model string) string {
	return fmt.Sprintf(`{"timestamp":%q,"type":"turn_context","payload":{"model":%q}}`, at, model)
}

func TestAnUnfinishedLastLineWaitsForTheNextReading(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	complete := claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1) + "\n"
	half := claudeLine("m2", "claude-opus-5-5", "2026-12-30T10:01:00Z", 5, 5, 50, 5)
	writeSession(t, path, complete, half[:len(half)/2])
	reading, err := ReadSession("claude:s1", []string{path}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(reading.Calls) != 1 || reading.Calls[0].Call.ID != "m1" || reading.AtRest {
		t.Fatalf("partial line: calls %+v, at rest %v", reading.Calls, reading.AtRest)
	}
	writeSession(t, path, complete, half+"\n")
	reading, err = ReadSession("claude:s1", []string{path}, nil)
	if err != nil || len(reading.Calls) != 2 || reading.Calls[1].Call.ID != "m2" {
		t.Fatalf("completed line: calls %+v, error %v", reading.Calls, err)
	}
}

func TestASessionWithoutAFileIsMissingNotEmpty(t *testing.T) {
	sessions := Sessions{Claude: t.TempDir(), Codex: t.TempDir()}
	for _, actor := range []string{"claude:none", "codex:none"} {
		if _, err := sessionFiles(sessions, actor); !errors.Is(err, UsageSessionFileMissing) {
			t.Fatalf("%s: error %v, want %v", actor, err, UsageSessionFileMissing)
		}
	}
	if _, err := sessionFiles(sessions, "other:s1"); !errors.Is(err, UsageUnsupportedProvider) {
		t.Fatalf("error %v, want %v", err, UsageUnsupportedProvider)
	}
}

func TestASessionWithoutUsageHasNoStartModel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	helper := filepath.Join(filepath.Dir(path), "s1", "subagents", "agent-a.jsonl")
	writeSessionLines(t, path,
		`{"type":"user","timestamp":"2026-12-30T10:00:00Z","message":{"content":"start"}}`,
		claudeLine("m1", "<synthetic>", "2026-12-30T10:00:01Z", 0, 0, 0, 0),
	)
	writeSessionLines(t, helper,
		claudeLine("h1", "claude-haiku-5-5", "2026-12-30T10:00:02Z", 7, 0, 70, 3),
	)
	reading, err := ReadSession("claude:s1", []string{path, helper}, nil)
	if err != nil || reading.Model != "" {
		t.Fatalf("start model %q, %v", reading.Model, err)
	}
	start, err := ReadSessionStart("claude:s1", path)
	if err != nil || start.Model != "" || !start.FirstEventAt.Equal(reading.FirstEventAt) {
		t.Fatalf("session start %+v, error %v", start, err)
	}
}

func TestClaudeKeepsTheTokensByTheFilesThatHoldTheMessage(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(dir, "s1.jsonl")
	first := filepath.Join(dir, "s1", "subagents", "agent-a.jsonl")
	second := filepath.Join(dir, "s1", "subagents", "agent-b.jsonl")
	shared := claudeLine("h2", "claude-fable-5-2", "2026-12-30T10:02:00Z", 1, 1, 20, 1)
	writeSessionLines(t, main, claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1))
	writeSessionLines(t, first, claudeLine("h1", "claude-haiku-5-5", "2026-12-30T10:01:00Z", 3, 0, 50, 3), shared)
	writeSessionLines(t, second, shared)
	reading, err := ReadSession("claude:s1", []string{main, first, second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		files  []int
		total  int64
		helper bool
	}{
		"m1": {[]int{0}, 13, false},
		"h1": {[]int{1}, 56, true},
		"h2": {[]int{1, 2}, 23, true},
	}
	if len(reading.Calls) != len(want) {
		t.Fatalf("got %d calls, want %d", len(reading.Calls), len(want))
	}
	for _, measured := range reading.Calls {
		expect, ok := want[measured.Call.ID]
		if !ok || !slices.Equal(measured.Files, expect.files) || tokenValue(measured.Total) != expect.total || measured.IsClaudeSubagent() != expect.helper {
			t.Errorf("%s: files %v, total %v, helper %v, want %+v", measured.Call.ID, measured.Files, tokenValue(measured.Total), measured.IsClaudeSubagent(), expect)
		}
		delete(want, measured.Call.ID)
	}
}

func TestAFileBeginsWithTheMessagesOfAnEarlierReading(t *testing.T) {
	sessions := Sessions{Claude: t.TempDir(), Codex: t.TempDir()}
	claude := filepath.Join(sessions.Claude, "projects", "plan", "s1.jsonl")
	codex := filepath.Join(sessions.Codex, "sessions", "2026", "12", "30", "rollout-2026-12-30T10-00-00-c1.jsonl")
	writeSessionLines(t, claude, claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1), claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:01Z", 1, 1, 10, 2))
	writeSessionLines(t, codex, codexCount("2026-12-30T10:01:00Z", 100, 60, 10))
	for actor, more := range map[string]struct{ path, line, other string }{
		"claude:s1": {claude, claudeLine("m2", "claude-opus-5-5", "2026-12-30T10:02:00Z", 1, 1, 10, 1), claudeLine("m3", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1)},
		"codex:c1":  {codex, codexCount("2026-12-30T10:02:00Z", 200, 120, 20), codexCount("2026-12-30T10:01:30Z", 100, 60, 10)},
	} {
		files, err := sessionFiles(sessions, actor)
		if err != nil {
			t.Fatal(err)
		}
		before, err := ReadSession(actor, files, nil)
		if err != nil || before.Files[0].Mark.Count != 1 {
			t.Fatalf("%s: marks %+v, %v", actor, before.Files, err)
		}
		earlier := before.Files[0].Mark
		original, err := os.ReadFile(more.path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(more.path, append(original, []byte(more.line+"\n")...), 0o600); err != nil {
			t.Fatal(err)
		}
		after, err := ReadSession(actor, files, []int{earlier.Count})
		if err != nil || after.Files[0].Mark.Count != 2 || !after.Files[0].BeginsWith(earlier) || !after.Files[0].BeginsWith(after.Files[0].Mark) {
			t.Fatalf("%s: the grown file %+v does not begin with %+v, %v", actor, after.Files[0], earlier, err)
		}
		writeSessionLines(t, more.path, more.other)
		other, err := ReadSession(actor, files, []int{earlier.Count})
		if err != nil || other.Files[0].BeginsWith(earlier) {
			t.Fatalf("%s: a file with other content begins with %+v, %v", actor, earlier, err)
		}
	}
}

func TestUsageMeasurementsAgreeOnSessionTokenTypes(t *testing.T) {
	dir := t.TempDir()
	claude := filepath.Join(dir, "claude.jsonl")
	helper := filepath.Join(dir, "claude", "subagents", "helper.jsonl")
	codex := filepath.Join(dir, "codex.jsonl")
	shared := claudeLine("m1", "opus", "2026-12-30T10:00:00Z", 10, 20, 30, 5)
	writeSessionLines(t, claude, shared, shared, claudeLine("synthetic", "<synthetic>", "2026-12-30T10:01:00Z", 0, 0, 0, 0))
	writeSessionLines(t, helper, shared, claudeLine("h1", "haiku", "2026-12-30T10:01:00Z", 2, 0, 40, 4))
	writeSessionLines(t, codex,
		codexModel("2026-12-30T10:00:00Z", "astra"),
		`{"type":"compacted","timestamp":"2026-12-30T10:01:00Z","payload":{}}`,
		codexCountWithCacheWrite("2026-12-30T10:01:01Z", 100, 60, 10, 5),
		codexCountWithCacheWrite("2026-12-30T10:02:00Z", 200, 130, 30, 8),
	)
	for _, tc := range []struct {
		provider string
		files    []string
		want     [4]int64
	}{
		{providerClaude, []string{claude, helper}, [4]int64{12, 20, 70, 9}},
		{providerCodex, []string{codex}, [4]int64{62, 8, 130, 30}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			actor := tc.provider + ":session"
			reading, err := ReadSession(actor, tc.files, nil)
			if err != nil {
				t.Fatal(err)
			}
			backlog, err := ReadUsage(actor, tc.files)
			if err != nil {
				t.Fatal(err)
			}
			var calls [4]int64
			for _, measured := range reading.Calls {
				call := measured.Call
				for i, part := range [4]*int64{call.Input, call.CacheWrite, call.CacheRead, call.Output} {
					if part == nil {
						t.Fatalf("call %s has unknown token type %d", call.ID, i)
					}
					calls[i] += *part
				}
			}
			for i, part := range [4]*int64{backlog.Amounts.Input, backlog.Amounts.CacheWrite, backlog.Amounts.CacheRead, backlog.Amounts.Output} {
				call := calls[i]
				if part == nil || call != tc.want[i] || *part != tc.want[i] {
					t.Errorf("token type %d: calls %+v, backlog %+v, want %d", i, call, tokenValue(part), tc.want[i])
				}
			}
		})
	}
}

func TestUsageWithMissingCodexCacheWriteKeepsTheLatestSessionAmount(t *testing.T) {
	file := filepath.Join(t.TempDir(), "codex.jsonl")
	writeSessionLines(t, file,
		codexModel("2026-12-30T10:00:00Z", "astra"),
		codexCount("2026-12-30T10:01:01Z", 100, 60, 10),
		codexCountWithCacheWrite("2026-12-30T10:02:00Z", 200, 130, 30, 8),
	)
	files := []string{file}
	calls, err := ReadSession("codex:session", files, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls.Calls) != 2 {
		t.Fatalf("got %d calls, want two calls", len(calls.Calls))
	}
	for i, want := range []int64{40, 30} {
		call := calls.Calls[i].Call
		if call == nil || call.CacheWrite != nil || call.Input == nil || *call.Input != want {
			t.Errorf("call %d = %+v, want unknown cache write and input %d", i, call, want)
		}
	}
	backlog, err := ReadUsage("codex:session", files)
	if err != nil {
		t.Fatal(err)
	}
	if got := backlog.Amounts; got.CacheWrite == nil || *got.CacheWrite != 8 || got.Input == nil || *got.Input != 62 {
		t.Errorf("backlog input=%v cache write=%v, want 62 and 8", tokenValue(got.Input), tokenValue(got.CacheWrite))
	}
}

func tokenValue(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func codexCountWithCacheWrite(at string, input, cached, output, written int) string {
	return strings.Replace(codexCount(at, input, cached, output), `"total_token_usage":{`,
		fmt.Sprintf(`"total_token_usage":{"cache_write_input_tokens":%d,`, written), 1)
}
