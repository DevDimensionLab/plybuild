package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

func planAgentFixture(t *testing.T) (string, agentStartDependencies, *fakeAgentHerdr) {
	t.Helper()
	root := newAssignmentWorkspace(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_SOCKET_PATH", "")
	_, err := workspacedef.Apply(root, func(d *workspacedef.Definitions) (bool, error) {
		d.Projects[0].Agents = []workspacedef.Agent{{Name: "planner", Role: "planner", Repo: "a-app", Work: "expert", Enabled: true, Read: []string{"next.md"}, Prompt: "Repository-specific instructions."}}
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeAgentHerdr{}
	policy := quota.PolicyStore(t.TempDir())
	d := agentStartDependencies{trustConfig: systemFolderTrustConfig, quota: agentQuotaReaders{state: quota.SystemState, policy: func() quota.PolicyStore { return policy },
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
		here: func(string, string, string, string, string, string, []string) error {
			t.Fatal("unexpected exec")
			return nil
		},
	}
	d.register = agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: h, now: func() time.Time { return registerNow }}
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
	for _, tc := range []struct{ name, provider, want string }{
		{"unpinned", "", "/ply-agent-start planner --project a"},
		{"pinned claude", "claude", "/ply-agent-start planner --project a"},
		{"pinned codex", "codex", "$ply-agent-start planner --project a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			pinPlanAgentProvider(t, root, tc.provider)
			d.quota.codex = func(context.Context) (*quota.Snapshot, error) { t.Fatal("quota read"); return nil, nil }
			d.quota.claude = func() (*quota.Snapshot, error) { t.Fatal("quota read"); return nil, nil }
			h.listErr = errors.New("offline")
			out, err := runPlanAgent(t, d, "planner", "--project", "a", "--print-prompt")
			if err != nil || !strings.HasPrefix(out, tc.want+"\n") {
				t.Fatalf("prompt %q %v", out, err)
			}
			if h.reads != 0 {
				t.Fatal("read Herdr")
			}
		})
	}
}

func pinPlanAgentProvider(t *testing.T, root, provider string) {
	t.Helper()
	_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
		f.Projects[0].Agents[0].Provider = provider
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
}

func TestAgentHandoffStillRequiresOneValidState(t *testing.T) {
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
		raw string
		bad bool
	}{
		{"Status: ready\n" + strings.Repeat("private context\n", 2000), false},
		{"Status: idle\n", false}, {"Status: blocked\n", false},
		{"Status: ready\nStatus: ready\n", true}, {"Status: invalid\n", true}, {"no state", true},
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
		if err != nil || !strings.HasPrefix(out, "/ply-agent-start planner --project a\n") {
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
	state, _ := stateDirectory(systemAbsoluteStateDirectory).plyDir()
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
	d.here = func(cwd, provider, model, effort, prompt, name string, _ []string) error {
		called = true
		if cwd != filepath.Join(root, "a/app") || provider != "claude" || model != "claude-fable-5-2" || effort != "high" || name != "planner" || !strings.HasPrefix(prompt, "/ply-agent-start planner --project a\n") {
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
	state, _ := stateDirectory(systemAbsoluteStateDirectory).plyDir()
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
		if provider == "claude" && !slices.Contains(args, "--settings") {
			t.Fatalf("claude without the Stop hook %q", args)
		}
		if provider == "codex" && !strings.Contains(strings.Join(args, " "), `--no-daemon -c model_reasoning_effort="high"`) {
			t.Fatalf("codex %q", args)
		}
	}
}

func TestAgentResumeRepairsThePostWithItsOriginalStarter(t *testing.T) {
	root, d, herdr := planAgentFixture(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "parent")
	t.Setenv("CODEX_THREAD_ID", "")
	agentHelloJSON(t, herdr, root, "--name", "caller", "--role", "delegate")
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	if calls := planAgentCalls(t, log); !strings.Contains(calls, "--env PLY_AGENT_STARTED_BY_AGENT=caller ") {
		t.Fatalf("start did not pass the caller to the new agent: %s", calls)
	}
	if _, err := runAgentRegister(t, herdr, root, "forget", "--actor", "claude:s1"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	if _, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume"); err != nil {
		t.Fatal(err)
	}
	out, err := runAgentRegister(t, herdr, root, "list", "--format", "json")
	if err != nil || !strings.Contains(out, `"started_by_agent": "caller"`) {
		t.Fatalf("agent list = %s, want original starter caller: %v", out, err)
	}
}

func TestAgentTabStartsBothProvidersAndRestartsAfterTheyLeave(t *testing.T) {
	for provider, mention := range map[string]string{"claude": "/ply-agent-start", "codex": "$ply-agent-start"} {
		t.Run(provider, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			pinPlanAgentProvider(t, root, provider)
			d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
			binary, log := fakeHerdrBinary(t)
			d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
			resolve, checkTrust := checkLaunchTrust(t, provider, filepath.Dir(binary.Path))
			d.trustConfig = resolve
			out, err := runPlanAgent(t, d, "planner", "--project", "a")
			if err != nil || !strings.Contains(out, `"reached": "prompt_submitted"`) {
				t.Fatalf("start %s %v", out, err)
			}
			checkTrust(filepath.Join(root, "a/app"))
			calls := planAgentCalls(t, log)
			if !strings.Contains(calls, "--label planner --env PLY_ACTOR=planner") || !strings.Contains(calls, "--kind "+provider) {
				t.Fatalf("calls %s", calls)
			}
			if !strings.Contains(calls, "agent prompt w1:p2 "+mention+" planner --project a\n") {
				t.Fatalf("start prompt calls: %s", calls)
			}
			store, _ := d.register.store()
			records, _, err := store.List()
			if err != nil || len(records) != 1 || records[0].StartedBy != "ply" || records[0].Actor != provider+":s1" || records[0].Model == "" || records[0].Effort != "high" || records[0].RegisteredPane != "w1:p2" {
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
	for provider, mention := range map[string]string{"claude": "/ply-agent-start", "codex": "$ply-agent-start"} {
		t.Run(provider, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			pinPlanAgentProvider(t, root, provider)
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
			h.agents = append(h.agents, herdrAgent(provider, "s1", "w1:p2", "w1:t2", ""))
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
			out, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume")
			if err != nil || !strings.Contains(out, `"reached": "prompt_submitted"`) || strings.Count(planAgentCalls(t, log), "tab create") != 1 {
				t.Fatalf("resume %s %v, calls %s", out, err, planAgentCalls(t, log))
			}
			if calls := planAgentCalls(t, log); !strings.Contains(calls, "agent prompt w1:p2 "+mention+" planner --project a\n") {
				t.Fatalf("resume prompt calls: %s", calls)
			}
		})
	}
}

func TestAgentStartsInNewHerdrWorkspaceAndResumesThere(t *testing.T) {
	root, d, h := planAgentFixture(t)
	t.Setenv("HERDR_WORKSPACE_ID", "")
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	marker := filepath.Join(filepath.Dir(binary.Path), "fail-start")
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--new-herdr-workspace")
	if err == nil || !strings.Contains(out, `"workspace": "w1"`) || !strings.Contains(out, `"new_workspace": true`) {
		t.Fatalf("start %s %v", out, err)
	}
	calls := planAgentCalls(t, log)
	if !strings.Contains(calls, "workspace create --cwd "+filepath.Join(root, "a/app")+" --label planner --env PLY_ACTOR=planner") || !strings.Contains(calls, " --no-focus\n") || strings.Contains(calls, "tab create") {
		t.Fatalf("calls %s", calls)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	h.agents = append(h.agents, herdrAgent("claude", "s1", "w1:p2", "w1:t2", ""))
	out, err = runPlanAgent(t, d, "planner", "--project", "a", "--resume")
	calls = planAgentCalls(t, log)
	if err != nil || !strings.Contains(out, `"reached": "prompt_submitted"`) || strings.Count(calls, "workspace create") != 1 || strings.Count(calls, "workspace list") != 1 || strings.Contains(calls, "tab create") {
		t.Fatalf("resume %s %v, calls %s", out, err, calls)
	}
}

func TestAgentNewHerdrWorkspaceReusesTheWorkspaceLabelledWithTheName(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	t.Setenv("HERDR_WORKSPACE_ID", "")
	d.start = agentstart.StartAgent
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	list := `{"result":{"workspaces":[{"workspace_id":"w0","label":"plybuild"},{"workspace_id":"w1","label":"planner"}]}}`
	if err := os.WriteFile(filepath.Join(filepath.Dir(binary.Path), "workspaces"), []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--new-herdr-workspace")
	calls := planAgentCalls(t, log)
	if err != nil || !strings.Contains(out, `"reached": "prompt_submitted"`) || strings.Contains(out, "new_workspace") {
		t.Fatalf("start %s %v", out, err)
	}
	if !strings.Contains(calls, "workspace list\ntab create --workspace w1 ") || strings.Contains(calls, "workspace create") {
		t.Fatalf("calls %s", calls)
	}
}

func TestAgentNewHerdrWorkspaceExcludesAGivenWorkspace(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	_, err := runPlanAgent(t, d, "planner", "--project", "a", "--new-herdr-workspace", "--herdr-workspace", "w1")
	if err == nil || !strings.Contains(err.Error(), "--new-herdr-workspace and --herdr-workspace are mutually exclusive") {
		t.Fatalf("%v", err)
	}
}

// An unknown tab_create leaves a receipt without pane. An agent that cannot
// start is worse than a possible duplicate, so it only warns: on stderr and in
// the prompt of the started agent (backlog 20261207-bb45a507).
func TestAgentUnknownStartWithoutPaneWarnsAndStarts(t *testing.T) {
	const raw = `{"key":"agent-start:planner","provider":"claude","model":"claude-fable-5-2","effort":"high","input_sha256":"unknown","reached":"reserved","pending":"tab_create"}`
	const warning = "Warning: an earlier start of planner has an unknown effect and may have left an agent tab running; check `herdr agent list` and `herdr tab list` and close a duplicate\n"
	offline := func(h *fakeAgentHerdr) { h.listErr = errors.New("offline") }
	for _, tc := range []struct {
		name, mode, provider string
		arrange              func(*fakeAgentHerdr)
		refusal              []string
	}{
		{name: "tab", mode: "start"},
		{name: "tab, codex", mode: "start", provider: "codex"},
		{name: "tab, a tab has the name", mode: "start", arrange: func(h *fakeAgentHerdr) {
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
		}},
		{name: "here", mode: "--here"},
		{name: "here, agent list fails", mode: "--here", arrange: offline},
		{name: "here, tab list fails", mode: "--here", arrange: func(h *fakeAgentHerdr) { h.tabsErr = errors.New("offline") }},
		{name: "check", mode: "--check"},
		{name: "resume", mode: "--resume", refusal: []string{"agent_start_unknown", "without --resume"}},
		{name: "resume, agent list fails", mode: "--resume", arrange: offline, refusal: []string{"agent_start_unknown", "without --resume"}},
		// Without Herdr no tab can be created, with or without the receipt.
		{name: "tab, agent list fails", mode: "start", arrange: offline, refusal: []string{"Herdr unavailable", "offline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			pinPlanAgentProvider(t, root, tc.provider)
			path := writePlanReceipt(t, raw)
			if tc.arrange != nil {
				tc.arrange(h)
			}
			prompt := ""
			d.here = func(_, _, _, _, text, _ string, _ []string) error { prompt = text; return nil }
			if tc.refusal == nil && tc.mode == "start" {
				d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
				d.start = func(_ context.Context, in agentstart.StartInput) (agentstart.Receipt, error) {
					prompt = in.Prompt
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
			if tc.refusal != nil {
				if err == nil {
					t.Fatal("expected refusal")
				}
				for _, want := range tc.refusal {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("missing %q in %v", want, err)
					}
				}
				if strings.Contains(err.Error(), "agent_start_unknown") != (tc.mode == "--resume") {
					t.Errorf("only --resume is refused for the unknown start: %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(stderr, warning) != 1 {
					t.Fatalf("warning not stated once on stderr: %s", stderr)
				}
				want := ""
				if tc.mode != "--check" {
					want = "/ply-agent-start planner --project a --earlier-start-unknown"
					if tc.provider == "codex" {
						want = "$ply-agent-start planner --project a --earlier-start-unknown"
					}
				}
				if line, _, _ := strings.Cut(prompt, "\n"); line != want {
					t.Fatalf("prompt %q; want %q", prompt, want)
				}
				if tc.mode == "start" {
					return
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

func TestAgentTabPassesSelectedMetadataToHello(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		for _, override := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/override=%t", provider, override), func(t *testing.T) {
				root, d, _ := planAgentFixture(t)
				pinPlanAgentProvider(t, root, provider)
				d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
				d.start = func(_ context.Context, in agentstart.StartInput) (agentstart.Receipt, error) {
					for _, want := range []string{"PLY_AGENT_MODEL=" + *in.Model, "PLY_AGENT_EFFORT=" + *in.Effort} {
						if !slices.Contains(in.Env, want) {
							t.Errorf("missing %q in tab environment: %q", want, in.Env)
						}
					}
					if override {
						if in.QuotaOverride == nil || !slices.Contains(in.Env, "PLY_AGENT_QUOTA_OVERRIDE="+string(*in.QuotaOverride)) {
							t.Errorf("tab environment lacks the receipt's quota override: %q", in.Env)
						}
					} else {
						for _, entry := range in.Env {
							if strings.HasPrefix(entry, "PLY_AGENT_QUOTA_OVERRIDE=") {
								t.Errorf("unexpected quota override in tab environment: %q", entry)
							}
						}
					}
					return agentstart.Receipt{}, nil
				}
				args := []string{"planner", "--project", "a"}
				if override {
					args = append(args, "--quota-override", "owner chose this")
				}
				if _, err := runPlanAgent(t, d, args...); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestAgentTabWithoutSessionRegistersLaunchMetadataThroughHello(t *testing.T) {
	root, d, h := planAgentFixture(t)
	pinPlanAgentProvider(t, root, "codex")
	registerSession(t, "", "codex-session")
	t.Setenv("PLY_AGENT_MODEL", "")
	t.Setenv("PLY_AGENT_EFFORT", "")
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return agentstart.HerdrBinary{}, nil }
	var model, effort string
	d.start = func(_ context.Context, in agentstart.StartInput) (agentstart.Receipt, error) {
		if !strings.Contains(in.SessionlessPrompt, "ply agent hello --name planner --role planner --project a --repo a-app") {
			t.Fatalf("sessionless prompt %q", in.SessionlessPrompt)
		}
		model, effort = *in.Model, *in.Effort
		for _, entry := range in.Env {
			key, value, _ := strings.Cut(entry, "=")
			t.Setenv(key, value)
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
	hello := agentHelloJSON(t, h, filepath.Join(root, "a/app"), "--name", "planner", "--role", "planner")
	if hello.Agent.Actor != "codex:codex-session" || hello.Agent.Model != model || hello.Agent.Effort != effort || model == "" || effort == "" {
		t.Fatalf("hello registered %+v; want model %q and effort %q", hello.Agent, model, effort)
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
	d.quota = goalQuota(0, 90).readers(t)
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--check")
	if err != nil || !strings.Contains(out, `"status": "refused"`) || !strings.Contains(out, `"provider": "codex"`) {
		t.Fatalf("pinned check %s %v", out, err)
	}
	_, err = runPlanAgent(t, d, "planner", "--project", "a", "--here")
	if err == nil || !strings.Contains(err.Error(), quota.CodeFloor) {
		t.Fatalf("unguarded pinned start %v", err)
	}
}

func TestAgentStartExplainsQuotaRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, code, model, reason, renewal, advice string
		remaining                                  *float64
	}{
		{
			name: "floor", code: quota.CodeFloor, model: "gpt-6-astra",
			reason:  "codex has 1% remaining in a window at or below the quota floor",
			renewal: "2026-11-07 18:20 UTC (in about 20 min)",
			advice:  "Remove provider and model from the definition and save it with ply agent define --file so Ply can choose another provider.",
		},
		{
			name: "reported exhaustion", code: quota.CodeModelExhausted, model: "gpt-6-astra",
			reason:  "codex gpt-6-astra is reported exhausted",
			renewal: "2026-11-07 19:00:45 UTC (in about 1 h)",
			advice:  "Remove model from the definition and save it with ply agent define --file so Ply can choose by quota.",
		},
		{
			name: "reported remaining quota", code: quota.CodeModelExhausted, model: "gpt-6-astra",
			reason:    "codex gpt-6-astra is at 1% (reported), at or below the floor",
			renewal:   "2026-11-07 19:00:45 UTC (in about 1 h)",
			advice:    "Remove model from the definition and save it with ply agent define --file so Ply can choose by quota.",
			remaining: new(1.0),
		},
		{
			name: "skew with reserve and only provider pinned", code: quota.CodeSkewed,
			reason:  "codex has 25%/day of quota capacity, less than one third of claude's 125%/day",
			renewal: "2026-11-08 18:00 UTC (in about 24 h)",
			advice:  "Remove provider and model from the definition and save it with ply agent define --file so Ply can choose another provider.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, d, _ := planAgentFixture(t)
			_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
				a := &f.Projects[0].Agents[0]
				a.Provider, a.Model = "codex", tc.model
				return true, nil
			}, func(workspacedef.Definitions) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			fakes := goalQuota(90, 90)
			if tc.code == quota.CodeSkewed {
				fakes = goalQuota(25, 25)
				_, err := quota.SystemState().AddReserve(io.Discard, quota.Reserve{
					Provider: quota.SourceClaude, Kind: quota.ReserveWeekly, ExpiresAt: *agentAt(48 * time.Hour),
				}, agentNow)
				if err != nil {
					t.Fatal(err)
				}
			}
			if tc.code == quota.CodeFloor {
				fakes.codex = func(context.Context) (*quota.Snapshot, error) {
					return &quota.Snapshot{Source: quota.SourceCodex, ObservedAt: agentNow, Windows: []quota.Window{
						{ID: quota.Weekly, UsedPercent: 95, ResetsAt: agentAt(7 * 24 * time.Hour)},
						{ID: quota.FiveHour, UsedPercent: 99, ResetsAt: agentAt(20 * time.Minute)},
					}}, nil
				}
			}
			if tc.code == quota.CodeModelExhausted {
				err := quota.SystemState().WriteReport(quota.Report{
					Provider: quota.SourceCodex, Model: tc.model, ReportedAt: agentNow, ResetsAt: *agentAt(time.Hour + 45*time.Second),
					RemainingPercent: tc.remaining,
				}, agentNow)
				if err != nil {
					t.Fatal(err)
				}
			}
			d.quota = fakes.readers(t)

			want := tc.code + ": " + tc.reason + ".\nQuota resets " + tc.renewal + ". Run the same command again after the reset." +
				"\nTo start now, use --quota-override \"<reason>\"."
			want += "\n" + tc.advice
			_, err = runPlanAgent(t, d, "planner", "--project", "a", "--here")
			if err == nil || err.Error() != want {
				t.Errorf("start error:\n%v\nwant:\n%s", err, want)
			}
			out, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--project", "a", "--check")
			if err != nil || !strings.Contains(out, `"status": "refused"`) || !strings.Contains(stderr, want+"\n") {
				t.Errorf("check error %v, refused in JSON %t, stderr %q", err, strings.Contains(out, `"status": "refused"`), stderr)
			}
		})
	}
}

func TestAgentCheckRanksModelsOfPinnedProviderByCapacity(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
		f.Projects[0].Agents[0].Provider = "claude"
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	d.quota = goalQuota(90, 50).readers(t)
	remaining := 10.0
	if err := quota.SystemState().WriteReport(quota.Report{ReportedAt: agentNow, Provider: quota.SourceClaude, Model: "claude-fable-5-2", RemainingPercent: &remaining, ResetsAt: *agentAt(24 * time.Hour)}, agentNow); err != nil {
		t.Fatal(err)
	}
	out, err := runPlanAgent(t, d, "planner", "--project", "a", "--check")
	var plan struct {
		Choice quota.AgentChoice `json:"choice"`
	}
	if err != nil || json.Unmarshal([]byte(out), &plan) != nil {
		t.Fatalf("check %s %v", out, err)
	}
	if c := plan.Choice; c.Provider != quota.SourceClaude || c.Model != "claude-opus-5-5" || c.Effort != "high" || c.Reason != "pinned provider; claude-fable-5-2 has less quota per day (10.0) than claude-opus-5-5 (50.0)" {
		t.Fatalf("pinned choice %+v", c)
	}
	d.quota = goalQuotaUnknownFakes().readers(t)
	out, err = runPlanAgent(t, d, "planner", "--project", "a", "--check")
	if err != nil || json.Unmarshal([]byte(out), &plan) != nil {
		t.Fatalf("check %s %v", out, err)
	}
	if c := plan.Choice; c.Model != "claude-opus-5-5" || c.Reason != "pinned provider; claude-fable-5-2 reports 10.0 per day; claude-opus-5-5 capacity unknown" {
		t.Fatalf("pinned choice with unknown quota %+v", c)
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
	d.quota = goalQuota(90, 0).readers(t)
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

// The tab label is display only: a live agent in a tab labeled with the name
// is no evidence that the named agent runs.
func TestAgentStartIgnoresLiveAgentInTabLabeledWithTheName(t *testing.T) {
	for _, mode := range []string{"--check", "--here", "start"} {
		t.Run(mode, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			ignoreBuildDir(t, root)
			d.trustConfig, _ = checkLaunchTrust(t, "claude")
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
			h.agents = []agentwork.Observation{herdrAgent("codex", "", "w1:p2", "w1:t2", "")}
			called := false
			d.here = func(string, string, string, string, string, string, []string) error { called = true; return nil }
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
				t.Fatalf("the tab label stopped the start: called=%v err=%v", called, err)
			}
			if strings.Contains(stderr, "Warning:") {
				t.Fatalf("the tab label gave a warning: %s", stderr)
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
			d.here = func(string, string, string, string, string, string, []string) error { return nil }
			_, err := runPlanAgent(t, d, "planner", "--here")
			if err == nil || !strings.Contains(err.Error(), "agent_running") {
				t.Fatalf("duplicate: %v", err)
			}
		})
	}
}

func writePlanReceipt(t *testing.T, raw string) string {
	t.Helper()
	state, _ := stateDirectory(systemAbsoluteStateDirectory).plyDir()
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
				state, _ := stateDirectory(systemAbsoluteStateDirectory).plyDir()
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
	if _, _, err := store.Hello(r, map[string]bool{"model": true, "effort": true}); err != nil {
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

// --resume of a finished start only reads its receipt: the post, with the
// pane and plan the session has since changed, stays as it is.
func TestAgentResumeOfAFinishedStartKeepsThePost(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, _ := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	if _, err := runPlanAgent(t, d, "planner"); err != nil {
		t.Fatal(err)
	}
	store, _ := d.register.store()
	records, _, _ := store.List()
	if len(records) != 1 {
		t.Fatalf("register %+v", records)
	}
	r := records[0]
	r.RegisteredPane, r.Plan = "w9:p9", &agentregister.Plan{Project: "a", ID: "PLAN-1"}
	stored, err := store.Put(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runPlanAgent(t, d, "planner", "--resume"); err != nil {
		t.Fatal(err)
	}
	if records, _, _ = store.List(); len(records) != 1 || !reflect.DeepEqual(records[0], stored) {
		t.Fatalf("resume changed the post: %+v, want %+v", records, stored)
	}
	// Without a post the same resume writes it again from the receipt.
	if _, err = store.Forget(r.Actor); err != nil {
		t.Fatal(err)
	}
	if _, err = runPlanAgent(t, d, "planner", "--resume"); err != nil {
		t.Fatal(err)
	}
	if records, _, _ = store.List(); len(records) != 1 || records[0].Actor != r.Actor || records[0].Name != "planner" || records[0].RegisteredPane == "" || records[0].RegisteredPane == "w9:p9" || records[0].Plan != nil {
		t.Fatalf("missing post not repaired: %+v", records)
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
	d.quota = goalQuota(0, 90).readers(t)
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

func TestAgentHerePassesSelectedMetadataToHello(t *testing.T) {
	for provider, mention := range map[string]string{"claude": "/ply-agent-start", "codex": "$ply-agent-start"} {
		for _, override := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/override=%t", provider, override), func(t *testing.T) {
				root, d, _ := planAgentFixture(t)
				pinPlanAgentProvider(t, root, provider)
				args := []string{"planner", "--here"}
				wantPrompt := mention + " planner --project a"
				if override {
					args = append(args, "--quota-override", "owner chose this")
					writePlanReceipt(t, `{"key":"agent-start:planner","input_sha256":"unknown","reached":"reserved","pending":"tab_create"}`)
					wantPrompt += " --earlier-start-unknown"
				}
				d.here = func(_, _, model, effort, prompt, name string, set []string) error {
					if !strings.HasPrefix(prompt, wantPrompt+"\n") {
						t.Errorf("prompt %q; want %q", prompt, wantPrompt)
					}
					env := agentHereEnv([]string{"PLY_AGENT_MODEL=old", "PLY_AGENT_EFFORT=old", "PLY_AGENT_QUOTA_OVERRIDE=old"}, name, set)
					values := make(map[string]string)
					for _, entry := range env {
						key, value, _ := strings.Cut(entry, "=")
						if _, duplicate := values[key]; duplicate {
							t.Errorf("duplicate environment key %s", key)
						}
						values[key] = value
					}
					if model == "" || effort == "" || values["PLY_AGENT_MODEL"] != model || values["PLY_AGENT_EFFORT"] != effort {
						t.Errorf("model and effort missing from environment: %q", env)
					}
					raw, present := values["PLY_AGENT_QUOTA_OVERRIDE"]
					var audit agentregister.QuotaOverride
					if present != override || (present && (json.Unmarshal([]byte(raw), &audit) != nil || audit.Reason != "owner chose this")) {
						t.Errorf("unexpected quota override %q (present=%v)", raw, present)
					}
					return nil
				}
				if _, err := runPlanAgent(t, d, args...); err != nil {
					t.Fatal(err)
				}
			})
		}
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
				h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
			} else {
				h.tabsErr = errors.New("offline")
				h.agents = []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p2", "w1:t2", "")}
			}
			d.here = func(string, string, string, string, string, string, []string) error { return nil }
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
					root, d, h := planAgentFixture(t)
					p, err := d.plan("planner", "a")
					if err != nil {
						t.Fatal(err)
					}
					ignoreBuildDir(t, root)
					d.trustConfig, _ = checkLaunchTrust(t, "claude")
					h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "old-launcher"}}
					h.agents = []agentwork.Observation{herdrAgent(provider, "", "w1:p2", "w1:t2", filepath.Join(p.Cwd, subdir))}
					called := false
					d.here = func(string, string, string, string, string, string, []string) error { called = true; return nil }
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

// Herdr can keep the session of a stopped agent in the pane where a newer
// agent registered (backlog 20261210-ee35fa46); the start check follows the
// post that took the pane, as ply agent list does.
func TestAgentStartFollowsThePostThatTookAPaneWhereHerdrShowsAnOlderSession(t *testing.T) {
	for name, tc := range map[string]struct {
		oldName, newName string
		running          bool
	}{
		"stopped agent has the name": {"planner", "other", false},
		"new agent has the name":     {"other", "planner", true},
	} {
		t.Run(name, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
			if err != nil {
				t.Fatal(err)
			}
			put := func(session, name, pane string, at time.Time) {
				r := agentRecordForTest(root)
				r.Actor, r.Name, r.RegisteredPane = "claude:"+session, name, pane
				if _, err := agentregister.Open(filepath.Join(state, "agents"), func() time.Time { return at }).Put(r); err != nil {
					t.Fatal(err)
				}
			}
			put("old", tc.oldName, "", registerNow)
			put("new", tc.newName, "w1:p1", registerNow.Add(time.Minute))
			h.agents = []agentwork.Observation{herdrAgent("claude", "old", "w1:p1", "w1:t1", "/elsewhere")}
			_, err = runPlanAgent(t, d, "planner", "--project", "a", "--check")
			if tc.running != (err != nil && strings.Contains(err.Error(), "agent_running") && strings.Contains(err.Error(), "w1:p1")) {
				t.Fatalf("running %t, error %v", tc.running, err)
			}
			if !tc.running && err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAgentStartRefusesRegisteredSessionAlsoInWorkingDirectory(t *testing.T) {
	root, d, h := planAgentFixture(t)
	p, err := d.plan("planner", "a")
	if err != nil {
		t.Fatal(err)
	}
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "old-launcher"}}
	store, _ := d.register.store()
	if _, err := store.Put(agentRecordForTest(root)); err != nil {
		t.Fatal(err)
	}
	h.agents = []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p2", "w1:t2", p.Cwd)}
	_, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--check")
	if err == nil || !strings.Contains(err.Error(), "agent_running") || !strings.Contains(err.Error(), "w1:p2") {
		t.Fatalf("live agent: %v", err)
	}
	if strings.Contains(stderr, "Warning:") {
		t.Fatalf("refusal also warned: %s", stderr)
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
				h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
				if shellRow {
					h.agents = []agentwork.Observation{herdrAgent("", "", "w1:p2", "w1:t2", p.Cwd)}
				}
				writePlanReceipt(t, `{"pane":"w1:p2","tab":"w1:t2","input_sha256":"test","reached":"prompt_submitted"}`)
				if mode == "--here" {
					t.Setenv("HERDR_PANE_ID", "w1:p2")
				}
				called := false
				d.here = func(string, string, string, string, string, string, []string) error { called = true; return nil }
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

func TestAgentHereLeavesTheLabelOfItsOwnTab(t *testing.T) {
	root, d, h := planAgentFixture(t)
	ignoreBuildDir(t, root)
	d.trustConfig, _ = checkLaunchTrust(t, "claude")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	h.tabs = []agentwork.Tab{{ID: "w1:t1", Label: "other"}, {ID: "w1:t2", Label: "shell"}}
	called := false
	d.here = func(string, string, string, string, string, string, []string) error { called = true; return nil }
	_, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--here")
	if err != nil || !called {
		t.Fatalf("called=%v err=%v", called, err)
	}
	if h.tabs[0].Label != "other" || h.tabs[1].Label != "shell" {
		t.Fatalf("start here changed a tab label: %+v", h.tabs)
	}
	if strings.Contains(stderr, "Warning:") {
		t.Fatalf("stderr %q", stderr)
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

func TestAgentHereStartsInOwnNamedTabWithOnlyItsShell(t *testing.T) {
	root, d, h := planAgentFixture(t)
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
	pinPlanAgentProvider(t, root, "claude")
	resolve, checkTrust := checkLaunchTrust(t, "claude")
	d.trustConfig = resolve
	called := false
	d.here = func(string, string, string, string, string, string, []string) error {
		checkTrust(filepath.Join(root, "a/app"))
		called = true
		return nil
	}
	if _, err := runPlanAgent(t, d, "planner", "--here"); err != nil || !called {
		t.Fatalf("own shell tab blocked exec: called=%v err=%v", called, err)
	}
}

func TestAgentHereStartsWithWarningWhenTrustLockIsBusy(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	pinPlanAgentProvider(t, root, "claude")
	d.trustConfig, _ = checkLaunchTrust(t, "claude")
	state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(filepath.Join(state, "folder-trust.lock"), filelock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	called := false
	d.here = func(string, string, string, string, string, string, []string) error { called = true; return nil }
	config, err := d.trustConfig("claude", root, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--here")
	want := "Warning: folder trust: " + config
	if err != nil || !called || !strings.Contains(stderr, want) || !strings.Contains(stderr, filelock.ErrBusy.Error()) {
		t.Fatalf("started=%t, stderr %q, err %v", called, stderr, err)
	}
}

func TestAgentHereExcludesOwnPaneFromLiveChecks(t *testing.T) {
	for _, evidence := range []string{"directory", "receipt", "session"} {
		t.Run(evidence, func(t *testing.T) {
			root, d, h := planAgentFixture(t)
			t.Setenv("HERDR_PANE_ID", "w1:p2")
			h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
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
			d.here = func(string, string, string, string, string, string, []string) error { called = true; return nil }
			if _, err := runPlanAgent(t, d, "planner", "--here"); err != nil || !called {
				t.Fatalf("own pane blocked exec: called=%v err=%v", called, err)
			}
		})
	}
}

// folderAgentFixture is planAgentFixture with the shell outside any agent
// session, as when the owner types the command.
func folderAgentFixture(t *testing.T) (string, agentStartDependencies, *fakeAgentHerdr) {
	t.Helper()
	root, d, h := planAgentFixture(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	return root, d, h
}

func editFolderAgentDefinitions(t *testing.T, root string, edit func(*workspacedef.Definitions)) {
	t.Helper()
	_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
		edit(f)
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
}

func folderAgent(name, repo string) workspacedef.Agent {
	return workspacedef.Agent{Name: name, Role: "planner", Repo: repo, Work: "expert", Enabled: true, Read: []string{}, Prompt: ""}
}

type folderAgentStart struct{ cwd, name, prompt string }

func captureFolderAgentStart(d *agentStartDependencies) *folderAgentStart {
	started := &folderAgentStart{}
	d.here = func(cwd, _, _, _, prompt, name string, _ []string) error {
		*started = folderAgentStart{cwd: cwd, name: name, prompt: prompt}
		return nil
	}
	return started
}

func TestAgentStartWithoutNameStartsTheAgentOfTheFolderHere(t *testing.T) {
	for _, dir := range []string{"a/app", "a/app/docs/deep"} {
		t.Run(dir, func(t *testing.T) {
			root, d, _ := folderAgentFixture(t)
			t.Setenv("HERDR_WORKSPACE_ID", "")
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Chdir(filepath.Join(root, dir))
			started := captureFolderAgentStart(&d)
			out, stderr, err := runPlanAgentWithStderr(t, d)
			if err != nil {
				t.Fatal(err)
			}
			if started.cwd != filepath.Join(root, "a/app") || started.name != "planner" || !strings.HasPrefix(started.prompt, "/ply-agent-start planner --project a\n") {
				t.Fatalf("started %+v", started)
			}
			if !strings.Contains(stderr, "Agent planner, Project a, working directory "+filepath.Join(root, "a/app")+"\n") {
				t.Fatalf("stderr %q", stderr)
			}
			if out != "" {
				t.Fatalf("stdout %q", out)
			}
			state, _ := stateDirectory(systemAbsoluteStateDirectory).plyDir()
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("start here wrote a receipt: %v", err)
			}
		})
	}
}

func TestAgentStartWithoutNameAcceptsExplicitHere(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	t.Chdir(filepath.Join(root, "a/app"))
	started := captureFolderAgentStart(&d)
	if _, err := runPlanAgent(t, d, "--here"); err != nil || started.name != "planner" {
		t.Fatalf("started %+v, error %v", started, err)
	}
}

func TestAgentStartWithoutNameRunsTheChecksOfStartHere(t *testing.T) {
	root, d, h := folderAgentFixture(t)
	t.Chdir(filepath.Join(root, "a/app"))
	store, _ := d.register.store()
	if _, err := store.Put(agentRecordForTest(root)); err != nil {
		t.Fatal(err)
	}
	h.agents = []agentwork.Observation{herdrAgent("claude", "s-live", "w1:p1", "w1:t1", "")}
	_, err := runPlanAgent(t, d)
	if err == nil || !strings.Contains(err.Error(), "agent_running") {
		t.Fatalf("running agent: %v", err)
	}
	h.agents = nil
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) { f.Projects[0].Agents[0].Enabled = false })
	_, err = runPlanAgent(t, d)
	if err == nil || !strings.Contains(err.Error(), "agent_disabled: planner") {
		t.Fatalf("disabled agent: %v", err)
	}
}

func TestAgentStartWithoutNameFindsNoAgentOutsideEveryRepo(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	for _, dir := range []string{root, filepath.Join(root, "a"), filepath.Join(root, "a/lib")} {
		t.Chdir(dir)
		_, err := runPlanAgent(t, d)
		if err == nil || err.Error() != "agent_not_found_for_folder: "+dir {
			t.Fatalf("%s: %v", dir, err)
		}
	}
}

func TestAgentStartWithoutNameUsesTheDeepestRepo(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "a/app/inner/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		f.Projects[1].Repos = append(f.Projects[1].Repos, workspacedef.Repo{ID: "b-inner", Path: "a/app/inner"})
		f.Projects[1].Agents = []workspacedef.Agent{folderAgent("inner", "b-inner")}
	})
	for dir, want := range map[string]string{"a/app/inner/sub": "inner", "a/app/inner": "inner", "a/app": "planner"} {
		t.Chdir(filepath.Join(root, dir))
		started := captureFolderAgentStart(&d)
		if _, err := runPlanAgent(t, d); err != nil || started.name != want {
			t.Fatalf("%s: started %+v, error %v, want %s", dir, started, err, want)
		}
	}
}

func TestAgentStartWithoutNameListsCandidatesOfAnAmbiguousFolder(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		f.Projects[0].Agents = append(f.Projects[0].Agents, folderAgent("reviewer", "a-app"))
		f.Projects[1].Repos = append(f.Projects[1].Repos, workspacedef.Repo{ID: "b-shared", Path: "a/app"})
		f.Projects[1].Agents = []workspacedef.Agent{folderAgent("guest", "b-shared")}
	})
	t.Chdir(filepath.Join(root, "a/app"))
	_, err := runPlanAgent(t, d)
	if err == nil || !strings.HasPrefix(err.Error(), "agent_ambiguous_for_folder: ") {
		t.Fatalf("ambiguous: %v", err)
	}
	for _, candidate := range []string{"planner (Project a)", "reviewer (Project a)", "guest (Project b)"} {
		if !strings.Contains(err.Error(), candidate) {
			t.Fatalf("missing candidate %q in %v", candidate, err)
		}
	}
	started := captureFolderAgentStart(&d)
	if _, err = runPlanAgent(t, d, "--project", "b"); err != nil || started.name != "guest" || !strings.Contains(started.prompt, "--project b") {
		t.Fatalf("--project b: started %+v, error %v", started, err)
	}
	_, err = runPlanAgent(t, d, "--project", "a")
	if err == nil || !strings.Contains(err.Error(), "agent_ambiguous_for_folder") || strings.Contains(err.Error(), "guest") {
		t.Fatalf("--project a: %v", err)
	}
}

// skipUnlessCaseAlias skips when the volume is case-sensitive: there alias
// names another directory, or none, and not dir itself.
func skipUnlessCaseAlias(t *testing.T, dir, alias string) {
	t.Helper()
	want, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.Stat(alias)
	if err != nil || !os.SameFile(want, got) {
		t.Skip("case-sensitive volume: " + alias + " is not " + dir)
	}
}

func TestAgentStartWithoutNameUsesTheDeepestRepoThroughACaseAlias(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	if err := os.MkdirAll(filepath.Join(root, "a/app/inner/sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	skipUnlessCaseAlias(t, filepath.Join(root, "a/app/inner"), filepath.Join(root, "a/app/INNER"))
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		f.Projects[1].Repos = append(f.Projects[1].Repos, workspacedef.Repo{ID: "b-inner", Path: "a/app/INNER"})
		f.Projects[1].Agents = []workspacedef.Agent{folderAgent("inner", "b-inner")}
	})
	t.Chdir(filepath.Join(root, "a/app/inner/sub"))
	started := captureFolderAgentStart(&d)
	if _, err := runPlanAgent(t, d); err != nil || started.name != "inner" {
		t.Fatalf("started %+v, error %v, want inner", started, err)
	}
}

func TestAgentStartWithoutNameListsCandidatesOfACaseAliasedFolder(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	skipUnlessCaseAlias(t, filepath.Join(root, "a/app"), filepath.Join(root, "a/APP"))
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		f.Projects[1].Repos = append(f.Projects[1].Repos, workspacedef.Repo{ID: "b-shared", Path: "a/APP"})
		f.Projects[1].Agents = []workspacedef.Agent{folderAgent("other", "b-shared")}
	})
	t.Chdir(filepath.Join(root, "a/app"))
	started := captureFolderAgentStart(&d)
	_, err := runPlanAgent(t, d)
	if err == nil || !strings.HasPrefix(err.Error(), "agent_ambiguous_for_folder: ") || started.name != "" {
		t.Fatalf("ambiguous: started %+v, error %v", started, err)
	}
	for _, candidate := range []string{"planner (Project a)", "other (Project b)"} {
		if !strings.Contains(err.Error(), candidate) {
			t.Fatalf("missing candidate %q in %v", candidate, err)
		}
	}
}

func TestAgentStartWithoutNameProjectNarrowsTheLookup(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	t.Chdir(filepath.Join(root, "a/app"))
	_, err := runPlanAgent(t, d, "--project", "b")
	if err == nil || !strings.Contains(err.Error(), "agent_not_found_for_folder") {
		t.Fatalf("other Project: %v", err)
	}
	_, err = runPlanAgent(t, d, "--project", "missing")
	if err == nil || !strings.Contains(err.Error(), "--project") {
		t.Fatalf("unknown Project: %v", err)
	}
}

func TestAgentCheckAndPrintPromptWithoutNameShowTheAgentOfTheFolder(t *testing.T) {
	root, d, h := folderAgentFixture(t)
	t.Chdir(filepath.Join(root, "a/app"))
	out, stderr, err := runPlanAgentWithStderr(t, d, "--print-prompt")
	if err != nil || !strings.HasPrefix(out, "/ply-agent-start planner --project a\n") || !strings.Contains(stderr, "Agent planner, Project a") {
		t.Fatalf("prompt %s %s %v", out, stderr, err)
	}
	if h.reads != 0 {
		t.Fatal("print-prompt read Herdr")
	}
	out, stderr, err = runPlanAgentWithStderr(t, d, "--check")
	if err != nil || !strings.Contains(out, `"name": "planner"`) || !strings.Contains(out, `"project": "a"`) || !strings.Contains(out, filepath.Join(root, "a/app")) || !strings.Contains(stderr, "Agent planner, Project a") {
		t.Fatalf("check %s %s %v", out, stderr, err)
	}
	state, _ := stateDirectory(systemAbsoluteStateDirectory).plyDir()
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Fatalf("check wrote state: %v", err)
	}
}

func TestAgentCheckWithoutNameChecksStartHere(t *testing.T) {
	root, d, h := folderAgentFixture(t)
	t.Chdir(filepath.Join(root, "a/app"))
	t.Setenv("HERDR_WORKSPACE_ID", "")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	h.tabs = []agentwork.Tab{{ID: "w1:t2", Label: "planner"}}
	h.agents = []agentwork.Observation{herdrAgent("claude", "", "w1:p2", "w1:t2", "")}
	out, err := runPlanAgent(t, d, "--check")
	if err != nil || !strings.Contains(out, `"name": "planner"`) {
		t.Fatalf("own pane or missing HERDR_WORKSPACE_ID stopped the check: %s %v", out, err)
	}
	store, _ := d.register.store()
	if _, err := store.Put(agentRecordForTest(root)); err != nil {
		t.Fatal(err)
	}
	h.agents = append(h.agents, herdrAgent("claude", "s-live", "w1:p3", "w1:t2", ""))
	_, err = runPlanAgent(t, d, "--check")
	if err == nil || !strings.Contains(err.Error(), "agent_running") || !strings.Contains(err.Error(), "w1:p3") {
		t.Fatalf("other live pane: %v", err)
	}
}

func TestAgentStartWithoutNameRefusesTabStartFlags(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	t.Chdir(filepath.Join(root, "a/app"))
	for _, args := range [][]string{{"--resume"}, {"--herdr-workspace", "w1"}, {"--check", "--herdr-workspace", "w1"}, {"--new-herdr-workspace"}} {
		_, err := runPlanAgent(t, d, args...)
		if err == nil || !strings.Contains(err.Error(), "--resume, --herdr-workspace and --new-herdr-workspace require an agent name") {
			t.Fatalf("%v: %v", args, err)
		}
	}
	if _, err := runPlanAgent(t, d, "planner", "extra"); err == nil {
		t.Fatal("two names accepted")
	}
}

func TestAgentStartWithoutNameResolvesSymlinks(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	real := filepath.Join(root, "real-b")
	if err := os.MkdirAll(filepath.Join(real, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "b/app")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(root, "b/app")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a/app"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		f.Projects[1].Agents = []workspacedef.Agent{folderAgent("b-planner", "b-app")}
	})
	for dir, want := range map[string][2]string{
		filepath.Join(root, "link"):      {"planner", filepath.Join(root, "a/app")},
		filepath.Join(real, "sub"):       {"b-planner", real},
		filepath.Join(root, "b/app/sub"): {"b-planner", real},
	} {
		t.Chdir(dir)
		started := captureFolderAgentStart(&d)
		if _, err := runPlanAgent(t, d); err != nil || started.name != want[0] || started.cwd != want[1] {
			t.Fatalf("%s: started %+v, error %v, want %v", dir, started, err, want)
		}
	}
}

func TestAgentStartWithoutNameSeparatesSameNameInTwoProjectsByFolder(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		f.Projects[1].Agents = []workspacedef.Agent{folderAgent("planner", "b-app")}
	})
	for dir, project := range map[string]string{"a/app": "a", "b/app": "b"} {
		t.Chdir(filepath.Join(root, dir))
		started := captureFolderAgentStart(&d)
		_, stderr, err := runPlanAgentWithStderr(t, d)
		if err != nil || started.cwd != filepath.Join(root, dir) || !strings.HasPrefix(started.prompt, "/ply-agent-start planner --project "+project+"\n") || !strings.Contains(stderr, "Agent planner, Project "+project+",") {
			t.Fatalf("%s: started %+v, stderr %q, error %v", dir, started, stderr, err)
		}
	}
	_, err := runPlanAgent(t, d, "planner", "--check")
	if err == nil || !strings.Contains(err.Error(), "ambiguous; select --project") {
		t.Fatalf("named start changed: %v", err)
	}
}

func TestAgentStartWithoutNameSkipsBrokenDefinitions(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		f.Projects[1].Repos = append(f.Projects[1].Repos, workspacedef.Repo{ID: "b-gone", Path: "b/gone"})
		f.Projects[1].Agents = []workspacedef.Agent{folderAgent("unknown-repo", "no-such-repo"), folderAgent("missing-folder", "b-gone")}
	})
	t.Chdir(filepath.Join(root, "a/app"))
	started := captureFolderAgentStart(&d)
	if _, err := runPlanAgent(t, d); err != nil || started.name != "planner" {
		t.Fatalf("started %+v, error %v", started, err)
	}
}

func TestAgentStartWithoutNameIsRefusedInsideAnAgentSession(t *testing.T) {
	for _, variable := range []string{"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID"} {
		t.Run(variable, func(t *testing.T) {
			root, d, _ := folderAgentFixture(t)
			t.Chdir(filepath.Join(root, "a/app"))
			t.Setenv(variable, "session-1")
			for _, args := range [][]string{{}, {"--here"}, {"--check"}} {
				_, err := runPlanAgent(t, d, args...)
				if err == nil || !strings.HasPrefix(err.Error(), "agent_start_inside_agent: ") {
					t.Fatalf("%v: %v", args, err)
				}
			}
			if out, err := runPlanAgent(t, d, "--print-prompt"); err != nil || !strings.HasPrefix(out, "/ply-agent-start planner --project a\n") {
				t.Fatalf("print-prompt: %s %v", out, err)
			}
		})
	}
}

func TestAgentStartWithNameIsUnchangedByFolderAndAgentSession(t *testing.T) {
	root, d, _ := folderAgentFixture(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "session-1")
	t.Setenv("HERDR_WORKSPACE_ID", "")
	t.Chdir(filepath.Join(root, "b/app"))
	_, _, err := runPlanAgentWithStderr(t, d, "planner", "--check")
	if err == nil || !strings.Contains(err.Error(), "--herdr-workspace, --new-herdr-workspace or HERDR_WORKSPACE_ID is required") {
		t.Fatalf("named check without Herdr workspace: %v", err)
	}
	out, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--check", "--herdr-workspace", "w1")
	if err != nil || !strings.Contains(out, `"herdr_workspace": "w1"`) || !strings.Contains(out, filepath.Join(root, "a/app")) || strings.Contains(stderr, "Agent planner") {
		t.Fatalf("named check %s %q %v", out, stderr, err)
	}
	started := captureFolderAgentStart(&d)
	if _, err = runPlanAgent(t, d, "planner", "--here"); err != nil || started.cwd != filepath.Join(root, "a/app") {
		t.Fatalf("named start here: %+v %v", started, err)
	}
}

func TestAgentHereEnvironmentReplacesInheritedIdentityAndWriteLocations(t *testing.T) {
	inherited := []string{"PATH=/bin", "TMPDIR=/old", "PLY_ACTOR=other", "PLY_AGENT_STARTED_BY=human", "CLAUDE_CODE_SESSION_ID=s", "CODEX_THREAD_ID=c", "GOCACHE=/shared", "PLY_AGENT_MODEL=old", "PLY_AGENT_EFFORT=old", "PLY_AGENT_QUOTA_OVERRIDE=old", "PLY_AGENT_PLAN=a:PLAN-1"}
	inherited = append(inherited, "PLY_AGENT_PROJECT=a", "PLY_AGENT_REPO=a-app", "PLY_AGENT_TASK=old-task", "PLY_AGENT_ROLE=reviewer", "PLY_AGENT_CWD=/old")
	got := agentHereEnv(inherited, "planner", []string{"TMPDIR=/r/.build/tmp", "GOCACHE=/r/.build/go-build"})
	if want := []string{"PATH=/bin", "PLY_ACTOR=planner", "PLY_AGENT_STARTED_BY=ply", "TMPDIR=/r/.build/tmp", "GOCACHE=/r/.build/go-build"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("env %q; want %q", got, want)
	}
	got = agentHereEnv(inherited, "planner", nil)
	if want := []string{"PATH=/bin", "TMPDIR=/old", "GOCACHE=/shared", "PLY_ACTOR=planner", "PLY_AGENT_STARTED_BY=ply"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("env without write locations %q; want %q", got, want)
	}
}

func TestAgentStartPreviewsCreateNoBuildDir(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	ignoreBuildDir(t, root)
	herdr := paneHerdr(t)
	leaveAgentTemp(t, filepath.Join(root, "left"), "0000aaaa", agentTempMarkerJSON("term-gone", testHerdrSocket, ""))
	if err := os.Rename(filepath.Join(root, "left"), filepath.Join(root, ".build")); err != nil {
		t.Fatal(err)
	}
	for _, preview := range []string{"--check", "--print-prompt"} {
		if _, _, err := runPlanAgentWithStderr(t, d, "planner", "--project", "a", preview); err != nil {
			t.Fatalf("%s: %v", preview, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "a/app", ".build")); !os.IsNotExist(err) {
			t.Fatalf("%s created .build: %v", preview, err)
		}
		entries, err := os.ReadDir(filepath.Join(root, ".build"))
		if err != nil || len(entries) != 2 || herdr.calls() != "" {
			t.Fatalf("%s changed the temp dirs of the workspace or read Herdr: %v %v, calls %q", preview, entries, err, herdr.calls())
		}
	}
}

func TestAgentHereGetsTempAndGoCacheInTheBuildDirs(t *testing.T) {
	const key = "agent-start:planner"
	root, d, _ := planAgentFixture(t)
	cwd := filepath.Join(root, "a/app")
	d.trustConfig, _ = checkLaunchTrust(t, "claude")
	marker := filepath.Join(root, ".build", "tmp", agentTempIDOf(key)+".json")
	var got [][]string
	var bound []string
	d.here = func(_, _, _, _, _, _ string, env []string) error {
		raw, _ := os.ReadFile(marker)
		var buildEnv []string
		for _, entry := range env {
			if !strings.HasPrefix(entry, "PLY_AGENT_") {
				buildEnv = append(buildEnv, entry)
			}
		}
		got, bound = append(got, buildEnv), append(bound, string(raw))
		return nil
	}
	_, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--project", "a", "--here")
	if err != nil || len(got) != 1 || got[0] != nil || strings.Count(stderr, "Warning: ") != 2 || !strings.Contains(stderr, cwd) || !strings.Contains(stderr, "the line .build/ in .gitignore") {
		t.Fatalf("no build dir ignored: env %q, stderr %q, %v", got, stderr, err)
	}
	ignoreBuildDir(t, cwd)
	_, stderr, err = runPlanAgentWithStderr(t, d, "planner", "--project", "a", "--here")
	if err != nil || len(got) != 2 || !reflect.DeepEqual(got[1], wantAgentBuildEnv("", cwd, key)) || strings.Count(stderr, "Warning: ") != 1 || !strings.Contains(stderr, root+":") {
		t.Fatalf("build dir ignored in cwd only: env %q, stderr %q, %v", got, stderr, err)
	}
	ignoreBuildDir(t, root)
	paneHerdr(t).panes(t, "w1:p1=term-1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	_, stderr, err = runPlanAgentWithStderr(t, d, "planner", "--project", "a", "--here")
	if err != nil || len(got) != 3 || !reflect.DeepEqual(got[2], wantAgentBuildEnv(root, cwd, key)) || strings.Contains(stderr, "Warning: ") {
		t.Fatalf("build dir ignored: env %q, stderr %q, %v", got, stderr, err)
	}
	// The agent replaces this process, so its terminal is bound before it starts.
	if bound[2] != agentTempMarkerJSON("term-1", testHerdrSocket, "planner") {
		t.Fatalf("marker when the agent starts: %q", bound[2])
	}
	if info, err := os.Stat(filepath.Join(root, ".build", "tmp", agentTempIDOf(key))); err != nil || !info.IsDir() {
		t.Fatalf("temp dir: %v", err)
	}
}

func TestAgentTabGetsTempAndGoCacheInTheBuildDirs(t *testing.T) {
	const key = "agent-start:planner"
	root, d, _ := planAgentFixture(t)
	cwd := filepath.Join(root, "a/app")
	d.trustConfig, _ = checkLaunchTrust(t, "claude")
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	_, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--project", "a")
	if err != nil || !strings.Contains(planAgentCalls(t, log), "--env PLY_ACTOR=planner --env PLY_AGENT_STARTED_BY=ply --env PLY_AGENT_MODEL=") || strings.Count(stderr, "Warning: ") != 2 || !strings.Contains(stderr, cwd) {
		t.Fatalf("no build dir ignored: %s, stderr %q, %v", planAgentCalls(t, log), stderr, err)
	}
	ignoreBuildDir(t, root)
	paneHerdr(t)
	_, stderr, err = runPlanAgentWithStderr(t, d, "planner", "--project", "a")
	want := "--env " + strings.Join(wantAgentBuildEnv(root, cwd, key), " --env ") + " --env PLY_AGENT_STARTED_BY_AGENT= --no-focus"
	if err != nil || !strings.Contains(planAgentCalls(t, log), want) || strings.Contains(stderr, "Warning: ") {
		t.Fatalf("build dir ignored: %s, stderr %q, %v", planAgentCalls(t, log), stderr, err)
	}
	if info, err := os.Stat(filepath.Join(cwd, ".build", "go-build")); err != nil || !info.IsDir() {
		t.Fatalf("Go build cache dir: %v", err)
	}
	// The temp dir is bound to the terminal of the new tab.
	own := filepath.Join(root, ".build", "tmp", agentTempIDOf(key))
	if raw, err := os.ReadFile(own + ".json"); err != nil || string(raw) != agentTempMarkerJSON("term-2", testHerdrSocket, "planner") {
		t.Fatalf("marker %s %v", raw, err)
	}
	// A resume is the same start, also when the temp dir is gone.
	if err = os.RemoveAll(own); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--project", "a", "--resume")
	if err != nil || !strings.Contains(out, `"reached": "prompt_submitted"`) || strings.Contains(stderr, "Warning: ") || !exists(own) || !exists(own+".json") {
		t.Fatalf("resume %s, stderr %q, %v", out, stderr, err)
	}
}

func TestAgentStartOfAnOldWorkValueStopsOnlyThatAgent(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	editFolderAgentDefinitions(t, root, func(f *workspacedef.Definitions) {
		old := folderAgent("old", "a-app")
		old.Work = "develop"
		f.Projects[0].Agents = append(f.Projects[0].Agents, old)
	})
	_, err := runPlanAgent(t, d, "old", "--project", "a", "--print-prompt")
	if err == nil || !strings.Contains(err.Error(), "develop") || !strings.Contains(err.Error(), "run ply agent define") {
		t.Fatalf("old work value: %v", err)
	}
	if out, err := runPlanAgent(t, d, "planner", "--project", "a", "--print-prompt"); err != nil || out == "" {
		t.Fatalf("other agent stopped: %q %v", out, err)
	}
}

func TestAgentStartWithAStoredVersionOnePolicyUsesTheDefaultAndWarns(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	store, path := corruptAgentPolicy(t)
	d.quota.policy = func() quota.PolicyStore { return store }
	if err := os.WriteFile(path, []byte(`{"kind":"PlyAgentPolicy@1","schema_version":1,"min_remaining_percent":1,"providers":{"claude":{"expert":[{"model":"claude-fable-5-2","effort":"high"}]}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	out, stderr, err := runPlanAgentWithStderr(t, d, "planner", "--project", "a", "--check")
	var plan agentStartPlan
	if err != nil || json.Unmarshal([]byte(out), &plan) != nil || plan.Choice.Model != "claude-fable-5-2" || plan.Choice.Effort != "high" {
		t.Fatalf("start refused %s %v", out, err)
	}
	if !strings.Contains(stderr, "warning: agent policy could not be read; using default policy") || !strings.Contains(stderr, path) {
		t.Fatalf("no warning: %s", stderr)
	}
}

func TestAgentStartLetsAReviewerUseASkewedProvider(t *testing.T) {
	for _, tc := range []struct {
		role      string
		codexLeft float64
		want      string
	}{
		{"reviewer", 5, `"status": "ok"`},
		{"developer", 5, `"code": "quota_skewed"`},
		{"reviewer", 0, `"code": "quota_floor"`},
	} {
		t.Run(fmt.Sprintf("%s %.0f", tc.role, tc.codexLeft), func(t *testing.T) {
			root, d, _ := planAgentFixture(t)
			_, err := workspacedef.Apply(root, func(f *workspacedef.Definitions) (bool, error) {
				a := &f.Projects[0].Agents[0]
				a.Role, a.Provider, a.Model = tc.role, "codex", "gpt-6-astra"
				return true, nil
			}, func(workspacedef.Definitions) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			d.quota = goalQuota(tc.codexLeft, 90).readers(t)
			out, err := runPlanAgent(t, d, "planner", "--project", "a", "--check")
			if err != nil || !strings.Contains(out, tc.want) {
				t.Fatalf("check %s %v", out, err)
			}
		})
	}
}

func TestAgentCheckMeasuresClaudeModelsWithRefresh(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	fakes := goalQuota(90, 50)
	fakes.claudeModels = measuredFable(40)
	d.quota = fakes.readers(t)
	if out, err := runPlanAgent(t, d, "planner", "--project", "a", "--check"); err != nil {
		t.Fatalf("check %s %v", out, err)
	}
	if len(fakes.measures) != 1 || fakes.measures[0] != quota.ClaudeMeasureUnpaced {
		t.Fatalf("measures %v, want one unpaced", fakes.measures)
	}
}

func TestAgentStartSuppliesDefinitionPlanAndWakeWithoutLearning(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	if _, err := runPlan(t, root, planV1Snapshot, "add", "--project", "a", "--actor", "planner", "--reason", "role"); err != nil {
		t.Fatal(err)
	}
	_, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Agents[0].Prompt = "Check open work. Role plan: PLAN-1."
		return true, nil
	}, func(workspacedef.Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	_, err = runAgentLearning(t, "add", "planner", "--what", "One observation", "--evidence", "Its evidence", "--next", "Check the result")
	if err != nil {
		t.Fatal(err)
	}
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	d.start, d.resume = agentstart.StartAgent, agentstart.ResumeAgent
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	calls := planAgentCalls(t, log)
	for _, want := range []string{"Check open work.", "next.md", "PLY_AGENT_PLAN=a:PLAN-1"} {
		if !strings.Contains(calls, want) {
			t.Errorf("launch lacks %q", want)
		}
	}
	// The agent reads its learning when it chooses to; the prompt does not carry it.
	for _, unwanted := range []string{"Learning:", "One observation", "Its evidence"} {
		if strings.Contains(calls, unwanted) {
			t.Errorf("launch carries learning %q", unwanted)
		}
	}
	if strings.Contains(calls, "ply agent hello") {
		t.Error("bound session was asked to register")
	}
	reg, err := d.register.store()
	if err != nil {
		t.Fatal(err)
	}
	post, err := agentPost(reg, "claude:s1")
	if err != nil || post.Plan == nil || post.Plan.String() != "a:PLAN-1" {
		t.Errorf("plan %v, err %v", post.Plan, err)
	}
	job, err := executeLoop(t, "", "job", "show", "backlog-round-planner", "--project", "a", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var wake loop.Job
	decodeAssignmentJSON(t, job, &wake)
	if wake.Owner != "planner" || wake.Type != loop.WakeJob || !wake.Enabled || wake.Schedule != "0 * * * *" {
		t.Fatal(job)
	}
	// A completed receipt remains readable after the agent records more learning.
	if _, err := runAgentLearning(t, "add", "planner", "--what", "New learning", "--evidence", "Checked", "--next", "Use it"); err != nil {
		t.Fatal(err)
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume"); err != nil {
		t.Fatal(err)
	}
	editFolderAgentDefinitions(t, root, func(defs *workspacedef.Definitions) {
		defs.Projects[0].Agents[0].Prompt += " Different work."
	})
	if _, err := runPlanAgent(t, d, "planner", "--project", "a", "--resume"); err == nil || !strings.Contains(err.Error(), "input_mismatch") {
		t.Fatalf("changed definition must not resume: %v", err)
	}
	if calls != planAgentCalls(t, log) {
		t.Fatal("a read-only resume sent more Herdr calls")
	}
}

func TestAgentStartHereProvidesHelloAndKeepsExistingWakeSchedule(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	if _, err := executeLoop(t, `{"id":"my-job","owner":"planner","type":"wake","schedule":"15 * * * *","enabled":false}`, "job", "add", "--project", "a"); err != nil {
		t.Fatal(err)
	}
	d.here = func(_, _, _, _, prompt, _ string, _ []string) error {
		if !strings.Contains(prompt, "ply agent hello --name planner --role planner --project a --repo a-app") {
			t.Errorf("missing hello: %s", prompt)
		}
		return nil
	}
	if _, err := runPlanAgent(t, d, "planner", "--project", "a", "--here"); err != nil {
		t.Fatal(err)
	}
	out, err := executeLoop(t, "", "job", "list", "--project", "a", "--owner", "planner", "--format", "json")
	if err != nil {
		t.Fatal(err)
	}
	var listed loopJobList
	decodeAssignmentJSON(t, out, &listed)
	if len(listed.Jobs) != 1 || listed.Jobs[0].ID != "my-job" || listed.Jobs[0].Enabled || listed.Jobs[0].Schedule != "15 * * * *" {
		t.Fatal(out)
	}
}

func TestAgentStartWakeFailureLeavesNoTabOrAgent(t *testing.T) {
	_, d, _ := planAgentFixture(t)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CODEX_THREAD_ID", "")
	_, err := executeLoop(t, `{"id":"backlog-round-planner","owner":"other","type":"wake","schedule":"15 * * * *","enabled":true}`, "job", "add", "--project", "a")
	if err != nil {
		t.Fatal(err)
	}
	binary, log := fakeHerdrBinary(t)
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	d.start = agentstart.StartAgent
	if _, err := runPlanAgent(t, d, "planner", "--project", "a"); err == nil || !strings.Contains(err.Error(), "job_exists") {
		t.Fatalf("want wake job conflict, got %v", err)
	}
	calls, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if strings.Contains(string(calls), "tab create") || strings.Contains(string(calls), "agent start") {
		t.Fatalf("Herdr launched before the wake job check: %s", calls)
	}
}

func TestAgentStartsInItsDefinedSpaceWithItsOwnTabName(t *testing.T) {
	root, d, _ := planAgentFixture(t)
	file := filepath.Join(root, "space.json")
	if err := os.WriteFile(file, []byte(`{"name":"planner","space":"Team A","role":"planner","repo":"a-app","work":"expert","enabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgentDefinition(t, "define", "--file", file); err != nil {
		t.Fatal(err)
	}
	binary, log := fakeHerdrBinary(t)
	d.start = agentstart.StartAgent
	d.resolveHerdr = func() (agentstart.HerdrBinary, error) { return binary, nil }
	if out, err := runPlanAgent(t, d, "planner", "--new-herdr-workspace"); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	calls := planAgentCalls(t, log)
	if !strings.Contains(calls, "--label Team A ") || !strings.Contains(calls, "tab rename w1:t2 planner") {
		t.Fatal(calls)
	}
}
