package plannerusage

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

func oslo(t *testing.T) *time.Location {
	t.Helper()
	zone, err := time.LoadLocation(TimeZone)
	if err != nil {
		t.Fatal(err)
	}
	return zone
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

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func allFiles(reading Reading) []Day {
	type key struct{ date, model string }
	sums := map[key]*parts{}
	for _, held := range reading.Held {
		for _, day := range held.Days {
			k := key{day.Date, modelName(day.Model)}
			if sums[k] == nil {
				sums[k] = &parts{}
			}
			sums[k].fresh.add(day.New)
			sums[k].cacheRead.add(day.CacheRead)
			sums[k].total.add(day.Total)
		}
	}
	days := []Day{}
	for k, sum := range sums {
		day := Day{Date: k.date, New: sum.fresh.value(), CacheRead: sum.cacheRead.value(), Total: sum.total.value()}
		if k.model != "" {
			day.Model = &k.model
		}
		days = append(days, day)
	}
	slices.SortFunc(days, func(a, b Day) int {
		return cmp.Or(cmp.Compare(a.Date, b.Date), cmp.Compare(modelName(a.Model), modelName(b.Model)))
	})
	return days
}

func rows(reading Reading) string {
	var b strings.Builder
	show := func(n *int64) string {
		if n == nil {
			return "null"
		}
		return fmt.Sprint(*n)
	}
	for _, day := range allFiles(reading) {
		model := "null"
		if day.Model != nil {
			model = *day.Model
		}
		fmt.Fprintf(&b, "%s %s new=%s cache=%s total=%s\n", day.Date, model, show(day.New), show(day.CacheRead), show(day.Total))
	}
	return b.String()
}

func readSession(t *testing.T, sessions workmeasure.Sessions, actor string) (Reading, error) {
	t.Helper()
	files, err := Files(sessions, actor)
	if err != nil {
		return Reading{}, err
	}
	return Read(actor, files, oslo(t), nil)
}

func TestClaudeCountsEachMessageOncePerOsloDateAndModelWithHelpers(t *testing.T) {
	sessions := workmeasure.Sessions{Claude: t.TempDir()}
	main := filepath.Join(sessions.Claude, "projects", "plan", "s1.jsonl")
	writeLines(t, main,
		`{"type":"user","timestamp":"2026-12-29T22:59:50Z","message":{"content":"an assistant is mentioned"}}`,
		claudeLine("m1", "claude-opus-5-5", "2026-12-29T22:59:58Z", 10, 20, 300, 5),
		claudeLine("m1", "claude-opus-5-5", "2026-12-29T22:59:59Z", 10, 20, 300, 5),
		claudeLine("m2", "claude-opus-5-5", "2026-12-29T22:59:59Z", 1, 0, 100, 1),
		claudeLine("m2", "claude-opus-5-5", "2026-12-29T23:00:01Z", 1, 0, 100, 2),
		claudeLine("m3", "claude-fable-5-2", "2026-12-29T23:30:00Z", 2, 3, 50, 4),
		claudeLine("m4", "<synthetic>", "2026-12-29T23:31:00Z", 0, 0, 0, 0),
	)
	writeLines(t, filepath.Join(sessions.Claude, "projects", "plan", "s1", "subagents", "agent-a.jsonl"),
		claudeLine("h1", "claude-haiku-5-5", "2026-12-29T23:40:00Z", 7, 0, 70, 3),
	)
	reading, err := readSession(t, sessions, "claude:s1")
	if err != nil {
		t.Fatal(err)
	}
	want := "2026-12-29 claude-opus-5-5 new=35 cache=300 total=335\n" +
		"2026-12-30 claude-fable-5-2 new=9 cache=50 total=59\n" +
		"2026-12-30 claude-haiku-5-5 new=10 cache=70 total=80\n" +
		"2026-12-30 claude-opus-5-5 new=3 cache=100 total=103\n"
	if got := rows(reading); got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
	if want := time.Date(2026, 12, 29, 22, 59, 50, 0, time.UTC); !reading.FirstEventAt.Equal(want) {
		t.Fatalf("first event %s, want %s", reading.FirstEventAt, want)
	}
	if reading.StartModel != "claude-opus-5-5" {
		t.Fatalf("start model %q", reading.StartModel)
	}
}

func TestClaudeKeepsThePartsTheFileHasWhenCacheReadIsMissing(t *testing.T) {
	sessions := workmeasure.Sessions{Claude: t.TempDir()}
	writeLines(t, filepath.Join(sessions.Claude, "projects", "plan", "s1.jsonl"),
		claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:00Z", 10, 20, 300, 5),
		`{"type":"assistant","timestamp":"2026-12-30T10:01:00Z","message":{"id":"m2","model":"claude-opus-5-5","usage":{"input_tokens":1,"cache_creation_input_tokens":2,"output_tokens":3}}}`,
	)
	reading, err := readSession(t, sessions, "claude:s1")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rows(reading), "2026-12-30 claude-opus-5-5 new=41 cache=null total=null\n"; got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
}

func TestCodexSpreadsTheGrowthOfTheTotalOnDatesAndModels(t *testing.T) {
	sessions := workmeasure.Sessions{Codex: t.TempDir()}
	writeLines(t, filepath.Join(sessions.Codex, "sessions", "2026", "12", "29", "rollout-2026-12-29T23-50-00-c1.jsonl"),
		`{"timestamp":"2026-12-29T22:50:00Z","type":"session_meta","payload":{"cwd":"/somewhere"}}`,
		codexModel("2026-12-29T22:50:01Z", "gpt-6.2-astra"),
		`{"timestamp":"2026-12-29T22:50:02Z","type":"event_msg","payload":{"type":"token_count","info":null}}`,
		codexCount("2026-12-29T22:55:00Z", 100, 60, 10),
		codexCount("2026-12-29T22:55:01Z", 100, 60, 10),
		codexCount("2026-12-29T23:05:00Z", 300, 200, 30),
		codexModel("2026-12-29T23:10:00Z", "gpt-6.2-nova"),
		codexCount("2026-12-29T23:11:00Z", 350, 240, 35),
	)
	reading, err := readSession(t, sessions, "codex:c1")
	if err != nil {
		t.Fatal(err)
	}
	want := "2026-12-29 gpt-6.2-astra new=50 cache=60 total=110\n" +
		"2026-12-30 gpt-6.2-astra new=80 cache=140 total=220\n" +
		"2026-12-30 gpt-6.2-nova new=15 cache=40 total=55\n"
	if got := rows(reading); got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
	if reading.StartModel != "gpt-6.2-astra" {
		t.Fatalf("start model %q", reading.StartModel)
	}
}

func TestCodexKeepsTheTotalWhenTheCachePartIsMissing(t *testing.T) {
	sessions := workmeasure.Sessions{Codex: t.TempDir()}
	writeLines(t, filepath.Join(sessions.Codex, "sessions", "2026", "12", "30", "rollout-2026-12-30T10-00-00-c1.jsonl"),
		codexModel("2026-12-30T10:00:00Z", "gpt-6.2-astra"),
		`{"timestamp":"2026-12-30T10:01:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}}`,
	)
	reading, err := readSession(t, sessions, "codex:c1")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rows(reading), "2026-12-30 gpt-6.2-astra new=null cache=null total=110\n"; got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
}

func TestAFallingCodexTotalIsAnUnknownFormatNotANegativeNumber(t *testing.T) {
	sessions := workmeasure.Sessions{Codex: t.TempDir()}
	writeLines(t, filepath.Join(sessions.Codex, "sessions", "2026", "12", "30", "rollout-2026-12-30T10-00-00-c1.jsonl"),
		codexCount("2026-12-30T10:01:00Z", 100, 60, 10),
		codexCount("2026-12-30T10:02:00Z", 50, 30, 5),
	)
	if _, err := readSession(t, sessions, "codex:c1"); !errors.Is(err, workmeasure.UsageUnknownFormat) {
		t.Fatalf("error %v, want %v", err, workmeasure.UsageUnknownFormat)
	}
}

func TestAnUnfinishedLastLineWaitsForTheNextReading(t *testing.T) {
	sessions := workmeasure.Sessions{Claude: t.TempDir()}
	path := filepath.Join(sessions.Claude, "projects", "plan", "s1.jsonl")
	complete := claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1) + "\n"
	half := claudeLine("m2", "claude-opus-5-5", "2026-12-30T10:01:00Z", 5, 5, 50, 5)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(complete+half[:len(half)/2]), 0o600); err != nil {
		t.Fatal(err)
	}
	reading, err := readSession(t, sessions, "claude:s1")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rows(reading), "2026-12-30 claude-opus-5-5 new=3 cache=10 total=13\n"; got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
}

func TestASessionWithoutAFileIsMissingNotEmpty(t *testing.T) {
	sessions := workmeasure.Sessions{Claude: t.TempDir(), Codex: t.TempDir()}
	for _, actor := range []string{"claude:none", "codex:none"} {
		if _, err := Files(sessions, actor); !errors.Is(err, workmeasure.UsageSessionFileMissing) {
			t.Fatalf("%s: error %v, want %v", actor, err, workmeasure.UsageSessionFileMissing)
		}
	}
	if _, err := Files(sessions, "other:s1"); !errors.Is(err, workmeasure.UsageUnsupportedProvider) {
		t.Fatalf("error %v, want %v", err, workmeasure.UsageUnsupportedProvider)
	}
}

func TestASessionWithoutUsageHasNoStartModel(t *testing.T) {
	sessions := workmeasure.Sessions{Claude: t.TempDir()}
	writeLines(t, filepath.Join(sessions.Claude, "projects", "plan", "s1.jsonl"),
		`{"type":"user","timestamp":"2026-12-30T10:00:00Z","message":{"content":"start"}}`,
		claudeLine("m1", "<synthetic>", "2026-12-30T10:00:01Z", 0, 0, 0, 0),
	)
	writeLines(t, filepath.Join(sessions.Claude, "projects", "plan", "s1", "subagents", "agent-a.jsonl"),
		claudeLine("h1", "claude-haiku-5-5", "2026-12-30T10:00:02Z", 7, 0, 70, 3),
	)
	reading, err := readSession(t, sessions, "claude:s1")
	if err != nil || reading.StartModel != "" {
		t.Fatalf("start model %q, %v", reading.StartModel, err)
	}
}

func TestCodexSplitsAgainFromTheNextTwoWholeCountersAfterOneWithoutTheCachePart(t *testing.T) {
	sessions := workmeasure.Sessions{Codex: t.TempDir()}
	writeLines(t, filepath.Join(sessions.Codex, "sessions", "2026", "12", "28", "rollout-2026-12-28T23-50-00-c1.jsonl"),
		codexModel("2026-12-28T22:50:00Z", "gpt-6.2-astra"),
		`{"timestamp":"2026-12-28T22:55:00Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"output_tokens":10,"total_tokens":110}}}}`,
		codexCount("2026-12-28T22:59:00Z", 150, 100, 20),
		codexModel("2026-12-28T23:00:30Z", "gpt-6.2-nova"),
		codexCount("2026-12-28T23:01:00Z", 180, 120, 25),
	)
	reading, err := readSession(t, sessions, "codex:c1")
	if err != nil {
		t.Fatal(err)
	}
	want := "2026-12-28 gpt-6.2-astra new=null cache=null total=170\n" +
		"2026-12-29 gpt-6.2-nova new=15 cache=20 total=35\n"
	if got := rows(reading); got != want {
		t.Fatalf("rows:\n%s\nwant:\n%s", got, want)
	}
}

func TestClaudeKeepsTheTokensByTheFilesThatHoldTheMessage(t *testing.T) {
	sessions := workmeasure.Sessions{Claude: t.TempDir()}
	main := filepath.Join(sessions.Claude, "projects", "plan", "s1.jsonl")
	first := filepath.Join(sessions.Claude, "projects", "plan", "s1", "subagents", "agent-a.jsonl")
	second := filepath.Join(sessions.Claude, "projects", "plan", "s1", "subagents", "agent-b.jsonl")
	shared := claudeLine("h2", "claude-fable-5-2", "2026-12-30T10:02:00Z", 1, 1, 20, 1)
	writeLines(t, main, claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1))
	writeLines(t, first, claudeLine("h1", "claude-haiku-5-5", "2026-12-30T10:01:00Z", 3, 0, 50, 3), shared)
	writeLines(t, second, shared)
	reading, err := readSession(t, sessions, "claude:s1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, held := range reading.Held {
		names := []string{}
		for _, path := range held.Paths {
			names = append(names, filepath.Base(path))
		}
		got = append(got, fmt.Sprintf("%s: %s total=%d", strings.Join(names, "+"), *held.Days[0].Model, *held.Days[0].Total))
	}
	want := []string{"s1.jsonl: claude-opus-5-5 total=13", "agent-a.jsonl: claude-haiku-5-5 total=56", "agent-a.jsonl+agent-b.jsonl: claude-fable-5-2 total=23"}
	if !slices.Equal(got, want) {
		t.Fatalf("held %q, want %q", got, want)
	}
}

func TestAFileBeginsWithTheMessagesOfAnEarlierReading(t *testing.T) {
	sessions := workmeasure.Sessions{Claude: t.TempDir(), Codex: t.TempDir()}
	claude := filepath.Join(sessions.Claude, "projects", "plan", "s1.jsonl")
	codex := filepath.Join(sessions.Codex, "sessions", "2026", "12", "30", "rollout-2026-12-30T10-00-00-c1.jsonl")
	writeLines(t, claude, claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1), claudeLine("m1", "claude-opus-5-5", "2026-12-30T10:00:01Z", 1, 1, 10, 2))
	writeLines(t, codex, codexCount("2026-12-30T10:01:00Z", 100, 60, 10))
	for actor, more := range map[string]struct{ path, line, other string }{
		"claude:s1": {claude, claudeLine("m2", "claude-opus-5-5", "2026-12-30T10:02:00Z", 1, 1, 10, 1), claudeLine("m3", "claude-opus-5-5", "2026-12-30T10:00:00Z", 1, 1, 10, 1)},
		"codex:c1":  {codex, codexCount("2026-12-30T10:02:00Z", 200, 120, 20), codexCount("2026-12-30T10:01:30Z", 100, 60, 10)},
	} {
		files, err := Files(sessions, actor)
		if err != nil {
			t.Fatal(err)
		}
		before, err := Read(actor, files, oslo(t), nil)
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
		after, err := Read(actor, files, oslo(t), []int{earlier.Count})
		if err != nil || after.Files[0].Mark.Count != 2 || !after.Files[0].BeginsWith(earlier) || !after.Files[0].BeginsWith(after.Files[0].Mark) {
			t.Fatalf("%s: the grown file %+v does not begin with %+v, %v", actor, after.Files[0], earlier, err)
		}
		writeLines(t, more.path, more.other)
		other, err := Read(actor, files, oslo(t), []int{earlier.Count})
		if err != nil || other.Files[0].BeginsWith(earlier) {
			t.Fatalf("%s: a file with other content begins with %+v, %v", actor, earlier, err)
		}
	}
}

func TestCallsExplainDailyRowsAndKeepCompactionMeasurements(t *testing.T) {
	tests := []struct {
		provider     string
		lines        []string
		helper       string
		wantCalls    []Call
		wantBoundary Compaction
	}{
		{
			provider: providerClaude,
			lines: []string{
				claudeLine("m1", "opus", "2026-12-30T22:59:00Z", 10, 25, 30, 5),
				`{"type":"assistant","timestamp":"2026-12-30T22:59:01Z","message":{"id":"m1","model":"opus","usage":{"input_tokens":10,"cache_creation_input_tokens":25,"cache_read_input_tokens":30,"output_tokens":7,"cache_creation":{"ephemeral_5m_input_tokens":5,"ephemeral_1h_input_tokens":20},"output_tokens_details":{"thinking_tokens":3},"speed":"fast","inference_geo":"us"}}}`,
				`{"type":"system","subtype":"compact_boundary","timestamp":"2026-12-30T22:59:05Z","compactMetadata":{"trigger":"auto","preTokens":65,"postTokens":21,"durationMs":500}}`,
				claudeLine("m2", "opus", "2026-12-30T23:00:01Z", 3, 0, 15, 2),
			},
			helper: claudeLine("h1", "haiku", "2026-12-30T23:00:02Z", 2, 0, 0, 4),
			wantCalls: []Call{
				{ID: "m1", Model: "opus", Input: new(int64(10)), CacheWrite: new(int64(25)), CacheWrite5m: new(int64(5)), CacheWrite1h: new(int64(20)), CacheRead: new(int64(30)), Output: new(int64(7)), Thinking: new(int64(3)), Speed: new("fast"), InferenceGeo: new("us")},
				{ID: "m2", Model: "opus", Input: new(int64(3)), CacheWrite: new(int64(0)), CacheRead: new(int64(15)), Output: new(int64(2))},
				{ID: "h1", Model: "haiku", Input: new(int64(2)), CacheWrite: new(int64(0)), CacheRead: new(int64(0)), Output: new(int64(4))},
			},
			wantBoundary: Compaction{Trigger: "auto", PreTokens: new(int64(65)), PostTokens: new(int64(21)), DurationMS: new(int64(500))},
		},
		{
			provider: providerCodex,
			lines: []string{
				codexModel("2026-12-30T22:58:00Z", "astra"),
				`{"type":"event_msg","timestamp":"2026-12-30T22:59:01Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":60,"output_tokens":10,"total_tokens":110,"cache_write_input_tokens":5,"reasoning_output_tokens":3}}}}`,
				`{"type":"compacted","timestamp":"2026-12-30T22:59:05Z","payload":{}}`,
				codexModel("2026-12-30T23:00:00Z", "nova"),
				`{"type":"event_msg","timestamp":"2026-12-30T23:00:01Z","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":200,"cached_input_tokens":130,"output_tokens":30,"total_tokens":230,"cache_write_input_tokens":8,"reasoning_output_tokens":8}}}}`,
			},
			wantCalls: []Call{
				{ID: `2026-12-30T22:59:01Z {"input_tokens":100,"cached_input_tokens":60,"output_tokens":10,"total_tokens":110}`, Model: "astra", Input: new(int64(35)), CacheWrite: new(int64(5)), CacheRead: new(int64(60)), Output: new(int64(10)), Thinking: new(int64(3))},
				{ID: `2026-12-30T23:00:01Z {"input_tokens":200,"cached_input_tokens":130,"output_tokens":30,"total_tokens":230}`, Model: "nova", Input: new(int64(27)), CacheWrite: new(int64(3)), CacheRead: new(int64(70)), Output: new(int64(20)), Thinking: new(int64(5))},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.provider, func(t *testing.T) {
			dir := t.TempDir()
			main := filepath.Join(dir, "main.jsonl")
			files := []string{main}
			writeLines(t, main, tc.lines...)
			if tc.helper != "" {
				helper := filepath.Join(dir, "main", "subagents", "helper.jsonl")
				writeLines(t, helper, tc.helper)
				files = append(files, helper)
			}
			zone := oslo(t)
			reading, err := Read(tc.provider+":session", files, zone, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := len(reading.Events), len(tc.wantCalls)+1; got != want {
				t.Fatalf("events = %d, want %d", got, want)
			}
			var calls []Call
			var boundaries []Compaction
			sums := tally{}
			for i, event := range reading.Events {
				wantFile := main
				if tc.helper != "" && i == len(reading.Events)-1 {
					wantFile = files[1]
				}
				if event.File != wantFile {
					t.Errorf("file = %q, want %q", event.File, wantFile)
				}
				if event.Compaction != nil {
					if at := event.At.UTC().Format(time.RFC3339); at != "2026-12-30T22:59:05Z" {
						t.Errorf("compaction time = %s", at)
					}
					boundaries = append(boundaries, *event.Compaction)
					continue
				}
				if event.Call == nil {
					t.Fatal("event has no call or compaction")
				}
				call := *event.Call
				calls = append(calls, call)
				fresh := sumOf(call.Input, call.CacheWrite, call.Output)
				sums.add(event.At, zone, call.Model, fresh, call.CacheRead, sumOf(fresh, call.CacheRead))
			}
			if !reflect.DeepEqual(calls, tc.wantCalls) {
				t.Errorf("calls = %+v, want %+v", calls, tc.wantCalls)
			}
			if !reflect.DeepEqual(boundaries, []Compaction{tc.wantBoundary}) {
				t.Errorf("compactions = %+v, want %+v", boundaries, tc.wantBoundary)
			}
			if got, want := sums.days(), allFiles(reading); !reflect.DeepEqual(got, want) {
				t.Errorf("call totals = %+v, want daily rows %+v", got, want)
			}
		})
	}
}
