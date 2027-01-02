package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
)

const receipt = `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null}`

func loopFixture(t *testing.T) (Store, Job) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "prompt.md"), []byte("sweep"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Open("test", projectdata.For("test", root))
	if err != nil {
		t.Fatal(err)
	}
	return store, Job{
		ID: "sweep", Title: "Sweep", Enabled: true, Schedule: "0 3 * * *", Provider: "claude",
		CWD: root, PromptFile: "prompt.md", MaxDuration: "1m",
	}
}

func requireCode(t *testing.T, err error, code string) {
	t.Helper()
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != code {
		t.Fatalf("error = %v, want %s", err, code)
	}
}

func TestJobsPreserveCreationAndRunRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, job := loopFixture(t)
		added, err := store.Add(job)
		if err != nil {
			t.Fatal(err)
		}
		if added.Kind != "PlyLoopJob@1" || added.Project != "test" || added.ProviderArgs == nil || added.CreatedAt.IsZero() {
			t.Fatalf("added = %+v", added)
		}
		_, err = store.Add(job)
		requireCode(t, err, "job_exists")
		time.Sleep(time.Second) // advances only the synctest clock
		requested, err := store.RequestRun(job.ID)
		if err != nil || requested.RequestedRunAt == nil || !requested.RequestedRunAt.After(added.CreatedAt) {
			t.Fatalf("request = %+v, %v", requested, err)
		}
		job.Title = "New title"
		updated, err := store.Update(job.ID, job)
		if err != nil || updated.CreatedAt != added.CreatedAt || updated.RequestedRunAt == nil ||
			!updated.RequestedRunAt.Equal(*requested.RequestedRunAt) || updated.Title != job.Title {
			t.Fatalf("updated = %+v, %v", updated, err)
		}
		rows, err := store.Jobs()
		if err != nil || len(rows) != 1 || rows[0].Running || rows[0].LastRun != nil {
			t.Fatalf("list = %+v, %v", rows, err)
		}
		if err := store.Remove(job.ID); err != nil {
			t.Fatal(err)
		}
		_, err = store.Show(job.ID)
		requireCode(t, err, "job_not_found")
	})
}

func TestJobValidation(t *testing.T) {
	store, good := loopFixture(t)
	for _, schedule := range []string{"*/5 0-6/2 1,15 1-12 0,7", "0 3 * * *", "59 23 31 12 7"} {
		job := good
		job.Schedule = schedule
		if err := validateJob(job); err != nil {
			t.Errorf("valid schedule %q: %v", schedule, err)
		}
	}
	for _, schedule := range []string{"@daily", "* * * *", "60 * * * *", "0 24 * * *", "0 0 0 * *",
		"0 0 * 13 *", "0 0 * * 8", "*/0 * * * *", "2-1 * * * *", "0 0 * jan *", "0,,1 0 * * *",
		"0 0 * * +1", "*//2 * * * *"} {
		job := good
		job.Schedule = schedule
		requireCode(t, validateJob(job), "job_invalid")
	}
	for _, edit := range []func(*Job){
		func(j *Job) { j.ID = "../sweep" },
		func(j *Job) { j.Provider = "bash" },
		func(j *Job) { j.CWD = "relative" },
		func(j *Job) { j.CWD = filepath.Join(j.CWD, "absent") },
		func(j *Job) { j.PromptFile = filepath.Join(j.CWD, "prompt.md") },
		func(j *Job) { j.PromptFile = "nested/../prompt.md" },
		func(j *Job) { j.MaxDuration = "59s" },
		func(j *Job) { j.MaxDuration = "12h1s" },
	} {
		job := good
		edit(&job)
		_, err := store.Add(job)
		requireCode(t, err, "job_invalid")
	}

	base, err := json.Marshal(good)
	if err != nil {
		t.Fatal(err)
	}
	input := strings.TrimSuffix(string(base), "}") + `,"unknown":true}`
	_, err = DecodeJob(strings.NewReader(input))
	requireCode(t, err, "job_invalid")
	_, err = DecodeJob(strings.NewReader(string(base) + "{}"))
	requireCode(t, err, "job_invalid")
}

func TestJobRejectsPromptSymlinkLeavingCWD(t *testing.T) {
	store, job := loopFixture(t)
	outside := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	job.PromptFile = "escape.md"
	if err := os.Symlink(outside, filepath.Join(job.CWD, job.PromptFile)); err != nil {
		t.Fatal(err)
	}
	_, err := store.Add(job)
	requireCode(t, err, "job_invalid")
}

func TestRunValidatesReceiptAndPreservesHistory(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestRun(job.ID); err != nil {
		t.Fatal(err)
	}
	path, err := store.area.Backlog()
	if err != nil {
		t.Fatal(err)
	}
	item, err := backlog.Open(path).Add("Found", "Evidence", "fixture-planner")
	if err != nil {
		t.Fatal(err)
	}
	valid := strings.Replace(receipt, "[]", `["`+item.ID+`"]`, 1)
	installFake(t, job.CWD, "claude")
	t.Setenv("PLY_LOOP_RUN_ID", "old")
	t.Setenv("PLY_LOOP_LAST_OK_AT", "old")
	t.Setenv("PLY_TEST_AGENT_REPLY", "Summary\n"+valid+"\n\n")
	run, err := store.Run(context.Background(), job.ID, "manual")
	if err != nil || run.Status != "ok" || run.Result == nil || len(run.Result.BacklogItems) != 1 ||
		run.LastMessage == "" || run.EndedAt == nil || run.ExitCode == nil || *run.ExitCode != 0 {
		t.Fatalf("first run = %+v, %v", run, err)
	}
	first := run
	checkAgentEnv(t, job.CWD, first.ID, "")
	shown, err := store.Show(job.ID)
	if err != nil || shown.RequestedRunAt != nil {
		t.Fatalf("show after run = %+v, %v", shown, err)
	}
	latest, err := store.Jobs()
	if err != nil || len(latest) != 1 || latest[0].LastRun == nil || latest[0].LastRun.ID != first.ID {
		t.Fatalf("jobs = %+v, %v", latest, err)
	}

	job.Provider = "codex"
	model := "test-model"
	job.Model = &model
	job.ProviderArgs = []string{"--test-value", "one value"}
	if _, err = store.Update(job.ID, job); err != nil {
		t.Fatal(err)
	}
	installFake(t, job.CWD, "codex")
	for _, tc := range []struct {
		reply, exit, code string
		status            Status
	}{
		{receipt, "", "", "ok"},
		{"", "", "result_invalid", "failed"},
		{`{"kind":"wrong","schema_version":1,"backlog_items":[],"since":null}`, "", "result_invalid", "failed"},
		{strings.Replace(receipt, "[]", `["20260101-00000001"]`, 1), "", "result_invalid", "failed"},
		{receipt, "1", "agent_failed", "failed"},
	} {
		t.Setenv("PLY_TEST_AGENT_REPLY", tc.reply)
		t.Setenv("PLY_TEST_AGENT_EXIT", tc.exit)
		run, err = store.Run(context.Background(), job.ID, "schedule")
		if tc.code != "" {
			requireCode(t, err, tc.code)
		}
		if (tc.code == "" && err != nil) || run.Status != tc.status || run.Trigger != "schedule" {
			t.Fatalf("run = %+v, %v", run, err)
		}
		if tc.code == "" {
			checkAgentEnv(t, job.CWD, run.ID, first.EndedAt.Format(time.RFC3339Nano))
		}
	}
	entries, err := os.ReadDir(filepath.Join(store.root, "tmp"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("codex temp output: %v, %v", entries, err)
	}
	t.Setenv("PATH", t.TempDir())
	run, err = store.Run(context.Background(), job.ID, "manual")
	requireCode(t, err, "agent_missing")
	if run.Status != "agent_missing" {
		t.Fatalf("missing agent: %+v", run)
	}

	if err := store.Remove(job.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := store.Runs(job.ID, 2)
	if err != nil || len(rows) != 2 || rows[0].ID != run.ID || !rows[0].StartedAt.After(rows[1].StartedAt) {
		t.Fatalf("history = %+v, %v", rows, err)
	}
}

func checkAgentEnv(t *testing.T, cwd, runID, lastAt string) {
	t.Helper()
	input, err := os.ReadFile(filepath.Join(cwd, "agent-env"))
	if err != nil || string(input) != runID+"\n"+lastAt+"\nsweep" {
		t.Fatalf("agent observed %q, %v", input, err)
	}
}

func TestDisabledJobAndUnreadablePrompt(t *testing.T) {
	store, job := loopFixture(t)
	job.Enabled = false
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	_, err := store.Run(context.Background(), job.ID, "manual")
	requireCode(t, err, "job_disabled")
	job.Enabled = true
	if _, err = store.Update(job.ID, job); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(job.CWD, job.PromptFile)); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "escape")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(job.CWD, job.PromptFile)); err != nil {
		t.Fatal(err)
	}
	_, err = store.Run(context.Background(), job.ID, "manual")
	requireCode(t, err, "prompt_unreadable")
}

func TestRunValidatesCounts(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	installFake(t, job.CWD, "claude")
	oneCount := `{"label":"Found","value":0}`
	maxCounts := "[" + strings.Repeat(oneCount+",", 31) + oneCount + "]"
	for _, tc := range []struct {
		name, counts string
		valid        bool
	}{
		{name: "absent", valid: true},
		{name: "empty", counts: "[]", valid: true},
		{name: "boundary", counts: maxCounts, valid: true},
		{name: "maximum label", counts: `[{"label":"` + strings.Repeat("ø", 100) + `","value":1}]`, valid: true},
		{name: "too many", counts: "[" + strings.Repeat(oneCount+",", 32) + oneCount + "]"},
		{name: "null list", counts: "null"},
		{name: "non-list", counts: "{}"},
		{name: "null element", counts: "[null]"},
		{name: "empty label", counts: `[{"label":"","value":0}]`},
		{name: "missing label", counts: `[{"value":0}]`},
		{name: "multiline label", counts: `[{"label":"a\nb","value":0}]`},
		{name: "long label", counts: `[{"label":"` + strings.Repeat("ø", 101) + `","value":0}]`},
		{name: "negative value", counts: `[{"label":"Found","value":-1}]`},
		{name: "fractional value", counts: `[{"label":"Found","value":1.5}]`},
		{name: "missing value", counts: `[{"label":"Found"}]`},
		{name: "null value", counts: `[{"label":"Found","value":null}]`},
		{name: "unknown field", counts: `[{"label":"Found","value":0,"other":1}]`},
		{name: "every effect", counts: `[{"label":"Nye saker","value":2,"effect":"created"},{"label":"Endret","value":1,"effect":"changed"},{"label":"Slettet","value":0,"effect":"removed"},{"label":"Lest","value":9,"effect":"read"}]`, valid: true},
		{name: "unknown effect", counts: `[{"label":"Found","value":0,"effect":"made"}]`},
		{name: "empty effect", counts: `[{"label":"Found","value":0,"effect":""}]`},
		{name: "null effect", counts: `[{"label":"Found","value":0,"effect":null}]`},
		{name: "non-string effect", counts: `[{"label":"Found","value":0,"effect":1}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := receipt
			if tc.counts != "" {
				reply = strings.TrimSuffix(reply, "}") + `,"counts":` + tc.counts + "}"
			}
			t.Setenv("PLY_TEST_AGENT_REPLY", reply)
			run, err := store.Run(context.Background(), job.ID, "manual")
			if !tc.valid {
				requireCode(t, err, "result_invalid")
				if run.Status != Failed || run.Result != nil {
					t.Fatalf("invalid counts run = %+v", run)
				}
				return
			}
			if err != nil || run.Status != OK {
				t.Fatalf("valid counts run = %+v, %v", run, err)
			}
			result, err := json.Marshal(run.Result)
			if err != nil || string(result) != reply {
				t.Fatalf("result = %s, %v, want %s", result, err, reply)
			}
		})
	}
}

// last_message is the agent's summary without the receipt line once Ply has
// read that line into result. A line Ply did not accept stays. The 2000
// character limit applies after the line is removed.
func TestRunLastMessageOmitsTheAcceptedReceipt(t *testing.T) {
	store, job := loopFixture(t)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	installFake(t, job.CWD, "claude")
	wrong := `{"kind":"wrong","schema_version":1,"backlog_items":[],"since":null}`
	unknownItem := strings.Replace(receipt, "[]", `["20260101-00000001"]`, 1)
	long := strings.Repeat("é", messageLimit-10)
	longer := strings.Repeat("x", messageLimit+5)
	for _, tc := range []struct {
		name, reply, want string
		status            Status
	}{
		{"accepted", "  Summary\n\n- item\n" + receipt + "\n\n", "  Summary\n\n- item", OK},
		{"receipt only", receipt, "", OK},
		{"limit after removal", long + "\n" + receipt, long, OK},
		{"summary over limit", longer + "\n" + receipt, longer[:messageLimit], OK},
		{"wrong kind", "Summary\n" + wrong, "Summary\n" + wrong, Failed},
		{"unknown backlog item", "Summary\n" + unknownItem, "Summary\n" + unknownItem, Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PLY_TEST_AGENT_REPLY", tc.reply)
			run, _ := store.Run(context.Background(), job.ID, "manual")
			if run.Status != tc.status || run.LastMessage != tc.want {
				t.Fatalf("status %s, last_message %q, want %s %q", run.Status, run.LastMessage, tc.status, tc.want)
			}
		})
	}
}

func TestWakeJobRegistration(t *testing.T) {
	store, _ := loopFixture(t)
	base := map[string]any{"id": "wake", "type": "wake", "owner": "plan", "enabled": true, "schedule": "* * * * *"}
	register := func(fields map[string]any) error {
		t.Helper()
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		job, err := DecodeJob(bytes.NewReader(body))
		if err != nil {
			return err
		}
		_, err = store.Add(job)
		return err
	}
	for _, tc := range []struct {
		key   string
		value any
	}{
		{"owner", ""}, {"text", " "}, {"title", "Wake"}, {"max_duration", "1m"}, {"max_duration", nil},
		{"provider", "claude"}, {"provider", ""}, {"provider_args", []string{}}, {"model", nil}, {"cwd", "/work"}, {"prompt_file", "prompt"}, {"type", "other"},
	} {
		fields := maps.Clone(base)
		fields[tc.key] = tc.value
		requireCode(t, register(fields), "job_invalid")
	}
	raw, _ := json.Marshal(base)
	job, err := DecodeJob(bytes.NewReader(bytes.Replace(raw, []byte("plan"), []byte{0xff}, 1)))
	if err == nil {
		_, err = store.Add(job)
	}
	requireCode(t, err, "job_invalid")
	if err := register(base); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(store.jobPath("wake"))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(stored, &fields); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"title", "text", "provider", "provider_args", "model", "cwd", "prompt_file", "max_duration"} {
		if _, present := fields[key]; present {
			t.Errorf("stored unexpected %s", key)
		}
	}
}

func TestPlyJobValidation(t *testing.T) {
	base := map[string]any{"id": "save", "title": "Save", "enabled": true, "schedule": "0 3 * * *", "type": "ply", "args": []string{"workspace", "commit", "--push"}, "max_duration": "1m"}
	check := func(fields map[string]any) error {
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		job, err := DecodeJob(bytes.NewReader(data))
		if err != nil {
			return err
		}
		return validateJob(job)
	}
	if err := check(base); err != nil {
		t.Errorf("valid command: %v", err)
	}
	for _, field := range []string{"provider", "model", "provider_args", "cwd", "prompt_file", "repo", "base_ref", "worktree_parent", "text"} {
		fields := maps.Clone(base)
		fields[field] = nil
		requireCode(t, check(fields), "job_invalid")
	}
	for _, value := range []any{nil, []string{}, []string{"loop", "runs"}, []string{"--json", "loop", "run"}, []string{""}, []any{"workspace", nil}, "workspace commit"} {
		fields := maps.Clone(base)
		fields["args"] = value
		requireCode(t, check(fields), "job_invalid")
	}
	delete(base, "max_duration")
	requireCode(t, check(base), "job_invalid")
}

func TestJobsDoNotInheritHerdrEnvironment(t *testing.T) {
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SOCKET_PATH", "")
	t.Setenv("PLY_TEST_HERDR_VALUE", "kept")
	for _, jobType := range []string{"model", "ply"} {
		t.Run(jobType, func(t *testing.T) {
			store, job := loopFixture(t)
			path := filepath.Join(job.CWD, "claude")
			reply, err := json.Marshal(map[string]string{"result": receipt})
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("PLY_TEST_AGENT_REPLY", string(reply))
			t.Setenv("PATH", job.CWD)
			if err := os.WriteFile(path, []byte(`#!/bin/sh
printf '%s\n' "${HERDR_PANE_ID-unset}" "${HERDR_SOCKET_PATH-unset}" "$PLY_TEST_HERDR_VALUE" > observed-env
printf '%s\n' "$PLY_TEST_AGENT_REPLY"
`), 0o700); err != nil {
				t.Fatal(err)
			}
			if jobType == "ply" {
				store = store.WithPlyCommand(job.CWD, func() (string, error) { return path, nil })
				job, err = DecodeJob(strings.NewReader(`{"id":"save","title":"Save","enabled":true,"schedule":"0 3 * * *","type":"ply","args":["workspace"],"max_duration":"1m"}`))
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.Add(job); err != nil {
				t.Fatal(err)
			}
			if run, err := store.Run(t.Context(), job.ID, "manual"); err != nil || run.Status != "ok" {
				t.Fatalf("run = %+v, %v", run, err)
			}
			if observed, err := os.ReadFile(filepath.Join(filepath.Dir(path), "observed-env")); err != nil || string(observed) != "unset\nunset\nkept\n" {
				t.Fatalf("job observed %q, %v", observed, err)
			}
		})
	}
}

func TestPlyJobRunsCommand(t *testing.T) {
	store, model := loopFixture(t)
	path := filepath.Join(model.CWD, "fake-ply")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
[ "$#" = 2 ] && [ "$1" = workspace ] && [ "$2" = 'one argument' ] || exit 9
printf '%s' "$PLY_LOOP_RUN_ID" > "$RUN_ID_FILE"
printf 'unused stdout\n'
printf 'first error\nlast error\n' >&2
exit "$COMMAND_EXIT"
`), 0700); err != nil {
		t.Fatal(err)
	}
	store = store.WithPlyCommand(model.CWD, func() (string, error) { return path, nil })
	envFile := filepath.Join(model.CWD, "run-id")
	t.Setenv("RUN_ID_FILE", envFile)
	job, err := DecodeJob(strings.NewReader(`{"id":"save","title":"Save","enabled":true,"schedule":"0 3 * * *","type":"ply","args":["workspace","one argument"],"max_duration":"1m"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Add(job); err != nil {
		t.Fatal(err)
	}
	for _, exit := range []string{"0", "7"} {
		t.Setenv("COMMAND_EXIT", exit)
		run, err := store.Run(t.Context(), job.ID, "schedule")
		id, readErr := os.ReadFile(envFile)
		if readErr != nil || string(id) != run.ID || run.ExitCode == nil || run.Result != nil {
			t.Fatalf("run %+v, env %q, %v", run, id, readErr)
		}
		if exit == "0" {
			if err != nil || run.Status != "ok" || *run.ExitCode != 0 {
				t.Fatalf("successful command: %+v, %v", run, err)
			}
		} else {
			requireCode(t, err, "command_failed")
			if run.Status != "failed" || *run.ExitCode != 7 || run.Error.Description != "last error" {
				t.Fatalf("failed command: %+v", run)
			}
		}
	}
}

// A ply job's command reports its effects as a PlyLoopResult@1 receipt in
// the file Ply names in PLY_LOOP_RESULT. Without the file the run has result
// null; stdout is never read, also when it holds a receipt. An invalid or
// oversized file fails the run as an invalid model receipt does.
func TestPlyJobRecordsTheReceiptItsCommandWrites(t *testing.T) {
	store, model := loopFixture(t)
	path := filepath.Join(model.CWD, "fake-ply")
	script := "#!/bin/sh\n" +
		"case \"$PLY_LOOP_RESULT\" in \"$EXPECTED_DIR\"/*.json) ;; *) exit 9 ;; esac\n" +
		"[ -n \"$COMMAND_RESULT\" ] && printf '%s\\n' \"$COMMAND_RESULT\" > \"$PLY_LOOP_RESULT\"\n" +
		"printf '%s\\n' \"$COMMAND_STDOUT\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EXPECTED_DIR", filepath.Join(store.root, "tmp"))
	store = store.WithPlyCommand(model.CWD, func() (string, error) { return path, nil })
	job, err := DecodeJob(strings.NewReader(`{"id":"clean","title":"Clean","enabled":true,"schedule":"0 3 * * *","type":"ply","args":["workspace","clean"],"max_duration":"1m"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Add(job); err != nil {
		t.Fatal(err)
	}
	receipt := `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Slettet","value":3,"effect":"removed"}]}`
	for _, tc := range []struct {
		name, file, stdout, result, code string
	}{
		{name: "receipt file", file: receipt, stdout: "removed a", result: receipt},
		{name: "no file", stdout: "nothing to clean"},
		{name: "receipt only on stdout", stdout: receipt},
		{name: "invalid receipt", file: strings.Replace(receipt, "removed\"", "gone\"", 1), code: "result_invalid"},
		{name: "not a receipt", file: "done", code: "result_invalid"},
		{name: "oversized file", file: strings.Repeat(" ", receiptFileLimit) + receipt, code: "result_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("COMMAND_RESULT", tc.file)
			t.Setenv("COMMAND_STDOUT", tc.stdout)
			run, err := store.Run(t.Context(), job.ID, "manual")
			if tc.code != "" {
				requireCode(t, err, tc.code)
				if run.Status != Failed || run.Result != nil {
					t.Fatalf("run = %+v", run)
				}
			} else {
				if err != nil || run.Status != OK {
					t.Fatalf("run = %+v, %v", run, err)
				}
				got := ""
				if run.Result != nil {
					raw, err := json.Marshal(run.Result)
					if err != nil {
						t.Fatal(err)
					}
					got = string(raw)
				}
				if got != tc.result {
					t.Fatalf("result = %s, want %s", got, tc.result)
				}
			}
			if left, _ := filepath.Glob(filepath.Join(store.root, "tmp", "*")); len(left) != 0 {
				t.Fatalf("left behind %v", left)
			}
		})
	}
}

func TestRenameOwnerChangesOnlyTheOwnerOfTheJobsOfTheOwner(t *testing.T) {
	store, model := loopFixture(t)
	model.Owner = "plyapp"
	for _, owner := range []string{"plyapp", "ply-plan"} {
		if err := store.EnsurePlannerWake(owner); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.Add(model); err != nil {
		t.Fatal(err)
	}
	before, err := store.Show("backlog-round-plyapp")
	if err != nil {
		t.Fatal(err)
	}
	other, err := os.ReadFile(store.jobPath("backlog-round-ply-plan"))
	if err != nil {
		t.Fatal(err)
	}
	// The editor restricts job edits, not a rename.
	changed, err := store.WithEditor("ply-plan").RenameOwner("plyapp", "plyapp-utvikling")
	if err != nil || changed != 2 {
		t.Fatalf("changed %d %v", changed, err)
	}
	after, err := store.Show("backlog-round-plyapp")
	if err != nil {
		t.Fatal(err)
	}
	want := before
	want.Owner, want.UpdatedAt = "plyapp-utvikling", after.UpdatedAt
	if !reflect.DeepEqual(after, want) {
		t.Fatalf("job %+v, want %+v", after, want)
	}
	if sweep, err := store.Show(model.ID); err != nil || sweep.Owner != "plyapp-utvikling" || sweep.PromptFile != model.PromptFile {
		t.Fatalf("model job %+v %v", sweep, err)
	}
	if stays, err := os.ReadFile(store.jobPath("backlog-round-ply-plan")); err != nil || string(stays) != string(other) {
		t.Fatalf("a job of another owner was written: %s %v", stays, err)
	}
	// The renamed job is the new owner's wake job: no second one is added.
	if err := store.EnsurePlannerWake("plyapp-utvikling"); err != nil {
		t.Fatal(err)
	}
	if jobs, err := store.Jobs(); err != nil || len(jobs) != 3 {
		t.Fatalf("jobs %+v %v", jobs, err)
	}
	if changed, err := store.RenameOwner("plyapp", "plyapp-utvikling"); err != nil || changed != 0 {
		t.Fatalf("repeated: %d %v", changed, err)
	}
}

func TestRenameOwnerRefusesAStoredWakeJobWithContentBeforeWriting(t *testing.T) {
	store, _ := loopFixture(t)
	if err := store.EnsurePlannerWake("plyapp"); err != nil {
		t.Fatal(err)
	}
	legacy := `{"kind":"PlyLoopJob@1","schema_version":1,"project":"test","id":"wake-old","title":"Wake","enabled":true,"schedule":"0 * * * *","type":"wake","owner":"plyapp","requested_run_at":null,"created_at":"2026-12-01T00:00:00Z","updated_at":"2026-12-01T00:00:00Z"}` + "\n"
	if err := os.WriteFile(store.jobPath("wake-old"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := store.RenameOwner("plyapp", "plyapp-utvikling")
	requireCode(t, err, "job_invalid")
	if changed != 0 || !strings.Contains(err.Error(), "wake-old") {
		t.Fatalf("changed %d %v", changed, err)
	}
	if job, err := store.Show("backlog-round-plyapp"); err != nil || job.Owner != "plyapp" {
		t.Fatalf("a job was written before the refusal: %+v %v", job, err)
	}
	if stored, err := os.ReadFile(store.jobPath("wake-old")); err != nil || string(stored) != legacy {
		t.Fatalf("stored %s %v", stored, err)
	}
}

func TestAgentRetirementFailureKeepsTheJobOutcome(t *testing.T) {
	for _, exit := range []string{"", "1"} {
		store, job := loopFixture(t)
		installFake(t, job.CWD, "claude")
		t.Setenv("PLY_TEST_AGENT_REPLY", receipt)
		t.Setenv("PLY_TEST_AGENT_EXIT", exit)
		store = store.WithAgentRetirement(func(string) error { return errors.New("state/ply/agents: cannot preserve metadata") })
		if _, err := store.Add(job); err != nil {
			t.Fatal(err)
		}
		run, err := store.Run(t.Context(), job.ID, "manual")
		if exit == "" {
			if err != nil || run.Status != OK || run.Error != nil {
				t.Fatalf("success with cleanup failure: %+v %v", run, err)
			}
		} else if err == nil || run.Error == nil || run.Error.Code != "agent_failed" || !strings.Contains(run.Error.Description, "cannot preserve metadata") {
			t.Fatalf("failure with cleanup failure: %+v %v", run, err)
		}
	}
}

func TestPlannerEditsPreserveConcurrentAndUnknownChoices(t *testing.T) {
	store, _ := loopFixture(t)
	fields := map[string]json.RawMessage{
		"kind": json.RawMessage(`"PlyLoopPlanners@1"`), "schema_version": json.RawMessage("1"),
		"future": json.RawMessage(`{"keep":true}`),
	}
	if err := store.writePlanners(fields, PlannerOverrides{"planner": {"future_option"}, "other": {PlannerWake}}); err != nil {
		t.Fatal(err)
	}
	var edits sync.WaitGroup
	for _, option := range []PlannerOption{PlannerWake, PlannerBacklog, PlannerCompact} {
		edits.Go(func() {
			if _, err := store.SetPlanner("planner", option, false); err != nil {
				t.Error(err)
			}
		})
	}
	edits.Wait()
	_, off, err := store.readPlanners()
	if err != nil {
		t.Fatal(err)
	}
	if row := off.Planner("test", "planner"); row.Wake || row.Backlog || row.Compact {
		t.Fatalf("concurrent edits lost choices: %+v", row)
	}
	for _, option := range []PlannerOption{PlannerWake, PlannerBacklog, PlannerCompact} {
		if _, err := store.SetPlanner("planner", option, true); err != nil {
			t.Fatal(err)
		}
	}
	fields, off, err = store.readPlanners()
	if err != nil {
		t.Fatal(err)
	}
	want := PlannerOverrides{"planner": {"future_option"}, "other": {PlannerWake}}
	if !reflect.DeepEqual(off, want) || string(fields["future"]) != `{"keep":true}` {
		t.Fatalf("choices after turning everything on = %+v, fields %s", off, fields)
	}
}

func TestJobsFindTheirFoldersAfterTheWrapperMoves(t *testing.T) {
	store, job := loopFixture(t)
	wrapper := job.CWD
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(wrapper, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	epicJob := Job{ID: "nightly", Title: "Nightly", Enabled: true, Schedule: "0 3 * * *", Provider: "claude", Repo: "ply", BaseRef: "refs/heads/master",
		WorktreeParent: filepath.Join(wrapper, "runs"), PromptFile: "prompt.md", MaxDuration: "1m"}
	if _, err := store.Add(epicJob); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(wrapper, moved); err != nil {
		t.Fatal(err)
	}
	store, err := Open("test", projectdata.For("test", moved))
	if err != nil {
		t.Fatal(err)
	}
	shown, err := store.Show(job.ID)
	if err != nil || shown.CWD != moved {
		t.Fatalf("cwd after the move = %q, %v; want %q", shown.CWD, err, moved)
	}
	shown, err = store.Show(epicJob.ID)
	if err != nil || shown.WorktreeParent != filepath.Join(moved, "runs") {
		t.Fatalf("worktree_parent after the move = %q, %v; want %q", shown.WorktreeParent, err, filepath.Join(moved, "runs"))
	}
}

func TestAJobWithATrailingSlashOutsideTheWrapperStaysReadable(t *testing.T) {
	store, job := loopFixture(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "prompt.md"), []byte("sweep"), 0o600); err != nil {
		t.Fatal(err)
	}
	job.CWD = outside + string(filepath.Separator)
	if _, err := store.Add(job); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.Jobs()
	if err != nil || len(jobs) != 1 || jobs[0].CWD != outside {
		t.Fatalf("jobs = %+v, %v; want cwd %q", jobs, err, outside)
	}
}
