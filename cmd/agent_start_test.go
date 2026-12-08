package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func planAgentFixture(t *testing.T) (string, agentStartDependencies, *fakeAgentHerdr) {
	t.Helper()
	root := newAssignmentWorkspace(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	t.Setenv("HERDR_PANE_ID", "")
	_, err := workspacedef.Apply(root, func(d *workspacedef.Definitions) (bool, error) {
		d.Projects[0].Agents = []workspacedef.Agent{{Name: "planner", Role: "planner", Repo: "a-app", Work: "expert", Enabled: true, Read: []string{"next.md"}, Prompt: "Repository-specific instructions."}}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeAgentHerdr{}
	d := agentStartDependencies{quota: agentQuotaReaders{
		codex:  func(context.Context) (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured },
		claude: func() (*quota.Snapshot, error) { return nil, quota.ErrNotConfigured }, now: func() time.Time { return registerNow },
	},
		resolveHerdr: func() (agentstart.HerdrBinary, error) {
			t.Fatal("unexpected Herdr resolution")
			return agentstart.HerdrBinary{}, nil
		},
		start: func(context.Context, agentstart.StartInput) (agentstart.Receipt, error) {
			t.Fatal("unexpected start")
			return agentstart.Receipt{}, nil
		},
		resume: func(context.Context, agentstart.StartInput) (agentstart.Receipt, error) {
			t.Fatal("unexpected resume")
			return agentstart.Receipt{}, nil
		},
		here:    func(string, string, string, string, string, string) error { t.Fatal("unexpected exec"); return nil },
		paneTab: h.PaneTab,
	}
	d.register = agentRegisterDependencies{workspace: workspace.SystemDependencies(), herdr: h, now: func() time.Time { return registerNow }}
	return root, d, h
}

func runPlanAgent(t *testing.T, d agentStartDependencies, args ...string) (string, error) {
	t.Helper()
	out, _, err := runPlanAgentWithStderr(t, d, args...)
	return out, err
}

func runPlanAgentWithStderr(t *testing.T, d agentStartDependencies, args ...string) (string, string, error) {
	t.Helper()
	c := newAgentStartCommand(d)
	c.SilenceUsage = true
	c.SilenceErrors = true
	var out, stderr bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&stderr)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), stderr.String(), err
}

func TestAgentPrintPromptNeedsNeitherHerdrNorQuota(t *testing.T) {
	_, d, h := planAgentFixture(t)
	d.quota.codex = func(context.Context) (*quota.Snapshot, error) { t.Fatal("quota read"); return nil, nil }
	h.listErr = errors.New("offline")
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--print-prompt")
	if err != nil || !strings.HasPrefix(out, "First run: ply agent hello --name planner --role planner --project a --repo a-app") || !strings.Contains(out, "ply-knowledge-capture") || !strings.Contains(out, "Repository-specific instructions.") {
		t.Fatalf("prompt %s %v", out, err)
	}
	previous := -1
	for _, line := range []string{
		"blocked: explain the blocker and the next actor; do no blocked work.",
		"Then run: ply agent learning list planner",
		"Record learning when it happens (a correction, a failed assumption, unexpected tool behaviour, a finished plan step):",
		"ply agent learning add planner --what ... --evidence ... --next ...",
		"Use ply-knowledge-capture only to share across agents or report something that does not work.",
		"Do not start launchers, nested sessions or loops.",
	} {
		position := strings.Index(out, line)
		if position <= previous {
			t.Errorf("missing or out-of-order instruction %q in %s", line, out)
		}
		previous = position
	}
	if h.reads != 0 {
		t.Fatal("read Herdr")
	}
}

func TestAgentHandoffReadsOneStateWithoutEmbeddingContents(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
		f.Projects[0].Agents[0].Handoff = &workspacedef.AgentHandoff{File: "next.md", Form: "status_line"}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "a/app/next.md")
	for _, tc := range []struct {
		raw, state string
		bad        bool
	}{
		{"Status: ready\n" + strings.Repeat("private context\n", 2000), "ready", false},
		{"Status: idle\n", "idle", false}, {"Status: blocked\n", "blocked", false},
		{"Status: ready\nStatus: ready\n", "", true}, {"Status: invalid\n", "", true}, {"no state", "", true},
	} {
		if err := os.WriteFile(file, []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := runPlanAgent(t, d, "planner", "--project", "a", "--print-prompt")
		if tc.bad {
			if err == nil || !strings.Contains(err.Error(), "handoff") {
				t.Fatalf("expected handoff refusal: %v", err)
			}
			continue
		}
		if err != nil || !strings.Contains(out, "State: "+tc.state) || strings.Contains(out, "private context") {
			t.Fatalf("prompt %s %v", out, err)
		}
	}
}

func TestAgentCheckChoosesWithoutWritingAndRefusesLiveAgent(t *testing.T) {
	root, d, h := planAgentFixture(t)
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--check")
	if err != nil || !strings.Contains(out, `"model": "claude-fable-5-2"`) || !strings.Contains(out, filepath.Join(root, "a/app")) {
		t.Fatalf("check %s %v", out, err)
	}
	state, _ := plyStateDir()
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("check wrote state: %v", err)
	}
	store, _ := d.register.store()
	_, err = store.Put(agentRecordForTest(root))
	if err != nil {
		t.Fatal(err)
	}
	h.agents = append(h.agents, herdrAgent("claude", "s-live", "w1:p1", "w1:t1", filepath.Join(root, "a/app")))
	_, err = runPlanAgent(t, d, "planner", "--project", "a", "--check")
	if err == nil || !strings.Contains(err.Error(), "agent_running") || !strings.Contains(err.Error(), "w1:p1") {
		t.Fatalf("live agent: %v", err)
	}
	h.agents = nil
	h.listErr = errors.New("Herdr offline")
	_, err = runPlanAgent(t, d, "planner", "--project", "a", "--check")
	if err == nil || !strings.Contains(err.Error(), "Herdr offline") {
		t.Fatalf("offline: %v", err)
	}
}

func agentRecordForTest(root string) agentregister.Record {
	return agentregister.Record{Actor: "claude:s-live", Name: "planner", Role: "planner", Project: "a", Repo: "a-app", Cwd: filepath.Join(root, "a/app"), Provider: "claude", StartedBy: agentregister.StartedByPly}
}

func TestAgentHereWarnsAndExecutesWhenHerdrIsOffline(t *testing.T) {
	root, d, h := planAgentFixture(t)
	h.listErr = errors.New("offline")
	t.Setenv("HERDR_WORKSPACE_ID", "")
	called := false
	d.here = func(cwd, provider, model, effort, prompt, name string) error {
		called = true
		if cwd != filepath.Join(root, "a/app") || provider != "claude" || model != "claude-fable-5-2" || effort != "high" || name != "planner" || !strings.Contains(prompt, "--model claude-fable-5-2 --effort high") {
			t.Fatalf("here args: %s %s %s %s %s %s", cwd, provider, model, effort, name, prompt)
		}
		return nil
	}
	c := newAgentStartCommand(d)
	var stderr bytes.Buffer
	c.SetOut(&bytes.Buffer{})
	c.SetErr(&stderr)
	c.SetArgs([]string{"planner", "--project", "a", "--here"})
	err := c.Execute()
	if !strings.Contains(stderr.String(), "cannot check whether planner is running") {
		t.Fatalf("missing warning: %s", stderr.String())
	}
	if err != nil || !called || h.reads == 0 {
		t.Fatalf("here called %t, reads %d, error %v", called, h.reads, err)
	}
	state, _ := plyStateDir()
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("here wrote receipt: %v", err)
	}
}

func TestAgentHereArgumentsKeepPromptAsOneArgument(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		args := agentHereArgs(provider, "native-model", "high", "prompt\nwith $shell and 'quotes'")
		if args[len(args)-1] != "prompt\nwith $shell and 'quotes'" || args[0] != provider {
			t.Fatalf("args %q", args)
		}
		if provider == "codex" && !strings.Contains(strings.Join(args, " "), `--no-daemon -c model_reasoning_effort="high"`) {
			t.Fatalf("codex %q", args)
		}
	}
}

func TestAgentTabStartsBothProvidersAndRestartsAfterTheyLeave(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
				f.Projects[0].Agents[0].Provider = provider
				return true, nil
			}, func(workspacedef.Definitions) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
			binary, log := fakeHerdrBinary(t)
			d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
			out, err := runPlanAgent(t, d, "planner", "--project", "a")
			if err != nil || !strings.Contains(out, `"reached": "prompt_submitted"`) {
				t.Fatalf("start %s %v", out, err)
			}
			calls := planAgentCalls(t, log)
			if !strings.Contains(calls, "--label planner --env PLY_ACTOR=planner") || !strings.Contains(calls, "--kind "+provider) {
				t.Fatalf("calls %s", calls)
			}
			store, _ := d.register.store()
			records, _, err := store.List()
			if err != nil || len(records) != 1 || records[0].StartedBy != "ply" || records[0].Actor != provider+":s1" || records[0].Model == "" || records[0].Effort != "high" {
				t.Fatalf("register %+v %v", records, err)
			}
			h.agents = append(h.agents, herdrAgent(provider, "s1", "w1:p2", "w1:t2", filepath.Join(root, "a/app")))
			_, err = runPlanAgent(t, d, "planner", "--project", "a")
			if err == nil || !strings.Contains(err.Error(), "agent_running") || planAgentCalls(t, log) != calls {
				t.Fatalf("duplicate %v", err)
			}
			h.agents = nil
			_, err = runPlanAgent(t, d, "planner", "--project", "a")
			if err != nil || strings.Count(planAgentCalls(t, log), "tab create") != 2 {
				t.Fatalf("restart %v, %s", err, planAgentCalls(t, log))
			}
		})
	}
}

func TestAgentResumeKeepsReceiptAndDoesNotCreateAnotherTab(t *testing.T) {
	_, d, h := planAgentFixture(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	marker := filepath.Join(filepath.Dir(binary.Path), "fail-start")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	_, err := runPlanAgent(t, d, "planner", "--project", "a")
	if err == nil {
		t.Fatal("expected fake start failure")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	h.agents = append(h.agents, herdrAgent("claude", "s1", "w1:p2", "w1:t2", ""))
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 1}}
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume")
	if err != nil || !strings.Contains(out, `"reached": "prompt_submitted"`) || strings.Count(planAgentCalls(t, log), "tab create") != 1 {
		t.Fatalf("resume %s %v, calls %s", out, err, planAgentCalls(t, log))
	}
}

// An unknown tab_create leaves a receipt without pane; only Herdr can tell
// whether the tab exists (backlog 20261207-bb45a507).
func TestAgentUnknownStartWithoutPaneIsReleasedOnlyWhenHerdrShowsNoTab(t *testing.T) {
	const raw = `{"key":"agent-start:planner","provider":"claude","model":"claude-fable-5-2","effort":"high","input_sha256":"unknown","reached":"reserved","pending":"tab_create"}`
	for _, tc := range []struct {
		name, mode string
		arrange    func(*fakeAgentHerdr)
		refusal    []string
	}{
		{name: "no tab", mode: "start"},
		{name: "no tab check", mode: "--check"},
		{name: "no tab resume", mode: "--resume", refusal: []string{"agent_start_unknown", "without --resume"}},
		{name: "agent list fails", mode: "start", arrange: func(h *fakeAgentHerdr) { h.listErr = errors.New("offline") }, refusal: []string{"agent_start_unknown", "herdr agent list", "herdr tab list", "tab named planner", "offline"}},
		{name: "tab list fails", mode: "start", arrange: func(h *fakeAgentHerdr) { h.tabsErr = errors.New("offline") }, refusal: []string{"agent_start_unknown", "herdr agent list", "herdr tab list", "tab named planner", "offline"}},
		{name: "named tab exists", mode: "start", arrange: func(h *fakeAgentHerdr) {
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 1}}
		}, refusal: []string{"agent_start_unknown", "w1:t2", "close"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, d, h := planAgentFixture(t)
			path := writePlanReceipt(t, raw)
			if tc.arrange != nil {
				tc.arrange(h)
			}
			started := false
			if tc.refusal == nil && tc.mode == "start" {
				d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
				d.start = func(context.Context, agentstart.StartInput) (agentstart.Receipt, error) {
					started = true
					if _, err := os.Stat(path); !os.IsNotExist(err) {
						t.Errorf("unknown receipt was not released before the start: %v", err)
					}
					return agentstart.Receipt{}, nil
				}
			}
			args := []string{"planner", "--project", "a"}
			if tc.mode != "start" {
				args = append(args, tc.mode)
			}
			_, stderr, err := runPlanAgentWithStderr(t, d, args...)
			if tc.refusal == nil {
				if err != nil || started != (tc.mode == "start") {
					t.Fatalf("started=%v err=%v", started, err)
				}
				if strings.Count(stderr, "earlier start of planner") != 1 {
					t.Fatalf("release not stated once on stderr: %s", stderr)
				}
				if tc.mode == "start" {
					return
				}
			} else {
				if err == nil {
					t.Fatal("expected refusal")
				}
				for _, want := range tc.refusal {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("missing %q in %v", want, err)
					}
				}
			}
			if after, _ := os.ReadFile(path); string(after) != raw {
				t.Fatalf("receipt changed: %s", after)
			}
		})
	}
}

func planAgentCalls(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAgentTabWithoutSessionLeavesRegistrationToHello(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
	d.start = func(_ context.Context, in agentstart.StartInput) (agentstart.Receipt, error) {
		if !strings.HasPrefix(in.Prompt, "First run: ply agent hello") || !strings.Contains(strings.Join(in.Env, " "), "PLY_AGENT_STARTED_BY=ply") {
			t.Fatalf("input %+v", in)
		}
		return agentstart.Receipt{Reached: agentstart.ReachedPromptSubmitted, Pane: "w1:p2"}, nil
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	store, _ := d.register.store()
	records, _, err := store.List()
	if err != nil || len(records) != 0 {
		t.Fatalf("invented registration %+v %v", records, err)
	}
}

func TestAgentStartLockRejectsConcurrentStart(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
	calls := 0
	d.start = func(_ context.Context, in agentstart.StartInput) (agentstart.Receipt, error) {
		calls++
		_, err := runPlanAgent(t, d, "planner", "--project", "a")
		if !errors.Is(err, filelock.ErrBusy) {
			t.Fatalf("concurrent start error %v", err)
		}
		return agentstart.Receipt{Reached: agentstart.ReachedPromptSubmitted}, nil
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("starts %d", calls)
	}
}

func TestAgentStartFindsNamedDefinitionAcrossProjects(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	if _, err := runPlanAgent(t, d, "planner", "--check"); err != nil {
		t.Fatal(err)
	}
}

func TestAgentCheckShowsPinnedChoiceEvenWhenGuardRefuses(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
		a := &f.Projects[0].Agents[0]
		a.Provider = "codex"
		a.Model = "gpt-6-astra"
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	d.quota = goalQuota(0, 90).readers()
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--check")
	if err != nil || !strings.Contains(out, `"status": "refused"`) || !strings.Contains(out, `"provider": "codex"`) {
		t.Fatalf("pinned check %s %v", out, err)
	}
	_, err = runPlanAgent(t, d, "planner", "--project", "a", "--here")
	if err == nil || !strings.Contains(err.Error(), quota.CodeFloor) {
		t.Fatalf("unguarded pinned start %v", err)
	}
}

func TestAgentResumeKeepsOriginalChoiceAfterQuotaChanges(t *testing.T) {
	_, d, h := planAgentFixture(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	marker := filepath.Join(filepath.Dir(binary.Path), "fail-start")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err == nil {
		t.Fatal("expected failed start")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	h.agents = []agentwork.Observation{herdrAgent("claude", "s1", "w1:p2", "w1:t2", "")}
	d.quota = goalQuota(90, 0).readers()
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume")
	if err != nil || !strings.Contains(out, `"provider": "claude"`) || strings.Count(planAgentCalls(t, log), "tab create") != 1 {
		t.Fatalf("resume with changed quota %s %v", out, err)
	}
}

func TestAgentResumeMismatchDoesNotRewriteTheExistingRegistration(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, _ := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	store, _ := d.register.store()
	before, _, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	_, err = workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
		f.Projects[0].Agents[0].Repo = "a-lib"
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	_, err = runPlanAgent(t, d, "planner", "--project", "a", "--resume")
	if err == nil || !strings.Contains(err.Error(), "input_mismatch") {
		t.Fatalf("expected mismatch: %v", err)
	}
	after, _, err := store.List()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("mismatch changed register: before %+v, after %+v", before, after)
	}
}

func TestAgentStartRefusesNamedTabWithoutBoundSession(t *testing.T) {
	for _, mode := range []string{"--check", "--here"} {
		t.Run(mode, func(t *testing.T) {
			_, d, h := planAgentFixture(t)
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 1}}
			h.agents = []agentwork.Observation{herdrAgent("codex", "", "w1:p2", "w1:t2", "")}
			d.here = func(string, string, string, string, string, string) error { return nil }
			_, err := runPlanAgent(t, d, "planner", mode)
			if err == nil || !strings.Contains(err.Error(), "agent_running") || !strings.Contains(err.Error(), "w1:p2") || !strings.Contains(err.Error(), "close") {
				t.Fatalf("duplicate: %v", err)
			}
		})
	}
}

func TestAgentHereRefusesLiveSessionAndReceiptPane(t *testing.T) {
	for _, receiptMatch := range []bool{false, true} {
		t.Run(fmt.Sprint(receiptMatch), func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			h.agents = []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p2", "w1:t2", "")}
			if receiptMatch {
				writePlanReceipt(t, `{"pane":"w1:p2","input_sha256":"test","reached":"prompt_submitted"}`)
			} else {
				store, _ := d.register.store()
				if _, err := store.Put(agentRecordForTest(root)); err != nil {
					t.Fatal(err)
				}
			}
			d.here = func(string, string, string, string, string, string) error { return nil }
			_, err := runPlanAgent(t, d, "planner", "--here")
			if err == nil || !strings.Contains(err.Error(), "agent_running") {
				t.Fatalf("duplicate: %v", err)
			}
		})
	}
}

func writePlanReceipt(t *testing.T, raw string) string {
	t.Helper()
	state, _ := plyStateDir()
	path := filepath.Join(state, "agent-starts", "planner.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAgentStartUnreadableStateGivesRecoveryAdvice(t *testing.T) {
	for _, kind := range []string{"register", "receipt"} {
		t.Run(kind, func(t *testing.T) {
			_, d, _ := planAgentFixture(t)
			want := "ply agent list"
			if kind == "receipt" {
				want = writePlanReceipt(t, "")
			} else {
				state, _ := plyStateDir()
				dir := filepath.Join(state, "agents")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("bad"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := runPlanAgent(t, d, "planner", "--check")
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("missing recovery %s: %v", want, err)
			}
		})
	}
}

func TestAgentResumePreservesModelUpdatedByHello(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, _ := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	if _, err := runPlanAgent(t, d, "planner"); err != nil {
		t.Fatal(err)
	}
	store, _ := d.register.store()
	records, _, _ := store.List()
	r := records[0]
	r.Model = "changed-model"
	r.Effort = "low"
	if _, err := store.Hello(r, map[string]bool{"model": true, "effort": true}); err != nil {
		t.Fatal(err)
	}
	if _, err := runPlanAgent(t, d, "planner", "--resume"); err != nil {
		t.Fatal(err)
	}
	records, _, _ = store.List()
	if records[0].Model != r.Model || records[0].Effort != r.Effort {
		t.Fatalf("overwrote hello: %+v", records)
	}
}

func TestAgentQuotaOverrideReturnedAndRegistered(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
		f.Projects[0].Agents[0].Provider = "codex"
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	d.quota = goalQuota(0, 90).readers()
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, _ := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	out, err := runPlanAgent(t, d, "planner", "--quota-override", "owner chose this")
	if err != nil {
		t.Fatal(err)
	}
	store, _ := d.register.store()
	records, _, _ := store.List()
	raw, _ := json.Marshal(records)
	resumed, err := runPlanAgent(t, d, "planner", "--resume")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resumed, "owner chose this") {
		t.Errorf("resume lost override: %s", resumed)
	}
	for _, result := range []string{out, string(raw)} {
		for _, want := range []string{`"quota_override"`, "owner chose this", quota.CodeFloor, `"rates"`} {
			if !strings.Contains(result, want) {
				t.Errorf("missing %s: %s", want, result)
			}
		}
	}
}

func TestAgentHerePassesQuotaOverrideToHello(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	d.here = func(cwd, provider, model, effort, prompt, name string) error {
		if !strings.Contains(prompt, "PLY_AGENT_QUOTA_OVERRIDE=") || !strings.Contains(prompt, "owner chose this") {
			t.Errorf("hello has no override: %s", prompt)
		}
		return nil
	}
	if _, err := runPlanAgent(t, d, "planner", "--here", "--quota-override", "owner chose this"); err != nil {
		t.Fatal(err)
	}
}

func TestAgentHereUsesLiveEvidenceWhenOtherHerdrReadFails(t *testing.T) {
	for _, failList := range []bool{false, true} {
		t.Run(fmt.Sprint(failList), func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			store, _ := d.register.store()
			if _, err := store.Put(agentRecordForTest(root)); err != nil {
				t.Fatal(err)
			}
			if failList {
				h.listErr = errors.New("offline")
				h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 1}}
			} else {
				h.tabsErr = errors.New("offline")
				h.agents = []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p2", "w1:t2", "")}
			}
			d.here = func(string, string, string, string, string, string) error { return nil }
			_, err := runPlanAgent(t, d, "planner", "--here")
			if failList {
				if err != nil {
					t.Fatalf("tab label alone is not live evidence: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "agent_running") {
				t.Fatalf("ignored live evidence: %v", err)
			}
		})
	}
}

// Herdr reports the directory of a pane's last shell cd, not the agent's
// working directory, so that directory alone only warns.
func TestAgentStartWarnsAboutUnboundAgentInWorkingDirectory(t *testing.T) {
	for _, mode := range []string{"--check", "--here", "start"} {
		for _, provider := range []string{"codex", "claude"} {
			for _, subdir := range []string{"", "nested"} {
				t.Run(mode+"/"+provider+"/"+subdir, func(t *testing.T) {
					_, d, h := planAgentFixture(t)
					p, err := d.plan("planner", "a")
					if err != nil {
						t.Fatal(err)
					}
					h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "old-launcher", PaneCount: 1}}
					h.agents = []agentwork.Observation{herdrAgent(provider, "", "w1:p2", "w1:t2", filepath.Join(p.Cwd, subdir))}
					called := false
					d.here = func(string, string, string, string, string, string) error { called = true; return nil }
					d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
					d.start = func(context.Context, agentstart.StartInput) (agentstart.Receipt, error) {
						called = true
						return agentstart.Receipt{}, nil
					}
					args := []string{"planner"}
					if mode != "start" {
						args = append(args, mode)
					}
					_, stderr, err := runPlanAgentWithStderr(t, d, args...)
					if err != nil || called != (mode != "--check") {
						t.Fatalf("working directory alone refused the start: called=%v err=%v", called, err)
					}
					if strings.Count(stderr, "Warning:") != 1 || !strings.Contains(stderr, "w1:p2") || !strings.Contains(stderr, "w1:t2") || !strings.Contains(stderr, "old-launcher") {
						t.Fatalf("want one warning naming pane and tab: %s", stderr)
					}
				})
			}
		}
	}
}

func TestAgentStartRefusesLabelAndRegisterAlsoInWorkingDirectory(t *testing.T) {
	for _, evidence := range []string{"label", "register"} {
		t.Run(evidence, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			p, err := d.plan("planner", "a")
			if err != nil {
				t.Fatal(err)
			}
			live := herdrAgent("claude", "", "w1:p2", "w1:t2", p.Cwd)
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "old-launcher", PaneCount: 1}}
			if evidence == "label" {
				h.tabs[0].Label = "planner"
			} else {
				live.Session = "s-live"
				store, _ := d.register.store()
				if _, err := store.Put(agentRecordForTest(root)); err != nil {
					t.Fatal(err)
				}
			}
			h.agents = []agentwork.Observation{live}
			_, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--check")
			if err == nil || !strings.Contains(err.Error(), "agent_running") || !strings.Contains(err.Error(), "w1:p2") {
				t.Fatalf("live agent: %v", err)
			}
			if strings.Contains(stderr, "Warning:") {
				t.Fatalf("refusal also warned: %s", stderr)
			}
		})
	}
}

func TestAgentStartAllowsNamedTabWithoutLiveAgent(t *testing.T) {
	for _, shellRow := range []bool{false, true} {
		for _, mode := range []string{"--check", "--here", "start"} {
			t.Run(fmt.Sprint(shellRow)+"/"+mode, func(t *testing.T) {
				_, d, h := planAgentFixture(t)
				p, err := d.plan("planner", "a")
				if err != nil {
					t.Fatal(err)
				}
				h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 1}}
				if shellRow {
					h.agents = []agentwork.Observation{herdrAgent("", "", "w1:p2", "w1:t2", p.Cwd)}
				}
				writePlanReceipt(t, `{"pane":"w1:p2","tab":"w1:t2","input_sha256":"test","reached":"prompt_submitted"}`)
				if mode == "--here" {
					t.Setenv("HERDR_PANE_ID", "w1:p2")
					h.paneTabs = map[string]string{"w1:p2": "w1:t2"}
				}
				called := false
				d.here = func(string, string, string, string, string, string) error { called = true; return nil }
				d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
				d.start = func(context.Context, agentstart.StartInput) (agentstart.Receipt, error) {
					called = true
					return agentstart.Receipt{}, nil
				}
				args := []string{"planner"}
				if mode != "start" {
					args = append(args, mode)
				}
				if _, err = runPlanAgent(t, d, args...); err != nil {
					t.Fatal(err)
				}
				if mode != "--check" && !called {
					t.Fatal("agent was not started")
				}
			})
		}
	}
}

func TestAgentHereRenamesOnlyOwnSinglePaneTabBeforeExec(t *testing.T) {
	for _, panes := range []int{1, 2} {
		t.Run(fmt.Sprint(panes), func(t *testing.T) {
			_, d, h := planAgentFixture(t)
			t.Setenv("HERDR_PANE_ID", "w1:p2")
			h.paneTabs = map[string]string{"w1:p2": "w1:t2"}
			h.tabs = []agentwork.Tab{{ID: "w1:t1", Label: "other", PaneCount: 1}, {ID: "w1:t2", Label: "shell", PaneCount: panes}}
			called := false
			d.here = func(string, string, string, string, string, string) error {
				called = true
				var want [][2]string
				if panes == 1 {
					want = [][2]string{{"w1:t2", "planner"}}
				}
				if !reflect.DeepEqual(h.renames, want) {
					t.Errorf("renames before exec = %v, want %v", h.renames, want)
				}
				return nil
			}
			if _, err := runPlanAgent(t, d, "planner", "--here"); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("agent was not started")
			}
		})
	}
}

func TestAgentStartAllowsAgentInSiblingDirectory(t *testing.T) {
	_, d, h := planAgentFixture(t)
	p, err := d.plan("planner", "a")
	if err != nil {
		t.Fatal(err)
	}
	h.agents = []agentwork.Observation{herdrAgent("codex", "", "w1:p2", "w1:t2", p.Cwd+"-other")}
	if _, err = runPlanAgent(t, d, "planner", "--check"); err != nil {
		t.Fatal(err)
	}
}

func TestAgentHereRefusesOtherLivePaneInOwnNamedTab(t *testing.T) {
	for _, provider := range agentregister.Providers {
		t.Run(provider, func(t *testing.T) {
			_, d, h := planAgentFixture(t)
			p, err := d.plan("planner", "a")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("HERDR_PANE_ID", "w1:p2")
			h.paneTabs = map[string]string{"w1:p2": "w1:t2"}
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 2}}
			h.agents = []agentwork.Observation{herdrAgent(provider, "", "w1:p3", "w1:t2", p.Cwd+"-other")}
			called := false
			d.here = func(string, string, string, string, string, string) error { called = true; return nil }
			_, err = runPlanAgent(t, d, "planner", "--here")
			if err == nil || !strings.Contains(err.Error(), "agent_running") || !strings.Contains(err.Error(), "w1:p3") {
				t.Fatalf("error = %v, want agent_running for w1:p3", err)
			}
			if called {
				t.Fatal("agent was started beside a live pane in its own named tab")
			}
		})
	}
}

func TestAgentHereStartsInOwnNamedTabWithOnlyItsShell(t *testing.T) {
	_, d, h := planAgentFixture(t)
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	h.paneTabs = map[string]string{"w1:p2": "w1:t2"}
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 1}}
	called := false
	d.here = func(string, string, string, string, string, string) error { called = true; return nil }
	if _, err := runPlanAgent(t, d, "planner", "--here"); err != nil || !called {
		t.Fatalf("own shell tab blocked exec: called=%v err=%v", called, err)
	}
}

func TestAgentHereExcludesOwnPaneFromLiveChecks(t *testing.T) {
	for _, evidence := range []string{"directory", "receipt", "session", "tab"} {
		t.Run(evidence, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			t.Setenv("HERDR_PANE_ID", "w1:p2")
			h.paneTabs = map[string]string{"w1:p2": "w1:t2"}
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner", PaneCount: 1}}
			live := herdrAgent("claude", "", "w1:p2", "w1:t2", "")
			switch evidence {
			case "directory":
				live.ForegroundCwd = filepath.Join(root, "a/app")
			case "receipt":
				writePlanReceipt(t, `{"pane":"w1:p2","input_sha256":"test","reached":"prompt_submitted"}`)
			case "session":
				live.Session = "s-live"
				store, err := d.register.store()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Put(agentRecordForTest(root)); err != nil {
					t.Fatal(err)
				}
			}
			h.agents = []agentwork.Observation{live}
			called := false
			d.here = func(string, string, string, string, string, string) error { called = true; return nil }
			if _, err := runPlanAgent(t, d, "planner", "--here"); err != nil || !called {
				t.Fatalf("own pane blocked exec: called=%v err=%v", called, err)
			}
		})
	}
}

func TestAgentHereWarnsAndExecutesWhenTabRenameFails(t *testing.T) {
	_, d, h := planAgentFixture(t)
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	h.paneTabs = map[string]string{"w1:p2": "w1:t2"}
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "shell", PaneCount: 1}}
	h.renameErr = errors.New("rename failed")
	called := false
	d.here = func(string, string, string, string, string, string) error { called = true; return nil }
	c := newAgentStartCommand(d)
	var stderr bytes.Buffer
	c.SetOut(&bytes.Buffer{})
	c.SetErr(&stderr)
	c.SetArgs([]string{"planner", "--here"})
	if err := c.Execute(); err != nil || !called {
		t.Fatalf("rename failure blocked exec: called=%v err=%v", called, err)
	}
	if !strings.Contains(stderr.String(), "Warning: cannot rename this Herdr tab") || !strings.Contains(stderr.String(), h.renameErr.Error()) {
		t.Fatalf("missing rename warning: %s", stderr.String())
	}
	if !reflect.DeepEqual(h.renames, [][2]string{{"w1:t2", "planner"}}) {
		t.Fatalf("rename not attempted: %v", h.renames)
	}
}
