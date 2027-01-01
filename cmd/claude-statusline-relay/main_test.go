//go:build !windows

package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/plannerusage"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
)

const input = `{"session_id":"CANARY","cwd":"/tmp/'q' \u00e9 ø","rate_limits":{"five_hour":{"used_percentage":14,"resets_at":1794080400}}}` + "  \n"

func buildRelay(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "claude-statusline-relay")
	if out, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return binary
}

func runRelay(t *testing.T, binary, home string, args ...string) (stdout, stderr string, exit int) {
	t.Helper()
	cmd := exec.Command(binary, args...)
	cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader(input)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	if exitErr, ok := err.(*exec.ExitError); ok {
		return out.String(), errOut.String(), exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), errOut.String(), 0
}

func snapshotPath(home string) string {
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "AI Usage", "claude-rate-limits.json")
	}
	return filepath.Join(home, ".local", "state", "ai-usage", "claude-rate-limits.json")
}

func TestRelayRendersStatusLineAndRecordsQuota(t *testing.T) {
	binary := buildRelay(t)
	home := t.TempDir()
	stdout, stderr, exit := runRelay(t, binary, home)
	if stdout != "? · ctx – │ /tmp/'q' é ø" || stderr != "" || exit != 0 {
		t.Fatalf("stdout %q stderr %q exit %d", stdout, stderr, exit)
	}
	snapshot, err := os.ReadFile(snapshotPath(home))
	if err != nil || !strings.Contains(string(snapshot), `"used_percentage":14`) || strings.Contains(string(snapshot), "CANARY") {
		t.Fatalf("snapshot %s, %v", snapshot, err)
	}
}

func TestRelayRecordingFailureKeepsStatusLine(t *testing.T) {
	binary := buildRelay(t)
	home := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(home, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if stdout, stderr, exit := runRelay(t, binary, home); stdout != "? · ctx – │ /tmp/'q' é ø" || stderr != "" || exit != 0 {
		t.Fatalf("stdout %q stderr %q exit %d", stdout, stderr, exit)
	}
}

func TestRelayRendersEffortBetweenModelAndContext(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	raw := `{"model":{"id":"claude-opus-5-5","display_name":"Opus 5.5"},"workspace":{"current_dir":"/w"},"effort":{"level":"medium"},"context_window":{"used_percentage":15}}`
	var stdout, stderr bytes.Buffer
	if exit := run(nil, strings.NewReader(raw), &stdout, &stderr); stdout.String() != "Opus 5.5 · medium · \x1b[32m● ctx 15%\x1b[0m │ /w" || stderr.Len() != 0 || exit != 0 {
		t.Fatalf("stdout %q stderr %q exit %d", &stdout, &stderr, exit)
	}
}

// The context share is green below 20 %, yellow from 20 % and red from 30 %,
// with a dot in the same colour (owner 2026-12-25, hiq_ab12022a).
func TestRelayColoursContextByShare(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for used, want := range map[string]string{
		"19.9": "\x1b[32m● ctx 19%\x1b[0m",
		"20":   "\x1b[33m● ctx 20%\x1b[0m",
		"29.9": "\x1b[33m● ctx 29%\x1b[0m",
		"30":   "\x1b[31m● ctx 30%\x1b[0m",
	} {
		raw := `{"model":{"display_name":"M"},"context_window":{"used_percentage":` + used + `}}`
		var stdout, stderr bytes.Buffer
		if exit := run(nil, strings.NewReader(raw), &stdout, &stderr); stdout.String() != "M · "+want || exit != 0 {
			t.Fatalf("%s: stdout %q exit %d", used, &stdout, exit)
		}
	}
}

func TestRelayRejectsInvalidArguments(t *testing.T) {
	binary := buildRelay(t)
	for _, args := range [][]string{{"--then"}, {"--then", "exit 0"}, {"--bogus"}, {"--then", "x", "extra"}} {
		if _, stderr, exit := runRelay(t, binary, t.TempDir(), args...); exit != 2 || !strings.Contains(stderr, "usage") {
			t.Fatalf("%v: exit %d stderr %q", args, exit, stderr)
		}
	}
}

func TestReadmeRelaySetupBuildsAndIsRecognized(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	const stablePath = "/absolute/stable/path/claude-statusline-relay"
	build := "go build -o " + stablePath + " ./cmd/claude-statusline-relay"
	var settings string
	for _, line := range strings.Split(string(readme), "\n") {
		if strings.HasPrefix(line, `{"statusLine"`) && strings.Contains(line, stablePath) {
			settings = line
		}
	}
	if !strings.Contains(string(readme), "\n"+build+"\n") || settings == "" {
		t.Fatalf("README relay setup is missing the build command or settings example")
	}
	binary := filepath.Join(t.TempDir(), "claude-statusline-relay")
	args := strings.Fields(strings.Replace(build, stablePath, binary, 1))
	command := exec.Command(args[0], args[1:]...)
	command.Dir = filepath.Join("..", "..")
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("README build: %v\n%s", err, out)
	}
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(settings), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := quota.ReadClaude(quota.ClaudeOptions{SettingsPath: settingsPath, SnapshotPath: filepath.Join(dir, "none.json")})
	if snapshot != nil || err != nil {
		t.Fatalf("README settings not recognized as configured relay: %v, %v", snapshot, err)
	}
}

// plain drops the colour and dot around the context share, which
// TestRelayColoursContextByShare covers.
func plain(line string) string {
	return strings.NewReplacer("\x1b[31m", "", "\x1b[32m", "", "\x1b[33m", "", "\x1b[0m", "", "● ", "").Replace(line)
}

func TestRelayRendersAndStoresContextForItsSession(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "state")
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", state)
	transcript := filepath.Join(home, "transcript.jsonl")
	lines := `{"type":"assistant","message":{"usage":{"input_tokens":40000}}}
{"type":"assistant","message":{"usage":{"input_tokens":5000,"cache_read_input_tokens":50000,"cache_creation_input_tokens":3000}}}
{"type":"user","message":{"usage":{"input_tokens":999999}}}
{"type":"assistant"`
	if err := os.WriteFile(transcript, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	largeTranscript := filepath.Join(home, "large.jsonl")
	if err := os.WriteFile(largeTranscript, []byte(`{"type":"assistant","message":{"usage":{"input_tokens":260000}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := agentregister.OpenState(state, time.Now)
	for _, tc := range []struct {
		session, modelID, transcript, context, suffix string
		want                                          int
	}{
		{"reported", "opus", transcript, `{"used_percentage":42.8}`, "42%", 42},
		{"compacted", "opus", transcript, `{"used_percentage":0}`, "0%", 0},
		{"fallback", "opus", transcript, `{}`, "29%", 29},
		{"specified-size", "opus", transcript, `{"context_window_size":100000}`, "58%", 58},
		{"large-model", "opus[1m]", transcript, `{}`, "5%", 5},
		{"large-usage", "opus", largeTranscript, `{}`, "26%", 26},
		{"unknown", "opus", "", `{}`, "–", -1},
	} {
		t.Run(tc.session, func(t *testing.T) {
			raw := fmt.Sprintf(`{"session_id":%q,"model":{"id":%q},"cwd":"/wrong","workspace":{"current_dir":%q},"transcript_path":%q,"context_window":%s}`,
				tc.session, tc.modelID, filepath.Join(home, "work"), tc.transcript, tc.context)
			var stdout, stderr bytes.Buffer
			exit := run(nil, strings.NewReader(raw), &stdout, &stderr)
			if want := tc.modelID + " · ctx " + tc.suffix + " │ ~/work"; plain(stdout.String()) != want || stderr.Len() != 0 || exit != 0 {
				t.Fatalf("stdout %q stderr %q exit %d, want %q", &stdout, &stderr, exit, want)
			}
			if got, _ := store.ClaudeContext(tc.session, time.Now()); tc.want < 0 && got != nil || tc.want >= 0 && (got == nil || *got != tc.want) {
				t.Fatalf("stored context %v, want %d", got, tc.want)
			}
			changes, err := plannerusage.OpenContextHistory(state).Read(time.Now().Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			kept := slices.IndexFunc(changes, func(change plannerusage.ContextChange) bool { return change.Actor == "claude:"+tc.session })
			if tc.want < 0 && kept >= 0 || tc.want >= 0 && (kept < 0 || changes[kept].Percent != tc.want) {
				t.Fatalf("context history %v, want %d for claude:%s", changes, tc.want, tc.session)
			}
		})
	}

	var stdout, stderr bytes.Buffer
	run(nil, strings.NewReader(`{"session_id":"reported","model":{"id":"opus","display_name":"Opus"},"context_window":{}}`), &stdout, &stderr)
	if got, _ := store.ClaudeContext("reported", time.Now()); got != nil || stdout.String() != "Opus · ctx –" {
		t.Fatalf("unknown update = %q, stored %v", &stdout, got)
	}
	if got, _ := store.ClaudeContext("compacted", time.Now()); got == nil || *got != 0 {
		t.Fatalf("compacted session context = %v", got)
	}
}
